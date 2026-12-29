package cli

// The half of the daemon that chooses a store driver and a workspace provider, which internal/web deliberately does not: it implements web.Manager, and the route calls it.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	stepsmcp "github.com/jtarchie/steps/internal/mcp"
	"github.com/jtarchie/steps/internal/pipeline"
	"github.com/jtarchie/steps/internal/runview"
	"github.com/jtarchie/steps/internal/scheduler"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/sqlite"
	"github.com/jtarchie/steps/internal/trigger"
	"github.com/jtarchie/steps/internal/web"
	"github.com/jtarchie/steps/internal/workspace"
)

// daemon holds the pipelines this process serves, and everything started for each one.
type daemon struct {
	server  *web.Server
	runner  *scheduler.LocalRunner
	state   State
	exec    ExecFlags
	history HistoryFlags
	// operator is the defaults and ceilings every pipeline this daemon accepts takes; see OperatorFlags.
	operator OperatorFlags
	// parse is operator's half that a pipeline is loaded under rather than handed afterwards, read once at boot.
	parse    []config.ParseOption
	interval time.Duration
	// secretCache is how long a poll's looked-up secret answers. Its own duration, not the interval: an answer stamped when its lookup returned is just short of one interval old at the next poll and past it at the one after, so tied to the interval the source ran every other poll.
	secretCache time.Duration
	// fence is the --fence policy every pipeline this daemon accepts is judged by; see fence.go.
	fence fencePolicy
	// artifacts is the --artifacts policy every pipeline this daemon accepts is judged by; see artifacts.go.
	artifacts string
	// defaultTag is --default-tag, the placement every pipeline this daemon accepts is loaded under.
	defaultTag string

	// wrapStore is a test seam: it wraps each store the daemon opens, so a fault is in place before the drain goroutine reads the store.
	wrapStore func(store.Store) store.Store
	// One answer for every pipeline's poll asking the identical check.
	checks *trigger.SharedChecks
	// Every pipeline's loops hang off a child of the process's own lifetime, so destroying one stops its loops and no others.
	base context.Context //nolint:containedctx // the daemon outlives any one request, and a set started from a request must not die with it
	// The verbs are serialized because each rebuilds a pipeline's world: interleaved, a destroy closes a store a concurrent set just handed to a poller.
	mu     sync.Mutex
	served map[string]*servedPipeline
	// The durable workspace roots this process has swept; see sweptRoot.
	swept map[string]bool
	// spared is every tree a run interrupted by the last process left, which the sweep must not take before the restart resumes it: read for every pipeline before any is restored, since pipelines may share a root.
	spared []string
	// releaseWorkers gives back what the shared registry still keeps warm; Close runs it after every loop that could hold a machine is gone.
	releaseWorkers func()
	// oneOffHistory is how many finished one-offs stay served, --one-off-history; zero keeps every one.
	oneOffHistory int
	// oneOffInputMax bounds the bytes a one-off's uploaded folders unpack to, --one-off-input-max-bytes; zero is no bound.
	oneOffInputMax int64
	// chains is each copied one-off's chain by name, read by its loop: not under mu, which a destroy holds while it waits for that loop to end.
	chains sync.Map
	// reaping is every one-off trim and task-cache reap in flight, each running outside the verbs' lock; Close waits for them.
	reaping sync.WaitGroup
	// reapDocker removes a gone pipeline's cache volumes from this machine's docker; a test seam, pipeline.ReapDockerTaskCaches otherwise.
	reapDocker func(ctx context.Context, pipeline string)
	// Embedded so the daemon IS a web.Authorizer, which is how the server finds one; see daemon_login.go and daemon_mcp.go.
	*logins
	*probes
}

var (
	_ web.Manager    = (*daemon)(nil)
	_ web.Authorizer = (*daemon)(nil)
)

// daemonWriteBound is what a give-back write gets on its own context, since the request's is likeliest to be cancelled exactly when one runs.
var daemonWriteBound = 30 * time.Second

// pending counts each served pipeline's queued builds, for the steps.queue.pending gauge.
func (d *daemon) pending(ctx context.Context) map[string]int64 {
	// Queried outside the lock, which every set, destroy and reap waits on, so a slow scrape stalls none of them.
	d.mu.Lock()

	queues := make(map[string]store.Queue, len(d.served))
	for name, served := range d.served {
		queues[name] = served.target.Store
	}

	d.mu.Unlock()

	counts := make(map[string]int64, len(queues))

	for name, queue := range queues {
		// ponytail: newest rows first, and enqueue coalesces to one pending row per job, so a pipeline would need over a thousand jobs to undercount; a COUNT query on the Queue facet is the upgrade.
		rows, err := queue.ListTriggerQueue(ctx, 1000)
		if err != nil {
			// A destroy since the snapshot closed this store: counted as nothing pending, which is what it now holds.
			if d.serves(name) {
				slog.WarnContext(ctx, "telemetry.queue", "pipeline", name, "error", err)
			}

			continue
		}

		for _, row := range rows {
			if row.Status == store.QueuePending {
				counts[name]++
			}
		}
	}

	return counts
}

func (d *daemon) serves(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	_, ok := d.served[name]

	return ok
}

// servedPipeline is one pipeline plus what has to be shut down when it goes.
type servedPipeline struct {
	oneOff bool
	target *web.Pipeline
	checks *trigger.Requests
	cancel context.CancelFunc
	loops  *sync.WaitGroup
	// Only the process's own exit compacts; see release.
	closer func(compact bool)
}

// newDaemon wires the manager into the server it registers pipelines with.
func newDaemon(
	ctx context.Context, server *web.Server, runner *scheduler.LocalRunner,
	state State, exec ExecFlags, history HistoryFlags, interval time.Duration,
) *daemon {
	// One registry for every job, poll and webhook this daemon starts, so the last of them out gives a machine back rather than the first.
	base, releaseWorkers := pipeline.WithWorkerRegistry(ctx, daemonIdentity(ctx, state))

	// A parked step's printed command must name any database but the default, which is all the read commands open without --db.
	if !state.isDefaultDaemonState() {
		runner.NameAnswerDB(shellArg(state.String()))
	}

	return &daemon{
		server:         server,
		runner:         runner,
		state:          state,
		exec:           exec,
		history:        history,
		interval:       interval,
		checks:         trigger.NewSharedChecks(interval),
		base:           base,
		served:         map[string]*servedPipeline{},
		swept:          map[string]bool{},
		releaseWorkers: releaseWorkers,
		reapDocker:     pipeline.ReapDockerTaskCaches,
		logins:         newLogins(base),
		probes:         newProbes(base),
	}
}

// load is what makes a restart pick up where the last process left off, with nobody setting anything again.
//
//nolint:contextcheck // opening a database and closing a handle are not context-taking operations in this driver
func (d *daemon) load(ctx context.Context) error {
	// Before any pipeline is restored, so no loop can be using a machine the previous life of this daemon left running.
	pipeline.SweepWorkers(d.base)
	pipeline.WarmWorkers(d.base)

	reader, err := openStateReader(d.state)

	// A database that is not there, or created but not yet filled in, is the
	// ordinary first start. Anything else — a corrupt file, a mode this
	// process cannot read, a schema this build cannot satisfy — is refused,
	// because the alternative is a daemon that starts clean, prints "no
	// pipelines set" and quietly stops polling and draining every pipeline
	// still in the file.
	if err != nil {
		if errors.Is(err, store.ErrNoState) || errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("web: could not read %s: %w", d.state, err)
	}

	rows, err := reader.Pipelines(ctx)

	closeErr := reader.Close()

	if err != nil {
		return fmt.Errorf("web: could not read %s: %w", d.state, err)
	}

	if closeErr != nil {
		return fmt.Errorf("web: could not read %s: %w", d.state, closeErr)
	}

	d.spared = interruptedTrees(ctx, d.state, rows)

	for _, row := range rows {
		// Recorded by a `steps run` against this file rather than set into this daemon: history worth keeping, and no configuration to serve.
		if row.CurrentSHA == "" {
			continue
		}

		// Served or shown broken, never dropped and never the reason the rest go unserved: one pipeline's disk problem is not another team's outage, and a daemon that silently skipped one would look healthy while missing it.
		err = d.restore(ctx, row.Name, row.Path, row.OneOff)
		if err != nil {
			hint := restoreHint(row.Name, err)
			d.server.MarkBroken(web.BrokenPipeline{Name: row.Name, SHA: row.CurrentSHA, From: row.Path, Reason: err.Error() + "\n" + hint, Provenance: row.Provenance})
			slog.ErrorContext(ctx, "web.not_serving", "pipeline", row.Name, "error", err, "hint", hint)
		}
	}

	return nil
}

// SetWorkerFloor is `steps workers floor`: in the registry's memory only, so a restart goes back to the --worker ?min=.
//
//nolint:contextcheck // the daemon's context, not the request's: a floor's give-backs must not end with the HTTP call that asked for them
func (d *daemon) SetWorkerFloor(_ context.Context, tag string, floor int) error {
	err := pipeline.SetWorkerFloor(d.base, tag, floor)

	switch {
	case errors.Is(err, pipeline.ErrNoSuchWorker):
		return fmt.Errorf("%w: %q", web.ErrNoSuchWorker, tag)
	case errors.Is(err, pipeline.ErrWorkerFloor):
		return fmt.Errorf("%w: %w", web.ErrFloorRefused, err)
	}

	return err //nolint:wrapcheck // the venue names the worker and what failed
}

// restoreHint says who can repair a pipeline restore refused: a set, unless what refused it is this machine or this daemon's own policy.
func restoreHint(name string, err error) string {
	if errors.Is(err, errCannotRunHere) || errors.Is(err, errUnfenced) || errors.Is(err, errBringsHome) {
		return "restart the daemon with this fixed, or set a configuration that does not need it"
	}

	return "`steps pipeline set -p " + name + "` repairs it"
}

// interruptedTrees is the workspace of every run still recorded running, which a restart resumes. Best-effort: a tree it cannot name is swept, and that run is built again from the top.
//
//nolint:contextcheck // opening and closing a store take none
func interruptedTrees(ctx context.Context, state State, rows []store.PipelineRow) []string {
	var trees []string

	for _, row := range rows {
		st, err := openExistingState(state, row.Name)
		if err != nil {
			slog.WarnContext(ctx, "web.interrupted_unread", "pipeline", row.Name, "error", err)

			continue
		}

		runs, err := st.ResumableRuns(ctx)

		release(st)

		if err != nil {
			slog.WarnContext(ctx, "web.interrupted_unread", "pipeline", row.Name, "error", err)

			continue
		}

		for _, run := range runs {
			trees = append(trees, run.Workspace)
		}
	}

	return trees
}

// restore serves a pipeline from the database, which after a restart is the only copy of it there is.
func (d *daemon) restore(ctx context.Context, name, from string, oneOff bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.restoreLocked(ctx, name, from, oneOff)
}

// restoreLocked is restore under a d.mu the caller already holds.
//
//nolint:contextcheck // opening and closing a store take none, and the placement check deliberately reads the daemon's own context — see accept
func (d *daemon) restoreLocked(ctx context.Context, name, from string, oneOff bool) error {
	st, err := d.stateFor(name, nil)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	revision, found, err := st.CurrentRevision(ctx)
	if err != nil {
		release(st)

		return fmt.Errorf("web: could not read the configuration of %q: %w", name, err)
	}

	if !found {
		release(st)

		return fmt.Errorf("web: %q has no configuration set", name)
	}

	cfg, err := d.accept(name, revision.Source, revision.Includes)
	if err != nil {
		release(st)

		return fmt.Errorf("web: %q cannot run here: %w", name, err)
	}

	provider, err := d.provider(st)
	if err != nil {
		release(st)

		return fmt.Errorf("web: %q cannot run here: %w", name, err)
	}

	slog.InfoContext(ctx, "web.pipeline.serving", "pipeline", name, "config", shortConfig(revision.SHA))

	d.start(name, cfg, st, provider, from, oneOff)

	return nil
}

// Set is the only way a pipeline arrives or changes.
//
//nolint:contextcheck // as restore: the validation reads the daemon's context on purpose, and opening a store takes none
func (d *daemon) Set(ctx context.Context, name string, req web.SetRequest) (web.SetResult, error) {
	if isOneOff(name) {
		return web.SetResult{}, errOneOffName(name)
	}

	// Before the lock: validation reads no served state, and a slow one must not stall every other verb.
	cfg, err := d.accept(name, req.Source, convertIncludes[string](req.Includes))
	if err != nil {
		return web.SetResult{}, err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	_, repairing := d.server.BrokenReason(name)

	existing, serving := d.served[name]

	st, err := d.stateFor(name, existing)
	if err != nil {
		return web.SetResult{}, err
	}

	result, err := d.check(ctx, st, cfg, req)
	if err != nil {
		d.closeIfNew(st, serving)

		return web.SetResult{}, err
	}

	// Resolved BEFORE the record, because the record is durable and this is the last thing that can refuse: a workspace this machine cannot supply used to leave current_revision_id naming a configuration the next restart refused, and a daemon that refuses to start has no endpoint left to fix it through.
	provider, err := d.workspaceFor(st, existing)
	if err != nil {
		d.closeIfNew(st, serving)

		return web.SetResult{}, err
	}

	err = d.record(ctx, st, cfg, req)
	if err != nil {
		closeProvider(provider)
		d.closeIfNew(st, serving)

		return web.SetResult{}, err
	}

	if serving {
		d.replace(existing, cfg, provider, req.From)
	} else {
		d.start(name, cfg, st, provider, req.From, false)
	}

	slog.InfoContext(ctx, "web.pipeline.set", "pipeline", name, "config", shortConfig(cfg.Revision.SHA))

	result.Repaired = repairing
	result.Unfenced = d.unfenced(name, cfg)
	result.BringsHome = d.bringsHome(name, cfg)

	return result, nil
}

func closeProvider(provider workspace.Provider) {
	if provider != nil {
		_ = provider.Close()
	}
}

// stateFor reuses the handle already serving this pipeline: a second one on the same file is a second pool contending for its write lock.
func (d *daemon) stateFor(name string, existing *servedPipeline) (store.Store, error) {
	if existing != nil {
		return existing.target.Store, nil
	}

	st, err := d.openStore(name)
	if err != nil {
		return nil, fmt.Errorf("could not open state for %q: %w", name, err)
	}

	return st, nil
}

// openStore is every handle the daemon opens, so a fault a test installs through wrapStore is under all of them.
func (d *daemon) openStore(name string) (store.Store, error) {
	st, err := openState(d.state, name)
	if err != nil {
		return nil, err
	}

	if d.wrapStore != nil {
		st = d.wrapStore(st)
	}

	return st, nil
}

// closeIfNew releases only a handle this set opened, since an already-served pipeline is still using its own.
func (d *daemon) closeIfNew(st store.Store, serving bool) {
	if !serving {
		release(st)
	}
}

// release lets go of a handle while the process goes on: Close compacts the whole shared file under its write lock, for as long as that takes, which only the process's own exit can afford.
func release(st store.Store) {
	handle, ok := st.(*sqlite.Store)
	if !ok {
		_ = st.Close()

		return
	}

	_ = handle.Release()
}

// errCannotRunHere marks a refusal about this machine (an unset key, a missing binary) rather than the file, which restore treats differently.
var errCannotRunHere = errors.New("cannot run here")

// accept is everything `steps validate` checks except the network, run HERE because every one of those answers is about this machine — and it is the bar `steps run` enforces, so a set that passes cannot produce a run that dies at preflight.
func (d *daemon) accept(name, source string, includes map[string]string) (*config.Config, error) {
	cfg, err := config.Parse([]byte(source), name, config.Bundle(includes), append(slices.Clone(d.parse), config.WithDefaultTag(d.defaultTag))...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", web.ErrRefused, err)
	}

	err = pipeline.FileProblems(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", web.ErrRefused, err)
	}

	// A rule that cannot compile would hide the pipeline from everyone but admins, so it is refused where somebody reads the reason.
	err = web.CheckAccess(cfg.Access)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", web.ErrRefused, name, err)
	}

	problems := cfg.CheckEnvironment(d.base)
	if len(problems) > 0 {
		return nil, fmt.Errorf("%w: %s %w:\n%s", web.ErrRefused, name, errCannotRunHere, renderProblems(problems))
	}

	// The DAEMON's context, not the request's: --worker was parsed onto the
	// process's, and a set carries none of it — the same reason the webhook
	// handler holds one. A polled resource whose tags: this daemon cannot
	// place can never be checked, and the poll loop's own reaction is to log
	// that every interval forever, so it is refused here where somebody reads.
	err = pipeline.ValidatePipelinePlacement(d.base, cfg, trigger.Resources(cfg))
	if err != nil {
		return nil, fmt.Errorf("%w: %s cannot run here: %w", web.ErrRefused, name, err)
	}

	// A refusal about this daemon's --worker flags, so a restart under new ones leaves the pipeline shown broken rather than deadlocking it.
	err = pipeline.ValidateExclusivePools(d.base, cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: %s %w:\n%w", web.ErrRefused, name, errCannotRunHere, err)
	}

	err = pipeline.CheckSecretSources(d.base, cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: %s %w: %w", web.ErrRefused, name, errCannotRunHere, err)
	}

	// A fact about this machine (is the sandbox here) and this daemon's --fence, so a restart under a stricter policy leaves the pipeline shown broken, as a --worker change does.
	_, fenceErr := d.fence.judge(name, cfg)
	_, artifactsErr := judgeArtifacts(d.base, d.artifacts, name, cfg)

	err = errors.Join(fenceErr, artifactsErr)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", web.ErrRefused, err)
	}

	d.history.Apply(cfg)
	d.operator.Apply(cfg)

	return cfg, nil
}

// check refuses a set whose sender diffed against a configuration that has since moved, which is what makes the diff worth showing.
func (d *daemon) check(ctx context.Context, st store.Store, cfg *config.Config, req web.SetRequest) (web.SetResult, error) {
	current, found, err := st.CurrentRevision(ctx)
	if err != nil {
		return web.SetResult{}, fmt.Errorf("could not read the current configuration: %w", err)
	}

	// An empty expectation is a sender that did not look, which a script legitimately is.
	if req.ExpectSHA != "" && req.ExpectSHA != current.SHA {
		return web.SetResult{}, fmt.Errorf("%w: it is now %s", web.ErrRevisionMoved, shortConfig(current.SHA))
	}

	if req.ExpectAbsent && found {
		return web.SetResult{}, fmt.Errorf("%w: it was created meanwhile, as %s", web.ErrRevisionMoved, shortConfig(current.SHA))
	}

	return web.SetResult{
		SHA:       cfg.Revision.SHA,
		Created:   !found,
		Unchanged: found && current.SHA == cfg.Revision.SHA,
	}, nil
}

// record interns the configuration and makes it the one this pipeline serves.
func (d *daemon) record(ctx context.Context, st store.Store, cfg *config.Config, req web.SetRequest) error {
	// Its own context, as Destroy's: all a set can refuse for was asked before this, and a sender hanging up between the writes left one made and not the other.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), daemonWriteBound)
	defer cancel()

	err := RecordRevision(writeCtx, st, cfg)
	if err != nil {
		return err
	}

	if req.Pause {
		err = st.Pause(writeCtx)
		if err != nil {
			return fmt.Errorf("could not pause: %w", err)
		}
	}

	// The switch is the last write and carries where it came from, because a write after it can fail with the database already naming a configuration nobody started serving.
	err = st.SetCurrentRevision(writeCtx, cfg.Revision.SHA, req.From, actor.From(ctx).String())
	if err != nil {
		return fmt.Errorf("could not set the configuration: %w", err)
	}

	return nil
}

// replace IS the list of everything re-derived when a configuration changes: the workspace built from it, the admission rules that live in SQL rather than in the Config, and the superseded revision nothing can reach any more.
func (d *daemon) replace(existing *servedPipeline, cfg *config.Config, provider workspace.Provider, from string) {
	if provider != nil {
		d.runner.SetProvider(existing.target.Slug, provider)
	}

	existing.target.SetConfig(cfg)
	existing.target.Store.HoldPins(pipeline.HeldPins(cfg, d.runner.Pinned()))
	existing.checks.Set()
	existing.target.SetPath(from)
	existing.target.SetUnfenced(d.unfenced(existing.target.Slug, cfg))

	// The daemon's context, never the request's: these are what make the queue obey the configuration just applied, and a sender that hung up must not leave serial: unwritten while the drain starts anyway.
	scheduler.SyncQueueLimits(d.base, existing.target.Pipeline)
	d.sweep(d.base, existing.target)
}

// start launches the two loops a served pipeline is: the drain that runs what the queue holds, and the poll that fills it.
func (d *daemon) start(
	name string, cfg *config.Config, st store.Store,
	provider workspace.Provider, from string, oneOff bool,
) {
	// Rooted in the daemon's lifetime rather than the request's: a set is over in milliseconds and what it starts has to outlive it.
	loopCtx, cancel := context.WithCancel(d.base)
	loopCtx = events.WithLogAttrs(loopCtx, "pipeline", name)

	st.HoldPins(pipeline.HeldPins(cfg, d.runner.Pinned()))

	bus := events.New(pipeline.StoreSink(st))
	// A daemon's runs are read in the browser, so its terminal gets them as debug log lines; RunJob prints only on a bus it attached itself, and this one is ours.
	bus.Observe(runview.Log(loopCtx, nil))

	target := web.NewPipeline(name, from, cfg, st, bus)
	if oneOff {
		target.Inputs = d.uploadsFor(loopCtx, name)

		if held, ok := d.chains.Load(name); ok {
			if chain, ok := held.(*scheduler.OneOffChain); ok {
				target.Chain = func() []web.OneOffJob { return chainJobs(chain.Status()) }
			}
		}
	}
	target.SetUnfenced(d.unfenced(name, cfg))

	// One memo for everything this pipeline resolves outside a run, built once: a poll and a delivery asking for the same reference share an answer for --secret-cache-duration, where a memo made per call would cache nothing.
	// A poll is no run: its secrets are cached for that long rather than per run, or a trigger: true resource would prompt every poll.
	outsideRuns := pipeline.WithPollSecrets(loopCtx, name, cmp.Or(d.secretCache, d.interval))

	target.Hooks = trigger.HookHandler(outsideRuns, d.interval, target.Config, st)

	checks := trigger.NewRequests()
	target.CheckNow = checks.Check
	target.CheckFrom = checks.CheckFrom
	target.Stalled = func(resource string) (string, time.Time, bool) {
		return pipeline.ResourceStalled(loopCtx, target.Config(), resource)
	}
	target.Passed = checks.Passed

	err := d.server.Add(target)
	// Only reachable if two sets of one name interleaved, which the lock above prevents, so this is the assertion rather than a path.
	if err != nil {
		cancel()
		slog.ErrorContext(loopCtx, "web.register", "error", err)

		return
	}

	d.memos.Store(target.Slug, outsideRuns)

	d.runner.SetProvider(name, provider)

	// Before either loop, because ResetStaleRunning reads every running row as abandoned — true for a pipeline nothing here is running yet, false a moment later. On the loops' own context, since a sender that hung up must not leave the queue admitting jobs the pipeline forbade.
	scheduler.PrepareQueue(loopCtx, target.Pipeline)
	scheduler.SyncQueueLimits(loopCtx, target.Pipeline)
	d.sweep(loopCtx, target)

	loops := &sync.WaitGroup{}
	loops.Add(2)

	go func() {
		defer loops.Done()

		d.runner.DrainPipeline(d.checks.Builds(loopCtx), target.Pipeline)
	}()

	if oneOff {
		// No poll: a one-off runs the job it was handed, never what its resources would trigger.
		go func() {
			defer loops.Done()

			d.trimWhenSettled(loopCtx, target.Pipeline)
		}()
	} else {
		go func() {
			defer loops.Done()

			// The METHOD, not its result: a later set swaps the configuration under this loop, and a value would pin it to whatever was set first.
			pollCtx := d.checks.Context(outsideRuns)

			pollErr := trigger.Poll(pollCtx, target.Config, st, d.interval, checks)
			if pollErr != nil {
				slog.ErrorContext(loopCtx, "web.poll_stopped", "pipeline", name, "error", pollErr)
			}
		}()
	}

	d.served[name] = &servedPipeline{
		oneOff: oneOff,
		target: target,
		checks: checks,
		cancel: cancel,
		loops:  loops,
		closer: func(compact bool) {
			// The bus first: it drains queued events INTO the store, so
			// closing the store first throws away the tail of whatever run
			// was in flight.
			bus.Close()

			if !compact {
				release(st)

				return
			}

			_ = st.Close()
		},
	}
}

// A set orphans a revision as readily as a reaped run does, and an operator iterating mints a multi-kilobyte row per upload.
func (d *daemon) sweep(ctx context.Context, target *web.Pipeline) {
	err := target.Store.Prune(ctx, store.Retention{}, "")
	if err != nil {
		slog.WarnContext(ctx, "web.prune_failed", "pipeline", target.Slug, "error", err)
	}
}

// Destroy forgets a pipeline: its loops, its handle, everything recorded under it, and its mcp logins, so a later pipeline given the name does not silently act as the accounts this one logged in with.
func (d *daemon) Destroy(ctx context.Context, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.destroyLocked(ctx, name)
}

// destroyLocked is Destroy under a d.mu the caller already holds.
func (d *daemon) destroyLocked(ctx context.Context, name string) error {
	if _, broken := d.server.BrokenReason(name); broken {
		return d.destroyBroken(ctx, name)
	}

	served, err := d.detach(name)
	if err != nil {
		return err
	}

	// Its own context: the likeliest reason a destroy is running is that the terminal that asked has already gone, and the request's context aborts the DELETE mid-transaction with the pipeline already torn down.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), daemonWriteBound)
	defer cancel()

	err = served.target.Store.Delete(writeCtx)

	served.closer(false)
	d.runner.RemoveProvider(name)

	// The logins stay when the rows did: a restart serves the pipeline again, and it would then need them.
	if err != nil {
		// Serve it again from the rows that survived, so a refused destroy is one that did not happen; the detach already stopped its runs, which the queue requeues like any restart's.
		restoreCtx, restoreCancel := context.WithTimeout(context.WithoutCancel(ctx), daemonWriteBound)
		defer restoreCancel()

		restoreErr := d.restoreLocked(restoreCtx, name, served.target.Path(), served.oneOff)
		if restoreErr != nil {
			// Shown broken, as a restart's failed restore is: unlisted, the pipeline would vanish until the next restart while its rows stay, and a second destroy would answer that there is no such pipeline.
			d.server.MarkBroken(web.BrokenPipeline{Name: name, SHA: served.target.Config().Revision.SHA, From: served.target.Path(), Reason: restoreErr.Error()})

			return fmt.Errorf("could not destroy %q: %w; nor could it be served again, so a restart does: %w", name, err, restoreErr)
		}

		return fmt.Errorf("could not destroy %q: %w", name, err)
	}

	d.reapTaskCaches(name, served.target.Config()) //nolint:contextcheck // the daemon's context carries its local: workers, and the reap outlives the request

	return d.forgetPipeline(ctx, name, served.target.Config().Name)
}

// destroyBroken forgets a pipeline nothing is serving, which is the only way out for one whose repair fails the check its restore did — a workspace root gone for good.
//
//nolint:contextcheck // opening a store takes none
func (d *daemon) destroyBroken(ctx context.Context, name string) error {
	st, err := d.openStore(name)
	if err != nil {
		return fmt.Errorf("could not destroy %q: %w", name, err)
	}

	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), daemonWriteBound)
	defer cancel()

	err = st.Delete(writeCtx)

	release(st)

	if err != nil {
		return fmt.Errorf("could not destroy %q: %w", name, err)
	}

	d.server.ClearBroken(name)
	d.reapTaskCaches(name, nil)

	// The slug is the name a served pipeline's Config().Name would have been.
	return d.forgetPipeline(ctx, name, name)
}

// forgetPipeline is what a destroy drops once the rows are gone: the logins, filed under loginsOf (the Config's name), and the probes, under the slug.
func (d *daemon) forgetPipeline(ctx context.Context, name, loginsOf string) error {
	d.forget(loginsOf)
	d.dropProbes(name)

	if isOneOff(name) {
		d.forgetUploads(ctx, name)
		d.chains.Delete(name)
	}

	err := stepsmcp.ForgetLogins(loginsOf)
	if err != nil {
		dir, _ := stepsmcp.LoginsExist(loginsOf)

		return fmt.Errorf("%q destroyed, but its mcp logins at %s were not removed: %w", name, dir, err)
	}

	slog.InfoContext(ctx, "web.pipeline.destroyed", "pipeline", name)

	return nil
}

// reapTaskCaches drops the caches of a name no pipeline holds any more, after the rows are gone so a refused destroy keeps them. Under d.mu it only moves the root's caches aside, a rename, so a set of the same name cannot find them; their removal and the docker reap run after, outside the lock and the request, which a large cache or a slow docker would otherwise hold past the CLI's own timeout. Detached from the request, on the daemon's context, which carries its local: workers.
func (d *daemon) reapTaskCaches(name string, cfg *config.Config) {
	var trash string

	if root := d.workspaceSettings().Root; cfg != nil && root != "" {
		var err error

		trash, err = workspace.TrashTaskCaches(root, pipeline.LiveTaskCacheKeys(cfg))
		if err != nil {
			slog.WarnContext(d.base, "web.task_cache_reap_failed", "pipeline", name, "error", err)
		}
	}

	ctx := context.WithoutCancel(d.base)

	d.reaping.Add(1)

	go func() {
		defer d.reaping.Done()

		if trash != "" {
			err := os.RemoveAll(trash)
			if err != nil {
				slog.WarnContext(ctx, "web.task_cache_reap_failed", "pipeline", name, "error", err)
			}
		}

		d.reapDocker(ctx, name)
	}()
}

// detach waits for the loops before returning, so nothing is still reading a handle its caller is about to close.
func (d *daemon) detach(name string) (*servedPipeline, error) {
	served, held := d.served[name]
	if !held || served == nil {
		return nil, fmt.Errorf("%w: %s", web.ErrNoSuchPipeline, name)
	}

	d.server.Remove(name)
	delete(d.served, name)

	served.cancel()
	served.loops.Wait()

	return served, nil
}

// Close stops every pipeline's loops and releases what they held.
func (d *daemon) Close() {
	d.closeServed()

	// After the lock is let go, since a reap waits on it; one that gets it now finds nothing served and does nothing.
	d.reaping.Wait()
}

func (d *daemon) closeServed() {
	// First, and outside the verbs' lock: a login waits on a browser, not on a pipeline, and its goroutine has to be gone before the process is.
	d.stop()
	d.stopProbes()

	d.mu.Lock()
	defer d.mu.Unlock()

	// Cancelled in one pass first, so the daemon's stop time is the longest pipeline's wind-down rather than the sum of all of them.
	for name, served := range d.served {
		d.server.Remove(name)
		served.cancel()
	}

	for _, served := range d.served {
		served.loops.Wait()
		served.closer(true)
	}

	d.served = map[string]*servedPipeline{}

	// The providers are the runner's, and only their Close removes the temp root each one created — closing the store alone left a steps-* tree behind on every shutdown.
	d.runner.Close()

	d.releaseWorkers()
}
