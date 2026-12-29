// Package shell runs pipeline-defined commands via `sh -c`, either on the
// host (HostRunner) or inside a container (DockerRunner, see docker.go).
package shell

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/dockerapi"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/redact"
)

// Runner runs pipeline-defined commands, either on the host or inside a
// container, against the working directory it was constructed with (see
// NewRunner) — binding cwd at construction, rather than taking it on every
// call, means a runner reused across many calls (an agent conversation's
// repeated run_shell calls, a task's fix-loop re-runs) resolves/validates
// its working directory once, not once per call.
type Runner interface {
	// Exec runs one command as cmd describes. Every runner answers the same
	// matrix (see Command); the package-level Run* helpers name the
	// combinations callers actually use.
	Exec(ctx context.Context, cmd Command) (Result, error)
	// WithLabel returns a copy of the runner that prefixes every line of
	// whatever it streams live (see Command.Stream) with "[label] ". A zero-value/unset
	// label (the default from NewRunner) streams unprefixed, byte-identical
	// to before this method existed.
	WithLabel(label string) Runner
	// Close releases whatever the runner holds open — for a DockerRunner,
	// the step's container. Every caller of NewRunner must call it (see
	// CloseRunner), including on the failure path: it is what keeps a step
	// from stranding a container. A HostRunner has nothing to release and
	// returns nil. Closing a runner that never ran a command is valid, as is
	// closing twice; a copy made by WithLabel shares one underlying session,
	// so closing either closes both.
	Close() error
}

// CloseRunner is a best-effort cleanup helper for the deferred Close calls
// every NewRunner caller owes: a cleanup failure must never mask the original
// error already being returned, so it is only logged. Mirrors
// internal/workspace's CloseBuild/CloseSpace precedent.
func CloseRunner(r Runner, label string) {
	err := r.Close()
	if err != nil {
		slog.Error("shell.runner_close", "label", label, "error", err)
	}
}

// RunnerSpec is everything that decides how one step's commands execute: the
// container to run them in (or the host, when Image is empty), the working
// directory, and the per-entity knobs a pipeline can set alongside image:.
//
// A struct rather than a parameter list because these arrive together from
// one config entity (a resource_type, task, or agent, with a step's overrides
// already merged in by config.Resolve*), and every future knob of the same
// kind belongs here rather than at the end of a growing signature.
type RunnerSpec struct {
	// Image runs commands in a container from this image; empty runs them on
	// the host.
	Image string
	// Cwd is the working directory on this machine. A host command runs in it; a container never mounts it — a venue copies it into Volumes and fetches the outputs back. Empty (a resource check:) has no tree.
	Cwd string
	// MountPath is where the tree's volume is mounted inside the container, and its working directory. Required beside Cwd for a container: without it the tree would have to be a bind mount, which steps never makes (steps#246).
	MountPath string
	// Workdir is where a venue should mount the tree, which it then hands on as MountPath: BuildDir of the step's name, GetDir or PutDir. Empty takes BuildDir(""), for a caller with no step to name. A request rather than MountPath itself, so a spec that reaches a container without passing a venue is still refused for having no tree.
	Workdir string
	// DockerHost is the daemon to run this step's containers on. Empty is
	// this machine's; a venue sets it to a socket it forwards to a worker.
	DockerHost string
	// Redial reaches DockerHost again after its connection dropped, for a reattachable command that outlived it; nil when the dial itself is all there is to retry.
	Redial func(ctx context.Context) error
	// DockerDial reaches DockerHost through a connection the caller makes, for a socket with no address here (a docker+ worker's, over ssh); DockerHost then only names it in errors.
	DockerDial func(ctx context.Context) (net.Conn, error)
	// Volumes are daemon-side named volumes as `name:target`: the tree at MountPath, and whatever else the venue mounts.
	Volumes []dockerapi.Bind
	// ContainerImage is the image a worker that can only run containers uses when Image is empty; everywhere else an empty Image still means the machine itself.
	ContainerImage string
	// EnvValues are variables the CALLER supplies with their values rather
	// than by name, for the ones that exist nowhere in this process's own
	// environment. A venue's STEPS_WORKER is the case: it names the tag a
	// placed command is running on, and Env's name-only forwarding cannot
	// carry a variable nobody set here.
	EnvValues map[string]string
	// Env are the variable NAMES the pipeline's env: opted this command into,
	// on top of hostEnvAllowlist. They resolve against the steps process's own
	// environment; a name that isn't set is simply absent, which is what lets
	// a pipeline name an optional variable without every operator having to
	// define it.
	Env []string
	// User is the container's user:, passed straight to the daemon. Empty
	// takes the image's own: with no bind mount there is no host ownership
	// to match. Ignored for host execution, which always runs as whoever
	// started steps.
	User string
	// Network is the container's network mode; "none" cuts the container off
	// from the network entirely.
	// Empty takes docker's own default. On a host command only "none" beside
	// Sandbox means anything; config rejects every other host use at load time.
	Network string
	// ExtraHosts are name:address entries added to the container's /etc/hosts. Ignored for host execution, which config rejects at load time.
	ExtraHosts []string
	// Privileged runs the container privileged. Ignored
	// for host execution, which config rejects at load time.
	Privileged bool
	// NoInit runs a Reattach command's container with no init as PID 1, for a built-in that lays images over its own root (config's builtinTasksWithoutInit).
	NoInit bool
	// Sandbox fences a HOST command with the OS sandbox (see newHostFence); with it, Network "none" cuts the host command off too. Config refuses it beside Image and on a placed step.
	Sandbox bool
	// CPUShares is a relative weight, not a core
	// count. Zero leaves it unset.
	CPUShares int
	// MemoryBytes is the memory limit, in bytes. Zero leaves it unset.
	// A container over it is OOM-killed, which surfaces as exit 137.
	MemoryBytes int64
	// PidsLimit is the process limit: zero takes the engine client's default, -1 is unlimited.
	PidsLimit int64
	// WorkerTag is the tag a step was placed by, published to the command
	// as STEPS_WORKER so a script can tell it is on a worker and which one.
	// Empty for a step running on this machine, which is what makes the
	// variable's absence meaningful.
	WorkerTag string
	// Fetch names the directories to bring back after each command, which for
	// a task step are its declared outputs.
	//
	// Named rather than everything, because a step that consumed a large
	// checkout should not ship it home again to prove it did not change. Empty
	// with a Worker set means a command whose effects on the tree are not
	// wanted — a guard, which reads the tree and answers a question about it.
	Fetch []string
	// FetchAll brings the WHOLE tree back after each command, for a command
	// whose output is the directory itself rather than a declared subset — a
	// resource's in:, which fills an empty directory and declares nothing.
	// Meaningless without a Worker.
	FetchAll bool
	// Caches are the step's caches: (path relative to Cwd → cache key). A host or local container gets them in Cwd already; a docker+ worker mounts a volume of its own at each, so the cache stays on the machine that ran the step.
	Caches map[string]string
	// CacheTTLs is the ttl of each of Caches that set one, by cache key: the venue holding a cache empties it when it went unused longer.
	CacheTTLs map[string]time.Duration
	// HoldAs is the artifact name a FetchAll tree kept on its worker (DeferFetch) is held under: the name the next step offers it by. Read only by the venue.
	HoldAs string
	// Keep leaves a worker's scratch behind, following --keep-workspace. Read
	// only by the venue: on this machine the workspace decides its own fate,
	// and it is the one that answered this.
	Keep bool
	// Subdir is where the command runs, relative to Cwd, for a step whose working directory is below the tree that has to travel. Only a placed agent with dir: sets it: the venue sends and fetches the whole step directory, so the outputs it declares still resolve, while the container works one level down. Empty runs in Cwd itself.
	Subdir string
	// ReusedWarm is set for a worker taken from its idle window (?idle=) with nothing proving it still alive, and asks its cloud whether it was reclaimed while kept: once per reuse, shared by every step dialing it. Read only by the venue: a machine the cloud says is gone is never dialed, and a first connection one refuses is treated as the machine having been reclaimed, so the step is re-placed rather than failed. Nil for any other worker.
	ReusedWarm func(context.Context) (reason string, reclaimed bool)
	// Reached is called by the venue once a session has reached its worker (sshd's handshake, and on a docker+ worker its daemon's first ping), before anything of the step's is set up there. Nil for none.
	Reached func()
	// DeferFetch keeps the declared outputs (or, with FetchAll, the whole
	// tree) ON the worker after each command instead of bringing them home:
	// the worker files them under their digests and reports the digests, and
	// the bytes come home only when something on this machine reads them.
	// Wrong for a step whose outputs are read here as part of the step
	// itself, a collecting cell, so the caller
	// sets it only when nothing does. Read only by the venue.
	DeferFetch bool
	// RemoteInputs are inputs whose bytes are NOT under Cwd: a worker holds
	// each, under the digest given, and the venue offers it to the step's
	// worker by that digest: pulled from the holder into a temporary
	// directory here and sent on, never into the step's own tree. Only meaningful with a Worker; the caller
	// leaves this empty otherwise and materializes the input under Cwd.
	RemoteInputs map[string]RemoteInput
	// InputDigests is what the build already digested of the inputs under Cwd, so a venue places an unchanged one without walking it again; nil walks every one.
	InputDigests InputDigests
}

// InputDigests is a step's view of its build's digest memo, keyed by the input's directory name under Cwd.
type InputDigests interface {
	KnownDigest(name string) (string, bool)
	LearnDigest(name, digest string)
}

// LazyInputs is a memo whose space left some inputs uncopied: a worker holding their digest never needs this machine's bytes, and cloning a large tree cost more than the step (steps#246).
type LazyInputs interface {
	Materialize(ctx context.Context, name string) error
}

// MaterializeInputs copies every input a lazy memo left out under cwd, for a venue that sends the whole tree.
func MaterializeInputs(ctx context.Context, memo InputDigests, cwd string) error {
	lazy, ok := memo.(LazyInputs)
	if !ok {
		return nil
	}

	entries, err := os.ReadDir(cwd)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	for _, entry := range entries {
		err = lazy.Materialize(ctx, entry.Name())
		if err != nil {
			return fmt.Errorf("input %q: %w", entry.Name(), err)
		}
	}

	return nil
}

// errTreeOutsideVolume is a container asked to work in a directory of this machine's, which only a bind mount could give it.
var errTreeOutsideVolume = errors.New("a container reaches its tree through volumes, never a bind mount; build the runner with venue.NewRunner (steps#246)")

// RemoteInput is where an input's bytes are when they are on a worker.
type RemoteInput struct {
	Digest string
	// Holder is the worker URL, as the mapping was written.
	Holder string
	// Fill writes the tree into an empty directory, for one this process carries rather than a worker holds; Holder is then empty.
	Fill func(ctx context.Context, dst string) error
}

// NewRunner returns a DockerRunner scoped to spec, or a HostRunner when
// spec.Image is empty — the single decision point every shell-out caller
// (task, agent, resource) funnels through. A DockerRunner with a tree needs
// it in Volumes (errTreeOutsideVolume). The returned runner
// has no label (see WithLabel) until a caller that wants prefixed output
// opts in explicitly.
func NewRunner(spec RunnerSpec) (Runner, error) {
	// Dropping spec.EnvValues here is not a silent loss: a venue only ever
	// hands this to the CONTAINER path — a placed step with no image runs on
	// ssh://, whose runner exports the env in the command it sends.
	if spec.Image == "" {
		host := HostRunner{cwd: joinSubdir(spec.Cwd, spec.Subdir), extraEnv: spec.Env}

		if spec.Sandbox {
			fence, err := newHostFence(hostSandbox, spec.Cwd, spec.Network != "none")
			if err != nil {
				return nil, err
			}

			host.fence = fence
		}

		return host, nil
	}

	// A tree reaches a container through volumes, which a venue builds (steps#246); a working directory without them would be a bind mount.
	if spec.Cwd != "" && spec.MountPath == "" {
		return nil, fmt.Errorf("working directory %q: %w", spec.Cwd, errTreeOutsideVolume)
	}

	resolvedCwd := spec.MountPath

	return DockerRunner{
		Image: spec.Image,
		session: &dockerSession{
			image:       spec.Image,
			resolvedCwd: resolvedCwd,
			subdir:      spec.Subdir,
			dockerHost:  spec.DockerHost,
			dockerDial:  spec.DockerDial,
			redial:      spec.Redial,
			volumes:     spec.Volumes,
			envNames:    spec.Env,
			envValues:   spec.EnvValues,
			user:        spec.User,
			network:     spec.Network,
			extraHosts:  spec.ExtraHosts,
			privileged:  spec.Privileged,
			noInit:      spec.NoInit,
			cpuShares:   spec.CPUShares,
			memoryBytes: spec.MemoryBytes,
			pidsLimit:   spec.PidsLimit,
		},
	}, nil
}

// joinSubdir is where a step's commands actually run: its directory, or the one below it that dir: named.
func joinSubdir(cwd, subdir string) string {
	if cwd == "" || subdir == "" {
		return cwd
	}

	return filepath.Join(cwd, subdir)
}

// captureWriter accumulates one stdout/stderr stream from a running command
// into a final string — used as cmd.Stdout/cmd.Stderr directly, so bytes are
// bounded (or not) as they arrive, never after the fact.
type captureWriter interface {
	io.Writer
	result() string
}

// SpillMaxBytes bounds how much of an overflowing stream spillWriter will
// write to disk — a disk-exhaustion guard against a runaway model-directed
// command, the same reason boundedWriter caps memory. A file that hits this
// cap gets the same trailing "... [truncated N bytes]" marker a dropped
// boundedWriter overflow gets, just applied to the file instead of memory.
const SpillMaxBytes = 10 << 20 // 10 MiB

// SpillPreviewBytes is how much of a spilled stream's head is echoed inline
// in the pointer message, so the model has some immediate signal without
// having to open the file first. Exported so internal/agent's one-shot spill
// helper (for MCP/sub-agent/fix output, which already holds its full
// content as a string rather than streaming it) uses the same preview size as
// spillWriter's own streaming spill path — one pointer-message shape across
// every spilled-output site, not two that can drift apart.
const SpillPreviewBytes = 2000

// newCaptureWriter returns an unboundedWriter when maxBytes <= 0 (matching
// every Run/RunCapture/RunCaptureFull caller's historical unbounded-buffer
// behavior exactly). Otherwise it returns a boundedWriter (truncate and
// drop the overflow) when spillDir is "", or a spillWriter (stream the
// overflow to a file under spillDir) when spillDir is set — both used only
// by RunCaptureFullLimited.
func newCaptureWriter(maxBytes int, spillDir string) captureWriter {
	if maxBytes <= 0 {
		return &unboundedWriter{}
	}

	if spillDir == "" {
		return &boundedWriter{max: maxBytes}
	}

	return &spillWriter{max: maxBytes, dir: spillDir}
}

// unboundedWriter is a plain, uncapped capture.
type unboundedWriter struct {
	buf bytes.Buffer
}

func (w *unboundedWriter) Write(p []byte) (int, error) { return w.buf.Write(p) } //nolint:wrapcheck // bytes.Buffer.Write never errors

func (w *unboundedWriter) result() string { return w.buf.String() }

// boundedWriter caps retained bytes at max while still tracking every byte
// offered, so result can report the true overflow via a trailing marker
// matching internal/agent's truncateToolOutput format. It never errors or
// short-writes (io.Writer's contract, and what exec.Cmd's output copiers
// require): overflow bytes are silently discarded, not rejected.
type boundedWriter struct {
	buf   bytes.Buffer
	max   int
	total int
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	n := len(p) // the real input length: io.Writer requires this back even when we retain less
	w.total += n

	if remaining := w.max - w.buf.Len(); remaining > 0 {
		if remaining < len(p) {
			p = p[:remaining]
		}

		w.buf.Write(p)
	}

	return n, nil
}

func (w *boundedWriter) result() string {
	s := w.buf.String()

	if overflow := w.total - w.buf.Len(); overflow > 0 {
		s += fmt.Sprintf("\n... [truncated %d bytes]", overflow)
	}

	return s
}

// spillWriter buffers up to max bytes in head, exactly like boundedWriter,
// but on overflow streams the FULL stream (head plus everything after,
// itself capped at SpillMaxBytes to bound disk use) to a new file under dir
// instead of dropping it. result() then returns a short pointer message —
// the file's path, the stream's true total size, and a head preview —
// rather than the raw content, so a caller (an agent's run_shell/custom
// tool) can hand the model something it can act on (grep/read the file)
// instead of silently losing whatever was truncated.
//
// It never errors or short-writes, matching boundedWriter's io.Writer
// contract; if creating or writing the spill file fails partway through, it
// degrades to boundedWriter's drop-the-overflow behavior and notes the
// failure in result().
type spillWriter struct {
	max       int
	dir       string
	total     int
	head      bytes.Buffer
	file      *os.File
	filePath  string
	fileBytes int
	spillErr  error
}

func (w *spillWriter) Write(p []byte) (int, error) {
	n := len(p) // the real input length: io.Writer requires this back even when we retain/write less
	w.total += n

	p = w.bufferHead(p)

	if w.file == nil && w.spillErr == nil && w.total > w.max {
		w.beginSpill()
	}

	if w.file != nil && len(p) > 0 {
		w.writeToFile(p)
	}

	return n, nil
}

// CreateSpill opens a new output-*.txt in dir and returns it with its path. It opens through an os.Root on dir's PARENT, never by path: dir sits in a workspace the step's own commands can write, and one swapped for a link out of that workspace is refused at the open instead of followed, so nothing is written where the link points.
func CreateSpill(dir string) (*os.File, string, error) {
	root, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return nil, "", fmt.Errorf("%w", err)
	}
	defer func() { _ = root.Close() }()

	name := "output-" + rand.Text() + ".txt"

	f, err := root.OpenFile(filepath.Join(filepath.Base(dir), name), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, "", fmt.Errorf("%w", err)
	}

	return f, filepath.Join(dir, name), nil
}

// bufferHead appends as much of p as still fits within max bytes of head
// (a no-op once head is already full or spilling has begun/failed) and
// returns whatever of p didn't fit, for the caller to spill instead.
func (w *spillWriter) bufferHead(p []byte) []byte {
	if w.file != nil || w.spillErr != nil {
		return p
	}

	remaining := w.max - w.head.Len()
	if remaining <= 0 {
		return p
	}

	toBuffer := p
	if remaining < len(toBuffer) {
		toBuffer = toBuffer[:remaining]
	}

	w.head.Write(toBuffer)

	return p[len(toBuffer):]
}

// beginSpill creates the spill file and flushes the already-buffered head
// (the first max bytes of the stream) to it, called exactly once per
// spillWriter, the first time a Write pushes total past max. A failure here
// (can't create/write the file — a full or read-only spill dir) is recorded
// in spillErr rather than returned: spillWriter, like boundedWriter, must
// never turn an io.Writer failure into a broken command capture — it just
// degrades to boundedWriter's drop-the-overflow behavior instead.
func (w *spillWriter) beginSpill() {
	f, path, err := CreateSpill(w.dir)
	if err != nil {
		w.spillErr = fmt.Errorf("create spill file: %w", err)

		return
	}

	_, err = f.Write(w.head.Bytes())
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path) // don't leave a half-created spill file behind on the degrade path

		w.spillErr = fmt.Errorf("write spill file: %w", err)

		return
	}

	w.file = f
	w.filePath = path
	w.fileBytes = w.head.Len()
}

// writeToFile appends p to the already-open spill file, capping the file's
// total size at SpillMaxBytes — a disk-exhaustion guard, mirroring why
// boundedWriter caps memory. Bytes beyond the cap are silently dropped, like
// boundedWriter's overflow; result reports that drop via the trailing marker.
func (w *spillWriter) writeToFile(p []byte) {
	if w.spillErr != nil || w.fileBytes >= SpillMaxBytes {
		return
	}

	remaining := SpillMaxBytes - w.fileBytes
	if remaining < len(p) {
		p = p[:remaining]
	}

	if len(p) == 0 {
		return
	}

	_, err := w.file.Write(p)
	if err != nil {
		w.spillErr = err

		return
	}

	w.fileBytes += len(p)
}

func (w *spillWriter) result() string {
	if w.file == nil {
		return w.resultFromHead()
	}

	return w.resultFromFile()
}

// resultFromHead is result() when Write never crossed max (nothing spilled)
// or spilling itself failed (spillErr set) — the exact same shape
// boundedWriter.result returns, plus a note when a spill was attempted and
// failed.
func (w *spillWriter) resultFromHead() string {
	s := w.head.String()

	overflow := w.total - w.head.Len()
	if overflow <= 0 {
		return s
	}

	s += fmt.Sprintf("\n... [truncated %d bytes]", overflow)

	if w.spillErr != nil {
		s += fmt.Sprintf(" (could not save full output: %s)", w.spillErr)
	}

	return s
}

// resultFromFile is result() once spilling succeeded: it appends a
// truncation marker to the file if SpillMaxBytes cut it short, closes it,
// and returns the pointer message the model actually sees in place of the
// raw content — via the same SpillPointerMessage format every other spilled-
// output path (internal/agent's one-shot spillOrTruncate) uses.
func (w *spillWriter) resultFromFile() string {
	overflow := w.total - w.fileBytes
	if overflow > 0 {
		// Best effort: the pointer message below is what the model reads, and nothing after this point would report a failed marker.
		_, _ = fmt.Fprintf(w.file, "\n... [truncated %d bytes]", overflow)
	}

	path := w.filePath

	_ = w.file.Close()

	preview := w.head.Bytes()
	if len(preview) > SpillPreviewBytes {
		preview = preview[:SpillPreviewBytes]
	}

	return SpillPointerMessage(w.total, path, preview)
}

// SpillPointerMessage renders the message a spilled-to-file tool result
// returns to the model in place of raw content: the true size, the file it
// was saved to, and a preview of its head. Shared by spillWriter (streaming
// command output, via resultFromFile) and internal/agent's one-shot
// spillOrTruncate (MCP tool text/structured content, a sub-agent's final
// answer — both of which already hold their full
// content as a string rather than streaming it), so every spilled-output path produces byte-identical
// wording rather than each inventing its own.
func SpillPointerMessage(totalBytes int, path string, preview []byte) string {
	msg := fmt.Sprintf(
		"<persistent_file>\nThe requested content was %d bytes. The content was saved to %s. Please read from it directly, obviously not the whole file. After this will be the first %s of the output.\n</persistent_file>",
		totalBytes, path, FormatBytes(len(preview)),
	)

	if len(preview) > 0 {
		msg += "\n\n" + string(preview)
	}

	return msg
}

// FormatBytes renders n as a human-readable size (bytes, KB, or MB with one
// decimal place) for the spill pointer message. Exported so internal/agent's
// one-shot spill helper renders the same units/precision SpillPointerMessage
// itself uses.
func FormatBytes(n int) string {
	const (
		kb = 1024
		mb = kb * 1024
	)

	switch {
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// HostRunner runs commands directly on the host via `sh -c`, with cwd as
// its working directory.
type HostRunner struct {
	cwd   string
	label string
	// extraEnv names variables the pipeline's env: opted in beyond
	// hostEnvAllowlist — see NewRunner.
	extraEnv []string
	// fence is non-nil under sandbox: true; WithLabel copies share it, so closing either removes its TMPDIR once.
	fence *hostFence
}

// WithLabel returns a copy of h that prefixes its live-streamed output —
// see the Runner interface doc.
func (h HostRunner) WithLabel(label string) Runner {
	h.label = label

	return h
}

// InSubdir runs h's commands in rel below its directory.
func (h HostRunner) InSubdir(rel string) Runner {
	h.cwd = filepath.Join(h.cwd, rel)

	return h
}

// Close removes a fenced runner's private TMPDIR; an unfenced one holds nothing open.
func (h HostRunner) Close() error {
	if h.fence == nil {
		return nil
	}

	return h.fence.close()
}

// hostEnvAllowlist is the fixed set of environment variable names a
// host-executed command (resource check/in/out, task run:, an agent's
// run_shell/custom tools, an mcp_servers: stdio server's subprocess) is
// allowed to see. Everything else the steps process itself was started with
// — most importantly every configured agent's api_key_env secret and any
// other credential an operator happens to have exported (cloud credentials,
// tokens, etc.) — is deliberately not passed through: DockerRunner already
// starts every containerized command from the image's own env with no host
// variables except the pipeline's env: names (see docker.go), and this brings the default host path to
// the same trust boundary instead of silently handing every pipeline-defined
// command, and by extension any LLM directing run_shell/a custom tool/a
// stdio MCP server, read access to the operator's full environment.
//
// A host-executed command that relies on any other exported variable —
// including SSH_AUTH_SOCK for a command that wants the ssh agent — opts it back in by name via
// the pipeline's env: (see hostEnvWith). Build metadata (see BuildMetadata) is
// added on top of this baseline. SSH_AUTH_SOCK is deliberately not
// in the baseline: the socket grants signing with every key the operator's
// agent holds, which is a credential capability, not plumbing.
//
//nolint:gochecknoglobals // static, read-only allowlist
var hostEnvAllowlist = map[string]bool{
	"PATH": true,
	"HOME": true,
	// Locale/terminal — affect command output formatting, not secrets.
	"LANG": true, "LC_ALL": true, "LC_CTYPE": true, "LC_MESSAGES": true, "TERM": true,
	// Temp/user identity — needed by common CLI tools (mktemp, git, ssh).
	"TMPDIR": true, "TMP": true, "TEMP": true, "USER": true, "LOGNAME": true, "SHELL": true,
	// Proxy configuration — operational routing, not credentials, and
	// commonly required in restricted network environments.
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true,
	"http_proxy": true, "https_proxy": true, "no_proxy": true,
}

// HostEnv returns the subset of the current process's environment allowed
// to reach a host-executed command (see hostEnvAllowlist), in os.Environ's
// "KEY=VALUE" form so it can be assigned directly to exec.Cmd.Env. Exported
// so internal/mcp's stdio transport can apply the same trust boundary to an
// mcp_servers: subprocess.
func HostEnv() []string {
	return hostEnvWith(nil)
}

// hostEnvWith is HostEnv plus the variables a pipeline's env: named
// explicitly (see NewRunner). A named variable that isn't set in the steps
// process's environment contributes nothing rather than an empty value: the
// two are different to a command that tests for presence, and inventing an
// empty one would turn "the operator forgot to export it" into a silent
// misconfiguration instead of the command's own clear failure.
func hostEnvWith(extra []string) []string {
	opted := make(map[string]bool, len(extra))
	for _, name := range extra {
		opted[name] = true
	}

	full := os.Environ()
	allowed := make([]string, 0, len(full))

	for _, kv := range full {
		key, _, ok := strings.Cut(kv, "=")
		if ok && (hostEnvAllowlist[key] || opted[key]) {
			allowed = append(allowed, kv)
		}
	}

	return allowed
}

// environ is the host baseline plus the pipeline's env: names, then the build
// metadata last. os/exec keeps the last duplicate, a backstop only: config
// refuses the metadata names in env:.
func (h HostRunner) environ(ctx context.Context) []string {
	return append(hostEnvWith(h.extraEnv), buildEnvPairs(ctx)...)
}

// wrapIfCanceled ensures err's chain satisfies errors.Is(_, ctx.Err()) when
// ctx was canceled by the time the command producing err finished. Go's
// os/exec only reliably surfaces a canceled context in cmd.Run's own
// returned error when the process happened to exit 0 despite cancellation
// (see exec.Cmd.Wait's watchCtx handling) — the far more common case (the
// process dies non-zero, or is killed by the cancellation itself) leaves no
// trace of *why* in Go's own error. Callers that need to tell "this command
// was interrupted by shutdown" apart from "this command just failed on its
// own" must go through this rather than trusting err alone. Only call this
// when err is already non-nil — it must never turn a successful command into
// a failure just because ctx happens to be canceled by the time it returns.
func wrapIfCanceled(ctx context.Context, err error) error {
	ctxErr := ctx.Err()
	if ctxErr == nil {
		return err
	}

	return fmt.Errorf("%w: %w", ctxErr, err)
}

// CanceledError returns a non-nil error wrapping ctx.Err() when ctx is
// canceled, or nil otherwise. RunCaptureFull/RunCaptureFullLimited
// deliberately report even a signal-killed process as data (a normal
// nonzero exit), not a Go error, so their own err return can't be used to
// detect "this result may be incomplete/unreliable because ctx was
// canceled while the command ran." A caller that needs that distinction —
// to tell a shutdown-interrupted step apart from a step that genuinely
// failed on its own — calls CanceledError immediately after such a call
// returns, instead.
func CanceledError(ctx context.Context) error {
	ctxErr := ctx.Err()
	if ctxErr == nil {
		return nil
	}

	return fmt.Errorf("context canceled: %w", ctxErr)
}

// exitCodeOf extracts a process's exit code from cmd.Run's error (0 for a
// nil error). A signal-killed process (e.g. one cut off by a context
// timeout) is also an *exec.ExitError, and Go reports its ExitCode() as -1 —
// the same sentinel a never-started process would need. So -1 here is
// ambiguous by itself; callers that must tell "ran but was killed" apart
// from "never started at all" use processStarted, not this return value.
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}

	// The capability, not the type: *exec.ExitError satisfies this through its
	// embedded *os.ProcessState and *ExitError satisfies it directly, so a
	// command that ran on a worker answers the same as one that ran here.
	var coder interface{ ExitCode() int }
	if errors.As(err, &coder) {
		return coder.ExitCode()
	}

	return -1
}

// processStarted reports whether cmd.Run's error indicates the process
// actually started — and then exited nonzero or was killed by a signal — as
// opposed to never starting at all (bad cwd, permission error, missing
// interpreter). Both cases can produce exitCodeOf(err) == -1, so this is the
// only reliable way to distinguish them.
func processStarted(err error) bool {
	if err == nil {
		return true
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return true
	}

	// A venue says the same thing about a command on another machine. It sends
	// this only when the remote process actually started; a worker that could
	// not be reached, or a command that never launched, comes back as a plain
	// error so that it stays "the machinery broke".
	var remoteErr *ExitError

	return errors.As(err, &remoteErr)
}

// Exec runs cmd via `sh -c` with h.cwd as its working directory. See Runner.
func (h HostRunner) Exec(ctx context.Context, cmd Command) (Result, error) {
	slog.DebugContext(ctx, "shell.exec", "command", redact.Command(cmd.Script), "cwd", h.cwd)

	argv := []string{"sh", "-c", cmd.Script}
	env := h.environ(ctx)

	var started *startSignal

	if h.fence != nil {
		var err error

		argv, env, started, err = h.fence.wrap(ctx, argv, env)
		if err != nil {
			return Result{Code: -1}, err
		}
	}

	proc := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // executing pipeline-defined commands is this tool's entire purpose
	proc.WaitDelay = cancelWaitDelay
	proc.Dir = h.cwd
	proc.Env = env
	proc.ExtraFiles = started.files()

	switch {
	case cmd.Input != "":
		proc.Stdin = strings.NewReader(cmd.Input)
	case cmd.Stdin:
		proc.Stdin = os.Stdin
	}

	out := cmd.Output(ctx, h.label)
	proc.Stdout, proc.Stderr = out.Stdout, started.stderr(out.Stderr)

	release, runErr := Start(ctx, proc)
	if runErr == nil {
		runErr = Wait(proc)

		events.RecordChild(ctx, proc.ProcessState)
		release()
	}

	out.Flush()

	res := out.Result(exitCodeOf(runErr))
	logFinished(ctx, "shell.exec", cmd, res, "cwd", h.cwd)

	err := started.check(ctx, cmd, runErr)
	if err != nil {
		return Result{Code: -1}, err
	}

	if cmd.ExitAsData {
		if !processStarted(runErr) {
			return Result{Code: -1}, fmt.Errorf("command %q failed to start: %w", redact.Command(cmd.Script), runErr)
		}

		return res, nil
	}

	if runErr != nil {
		return res, fmt.Errorf("command %q failed: %w", redact.Command(cmd.Script), wrapIfCanceled(ctx, runErr))
	}

	return res, nil
}

// Wait is cmd.Wait for a command with a WaitDelay. os/exec reports ErrWaitDelay only in place of a nil error, so a process that exited 0 while something it started still held its stdout or stderr: that is the process's own clean exit, not a failure to run it.
func Wait(cmd *exec.Cmd) error {
	err := cmd.Wait()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil {
		return nil
	}

	return err //nolint:wrapcheck // the caller names the command
}

// IsExitError reports whether err (however wrapped) stems from a process that
// started and then exited nonzero or was killed by a signal — as opposed to an
// infrastructure failure to run it at all. Callers use it to tell a task-level
// failure (a command's own nonzero exit) apart from an errored one so hooks
// dispatch correctly; a resource check's failure, by contrast, is left
// unwrapped so it classifies as errored.
//
// "Started and then exited nonzero" is exactly what processStarted answers,
// including for a command a venue ran on another machine — the two questions
// were always the same one, and only os/exec's monopoly on the answer made
// them look different.
func IsExitError(err error) bool {
	return err != nil && processStarted(err)
}

// cancelWaitDelay bounds how long a cancelled command is waited on after its
// own process has been killed.
//
// Killing `sh -c "sleep 5; echo done"` kills the shell, not the `sleep` it
// forked — and a surviving grandchild still holds the stdout pipe, so
// cmd.Wait would block on the I/O copy until that grandchild exits on its own.
// A cancelled step would then take as long as whatever it started, which
// defeats every feature built on cancellation: fail_fast, race:, and Ctrl-C.
//
// A headless command gets a session of its own and a cancel that kills the
// whole group (see Start), so this is a backstop there. An interactive one
// keeps the terminal's foreground group so its prompts work, and this bound
// is all it has.
const cancelWaitDelay = 2 * time.Second
