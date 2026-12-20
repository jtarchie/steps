package dockerapi

// Starting a container and running commands in it.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// ContainerSpec is everything that decides how a container is configured.
//
// Values, not flags. The distinction is worth naming because it removes a
// class of problem rather than guarding against it: there is no argument
// vector for an image name to be misread as an option in, and no `-e NAME`
// forwarding trick needed to keep a secret out of one, since the environment
// travels in a request body that no process list can show.
type ContainerSpec struct {
	Image string
	// Cmd is the container's command, passed as an argv, and subject to the image's own ENTRYPOINT unless Entrypoint replaces it.
	Cmd []string
	// Entrypoint replaces the image's ENTRYPOINT when set, for a container whose command must run as an exec would: never as arguments to the image's own program.
	Entrypoint []string
	Name       string
	// WorkingDir is where commands start; empty takes the image's own. It mounts nothing: a tree reaches a container through Volumes.
	WorkingDir string
	// Env are already-resolved NAME=value pairs. A variable the caller could
	// not resolve is simply absent from this, which is what makes naming an
	// optional variable safe.
	Env         []string
	Labels      map[string]string
	User        string
	Network     string
	Privileged  bool
	CapAdd      []string
	CPUShares   int64
	MemoryBytes int64
	// PidsLimit caps the container's processes (threads, to the kernel): zero takes defaultPidsLimit, -1 is unlimited.
	PidsLimit int64
	// Init supplies a real PID 1. It matters for a session container more
	// than for a one-shot: processes an exec leaves behind reparent to PID 1,
	// and a keepalive that is a bare `sleep` would never reap them.
	Init bool
	// AutoRemove has the daemon delete the container when it exits. Right for
	// a foreground run whose lifetime IS the process's; wrong for a session
	// container, whose postmortem is the whole diagnosis when an image
	// rejects the keepalive.
	AutoRemove bool
	// ExtraHosts are `name:address` entries, for reaching the host from
	// inside by a name that works on Docker Desktop and Linux alike.
	ExtraHosts []string
	// Mounts are further named volumes (caches, a holder's view); a host path is refused (volumesOnly).
	Mounts []Bind
	// Volumes are the named volumes holding the tree.
	Volumes []Bind
	// OpenStdin keeps the container's stdin open for a caller that attaches
	// to it, which a foreground run does and a session container does not.
	OpenStdin bool
	// Publish are container ports ("5432/tcp") bound to an ephemeral port on
	// 127.0.0.1 only; PublishedPort says which. Loopback because nothing
	// that asks for one wants it reachable from another host.
	Publish []string
	// LogDriver names the driver recording the main process's output; empty takes the daemon's default.
	LogDriver string
	// MaxOutput is RunOnce's bound on stdout for a caller that reads all of it: past it RunOnce fails with ErrOutputTruncated instead of answering with a cut. Zero keeps the first MiB and marks the cut, for an answer only the first line of matters.
	MaxOutput int
}

// CreateContainer defines a container without starting it, returning its id.
//
// An image the daemon does not have fails HERE, naming the image, rather than
// later as a container that would not start.
func (c *Client) CreateContainer(ctx context.Context, spec ContainerSpec) (string, error) {
	err := volumesOnly(slices.Concat(spec.Volumes, spec.Mounts))
	if err != nil {
		return "", err
	}

	config := &container.Config{
		Image:      spec.Image,
		Cmd:        spec.Cmd,
		Entrypoint: spec.Entrypoint,
		Env:        spec.Env,
		Labels:     spec.Labels,
		User:       spec.User,
		WorkingDir: spec.WorkingDir,
		OpenStdin:  spec.OpenStdin,
		StdinOnce:  spec.OpenStdin,
	}

	_, labelled := splitLabelled(slices.Concat(spec.Volumes, spec.Mounts))

	hostConfig := &container.HostConfig{
		Binds:       spec.binds(),
		Mounts:      labelled,
		NetworkMode: container.NetworkMode(spec.Network),
		Privileged:  spec.Privileged,
		CapAdd:      spec.CapAdd,
		AutoRemove:  spec.AutoRemove,
		ExtraHosts:  spec.ExtraHosts,
		Resources: container.Resources{
			// Zero omits each rather than passing 0, which the daemon reads
			// as "no limit" — the same thing, but spelled in a way that makes
			// a misconfiguration look deliberate in an inspect.
			CPUShares: spec.CPUShares,
			Memory:    spec.MemoryBytes,
			// Equal to Memory is docker's "no swap beyond the limit"; unset, a memory limit has as much swap again behind it.
			MemorySwap: spec.MemoryBytes,
		},
	}

	if spec.PidsLimit != 0 {
		hostConfig.PidsLimit = &spec.PidsLimit
	}

	if spec.LogDriver != "" {
		hostConfig.LogConfig = container.LogConfig{Type: spec.LogDriver}
	}

	if spec.Init {
		enabled := true
		hostConfig.Init = &enabled
	}

	err = spec.publish(config, hostConfig)
	if err != nil {
		return "", err
	}

	created, err := c.createContainer(ctx, client.ContainerCreateOptions{
		Name:       spec.Name,
		Config:     config,
		HostConfig: hostConfig,
	})
	if err != nil {
		return "", fmt.Errorf("creating a container from image %q: %w", spec.Image, err)
	}

	for _, warning := range created.Warnings {
		slog.WarnContext(ctx, "dockerapi.container_create_warning", "image", spec.Image, "warning", warning)
	}

	return created.ID, nil
}

// defaultPidsLimit is every container's process cap unless it names its own: room for a parallel build or a dind gate's nested containers, which count against it, and a wall for a fork bomb (one took a 12-core worker to load 2300 with none).
const defaultPidsLimit int64 = 4096

// createBound is how long a create is given once sent, independent of the caller.
const createBound = 30 * time.Second

// createContainer makes a container under its own bound rather than the caller's: a create cancelled once the daemon has it still makes the container, and the id it answers with is the only handle to remove it by. Measured: a step cancelled mid-start left its container, or its holder, Created, which no sweep takes while the process that made it lives. A caller gone meanwhile gets its cancellation back and nothing left behind.
func (c *Client) createContainer(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if ctx.Err() != nil {
		return client.ContainerCreateResult{}, ctx.Err() //nolint:wrapcheck // the callers wrap
	}

	if options.HostConfig == nil {
		options.HostConfig = &container.HostConfig{}
	}

	if options.HostConfig.PidsLimit == nil {
		limit := defaultPidsLimit
		options.HostConfig.PidsLimit = &limit
	}

	createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createBound)
	defer cancel()

	created, err := c.api.ContainerCreate(createCtx, options)
	if err != nil {
		return created, err //nolint:wrapcheck // the callers wrap
	}

	if ctx.Err() != nil {
		_ = c.RemoveContainer(createCtx, created.ID)

		return client.ContainerCreateResult{}, ctx.Err() //nolint:wrapcheck // the callers wrap
	}

	return created, nil
}

// publish fills in Publish, which needs both halves of the request: a port
// must be exposed to be bound.
func (spec ContainerSpec) publish(config *container.Config, hostConfig *container.HostConfig) error {
	if len(spec.Publish) == 0 {
		return nil
	}

	config.ExposedPorts = network.PortSet{}
	hostConfig.PortBindings = network.PortMap{}

	for _, published := range spec.Publish {
		port, err := network.ParsePort(published)
		if err != nil {
			return fmt.Errorf("publishing %q: %w", published, err)
		}

		config.ExposedPorts[port] = struct{}{}
		hostConfig.PortBindings[port] = []network.PortBinding{{HostIP: netip.AddrFrom4([4]byte{127, 0, 0, 1})}}
	}

	return nil
}

// PublishedPort is the host port a started container's port was bound to.
func (c *Client) PublishedPort(ctx context.Context, id, port string) (string, error) {
	parsed, err := network.ParsePort(port)
	if err != nil {
		return "", fmt.Errorf("container %s port %q: %w", id, port, err)
	}

	inspected, err := c.api.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("inspecting container %s: %w", id, err)
	}

	if inspected.Container.NetworkSettings != nil {
		for _, binding := range inspected.Container.NetworkSettings.Ports[parsed] {
			if binding.HostPort != "" {
				return binding.HostPort, nil
			}
		}
	}

	return "", fmt.Errorf("container %s: %w", id, errNotPublished)
}

// errNotPublished is a port the daemon bound to nothing: never asked for, or a
// container that is not running.
var errNotPublished = errors.New("the port is not published")

// binds are the volumes, then whatever else the caller mounted, but for a labelled bind, which only a mount can carry.
func (spec ContainerSpec) binds() []string {
	binds, _ := splitLabelled(slices.Concat(spec.Volumes, spec.Mounts))

	return binds
}

// errHostPath is a mount naming a path on a filesystem rather than a volume.
var errHostPath = errors.New("is a host path; a container mounts named volumes only (steps#246)")

// volumesOnly refuses any bind whose source is a path: a bind mount names a path on the DAEMON's filesystem, which is this machine's only by coincidence, and an unshared one is mounted empty rather than refused.
func volumesOnly(binds []Bind) error {
	for _, bind := range binds {
		if strings.ContainsAny(bind.Source, `/\`) {
			return fmt.Errorf("mount source %q %w", bind.Source, errHostPath)
		}
	}

	return nil
}

// StartContainer runs a created container.
func (c *Client) StartContainer(ctx context.Context, id string) error {
	_, err := c.api.ContainerStart(ctx, id, client.ContainerStartOptions{})
	if err != nil {
		return fmt.Errorf("starting container %s: %w", id, err)
	}

	return nil
}

// SettleFor waits up to bound for a container to die, reporting whether it
// did and with what status.
//
// This is the question "did it die AT BIRTH", and it cannot be answered by
// looking: starting a container reports that it STARTED, and one that cannot
// run its command (no shell, under an init) is still running at the instant
// the start returns — it exits a few milliseconds later. Inspecting immediately says
// "running" and is simply wrong, after which every exec reports a container
// that does not exist, naming neither the image nor the reason.
//
// The bound is a real cost: a healthy container pays it once per step. It is
// paid deliberately, and it is not new — the shape this replaced spawned a
// whole `docker inspect` process to ask the same question, which cost more.
func (c *Client) SettleFor(ctx context.Context, id string, bound time.Duration) (died bool, exitCode int, err error) {
	waitCtx, cancel := context.WithTimeout(context.WithValue(ctx, untracedKey{}, true), bound)
	defer cancel()

	result := c.api.ContainerWait(waitCtx, id, client.ContainerWaitOptions{
		Condition: container.WaitConditionNotRunning,
	})

	return settled(ctx, waitCtx, id, result.Result, result.Error)
}

// settled has no case for waitCtx ending, deliberately: the wait answers its own context on failed, and returning ahead of it strands the wait on an unbuffered send when the container exits right at the bound.
func settled(ctx, waitCtx context.Context, id string, exited <-chan container.WaitResponse, failed <-chan error) (died bool, exitCode int, err error) {
	select {
	case status := <-exited:
		return true, int(status.StatusCode), nil
	case waitErr := <-failed:
		// The bound elapsing is the ANSWER — the container is still up — and
		// arrives here as the wait's context ending. Anything else is a
		// daemon that could not be asked, which is not a reason to fail a
		// container that may well be fine.
		if waitCtx.Err() != nil && ctx.Err() == nil {
			return false, 0, nil
		}

		return false, 0, fmt.Errorf("waiting on container %s: %w", id, waitErr)
	}
}

// ContainerState reports whether a container is still running, and the status
// it exited with if it is not.
func (c *Client) ContainerState(ctx context.Context, id string) (running bool, exitCode int, err error) {
	inspected, err := c.api.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return false, 0, fmt.Errorf("inspecting container %s: %w", id, err)
	}

	if inspected.Container.State == nil {
		return false, 0, fmt.Errorf("container %s: %w", id, errNoState)
	}

	return inspected.Container.State.Running, inspected.Container.State.ExitCode, nil
}

// errNoState is a daemon that described a container without saying what it is
// doing, which nothing here can interpret.
var errNoState = errors.New("the daemon reported no state")

// ContainerLogTail returns the last lines the container produced.
//
// For a container that died at birth this is the image's own error message,
// and it is the whole diagnosis. Best effort by design: a failure to read it
// must not replace the failure being explained.
func (c *Client) ContainerLogTail(ctx context.Context, id string, lines int) string {
	logs, err := c.api.ContainerLogs(ctx, id, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       strconv.Itoa(lines),
	})
	if err != nil {
		return ""
	}

	defer func() { _ = logs.Close() }()

	var combined strings.Builder

	// Demultiplexed into one buffer on purpose: what is wanted is what the
	// container said, in the order it said it, not which stream it chose.
	_, _ = stdcopy.StdCopy(&combined, &combined, logs)

	return strings.TrimSpace(combined.String())
}

// ExecOptions is one command to run in an already-running container.
type ExecOptions struct {
	Cmd []string
	// Stdin is fed to the command; nil attaches nothing, so a command that
	// reads stdin sees an immediate end of file rather than waiting.
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// Env adds NAME=value pairs for this command only, over the container's own.
	Env []string
	// WorkingDir runs this command elsewhere than the container's own workdir; empty keeps it.
	WorkingDir string
}

// Exec runs one command in a running container and returns its exit status.
//
// The status is DATA, not an error: a command that exits nonzero has answered,
// and only a failure to run it at all is reported as an error here. That
// distinction is what the whole pipeline uses to tell a step saying no from
// the machinery breaking, and collapsing the two would classify every red
// step as infrastructure.
func (c *Client) Exec(ctx context.Context, containerID string, opts ExecOptions) (int, error) {
	created, err := c.api.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		Cmd:          opts.Cmd,
		Env:          opts.Env,
		WorkingDir:   opts.WorkingDir,
		AttachStdin:  opts.Stdin != nil,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return 0, fmt.Errorf("preparing a command in container %s: %w", containerID, err)
	}

	attached, err := c.api.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, fmt.Errorf("attaching to a command in container %s: %w", containerID, err)
	}

	defer attached.Close()

	// The hijacked POST /exec/{id}/start span ends at its headers, before any output, so without this the stream's time is under no span at all.
	_, stream := c.tracer().Start(ctx, "docker exec stream", trace.WithSpanKind(trace.SpanKindInternal))
	endStream := sync.OnceFunc(func() { stream.End() })

	defer endStream()

	// A cancelled caller has to stop this read, and nothing else can: the
	// output arrives on a hijacked connection, so StdCopy blocks in a socket
	// read that no context reaches. Closing the connection is the only
	// interruption there is. The command itself keeps running in the
	// container — exactly as killing a `docker exec` client did — and is
	// bounded by the session's own teardown.
	stopWatching := watchForCancel(ctx, attached.Conn)
	defer stopWatching()

	if opts.Stdin != nil {
		feedStdin(&attached, opts.Stdin)
	}

	// Demultiplexed: the daemon carries both streams over one connection with
	// a frame header, so a plain copy would interleave stderr into the stdout
	// a resource step parses.
	written, copyErr := stdcopy.StdCopy(writerOrDiscard(opts.Stdout), writerOrDiscard(opts.Stderr), attached.Reader)

	endStreamSpan(stream, written, copyErr, ctx.Err() != nil)
	endStream()

	// Answered BEFORE the status is asked for, and the order is the bug this
	// had. A copy that ended early because the CALLER gave up is not a failure
	// to run the command: it ran, and this end stopped listening. Asking the
	// daemon first meant asking on a context that had just died, so the
	// inspect failed and its error was reported instead — a timed-out step
	// came back as "docker failed to start", classified as infrastructure
	// rather than as the step being cut off, and threw away every byte it had
	// captured before the deadline.
	if copyErr != nil && ctx.Err() != nil {
		return SignalledExitCode, nil
	}

	// Stripped of cancellation for the narrow window that is left: the output
	// is already complete, so a context dying between the last byte and this
	// question would lose a status the daemon is holding. Not covered by a
	// test — the cancel branch above catches every case a test can arrange,
	// and this is the gap between two statements — so it is written to be
	// obviously right rather than proven.
	inspected, err := c.api.ExecInspect(context.WithoutCancel(ctx), created.ID, client.ExecInspectOptions{})
	if err != nil {
		if copyErr != nil {
			return 0, fmt.Errorf("reading the command's output: %w", copyErr)
		}

		return 0, fmt.Errorf("reading the command's status: %w", err)
	}

	if copyErr != nil {
		return 0, fmt.Errorf("reading the command's output: %w", copyErr)
	}

	return inspected.ExitCode, nil
}

// streamStatusLimit bounds a failed stream's status message, as telemetry bounds a step's.
const streamStatusLimit = 1024

// endStreamSpan records how an exec's output stream ended. Nothing from the command goes on it: its script, environment and directory carry secrets.
func endStreamSpan(span trace.Span, written int64, copyErr error, cutOff bool) {
	span.SetAttributes(
		attribute.Int64("steps.exec.output_bytes", written),
		attribute.Bool("steps.exec.cut_off", copyErr != nil && cutOff),
	)

	if copyErr != nil && !cutOff {
		text := copyErr.Error()
		if len(text) > streamStatusLimit {
			text = strings.ToValidUTF8(text[:streamStatusLimit], "") + "… (truncated)"
		}

		span.SetStatus(codes.Error, text)
	}
}

// SignalledExitCode is the status reported for a command that started and was
// then cut off rather than choosing its own — the same sentinel os/exec gives
// for a locally signalled process.
const SignalledExitCode = -1

// feedStdin writes the caller's input to the command and closes the write
// side, which is what tells a command reading stdin that there is no more.
//
// Only called when there IS input. A command with none is not given an
// attached stdin at all, so it reads an immediate end of file — there is no
// half-open stream to close, which is why nothing here handles that case.
//
// ponytail: with an INTERACTIVE terminal as stdin the goroutine parks in a
// read that nothing local can interrupt, and only notices the command is over
// on the next keystroke. Piped or redirected input — the case a pipeline
// actually has — ends on its own. The upgrade path is a stdin reader the
// caller can close.
func feedStdin(attached *client.ExecAttachResult, stdin io.Reader) {
	go func() {
		_, _ = io.Copy(attached.Conn, stdin)
		_ = attached.CloseWrite()
	}()
}

// watchForCancel closes conn if ctx ends first, returning a function that
// stops watching — waiting out a close already under way, so the caller never
// races it. The returned function must be called, or the watcher outlives the
// exec it was guarding.
func watchForCancel(ctx context.Context, conn net.Conn) func() {
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = conn.Close()
		close(closed)
	})

	return func() {
		if !stop() {
			<-closed
		}
	}
}

// writerOrDiscard lets a caller ask for only one of the two streams.
func writerOrDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}

	return w
}

// removalBound is how long a teardown's removal is given once detached from its caller, so a daemon that never answers cannot hold the caller with it.
var removalBound = 30 * time.Second

// Bind is one mount of a path or named volume into a container, in docker's `source:target[:options]` form.
type Bind struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
	// NoCopy stops docker filling an empty named volume from the image's content at Target.
	NoCopy bool `json:"no_copy"`
	// Labels, when set, are the labels docker gives Source if it has to create it at the mount: a volume removed between its create and the container's comes back as steps' own, where a plain bind would make it unlabelled and so unfindable by any reap.
	Labels map[string]string `json:"labels,omitempty"`
}

func (b Bind) String() string {
	switch {
	case b.ReadOnly && b.NoCopy:
		return b.Source + ":" + b.Target + ":ro,nocopy"
	case b.ReadOnly:
		return b.Source + ":" + b.Target + ":ro"
	case b.NoCopy:
		return b.Source + ":" + b.Target + ":nocopy"
	}

	return b.Source + ":" + b.Target
}

// splitLabelled leaves the plain binds as strings and turns a labelled one into a volume mount, whose options carry labels; docker sorts every mount by its target, so the split does not change what is mounted over what.
func splitLabelled(binds []Bind) ([]string, []mount.Mount) {
	var (
		plain  []Bind
		mounts []mount.Mount
	)

	for _, bind := range binds {
		if len(bind.Labels) == 0 {
			plain = append(plain, bind)

			continue
		}

		mounts = append(mounts, mount.Mount{
			Type: mount.TypeVolume, Source: bind.Source, Target: bind.Target, ReadOnly: bind.ReadOnly,
			VolumeOptions: &mount.VolumeOptions{NoCopy: bind.NoCopy, Labels: bind.Labels},
		})
	}

	return bindStrings(plain), mounts
}

func bindStrings(binds []Bind) []string {
	if binds == nil {
		return nil
	}

	out := make([]string, len(binds))
	for i, bind := range binds {
		out[i] = bind.String()
	}

	return out
}
