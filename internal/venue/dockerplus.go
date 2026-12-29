package venue

// The docker+ssh:// venue: the worker's own docker daemon, driven through its socket forwarded over ssh (steps#206). No binary is pushed and the step's command never runs over ssh (only the venue's own housekeeping does: a readiness wait, a reclamation watch); the step's tree goes into a volume, the step runs in a container that mounts it, and its outputs are read back out.

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jtarchie/steps/internal/dockerapi"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/treedigest"
	"github.com/jtarchie/steps/internal/wire"
)

// workdir is where the step's tree is mounted in its container: the path the step asked for (shell.BuildDir, GetDir, PutDir), never a local one, so it reads the same on every worker.
func (s *plusSession) workdir() string {
	if s.spec.Workdir != "" {
		return s.spec.Workdir
	}

	return shell.BuildDir("")
}

var (
	errLocalDaemon     = errors.New("local: reaches this machine's docker daemon")
	errNoImageOnDocker = errors.New("a docker+ worker runs every step in a container, and this step names no image")
	errPlusClosed      = errors.New("the worker session is closed")
)

// plusRunner holds its session by pointer so a WithLabel copy shares one worker.
type plusRunner struct {
	label string
	s     *plusSession
	// subdir runs this copy's commands below the step's tree, in the same session.
	subdir string
}

type plusSession struct {
	// carry puts close's own context under the span the session was opened under, so what it removes is traced there; nil until ensure.
	carry  func(context.Context) context.Context
	worker Worker
	spec   shell.RunnerSpec
	// reach is nil for local:, whose daemon is this machine's.
	reach  func(context.Context, Worker) (*ssh.Client, error)
	socket string
	// daemonNetwork is how the ssh server is asked to reach the daemon: its unix socket, or for fly://, whose ssh server forwards no socket, a TCP port on the machine's loopback.
	daemonNetwork string
	// workerWait is reachWaiting's first pause, a field so a test need not sit through a second of it.
	workerWait time.Duration
	// namespace keeps workers sharing one daemon from sharing its cache.
	namespace string
	// runID is the run whose outputs this session pins, read when it connects: close runs under no step's context.
	runID string
	// goos and goarch are the daemon's own, for the placement record.
	goos, goarch string
	// imageDigest is what the step's image resolved to on that daemon, asked once its container has run: before that, nothing has pulled it.
	imageDigest atomic.Pointer[string]
	// drainScript watches the machine's metadata for its own reclamation; empty for a machine nobody reclaims.
	drainScript string
	drain       atomic.Pointer[string]

	mu        sync.Mutex
	attempted bool
	startErr  error
	closed    bool

	conn *liveSSH
	// shared is a conn the registry keeps for every session on the worker, which this session's close leaves open.
	shared bool
	// reused is a shared connection this session found already up, until its daemon has answered through it.
	reused bool
	docker *dockerapi.Client
	inner  shell.Runner
	holder string
	work   string
	// emptyTree is a step whose tree began empty with nothing mounted into it, so the work volume alone is the tree.
	emptyTree bool
	volumes   []string
	// outputs are the declared outputs that got a plain volume of their own: only those can be held, since an overlay's data is visible only while something mounts it.
	outputs map[string]string
	// layered are declared outputs that are inputs from this machine, by their overlay, when the outputs are fetched: home already holds the lower, so only the upper has to travel.
	layered map[string]string
	// edited are declared outputs that are inputs too, by their overlay, when the step's outputs stay on the worker: the merged tree is held rather than its changes sent home (steps#412).
	edited map[string]string
	// flats are the edited outputs' trees as last copied out of their overlays, which is what gets filed.
	flats map[string]flatCopy
	// uppers names each overlay's upper volume.
	uppers map[string]string
	// kept are volumes now named by a digest, which outlive the session.
	kept map[string]bool
	// leaving reports, at close, that the process is going down with this step's run left to resume.
	leaving func() bool
	// fetchMu serializes fetches: an agent's concurrent tool calls would otherwise swap the same local paths and write kept at once.
	fetchMu sync.Mutex
	// stale is a write whose fetch was deferred, owed by the next Sync.
	stale     atomic.Bool
	heldMu    sync.Mutex
	held      map[string]string
	heldSizes map[string]int64

	sent, received atomic.Int64
	// filled are cache entries poured for this step, which outlive it and so are disk it cost the worker.
	filled []string
	// volumeBytes is weighed with the last held output, after each command; nil for a step that held none, since weighing alone would cost a container of its own.
	volumeBytes atomic.Pointer[int64]
	// reapBound, when set, replaces taskCacheReapBound.
	reapBound time.Duration
}

// newPlusSession picks how the worker's sshd is reached, and for a machine steps provisioned, how it hears of its own reclamation.
func newPlusSession(worker Worker, spec shell.RunnerSpec) *plusSession {
	s := &plusSession{worker: worker, spec: spec, conn: &liveSSH{}, kept: map[string]bool{}, uppers: map[string]string{}, socket: worker.Socket, daemonNetwork: "unix", workerWait: workerWaitFirst}

	switch worker.Scheme {
	case SchemeAWS:
		s.reach, s.drainScript, s.socket = awsSSHClient, awsDrainScript(), cloudDockerSocket
	case SchemeGCP:
		s.reach, s.drainScript, s.socket = gcpDockerClient, gcpDrainScript(), cloudDockerSocket
	case SchemeDO:
		// No spot capacity, so no notice to watch for.
		s.reach, s.socket = doSSHClient, cloudDockerSocket
	case SchemeFly:
		// No spot capacity either.
		s.reach, s.socket, s.daemonNetwork = flySSHClient, flyDaemon, "tcp"
	case SchemeLocal:
		// This machine's own daemon, no ssh; the root names a cache of its own, so two local: workers on one daemon are two caches.
		s.namespace = localNamespace(worker.Root)
	case SchemeSSH, SchemeDockerSSH:
		s.reach = sshClientFor
	}

	return s
}

// swept remembers which workers this process has already swept for what dead processes left.
var swept sync.Map //nolint:gochecknoglobals // per-process memory of a once-per-worker chore

func newPlusRunner(worker Worker, spec shell.RunnerSpec) (shell.Runner, error) {
	if spec.Image == "" {
		spec.Image = spec.ContainerImage
	}

	if spec.Image == "" {
		return nil, fmt.Errorf("%w %s: %w", ErrWorker, worker.Address(), errNoImageOnDocker)
	}

	return plusRunner{s: newPlusSession(worker, spec)}, nil
}

func (r plusRunner) Exec(ctx context.Context, cmd shell.Command) (shell.Result, error) {
	var res shell.Result

	err := r.around(ctx, func(inner shell.Runner) error {
		var runErr error

		res, runErr = inner.Exec(ctx, cmd)

		return runErr //nolint:wrapcheck // shell's error is the step's
	})
	if err == nil {
		err = r.s.evictionOfData(ctx, cmd, res)
	}

	return res, err
}

func (r plusRunner) WithLabel(label string) shell.Runner {
	r.label = label

	return r
}

func (r plusRunner) Close() error { return r.s.close() }

// InSubdir runs r's commands in rel below the step's tree, through the same volumes.
func (r plusRunner) InSubdir(rel string) shell.Runner {
	r.subdir = path.Join(r.subdir, rel)

	return r
}

// Sync brings home the outputs of every write since the last one.
func (r plusRunner) Sync(ctx context.Context) error {
	if !r.s.stale.Swap(false) {
		return nil
	}

	failed := r.s.conn.current()

	err := r.s.fetch(ctx)
	if _, wait := shell.WorkerWait(ctx); wait && err != nil && ctx.Err() == nil && unreachable(err) && r.s.reach != nil {
		err = r.s.refetch(ctx, failed)
	}

	if err != nil {
		r.s.stale.Store(true)
		r.s.conn.suspect.Store(true)
	}

	return err
}

func (r plusRunner) placement() (Placement, bool) { return r.s.placement() }

func (r plusRunner) reclaimed() (string, bool) {
	reason := r.s.drain.Load()
	if reason == nil {
		return "", false
	}

	return *reason, true
}

// around runs one command and then brings the outputs home, even after a nonzero exit, because the local tree must reflect the worker the moment a Run* returns (an assert: reads it).
func (r plusRunner) around(ctx context.Context, run func(shell.Runner) error) (err error) {
	// The cloud is asked only about a session that was up: a first connection refused (a host key, a Windows instance) is the setup's answer, not a machine taken.
	up := r.s.isUp()

	defer func() { err = r.s.evictionOf(ctx, err, up) }()

	inner, err := r.s.ensure(ctx)
	if err != nil {
		return err
	}

	up = true

	if r.label != "" {
		inner = inner.WithLabel(r.label)
	}

	inner, err = shell.InSubdir(inner, r.subdir)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	runErr := run(inner)
	r.s.noteImage(ctx)

	if runErr != nil && !shell.IsExitError(runErr) {
		r.s.conn.suspect.Store(true)

		return runErr
	}

	if shell.IsFetchDeferred(ctx) && !shell.IsReadOnly(ctx) {
		r.s.stale.Store(true)

		return runErr
	}

	err = r.s.fetch(ctx)
	if err != nil {
		r.s.conn.suspect.Store(true)

		return err
	}

	return runErr
}

// A failed first connection sticks: a worker that never answered costs one timeout, not one per command.
func (s *plusSession) ensure(ctx context.Context) (shell.Runner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, fmt.Errorf("%w %s: %w", ErrWorker, s.worker.Address(), errPlusClosed)
	}

	if !s.attempted {
		s.attempted = true
		s.carry = events.CarryTrace(ctx)

		err := s.connect(ctx)

		switch {
		case err == nil:
		case s.spec.WorkerTag == "":
			// An untagged image: step named no worker, so the error names the docker it actually asked.
			s.startErr = fmt.Errorf("this machine's docker (an untagged image: step runs there through volumes): %w", err)
		default:
			s.startErr = reachFailure(s.worker, err)
		}

		return s.inner, s.startErr
	}

	if s.startErr != nil {
		return nil, s.startErr
	}

	// Not sticky: a redial that fails leaves the next command free to try again.
	err := s.redial(ctx)
	if err != nil {
		return nil, err
	}

	return s.inner, nil
}

func (s *plusSession) isUp() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.inner != nil
}

func (s *plusSession) daemonName() string { return s.worker.Address() + ":" + s.socket }

// unanswered reads a failed dial, never under a context already ended, which is the job stopping. A machine its cloud calls gone is re-placed: what the dial heard, or one ask after it failed, which is how a joiner on a machine that died under its holder is found (#381) without asking before every join; never over a mapping at fault, which no machine dying explains. A machine handed out from its idle window with nothing proving it alive that no longer answers was most likely reclaimed while kept warm, so it is re-placed too.
func (s *plusSession) unanswered(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}

	var heard cloudGone
	if errors.As(err, &heard) {
		return fmt.Errorf("%w (%s): %w", ErrEvicted, heard.reason, err)
	}

	if s.spec.ReusedWarm != nil {
		return fmt.Errorf("%w (the machine kept warm did not answer): %w", ErrEvicted, err)
	}

	var asked cloudAsked
	if errors.Is(err, ErrWorker) || errors.As(err, &asked) {
		return err
	}

	reason, gone, askErr := reclaimedNow(ctx, s.worker)
	if askErr == nil && gone {
		return fmt.Errorf("%w (%s): %w", ErrEvicted, reason, err)
	}

	return err
}

// reclaimedWhileKept is a warm reuse its cloud says was taken while idle, which is not dialed: an aws:// one would wait out SSM's whole registration bound (#351). Not marked as unanswered, since the cloud answered.
func (s *plusSession) reclaimedWhileKept(ctx context.Context) error {
	if s.spec.ReusedWarm == nil {
		return nil
	}

	reason, reclaimed := s.spec.ReusedWarm(ctx)
	if !reclaimed {
		return nil
	}

	return fmt.Errorf("%w (kept warm, reclaimed while idle: %s)", ErrEvicted, reason)
}

// keepHouse is what every connect owes the worker's disk before its step adds to it; one call so a test can hold connect to all of it.
func (s *plusSession) keepHouse(ctx context.Context) {
	s.tidy(ctx)
	s.reapTaskCaches(ctx)
	s.boundTaskCaches(ctx)
}

func (s *plusSession) connect(ctx context.Context) error {
	err := s.reclaimedWhileKept(ctx)
	if err != nil {
		return err
	}

	dial, err := s.dialDaemon(ctx)
	if err != nil {
		return s.unanswered(ctx, err)
	}

	// Here, not in dialDaemon: only a step's session records a placement, and a pull would pay the round trip for nothing. Recorded, not relied on.
	s.goos, s.goarch, _ = s.docker.Platform(ctx)

	s.watchDrain()

	s.runID = events.RunID(ctx)

	s.keepHouse(ctx)

	s.leaving = func() bool { return shell.LeavingForRestart(ctx) }

	holder, adoptable := s.holderName(ctx)

	mounts, adopted, err := s.adopt(ctx, holder, adoptable)
	if err != nil {
		return err
	}

	if !adopted {
		mounts, err = s.lay(ctx, holder, adoptable)
		if err != nil {
			return err
		}
	}

	spec := s.spec
	spec.WorkerTag = ""
	spec.DockerHost = s.daemonName()
	spec.DockerDial = dial
	spec.Redial = s.redialUnder
	// The caller's values too: checkout: git's credential header exists nowhere in this process's environment.
	env := resolveEnv(spec.Env)
	if len(s.spec.EnvValues) > 0 {
		env = maps.Collect(maps.All(env))
		maps.Copy(env, s.spec.EnvValues)
	}

	spec.EnvValues = withWorkerTag(env, s.spec.WorkerTag)
	spec.Volumes = mounts
	spec.MountPath = s.workdir()

	s.inner, err = shell.NewRunner(spec)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	return nil
}

// lay makes the step's volumes and the holder that mounts them, and fills them with the step's tree.
func (s *plusSession) lay(ctx context.Context, holder string, adoptable bool) ([]dockerapi.Bind, error) {
	work, err := s.newVolume(ctx, "work")
	if err != nil {
		return nil, err
	}

	s.work = work.Name

	mounts, files, err := s.compose(ctx)
	if err != nil {
		return nil, err
	}

	caches, err := s.cacheMounts(ctx)
	if err != nil {
		return nil, err
	}

	mounts = append(mounts, caches...)

	labels := shell.OwnershipLabels()
	if adoptable {
		labels[shell.RunLabel] = s.runID

		labels[sessionLabel], err = s.layout(mounts)
		if err != nil {
			return nil, err
		}
	}

	s.holder, err = s.docker.CreateHolder(ctx, holder, treedigest.Image, labels, mounts)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	err = s.openRoots(ctx, mounts)
	if err != nil {
		return nil, err
	}

	if len(files) > 0 {
		err = s.pourFiles(ctx, files)
		if err != nil {
			return nil, err
		}
	}

	return mounts, nil
}

// sessionLabel carries a holder's layout, so a restarted steps resuming the same step adopts the volumes its command is still writing (steps#306).
const sessionLabel = "steps.session"

// sessionLayout is what a session made on the worker, as the holder's label records it.
type sessionLayout struct {
	Work      string            `json:"work"`
	Volumes   []string          `json:"volumes"`
	Outputs   map[string]string `json:"outputs"`
	Layered   map[string]string `json:"layered"`
	Edited    map[string]string `json:"edited,omitempty"`
	Uppers    map[string]string `json:"uppers"`
	EmptyTree bool              `json:"empty_tree"`
	Mounts    []dockerapi.Bind  `json:"mounts"`
}

func (s *plusSession) layout(mounts []dockerapi.Bind) (string, error) {
	encoded, err := json.Marshal(sessionLayout{Work: s.work, Volumes: s.volumes, Outputs: s.outputs, Layered: s.layered, Edited: s.edited, Uppers: s.uppers, EmptyTree: s.emptyTree, Mounts: mounts})
	if err != nil {
		return "", fmt.Errorf("recording the step's volumes: %w", err)
	}

	return string(encoded), nil
}

// holderName is derived from the run and the step's place in it when there is one, so a restarted steps resuming that step finds its holder; random otherwise.
func (s *plusSession) holderName(ctx context.Context) (string, bool) {
	key := shell.CommandKey(ctx)
	if s.runID == "" || key == "" {
		return "steps-holder-" + randomSuffix(), false
	}

	sum := sha256.Sum256([]byte(s.namespace + "\x00" + s.runID + "\x00" + key))

	return "steps-holder-" + hex.EncodeToString(sum[:12]), true
}

// adopt takes over the holder a previous steps process left for this step, with the volumes it mounts, so a command it left running writes where this session reads.
func (s *plusSession) adopt(ctx context.Context, holder string, adoptable bool) ([]dockerapi.Bind, bool, error) {
	if !adoptable {
		return nil, false, nil
	}

	labels, err := s.docker.ContainerLabels(ctx, holder)
	if dockerapi.IsNotFound(err) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("%w", err)
	}

	var layout sessionLayout

	err = json.Unmarshal([]byte(labels[sessionLabel]), &layout)
	if err != nil {
		return nil, false, fmt.Errorf("reading the volumes holder %s records: %w", holder, err)
	}

	s.holder, s.work, s.volumes, s.emptyTree = holder, layout.Work, layout.Volumes, layout.EmptyTree
	s.outputs, s.layered, s.edited = layout.Outputs, layout.Layered, layout.Edited
	if layout.Uppers != nil {
		s.uppers = layout.Uppers
	}

	slog.InfoContext(ctx, "venue.docker.adopted", "worker", s.worker.Address(), "holder", holder)

	return layout.Mounts, true, nil
}

// compose lays the step's tree out as volumes: each input directory a copy-on-write view of a cached tree, each empty output a plain volume of its own, and the work volume under them for whatever else the tree holds.
func (s *plusSession) compose(ctx context.Context) ([]dockerapi.Bind, []string, error) {
	mounts := []dockerapi.Bind{volumeMount(s.work, s.workdir(), false)}
	s.outputs, s.layered, s.edited = map[string]string{}, map[string]string{}, map[string]string{}

	declared := map[string]bool{}
	for _, name := range s.spec.Fetch {
		declared[name] = true
	}

	var files []string

	if s.spec.Cwd != "" {
		entries, err := os.ReadDir(s.spec.Cwd)
		if err != nil {
			return nil, nil, fmt.Errorf("%w", err)
		}

		for _, entry := range entries {
			name, local := entry.Name(), filepath.Join(s.spec.Cwd, entry.Name())

			if !entry.IsDir() {
				files = append(files, name)

				continue
			}

			mount, err := s.mountFor(ctx, name, local, declared[name])
			if err != nil {
				return nil, nil, err
			}

			mounts = append(mounts, mount)
		}
	}

	remote, err := s.remoteMounts(ctx, declared)
	if err != nil {
		return nil, nil, err
	}

	mounts = append(mounts, remote...)
	s.emptyTree = len(mounts) == 1 && len(files) == 0

	return mounts, files, nil
}

// remoteMounts places each input a worker holds; one the step also declares as an output is noted as edited.
func (s *plusSession) remoteMounts(ctx context.Context, declared map[string]bool) ([]dockerapi.Bind, error) {
	mounts := make([]dockerapi.Bind, 0, len(s.spec.RemoteInputs))

	for name, input := range s.spec.RemoteInputs {
		volume, err := s.placeRemote(ctx, name, input)
		if err != nil {
			return nil, err
		}

		if declared[name] {
			s.edited[name] = volume
		}

		mounts = append(mounts, volumeMount(volume, path.Join(s.workdir(), name), false))
	}

	return mounts, nil
}

// cacheMounts finds or makes each of the step's cache volumes on this worker, mounted over the empty stand-in the tree carried.
func (s *plusSession) cacheMounts(ctx context.Context) ([]dockerapi.Bind, error) {
	mounts := make([]dockerapi.Bind, 0, len(s.spec.Caches))

	for rel, key := range s.spec.Caches {
		mount := s.taskCacheMount(ctx, key, path.Join(s.workdir(), rel))

		ttl := s.spec.CacheTTLs[key]
		if ttl == 0 && s.worker.TaskCacheMax > 0 {
			// A bounded worker evicts by last use, so every mount stamps one; this cache never expires by age.
			ttl = math.MaxInt64
		}

		if ttl > 0 {
			s.expireCache(ctx, key, mount.Source, ttl)
		}

		_, err := s.docker.CreateVolume(ctx, mount.Source, mount.Labels, nil)
		if err != nil {
			return nil, fmt.Errorf("cache %q: %w", rel, err)
		}

		mounts = append(mounts, mount)
	}

	return mounts, nil
}

// taskCacheMount is one cache's volume at target, labelled at the mount too: a reap between the CreateVolume above and the container's create leaves docker to make the volume there, and only labels it carries let a later reap find it.
func (s *plusSession) taskCacheMount(ctx context.Context, key, target string) dockerapi.Bind {
	mount := volumeMount(taskCacheVolume(s.namespace, key), target, false)
	mount.Labels = taskCacheLabels(ctx, key)

	return mount
}

// expireCache restamps key's last use and, when the stamp it replaces is older than ttl, removes the cache volume, so the CreateVolume after it makes the cache empty. A stamp is an empty volume remade at each mount, and its age is the gap between the two stamps' CreatedAt: both set by the engine's own clock, so neither the daemon's clock nor anything a container can write judges it. Best effort: a stamp that cannot be read or made keeps the cache warm.
func (s *plusSession) expireCache(ctx context.Context, key, volume string, ttl time.Duration) {
	stamp := taskCacheStamp(s.namespace, key)

	last, err := s.docker.InspectVolume(ctx, stamp)
	if err == nil || dockerapi.IsNotFound(err) {
		err = s.docker.RemoveVolume(ctx, stamp)
	}

	var now dockerapi.Volume
	if err == nil {
		now, err = s.docker.CreateVolume(ctx, stamp, taskCacheLabels(ctx, key), nil)
	}

	if err != nil {
		slog.WarnContext(ctx, "venue.docker.task_cache_stamp_failed", "worker", s.worker.Address(), "volume", volume, "error", err)

		return
	}

	// No earlier stamp is a cache from before its ttl, or a first use: fresh, as Concourse's migration stamped every existing cache now().
	if last.CreatedAt.IsZero() || now.CreatedAt.Sub(last.CreatedAt) <= ttl {
		return
	}

	// Never forced: a volume a container mounts is refused, which keeps a running step's cache whole and this step's warm.
	err = s.docker.RemoveVolume(ctx, volume)
	if err != nil {
		slog.InfoContext(ctx, "venue.docker.task_cache_expiry_refused", "worker", s.worker.Address(), "volume", volume, "error", err)

		return
	}

	slog.InfoContext(ctx, "venue.docker.task_cache_expired", "worker", s.worker.Address(), "volume", volume, "ttl", ttl)
	events.MeasureStep(ctx, events.IntMeasure("steps.task_cache.expired", 1))
}

// taskCacheStamp names the empty volume whose CreatedAt is a cache's last use on this worker, for a cache with a ttl.
func taskCacheStamp(namespace, key string) string {
	sum := sha256.Sum256([]byte(namespace + "\x00" + key + "\x00used"))

	return "steps-tc-used-" + hex.EncodeToString(sum[:16])
}

// taskCacheVolume names a step's cache on this worker. Not in sessionPrefixes, so neither a session's teardown nor eviction ever removes it; reapTaskCaches does, once its pipeline stops naming it, and boundTaskCaches where the mapping says ?task_cache_max=. Unbounded otherwise, as Concourse's are.
func taskCacheVolume(namespace, key string) string {
	sum := sha256.Sum256([]byte(namespace + "\x00" + key))

	return "steps-tc-" + hex.EncodeToString(sum[:16])
}

// mountFor places one top-level directory; an empty declared output gets a fresh volume, which is what lets it be held afterwards without a copy.
func (s *plusSession) mountFor(ctx context.Context, name, local string, output bool) (dockerapi.Bind, error) {
	target := path.Join(s.workdir(), name)

	if output && isEmptyDir(local) {
		volume, err := s.newVolume(ctx, "out")
		if err != nil {
			return dockerapi.Bind{}, err
		}

		s.outputs[name] = volume.Name

		return volumeMount(volume.Name, target, false), nil
	}

	volume, err := s.placeLocal(ctx, name, local)
	if err != nil {
		return dockerapi.Bind{}, fmt.Errorf("input %q: %w", name, err)
	}

	switch {
	case output && s.spec.DeferFetch:
		s.edited[name] = volume
	case output:
		s.layered[name] = volume
	}

	return volumeMount(volume, target, false), nil
}

// volumeMount always says nocopy: docker otherwise fills an empty volume, mode and contents, from whatever the image has at the mount path, on every first mount, undoing openRoots.
func volumeMount(volume, target string, readOnly bool) dockerapi.Bind {
	return dockerapi.Bind{Source: volume, Target: target, ReadOnly: readOnly, NoCopy: true}
}

func isEmptyDir(dir string) bool {
	entries, err := os.ReadDir(dir)

	return err == nil && len(entries) == 0
}

// pourFiles sends the tree's top-level files, which no volume can be mounted over, into the work volume.
func (s *plusSession) pourFiles(ctx context.Context, names []string) error {
	reader, writer := io.Pipe()

	go func() { writer.CloseWithError(wire.PackPaths(writer, s.spec.Cwd, names)) }()

	err := s.docker.PutArchive(ctx, s.holder, s.workdir(), &byteCounter{r: reader, n: &s.sent})

	_ = reader.CloseWithError(io.ErrClosedPipe)

	if err != nil {
		return fmt.Errorf("sending the step's files: %w", err)
	}

	return nil
}

// daemonDialer opens what the engine API rides on: a streamlocal channel over ssh, or for local: this machine's own socket.
func (s *plusSession) daemonDialer(ctx context.Context) (func(context.Context) (net.Conn, error), error) {
	if s.reach == nil {
		host, err := dockerapi.ResolveHost()
		if err != nil {
			return nil, fmt.Errorf("%w", err)
		}

		network, address, ok := strings.Cut(host, "://")
		if !ok || (network != "unix" && network != "tcp") {
			return nil, fmt.Errorf("%w: this machine's docker host %q is neither a unix socket nor tcp", errLocalDaemon, host)
		}

		s.socket = address

		return func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}, nil
	}

	err := s.connectSSH(ctx)
	if err != nil {
		return nil, err
	}

	// Through whichever connection is current, so a redial reaches the daemon without rebuilding what was made on it.
	return func(ctx context.Context) (net.Conn, error) {
		return s.conn.current().DialContext(ctx, s.daemonNetwork, s.socket)
	}, nil
}

// connectSSH rides the connection the registry shares for the worker, when ctx carries one, dialling only when it is not up.
func (s *plusSession) connectSSH(ctx context.Context) error {
	if shared := sharedSSH(ctx, s.worker); shared != nil {
		s.conn, s.shared = shared, true
	}

	before := s.conn.current()

	err := s.conn.connect(ctx, s.dialSSH)
	if err != nil {
		return err
	}

	s.reused = s.shared && before != nil && s.conn.current() == before

	return nil
}

// redial replaces a connection that ended (a dropped tunnel, a keepalive that gave up): the volumes, holder and container live on the daemon, so the step's tree is where it was.
func (s *plusSession) redial(ctx context.Context) error {
	// A reattachable command (a task's run:, a resource's in:/out:) rides through a drop (steps#306); an exec a drop interrupted is still killed before the next one runs (see the shell runner's orphans).
	redialed, err := s.conn.redial(ctx, s.dialSSH)
	if err != nil {
		return reachFailure(s.worker, notAnswering(fmt.Errorf("dialling again after the connection dropped: %w", err)))
	}

	if redialed {
		s.watchDrain()
	}

	return nil
}

// refetch dials the worker afresh and fetches once more, for an answered agent whose fetch the connection failed: a worker merely asleep has the outputs, so this waits for it rather than lose them.
func (s *plusSession) refetch(ctx context.Context, failed *ssh.Client) error {
	// Replaced whether or not it looks gone: a connection that survived a sleep can answer a keepalive and still not carry a transfer.
	err := s.conn.replace(ctx, failed, s.dialSSH)
	if err != nil {
		return fmt.Errorf("%w %s: dialling again after the connection dropped: %w", ErrWorker, s.worker.Address(), err)
	}

	s.watchDrain()

	return s.fetch(ctx)
}

// redialUnder is redial for a command that lost its connection mid-read, which is suspect until a probe says otherwise.
func (s *plusSession) redialUnder(ctx context.Context) error {
	s.conn.suspect.Store(true)

	return s.redial(ctx)
}

// dialSSH waits only under a ctx an agent's tool call marked: nothing is in flight before a command, and a task's ctx is never marked. Spanned here, at the one place a dial happens, so a session riding a shared connection shows none (#409).
func (s *plusSession) dialSSH(ctx context.Context) (*ssh.Client, error) {
	ctx, end := events.StartSpan(ctx, "ssh connect")
	client, err := s.reachWaiting(ctx)
	end(err)

	return client, err
}

// localNamespace is "" for a bare local: and a short hash of the root otherwise.
func localNamespace(root string) string {
	if root == "" {
		return ""
	}

	sum := sha256.Sum256([]byte(root))

	return hex.EncodeToString(sum[:4]) + "-"
}

// dialDaemon reaches the daemon and readies the busybox every holder and digest runs on, all before any file moves.
func (s *plusSession) dialDaemon(ctx context.Context) (func(context.Context) (net.Conn, error), error) {
	dial, err := s.daemonDialer(ctx)
	if err != nil {
		return nil, notAnswering(err)
	}

	s.docker, err = dockerapi.NewDialer(s.daemonName(), dial)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	// Named here: a socket nothing listens on is otherwise the first PutArchive's opaque failure.
	err = s.pingThrough(ctx)
	if err != nil && s.reach == nil {
		return nil, fmt.Errorf("the docker daemon at %s did not answer: %w (local: uses this machine's daemon, found through DOCKER_HOST or the docker context in use)", s.socket, err)
	}

	if err != nil {
		return nil, notAnswering(daemonSilent(ctx, dial, s.socket, err))
	}

	reached(s.spec)

	// Containers a dead steps process on this machine left on the worker; nothing else would ever reclaim them.
	if _, done := swept.LoadOrStore("docker "+s.daemonName(), true); !done {
		shell.SweepOrphanedContainersOn(ctx, s.docker)
	}

	if !s.docker.ImagePresent(ctx, treedigest.Image) {
		err = s.docker.Pull(ctx, treedigest.Image, io.Discard)
		if err != nil {
			return nil, fmt.Errorf("%w", err)
		}
	}

	return dial, nil
}

// pingThrough pings the daemon. A shared connection can be dead before keepalive says so, so a session that only found it up asks it once and dials only if it is gone: a silent daemon must not cost a handshake per check, nor cut the connection under every other session.
func (s *plusSession) pingThrough(ctx context.Context) error {
	err := s.tracedPing(ctx)

	reused := s.reused
	s.reused = false

	if err == nil || !reused {
		return err
	}

	s.conn.suspect.Store(true)

	redialed, redialErr := s.conn.redial(ctx, s.dialSSH)
	if redialErr == nil && redialed {
		err = s.tracedPing(ctx)
	}

	return err
}

// tracedPing spans the ping, which dockerapi's filter leaves untraced, and with it the first forward the session opens to the daemon's socket.
func (s *plusSession) tracedPing(ctx context.Context) error {
	ctx, end := events.StartSpan(ctx, "docker ping")
	err := s.docker.Ping(ctx)
	end(err)

	return err //nolint:wrapcheck // dialDaemon names the daemon
}

// daemonSilent names a worker's daemon that did not answer, opening the forward once more for the evidence the docker client flattens away: only sshd refusing it earns the sshd hint, since a forward that opens, an EOF or a timeout is a machine too loaded to reply and the hint sent that operator after the wrong fix.
func daemonSilent(ctx context.Context, dial func(context.Context) (net.Conn, error), socket string, err error) error {
	conn, dialErr := dial(ctx)
	if dialErr == nil {
		_ = conn.Close()
	}

	var refused *ssh.OpenChannelError
	if errors.As(dialErr, &refused) {
		return fmt.Errorf("the docker daemon at %s did not answer: %w (sshd refused the socket forward: %s; the worker's sshd needs AllowTcpForwarding local or yes, and the ssh user must be able to open the socket, usually through the docker group)", socket, err, refused.Message)
	}

	return fmt.Errorf("the docker daemon at %s did not answer: %w (the worker may be overloaded, or its docker daemon not running)", socket, err)
}

func (s *plusSession) newVolume(ctx context.Context, kind string) (dockerapi.Volume, error) {
	created, err := s.docker.CreateVolume(ctx, "steps-"+kind+"-"+randomSuffix(), shell.OwnershipLabels(), nil)
	if err != nil {
		return dockerapi.Volume{}, fmt.Errorf("%w", err)
	}

	s.volumes = append(s.volumes, created.Name)

	return created, nil
}

// openRoots makes the root of every volume the holder mounts writable by any user, before the step's container mounts them: the daemon creates volumes root-owned 0755, and a step with a non-root user: could not write its own outputs. Each is fresh (the work volume, an empty output) or an overlay whose root is its fresh upper, so an input dir opens up too.
//
// Through the holder's archive endpoint, not a container: unpacking a directory entry over a directory that exists applies the entry's mode to it, a mount point included, and only "." is skipped, so the entries are written from the parent of the workdir.
//
// ponytail: an input's files arrive root-owned with the modes they had, so a non-root user: reads what is world-readable and adds to an input but cannot overwrite it; the cache is shared across users, so ownership cannot follow the step. Concourse has the same limit.
func (s *plusSession) openRoots(ctx context.Context, mounts []dockerapi.Bind) error {
	var roots bytes.Buffer

	archive := tar.NewWriter(&roots)

	for _, mount := range mounts {
		err := archive.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: strings.TrimPrefix(mount.Target, path.Dir(s.workdir())+"/") + "/", Mode: 0o777})
		if err != nil {
			return fmt.Errorf("opening the step's volumes: %w", err)
		}
	}

	err := archive.Close()
	if err != nil {
		return fmt.Errorf("opening the step's volumes: %w", err)
	}

	err = s.docker.PutArchive(ctx, s.holder, path.Dir(s.workdir()), &roots)
	if err != nil {
		return fmt.Errorf("opening the step's volumes: %w", err)
	}

	return nil
}

func (s *plusSession) fetch(ctx context.Context) error {
	if s.spec.Cwd == "" || (len(s.spec.Fetch) == 0 && !s.spec.FetchAll) || shell.IsReadOnly(ctx) {
		return nil
	}

	s.fetchMu.Lock()
	defer s.fetchMu.Unlock()

	if s.spec.FetchAll && s.spec.DeferFetch && s.emptyTree && s.spec.HoldAs != "" {
		// A get's tree is the work volume alone, so it is held whole, under the artifact name the next step offers it by.
		s.outputs[s.spec.HoldAs] = s.work

		return s.fetchDeclared(ctx, s.spec.HoldAs)
	}

	if s.spec.FetchAll {
		return s.fetchTree(ctx)
	}

	return s.fetchDeclared(ctx, s.spec.Fetch...)
}

// fetchTree brings the whole tree home: with inputs mounted into it, it is several volumes, not one to hold.
func (s *plusSession) fetchTree(ctx context.Context) error {
	err := mayLand(ctx, s.worker, "the step's tree")
	if err != nil {
		return err
	}

	return s.fetchInto(ctx, s.workdir()+"/.", s.spec.Cwd, "")
}

func (s *plusSession) fetchDeclared(ctx context.Context, names ...string) error {
	held, sizes := map[string]string{}, map[string]int64{}

	// The weighing rides in the last held output's digest run, whichever name that is: an output fetched home has no run to ride in.
	last := -1

	for i, name := range names {
		if _, ok := s.heldVolume(name); ok {
			last = i
		}
	}

	for i, name := range names {
		// Digested now, so HeldOf can answer; published only at close, once nothing writes the volume.
		if volume, ok := s.heldVolume(name); ok && s.spec.DeferFetch {
			digest, size, err := s.measure(ctx, volume, i == last)
			if err == nil {
				err = s.flatten(ctx, name, digest)
			}

			if err != nil {
				return fmt.Errorf("holding output %q: %w", name, err)
			}

			held[name] = digest
			sizes[name] = size

			continue
		}

		err := s.fetchOne(ctx, name)
		if err != nil {
			return err
		}
	}

	s.heldMu.Lock()
	s.held, s.heldSizes = held, sizes
	s.heldMu.Unlock()

	return nil
}

type flatCopy struct{ digest, volume string }

// heldVolume is the volume whose tree is the output name: its own, or for an edited input the overlay, read merged.
func (s *plusSession) heldVolume(name string) (string, bool) {
	if volume, ok := s.outputs[name]; ok {
		return volume, true
	}

	volume, ok := s.edited[name]

	return volume, ok
}

// fetchOne brings one declared output home: an input from this machine as the step's changes to it, anything else whole.
func (s *plusSession) fetchOne(ctx context.Context, name string) error {
	err := mayLand(ctx, s.worker, fmt.Sprintf("output %q", name))
	if err != nil {
		return err
	}

	if overlay, ok := s.layered[name]; ok {
		return s.fetchChanges(ctx, name, s.uppers[overlay])
	}

	return s.fetchInto(ctx, path.Join(s.workdir(), name), s.spec.Cwd, name)
}

// HoldsOutputs is shell.OutputHolder: a step told to defer keeps its outputs in this worker's volumes.
func (r plusRunner) HoldsOutputs() bool { return r.s.spec.DeferFetch }

func (r plusRunner) heldOutputs() (map[string]string, string, bool) {
	r.s.heldMu.Lock()
	defer r.s.heldMu.Unlock()

	if len(r.s.held) == 0 {
		return nil, "", false
	}

	return maps.Clone(r.s.held), r.s.worker.URL, true
}

// fetchInto unpacks src beside dst first and swaps it in, so a failed transfer never leaves an output half-replaced; name empty means dst's whole contents.
func (s *plusSession) fetchInto(ctx context.Context, src, dst, name string) error {
	content, err := s.docker.GetArchive(ctx, s.holder, src)
	if dockerapi.IsNotFound(err) {
		// An output the step never produced is reported where outputs are checked, not here.
		return nil
	}

	if err != nil {
		return fmt.Errorf("fetching %s: %w", src, err)
	}
	defer func() { _ = content.Close() }()

	staging, err := os.MkdirTemp(filepath.Dir(dst), ".steps-fetch-")
	if err != nil {
		return fmt.Errorf("fetching %s: %w", src, err)
	}
	defer func() { _ = os.RemoveAll(staging) }()

	err = wire.UnpackFetchedTree(&byteCounter{r: content, n: &s.received}, staging, fetchLimits())
	if err != nil {
		return fmt.Errorf("fetching %s: %w", src, err)
	}

	if name != "" {
		return replacePath(filepath.Join(staging, name), filepath.Join(dst, name))
	}

	return replaceContents(staging, dst)
}

func replacePath(from, to string) error {
	err := os.RemoveAll(to)
	if err != nil {
		return fmt.Errorf("replacing %s: %w", to, err)
	}

	err = os.Rename(from, to)
	if err != nil {
		return fmt.Errorf("replacing %s: %w", to, err)
	}

	return nil
}

func replaceContents(from, to string) error {
	existing, err := os.ReadDir(to)
	if err != nil {
		return fmt.Errorf("replacing %s: %w", to, err)
	}

	for _, entry := range existing {
		err = os.RemoveAll(filepath.Join(to, entry.Name()))
		if err != nil {
			return fmt.Errorf("replacing %s: %w", to, err)
		}
	}

	staged, err := os.ReadDir(from)
	if err != nil {
		return fmt.Errorf("replacing %s: %w", to, err)
	}

	for _, entry := range staged {
		err = os.Rename(filepath.Join(from, entry.Name()), filepath.Join(to, entry.Name()))
		if err != nil {
			return fmt.Errorf("replacing %s: %w", to, err)
		}
	}

	return nil
}

// noteImage asks the daemon what the step's image is, once. Under its own bound: the likeliest moment this runs for the last time is a step that was just cancelled, and the record of what ran matters most then.
func (s *plusSession) noteImage(ctx context.Context) {
	if s.imageDigest.Load() != nil || s.docker == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), imageDigestBound)
	defer cancel()

	digest := s.docker.ImageDigest(ctx, s.spec.Image)
	if digest != "" {
		s.imageDigest.Store(&digest)
	}
}

const imageDigestBound = 5 * time.Second

func (s *plusSession) imageDigestText() string {
	if digest := s.imageDigest.Load(); digest != nil {
		return *digest
	}

	return ""
}

func (s *plusSession) placement() (Placement, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.inner == nil {
		return Placement{}, false
	}

	return Placement{
		Tag:           s.spec.WorkerTag,
		Address:       s.worker.Address(),
		Instance:      s.worker.Instance,
		GOOS:          s.goos,
		GOARCH:        s.goarch,
		Workdir:       s.workdir(),
		Image:         s.spec.Image,
		ImageDigest:   s.imageDigestText(),
		BytesSent:     s.sent.Load(),
		BytesReceived: s.received.Load(),
		VolumeBytes:   s.volumeBytes.Load(),
	}, true
}

// Its own bound, never the caller's: the likeliest reason this runs is that the step's context just ended.
func (s *plusSession) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}

	s.closed = true

	ctx, cancel := context.WithTimeout(s.traced(context.Background()), closeTimeout)
	defer cancel()

	var errs []error

	// A drop since the last command would otherwise leave the container, the volumes and every held output out of reach.
	_, err := s.conn.redial(ctx, s.dialSSH)
	if err != nil {
		errs = append(errs, fmt.Errorf("dialling again after the connection dropped: %w", err))
	}

	if s.inner != nil {
		errs = append(errs, s.inner.Close())
	}

	if s.docker != nil {
		errs = append(errs, s.release(ctx)...)
	}

	if client := s.conn.current(); client != nil && !s.shared {
		_ = client.Close()
	}

	err = errors.Join(errs...)
	if err != nil {
		return fmt.Errorf("%w %s: releasing: %w", ErrWorker, s.worker.Address(), err)
	}

	return nil
}

// release publishes what the step held and removes what only it used, then lets the daemon go; going down with the run left to resume, the holder and its volumes stay for the restart to adopt.
func (s *plusSession) release(ctx context.Context) []error {
	var errs []error

	leaving := s.leaving != nil && s.leaving()

	if !leaving {
		errs = append(errs, s.publishHeld(ctx)...)
	}

	if !s.spec.Keep && !leaving {
		errs = append(errs, s.removeOwned(ctx)...)
	}

	return append(errs, s.docker.Close())
}

// publishHeld files each held output under the digest HeldOf reported. At close, after the step's container is gone: an alias published mid-step names a volume still being written, which a concurrent build could mount as an overlay's lower.
func (s *plusSession) publishHeld(ctx context.Context) []error {
	s.heldMu.Lock()
	held, sizes := maps.Clone(s.held), maps.Clone(s.heldSizes)
	s.heldMu.Unlock()

	var errs []error

	for name, digest := range held {
		volume := s.outputs[name]
		if flat := s.flats[name]; flat.digest == digest {
			volume = flat.volume
		}

		err := s.hold(ctx, volume, digest, sizes[name])
		if err != nil {
			errs = append(errs, fmt.Errorf("holding output %q: %w", name, err))
		}
	}

	return errs
}

// flatten copies an edited input's merged tree into a plain volume, since an overlay's tree is only there while mounted and its lower is a cached tree other builds read. Before the step is done rather than at close, whose failure is only logged: the run would name a tree no worker holds. ponytail: one copy per fetch that finds the tree changed; an agent that syncs often wants the copy made once, when its outputs are asked for.
func (s *plusSession) flatten(ctx context.Context, name, digest string) error {
	overlay, ok := s.edited[name]
	if !ok || s.flats[name].digest == digest {
		return nil
	}

	volume, err := s.flatCopy(ctx, overlay, digest)
	if err != nil {
		return fmt.Errorf("copying the edited tree: %w", err)
	}

	if old := s.flats[name].volume; slices.Contains(s.volumes, old) {
		_ = s.docker.RemoveVolume(ctx, old)
		s.volumes = slices.DeleteFunc(s.volumes, func(v string) bool { return v == old })
	}

	if s.flats == nil {
		s.flats = map[string]flatCopy{}
	}

	s.flats[name] = flatCopy{digest: digest, volume: volume}

	return nil
}

// flatCopy is the volume holding overlay's tree: the one the worker already files under digest, the edit having changed nothing new, or a fresh copy.
func (s *plusSession) flatCopy(ctx context.Context, overlay, digest string) (string, error) {
	existing, hit, err := s.cached(ctx, digest)
	if err != nil || hit {
		return existing.Name, err
	}

	flat, err := s.newVolume(ctx, "out")
	if err != nil {
		return "", err
	}

	// The copy is digested in the run that made it: filing under a digest the tree does not have would hand every later reader the wrong bytes.
	code, stdout, stderr, err := s.docker.RunOnce(ctx, dockerapi.ContainerSpec{
		Image:   treedigest.Image,
		Cmd:     []string{"sh", "-c", `cp -a ` + flattenMount + `/. ` + holderMount + `/ && sh -c "$1" sh ` + holderMount, "sh", treedigest.Script},
		Name:    "steps-flatten-" + randomSuffix(),
		Labels:  shell.OwnershipLabels(),
		Network: "none",
		Mounts:  []dockerapi.Bind{volumeMount(overlay, flattenMount, true), volumeMount(flat.Name, holderMount, false)},
	})
	if err != nil {
		return "", fmt.Errorf("%w", err)
	}

	if got, _, _ := strings.Cut(stdout, "\n"); code != 0 || got != digest {
		return "", fmt.Errorf("%w (exit %d): the copy hashes %q, the step's tree %q: %s", errDigestRunFailed, code, got, digest, stderr)
	}

	return flat.Name, nil
}

// weighMounts are the step's own volumes, read-only under weighMount. An overlay is weighed through its upper and work volumes, never mounted itself, whose merged view would count the cached tree it reads.
func (s *plusSession) weighMounts() []dockerapi.Bind {
	var mounts []dockerapi.Bind

	for _, name := range slices.Concat(s.volumes, s.filled) {
		if !strings.HasPrefix(name, overlayPrefix) {
			mounts = append(mounts, volumeMount(name, path.Join(weighMount, strconv.Itoa(len(mounts))), true))
		}
	}

	return mounts
}

// traced puts ctx under the span the session was opened under, when it was opened at all.
func (s *plusSession) traced(ctx context.Context) context.Context {
	if s.carry == nil {
		return ctx
	}

	return s.carry(ctx)
}

// removeOwned drops what only this session used: the holder, and every volume not now named by a digest. Newest first, so an overlay goes before its upper.
func (s *plusSession) removeOwned(ctx context.Context) []error {
	var errs []error

	if s.holder != "" {
		errs = append(errs, s.docker.RemoveContainer(ctx, s.holder))
	}

	for _, name := range slices.Backward(s.volumes) {
		if !s.kept[name] {
			errs = append(errs, s.docker.RemoveVolume(ctx, name))
		}
	}

	return errs
}

type byteCounter struct {
	r io.Reader
	n *atomic.Int64
}

func (c *byteCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))

	return n, err //nolint:wrapcheck // a Reader passes its source's EOF through untouched
}

func randomSuffix() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)

	return hex.EncodeToString(b)
}
