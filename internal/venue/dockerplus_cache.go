package venue

// A docker+ worker keeps what it has seen as content-addressed volumes: a data volume holding the tree, and an alias volume named by its digest that points at it. The alias is created only once the data is whole, so a half-filled tree is never found by its digest.

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/jtarchie/steps/internal/dockerapi"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/treedigest"
	"github.com/jtarchie/steps/internal/wire"
)

const (
	cacheLabel  = "steps.cache"
	cacheData   = "steps.data"
	cacheDigest = "steps.digest"
	cacheSize   = "steps.size"
	lowerLabel  = "steps.lower"
	upperLabel  = "steps.upper"
	ovlLabel    = "steps.ovl"
	aliasPrefix = "steps-a-"
	// overlayPrefix names a step's copy-on-write view of a cached tree; mounting one shows the tree under it.
	overlayPrefix = "steps-in-"
	holderMount   = "/d"
	// weighMount is where a step's own volumes are mounted to be weighed together.
	weighMount = "/w"
	// flattenMount is where an edited input's overlay is read from while it is copied flat.
	flattenMount = "/e"
)

var (
	errNotHeld         = errors.New("the worker no longer holds it")
	errDigestMismatch  = errors.New("the tree that arrived is not the one asked for")
	errDigestRunFailed = errors.New("the worker could not digest the tree")
)

// aliasName is where digest is published. STEPS_TEST_CACHE_NAMESPACE keeps test processes that share one daemon from sharing entries: one test's cleanup would otherwise remove a lower another process is mounting.
func aliasName(digest string) string {
	return aliasPrefix + os.Getenv("STEPS_TEST_CACHE_NAMESPACE") + digest
}

func (s *plusSession) aliasName(digest string) string {
	return aliasName(s.namespace + digest)
}

// cached finds the data volume holding digest, re-hashing it on the worker first: a volume someone edited, or an alias left pointing at a removed one, is a miss rather than the wrong tree.
func (s *plusSession) cached(ctx context.Context, digest string) (dockerapi.Volume, bool, error) {
	alias, data, err := s.lookup(ctx, digest)
	if err == nil {
		var actual string

		actual, err = s.digestOf(ctx, data.Name)
		if err == nil && actual == digest {
			return data, true, nil
		}
	}

	// A tree the digest script cannot read is as untrustworthy as one that hashes wrong; erroring instead would fail every placement of this digest until someone removed the alias by hand.
	if err != nil && !dockerapi.IsNotFound(err) && !errors.Is(err, errDigestRunFailed) {
		return dockerapi.Volume{}, false, err
	}

	// Stale: forget it, so the next placement fills a fresh one rather than re-checking this.
	if alias.Name != "" {
		_ = s.docker.RemoveVolume(ctx, alias.Name)
	}

	return dockerapi.Volume{}, false, nil
}

// lookup follows digest's alias to its data volume without re-hashing it; alias is zero when there is none.
func (s *plusSession) lookup(ctx context.Context, digest string) (dockerapi.Volume, dockerapi.Volume, error) {
	alias, err := s.docker.InspectVolume(ctx, s.aliasName(digest))
	if err != nil {
		return dockerapi.Volume{}, dockerapi.Volume{}, fmt.Errorf("%w", err)
	}

	data, err := s.docker.InspectVolume(ctx, alias.Labels[cacheData])
	if err != nil {
		return alias, dockerapi.Volume{}, fmt.Errorf("%w", err)
	}

	return alias, data, nil
}

// fill pours a tree into a new data volume and publishes it under digest; if another session published first, its volume wins and this one is dropped.
func (s *plusSession) fill(ctx context.Context, digest string, pack func(io.Writer) error) (dockerapi.Volume, error) {
	labels := shell.OwnershipLabels()
	labels[cacheLabel] = "data"
	labels[cacheDigest] = digest

	data, err := s.docker.CreateVolume(ctx, "steps-d-"+randomSuffix(), labels, nil)
	if err != nil {
		return dockerapi.Volume{}, fmt.Errorf("%w", err)
	}

	size, err := s.pour(ctx, data.Name, pack)
	if err != nil {
		_ = s.docker.RemoveVolume(context.WithoutCancel(ctx), data.Name)

		return dockerapi.Volume{}, err
	}

	kept, err := s.publish(ctx, digest, data, size)
	if err == nil && kept.Name == data.Name {
		s.filled = append(s.filled, data.Name)
	}

	return kept, err
}

// pour reports the bytes it sent, which is what the entry is weighed at for eviction.
func (s *plusSession) pour(ctx context.Context, volume string, pack func(io.Writer) error) (int64, error) {
	holder, err := s.docker.CreateHolder(ctx, "steps-fill-"+randomSuffix(), treedigest.Image, shell.OwnershipLabels(), []dockerapi.Bind{volumeMount(volume, holderMount, false)})
	if err != nil {
		return 0, fmt.Errorf("%w", err)
	}
	defer func() { _ = s.docker.RemoveContainer(context.WithoutCancel(ctx), holder) }()

	reader, writer := io.Pipe()

	go func() { writer.CloseWithError(pack(writer)) }()

	var poured atomic.Int64

	err = s.docker.PutArchive(ctx, holder, holderMount, &byteCounter{r: reader, n: &poured})

	_ = reader.CloseWithError(io.ErrClosedPipe)

	s.sent.Add(poured.Load())

	if err != nil {
		return 0, fmt.Errorf("sending a tree: %w", err)
	}

	return poured.Load(), nil
}

// publish names data by digest. CreateVolume answers an existing name with that volume, so a lost race shows up as an alias pointing elsewhere.
func (s *plusSession) publish(ctx context.Context, digest string, data dockerapi.Volume, size int64) (dockerapi.Volume, error) {
	labels := shell.OwnershipLabels()
	labels[cacheLabel] = "alias"
	labels[cacheData] = data.Name
	labels[cacheDigest] = digest
	labels[cacheSize] = strconv.FormatInt(size, 10)

	alias, err := s.docker.CreateVolume(ctx, s.aliasName(digest), labels, nil)
	if err != nil {
		return dockerapi.Volume{}, fmt.Errorf("%w", err)
	}

	if winner := alias.Labels[cacheData]; winner != data.Name {
		_ = s.docker.RemoveVolume(ctx, data.Name)

		winning, err := s.docker.InspectVolume(ctx, winner)
		if err != nil {
			return dockerapi.Volume{}, fmt.Errorf("%w", err)
		}

		return winning, nil
	}

	return data, nil
}

// digestOf is measure without the weighing: a cache hit's re-hash need not walk the tree a second time for a size nobody reads.
func (s *plusSession) digestOf(ctx context.Context, volume string) (string, error) {
	digest, _, err := s.runDigest(ctx, volume, "")

	return digest, err
}

// measure runs treedigest's script against a volume on the worker, read-only and with no network, and weighs it in the same run. With weighSession it also weighs the step's own volumes, in the container it was starting anyway.
func (s *plusSession) measure(ctx context.Context, volume string, weighSession bool) (string, int64, error) {
	if !weighSession {
		digest, weights, err := s.runDigest(ctx, volume, ` && du -sk `+holderMount)
		if err != nil {
			return "", 0, err
		}

		return digest, weights[0], nil
	}

	digest, weights, err := s.runDigest(ctx, volume, ` && du -sk `+holderMount+` && du -sk `+weighMount, s.weighMounts()...)
	if err != nil {
		return "", 0, err
	}

	s.volumeBytes.Store(&weights[1])

	return digest, weights[0], nil
}

// runDigest answers the digest and, in order, each du the weigh script printed, in bytes.
func (s *plusSession) runDigest(ctx context.Context, volume, weigh string, extra ...dockerapi.Bind) (string, []int64, error) {
	code, stdout, stderr, err := s.docker.RunOnce(ctx, dockerapi.ContainerSpec{
		Image:   treedigest.Image,
		Cmd:     []string{"sh", "-c", `sh -c "$1" sh ` + holderMount + weigh, "sh", treedigest.Script},
		Name:    "steps-digest-" + randomSuffix(),
		Labels:  shell.OwnershipLabels(),
		Network: "none",
		Mounts:  append([]dockerapi.Bind{volumeMount(volume, holderMount, true)}, extra...),
	})
	if err != nil {
		return "", nil, fmt.Errorf("%w", err)
	}

	digest, rest, _ := strings.Cut(stdout, "\n")
	lines := strings.Split(strings.TrimSpace(rest), "\n")

	if code != 0 || (weigh != "" && len(lines) != strings.Count(weigh, "du -sk")) {
		return "", nil, fmt.Errorf("%w (exit %d): %s", errDigestRunFailed, code, stderr)
	}

	if weigh == "" {
		return digest, []int64{}, nil
	}

	weights := make([]int64, 0, len(lines))

	for _, line := range lines {
		kib, err := strconv.ParseInt(strings.Fields(line)[0], 10, 64)
		if err != nil {
			return "", nil, fmt.Errorf("%w: du said %q", errDigestRunFailed, line)
		}

		weights = append(weights, kib*1024)
	}

	return digest, weights, nil
}

// overlay gives the step a copy-on-write view of data, so its writes land in a volume of its own and the cached tree stays as it was.
func (s *plusSession) overlay(ctx context.Context, data dockerapi.Volume) (string, error) {
	upper, err := s.newVolume(ctx, "upper")
	if err != nil {
		return "", err
	}

	work, err := s.newVolume(ctx, "ovl")
	if err != nil {
		return "", err
	}

	// Named on the child because docker tracks no dependency between volumes: eviction reads these to leave a lower, and the upper and work dirs no container mounts, alone while the overlay exists.
	labels := shell.OwnershipLabels()
	labels[lowerLabel] = data.Name
	labels[upperLabel] = upper.Name
	labels[ovlLabel] = work.Name

	child, err := s.docker.CreateVolume(ctx, overlayPrefix+randomSuffix(), labels,
		dockerapi.OverlayOptions(data.Mountpoint, upper.Mountpoint, work.Mountpoint))
	if err != nil {
		return "", fmt.Errorf("%w", err)
	}

	s.volumes = append(s.volumes, child.Name)
	s.uppers[child.Name] = upper.Name

	return child.Name, nil
}

// placeLocal is an input the orchestrator has on disk.
func (s *plusSession) placeLocal(ctx context.Context, name, dir string) (string, error) {
	memo := s.inputDigests(name)

	// Only a hit is trusted to the memo: a miss walks the copy, so a remembered digest can never name the volume a different tree fills.
	if known, ok := memoDigest(memo, name); ok {
		data, hit, err := s.cached(ctx, known)
		if err != nil {
			return "", err
		}

		if hit {
			return s.overlay(ctx, data)
		}
	}

	err := s.materialize(ctx, name)
	if err != nil {
		return "", err
	}

	digest, err := treedigest.Tree(dir)
	if err != nil {
		return "", fmt.Errorf("%w", err)
	}

	if memo != nil {
		memo.LearnDigest(name, digest)
	}

	data, hit, err := s.cached(ctx, digest)
	if err != nil {
		return "", err
	}

	if !hit {
		data, err = s.fill(ctx, digest, func(w io.Writer) error { return wire.PackTree(w, dir) })
		if err != nil {
			return "", err
		}
	}

	return s.overlay(ctx, data)
}

// placeRemote is an input another step left on a worker: found here by digest, or brought through this machine from its holder.
func (s *plusSession) placeRemote(ctx context.Context, name string, input shell.RemoteInput) (string, error) {
	data, hit, err := s.cached(ctx, input.Digest)
	if err != nil {
		return "", err
	}

	if hit {
		return s.overlay(ctx, data)
	}

	if input.Fill == nil {
		// Said, because the pipe runs before the step's first command and is otherwise a silent pause.
		events.Note(ctx, events.NoteInfo, fmt.Sprintf("piping %q from worker %s to worker %s", name, holderAddress(input.Holder), s.worker.Address()))
	}

	// ponytail: staged on this machine's temp disk, not streamed holder-to-consumer; streaming needs a worker-side re-digest before publish, since the holder is not trusted.
	staged, err := os.MkdirTemp("", "steps-pipe-")
	if err != nil {
		return "", fmt.Errorf("%w", err)
	}
	defer func() { _ = os.RemoveAll(staged) }()

	pulled, err := stage(ctx, name, input, staged)
	if err != nil {
		return "", err
	}

	// Counted as sent even when the worker turns out to hold it: the tree crossed to reach it, which is what a pipe costs.
	s.sent.Add(pulled)

	return s.placeLocal(ctx, "", staged)
}

// stage puts remote input name's tree in dst, an empty directory here, and counts what a worker sent for it.
func stage(ctx context.Context, name string, input shell.RemoteInput, dst string) (int64, error) {
	if input.Fill != nil {
		err := input.Fill(ctx, dst)
		if err != nil {
			return 0, fmt.Errorf("input %q: %w", name, err)
		}

		return 0, nil
	}

	pulled, err := Pull(ctx, input.Holder, input.Digest, dst)
	if err != nil {
		return 0, fmt.Errorf("input %q from %s: %w", name, holderAddress(input.Holder), err)
	}

	return pulled, nil
}

// materialize has the space copy a lazy input here, for a miss that must walk and send it.
func (s *plusSession) materialize(ctx context.Context, name string) error {
	lazy, ok := s.spec.InputDigests.(shell.LazyInputs)
	if !ok || name == "" {
		return nil
	}

	err := lazy.Materialize(ctx, name)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	return nil
}

// inputDigests is the build's memo for input name, or nil where the copy may differ from the artifact: a cache at or under it puts a stand-in in the copy.
func (s *plusSession) inputDigests(name string) shell.InputDigests {
	if name == "" || s.spec.InputDigests == nil {
		return nil
	}

	for rel := range s.spec.Caches {
		if rel == name || strings.HasPrefix(rel, name+"/") {
			return nil
		}
	}

	return s.spec.InputDigests
}

func memoDigest(memo shell.InputDigests, name string) (string, bool) {
	if memo == nil {
		return "", false
	}

	return memo.KnownDigest(name)
}

// hold files an output volume under its digest and keeps it past close, so the next step here finds it and nothing comes home.
func (s *plusSession) hold(ctx context.Context, volume, digest string, size int64) error {
	// Best effort: an unpinned hold is the exposure every hold had before pins, not a reason to lose the output.
	err := s.pin(ctx, digest)
	if err != nil {
		slog.WarnContext(ctx, "venue.docker.pin_failed", "worker", s.worker.Address(), "error", err)
	}

	// Through cached, which drops an alias whose volume changed since it was filed; publish alone would hand back that volume and drop this one, the real tree.
	existing, hit, err := s.cached(ctx, digest)
	if err != nil {
		return err
	}

	if hit {
		if existing.Name == volume {
			s.kept[volume] = true
		}

		return nil
	}

	data, err := s.docker.InspectVolume(ctx, volume)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	kept, err := s.publish(ctx, digest, data, size)
	if err != nil {
		return err
	}

	// An identical tree already held elsewhere wins the name; this volume then goes with the session.
	if kept.Name == volume {
		s.kept[volume] = true
	}

	return nil
}

// holderAddress is a holder's URL without its connection options, which can name key paths.
func holderAddress(holder string) string {
	worker, err := ParseWorker(holder)
	if err != nil {
		return holder
	}

	return worker.Address()
}

// mountHeld dials worker and mounts the tree it holds under digest, read-only, in a holder the caller's done removes.
func mountHeld(ctx context.Context, worker Worker, digest string) (*plusSession, string, func(), error) {
	s := newPlusSession(worker, shell.RunnerSpec{})
	//nolint:contextcheck // close runs under its own bound
	done := func() { _ = s.close() }

	_, err := s.dialDaemon(ctx)

	// The holder not answering is the holder's outage: unmarked, it cannot stall the consumer this tree was piped to.
	var marked noAnswer
	if errors.As(err, &marked) {
		err = marked.error
	}

	// No worker-side re-hash: a pull checks the digest of what lands, and hashing first would read the whole tree on the worker one extra time.
	var data dockerapi.Volume
	if err == nil {
		_, data, err = s.lookup(ctx, digest)
	}

	if dockerapi.IsNotFound(err) {
		err = fmt.Errorf("%s: %w", digest, errNotHeld)
	}

	if err != nil {
		done()

		return nil, "", nil, err
	}

	holder, err := s.docker.CreateHolder(ctx, "steps-pull-"+randomSuffix(), treedigest.Image, shell.OwnershipLabels(), []dockerapi.Bind{volumeMount(data.Name, holderMount, true)})
	if err != nil {
		done()

		return nil, "", nil, fmt.Errorf("%w", err)
	}

	return s, holder, func() {
		_ = s.docker.RemoveContainer(context.WithoutCancel(ctx), holder)

		done()
	}, nil
}

// pullPlus brings a held tree home from a docker+ worker and checks it against the digest it was asked for.
func pullPlus(ctx context.Context, worker Worker, digest, dst string) (int64, error) {
	s, holder, done, err := mountHeld(ctx, worker, digest)
	if err != nil {
		return 0, err
	}
	defer done()

	content, err := s.docker.GetArchive(ctx, holder, holderMount+"/.")
	if err != nil {
		return 0, fmt.Errorf("%w", err)
	}
	defer func() { _ = content.Close() }()

	err = wire.UnpackFetchedTree(&byteCounter{r: content, n: &s.received}, dst, fetchLimits())
	if err != nil {
		return 0, fmt.Errorf("%w", err)
	}

	got, err := treedigest.Tree(dst)
	if err != nil {
		return 0, fmt.Errorf("%w", err)
	}

	if got != digest {
		return 0, fmt.Errorf("%s: %w (got %s)", digest, errDigestMismatch, got)
	}

	return s.received.Load(), nil
}

// ErrNotAFile is a ReadHeld of something other than a regular file: a directory, or a link the holder will not follow.
var ErrNotAFile = errors.New("is not a regular file")

// ErrTooLarge is a ReadHeld of a file past the caller's limit.
var ErrTooLarge = errors.New("is above the limit")

// passesNoLink fails with ErrNotAFile when a directory on the way to rel inside holder's mount is a link.
func (s *plusSession) passesNoLink(ctx context.Context, holder, rel string) error {
	for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
		link, err := s.docker.PathIsLink(ctx, holder, holderMount+"/"+dir)
		if err != nil {
			return fmt.Errorf("%w", err)
		}

		if link {
			return ErrNotAFile
		}
	}

	return nil
}

// readPlus reads one file out of a held tree. Unchecked against the digest, which names the whole tree: the holder is trusted for one file as Concourse's StreamFile trusts its worker. A link on the way to the file would resolve inside the holder's own container, out of the tree, so each directory of the path is examined first and a link is the caller's to answer.
func readPlus(ctx context.Context, worker Worker, digest, rel string, limit int64) ([]byte, error) {
	s, holder, done, err := mountHeld(ctx, worker, digest)
	if err != nil {
		return nil, err
	}
	defer done()

	err = s.passesNoLink(ctx, holder, rel)
	if err != nil {
		return nil, err
	}

	content, err := s.docker.GetArchive(ctx, holder, holderMount+"/"+rel)
	if dockerapi.IsNotFound(err) {
		return nil, fmt.Errorf("open %s: %w", rel, fs.ErrNotExist)
	}

	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}
	defer func() { _ = content.Close() }()

	archive := tar.NewReader(content)

	entry, err := archive.Next()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rel, err)
	}

	if entry.Typeflag != tar.TypeReg {
		return nil, ErrNotAFile
	}

	if entry.Size > limit {
		return nil, fmt.Errorf("%w of %d bytes", ErrTooLarge, limit)
	}

	// The header's size is the holder's word; the reader's bound is ours.
	body, err := io.ReadAll(io.LimitReader(archive, limit))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rel, err)
	}

	return body, nil
}
