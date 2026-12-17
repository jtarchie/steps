// Package scheduler is the daemon's job-scheduling engine: it drains each held
// pipeline's durable queue in this process — workers, the --max-runs slots,
// the circuit breaker, pause, abort, the shutdown grace — and holds the
// workspace provider each pipeline's runs materialize in.
//
// Every trigger lands in that one queue — a poll, a webhook, a browser click,
// an approval release — and is drained by the same pipeline.RunJob every other
// path calls. There is deliberately no second execution route: a job started
// from a browser must be the same job, with the same caching, hooks, serial
// groups, and recording, as one started from a terminal. internal/web reaches
// this package only through its Runner interface; internal/cli wires the two.
package scheduler

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/pipeline"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/workspace"
)

// drainIdleBackoff is how often an idle queue is asked for work: the latency a person watching the follow page pays between pressing trigger and the run appearing. A second of that is visible; a quarter is not.
// A daemon asks once for every pipeline (WatchQueues); a process with no watch asks per worker, which costs nothing measurable for the one pipeline it has.
const drainIdleBackoff = 250 * time.Millisecond

// Bounded because a job with no timeout: of its own and a hung command would otherwise hold shutdown forever; one needing longer says so with its own timeout:, which still applies.
const nonInterruptibleGrace = 10 * time.Minute

// Detached because a finalize most often runs just after a SIGINT cancelled its caller; bounded because a wedged database must not hold the drain, and with it shutdown, forever.
const finalizeBound = 30 * time.Second

// LocalRunner drains each pipeline's queue in this process. It is the Runner
// the `steps web` command installs; a read-only server has none.
type LocalRunner struct {
	providers *providers
	// base is what every run this process starts shares — --pin, --force,
	// --answer, STEPS_URL, the printed answer command's --db. A property of
	// the process, not of a request: the operator pinned the daemon, and a
	// job triggered from the browser is still that daemon running it.
	// base.Force is --force: every job this process drains ignores the cache, however it was enqueued. Separate from `forced` below, which is one browser request asking for one run without the cache.
	base pipeline.Run
	// concurrent bounds how many of one pipeline's queued jobs run at once.
	// It was `steps web --max-concurrent`, and it is about keeping a daemon
	// responsive while a slow build runs — serial:/max_in_flight are the
	// pipeline's own limits and are enforced in SQL by ClaimNextJob, below
	// whatever this allows.
	concurrent int
	// slots is --max-runs, one token per build the whole daemon may have going across every pipeline; nil is no limit. In memory because one daemon owns the database: a token is held only for as long as this process is running something.
	slots chan struct{}
	// active counts claimed builds, which slots cannot: a worker also holds a token for the instant it probes an empty queue.
	active atomic.Int64
	// Only the end of process (StopWith) is a shutdown, the one thing a build that is not interruptible: waits out.
	process context.Context //nolint:containedctx // a lifetime to compare against, never one a call runs under
	// pending, when set, is the daemon-wide "which pipelines have a queued row" a single watch asks, and idle workers then park instead of each polling its own queue; unset, every worker polls as a one-pipeline process always has.
	pending func(context.Context) ([]string, error)
	// idle is how often the queue is asked when nothing is running. A field rather than the constant so a test can shorten it.
	idle time.Duration
	// draining is every pipeline with workers right now, by slug, for the watch to wake.
	draining map[string]*Pipeline
	// A field rather than the constant so a test can shorten it.
	grace time.Duration
	// A field rather than finalizeBound so a test can see it applied.
	finalizeBound time.Duration
	// forced is keyed by job because the queue row has no force column and EnqueueJob returns no id, so the claim spends it and AbortQueued drops it: a flag outliving its row forces a build nobody asked for.
	// In memory rather than in the schema because a force is a property of
	// this request, not of the job: a forced row that outlived a restart and
	// then re-ran everything would be a surprise nobody asked for. Losing the
	// flag on restart degrades to an ordinary (cached) run, which is the safe
	// direction.
	mu     sync.Mutex
	forced map[string]bool
	// running is how an abort reaches a run: its cancel, held for exactly as long as RunJob is.
	running map[runKey]runningBuild
}

type runningBuild struct {
	cancel context.CancelCauseFunc
	job    string
	// supersedable is a run of the job's ordinary trigger: a rerun, a pin or a person's resume is somebody naming that build, which a newer version does not overrule.
	// ponytail: a restart's own resume of an interrupted build is exempt too, since ordinaryRow cannot tell it from a person's; thread resumeAsked's answer here to make it eligible.
	supersedable bool
	// superseded is set once the cancel is sent, so a run still unwinding is neither asked nor cancelled again.
	superseded bool
}

// SupersedeInterval is how often a pipeline's running builds are asked whether a newer version replaced them. Its own loop rather than the drain's or the newer build's claim, since one worker and max_in_flight: 1 both hold those behind the very build to stop.
const SupersedeInterval = time.Second

// RunningBuild is a run in flight: what a refusal names so a person can find it and abort it.
type RunningBuild struct {
	JobName string
	RunID   string
}

// runKey scopes a run id to its pipeline, so a URL naming one pipeline cannot stop another's run.
type runKey struct{ slug, runID string }

// errAborted is what separates somebody stopping a run from the daemon going down: both cancel the same context, and only one of them is an outcome.
var errAborted = errors.New("aborted on request")

// NewLocalRunner builds a runner over per-pipeline workspace providers, keyed
// by pipeline slug. concurrent below 1 means one job at a time.
func NewLocalRunner(
	initial map[string]workspace.Provider, base pipeline.Run, concurrent int,
) *LocalRunner {
	if concurrent < 1 {
		concurrent = 1
	}

	held := newProviders()
	for slug, provider := range initial {
		held.set(slug, provider)
	}

	return &LocalRunner{
		providers:     held,
		base:          base,
		concurrent:    concurrent,
		grace:         nonInterruptibleGrace,
		idle:          drainIdleBackoff,
		draining:      map[string]*Pipeline{},
		finalizeBound: finalizeBound,
		forced:        map[string]bool{},
		running:       map[runKey]runningBuild{},
	}
}

// NameAnswerDB is the --db a parked step's printed answer command needs. Call it before draining.
func (r *LocalRunner) NameAnswerDB(db string) {
	r.base.AnswerDB = db
}

// Pinned is the daemon's --pin, which each pipeline's store holds against its prunes (pipeline.HeldPins).
func (r *LocalRunner) Pinned() map[string]string {
	return r.base.Pinned
}

// LimitRuns is --max-runs. Call it before draining; n <= 0 is no limit.
func (r *LocalRunner) LimitRuns(n int) {
	if n > 0 {
		r.slots = make(chan struct{}, n)
	}
}

// RunCapacity is the --max-runs limit (0 when unlimited) and how many builds hold a slot.
func (r *LocalRunner) RunCapacity() (int, int) {
	return cap(r.slots), int(r.active.Load())
}

// takeSlot waits for a --max-runs slot, reporting false when ctx ended first.
func (r *LocalRunner) takeSlot(ctx context.Context) (func(), bool) {
	if r.slots == nil {
		return func() {}, true
	}

	select {
	case r.slots <- struct{}{}:
		return func() { <-r.slots }, true
	case <-ctx.Done():
		return nil, false
	}
}

// StopWith names the context whose end is the process going down, as opposed to one pipeline's drain being stopped. Call it before draining.
func (r *LocalRunner) StopWith(process context.Context) { r.process = process }

// SetProvider installs the workspace a pipeline's runs materialize in, retiring whatever it replaces once the runs holding it finish.
func (r *LocalRunner) SetProvider(slug string, provider workspace.Provider) {
	r.providers.set(slug, provider)
}

// EnqueueRerun puts a person's retry of a run on the pipeline's queue.
func (r *LocalRunner) EnqueueRerun(ctx context.Context, target *Pipeline, jobName, reason, runID string) error {
	err := target.Store.EnqueueRerunJob(ctx, jobName, reason, runID, actor.From(ctx).String())
	if err != nil {
		return fmt.Errorf("scheduler: %w", err)
	}

	target.nudge()

	return nil
}

// ErrNotResumable is a resume asked of a run that cannot continue: not failed, nothing finished to keep, its tree gone, or its finished steps moved by an edit.
var ErrNotResumable = errors.New("this run cannot be resumed: only a failed run that finished a step, with its workspace still on disk and its finished steps where the pipeline still has them, can; Retry runs it from the top")

// ResumeAt is where a resume of a failed run would pick up: the step it runs first, and how many finished passes it keeps.
type ResumeAt struct {
	From string
	Kept int
}

// ResumePoint reports where a resume of runID would pick up, ok false when there is nothing a resume would gain or it would be refused.
func (r *LocalRunner) ResumePoint(ctx context.Context, target *Pipeline, runID string) (ResumeAt, bool) {
	run, found, err := target.Store.FindRunRow(ctx, runID)
	if err != nil || !found {
		return ResumeAt{}, false
	}

	job, err := target.Config().FindJob(run.JobName)
	if err != nil {
		return ResumeAt{}, false
	}

	from, kept, ok := pipeline.ResumePoint(ctx, target.Store, run, job)

	return ResumeAt{From: from, Kept: kept}, ok
}

// EnqueueResume puts a person's resume of a failed run on the pipeline's queue, refusing one ResumePoint would not offer: queued anyway, the claim would find nothing to continue.
func (r *LocalRunner) EnqueueResume(ctx context.Context, target *Pipeline, jobName, reason, runID string) error {
	if _, ok := r.ResumePoint(ctx, target, runID); !ok {
		return ErrNotResumable
	}

	job, err := target.Config().FindJob(jobName)
	if err != nil {
		return fmt.Errorf("scheduler: %w", err)
	}

	// The page skips this check because it reads every version the job gets, so the press pays for it once instead of every poll.
	_, err = pipeline.CheckResumable(ctx, target.Store, runID, job)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotResumable, err)
	}

	err = target.Store.EnqueueResumeJob(ctx, jobName, reason, runID, actor.From(ctx).String())
	if err != nil {
		return fmt.Errorf("scheduler: %w", err)
	}

	target.nudge()

	return nil
}

// EnqueuePinned puts a person's trigger of a job, pinned to the version fields named, on the pipeline's queue. The pin rides the row rather than this process's memory, so a restart between the request and the claim still builds what was asked for and not whatever is newest.
func (r *LocalRunner) EnqueuePinned(ctx context.Context, target *Pipeline, jobName, reason string, pin map[string]string) (int64, error) {
	encoded, err := json.Marshal(pin)
	if err != nil {
		return 0, fmt.Errorf("scheduler: %w", err)
	}

	id, err := target.Store.EnqueuePinnedJob(ctx, jobName, reason, string(encoded), actor.From(ctx).String())
	if err != nil {
		return 0, fmt.Errorf("scheduler: %w", err)
	}

	target.nudge()

	return id, nil
}

// RemoveProvider retires a destroyed pipeline's workspace, once nothing is running in it.
func (r *LocalRunner) RemoveProvider(slug string) { r.providers.remove(slug) }

// Close retires every workspace this runner holds. Only a provider's own Close removes the tree it created, so a shutdown that closed the stores alone left a steps-* directory per pipeline behind with nothing to reap it.
func (r *LocalRunner) Close() { r.providers.Close() }

// Enqueue puts a person's trigger on the pipeline's queue.
func (r *LocalRunner) Enqueue(ctx context.Context, target *Pipeline, jobName, reason string, force bool) (int64, error) {
	// Before the enqueue: set after, a worker claiming the row in between ran it cached and left the flag to force the job's next poll. Two forced requests collapse into one forced run, which is what a double-click meant.
	if force {
		r.mu.Lock()
		r.forced[jobKey(target.Slug, jobName)] = true
		r.mu.Unlock()
	}

	id, err := target.Store.EnqueueManualJob(ctx, jobName, reason, actor.From(ctx).String())
	if err != nil {
		if force {
			r.takeForce(target.Slug, jobName)
		}

		return 0, fmt.Errorf("scheduler: %w", err)
	}

	// The watch stays for rows a poller or webhook writes straight to the store; one enqueued in this process need not wait out its tick.
	target.nudge()

	return id, nil
}

// requestPin is the daemon's own --pin with one request's pin laid over it: the request is the narrower word.
func requestPin(base map[string]string, encoded string) (map[string]string, error) {
	// Unmarshal into a non-nil map keeps its entries, which is the overlay.
	pinned := maps.Clone(base)

	err := json.Unmarshal([]byte(encoded), &pinned)
	if err != nil {
		return nil, fmt.Errorf("scheduler: a queued trigger's pin %q does not parse: %w", encoded, err)
	}

	return pinned, nil
}

// jobKey identifies a job within a pipeline. A plain string, not a hash: two
// job names colliding would consume the wrong force flag, re-running one job
// from scratch while the job actually asked for quietly runs cached.
func jobKey(slug, jobName string) string {
	return slug + "\x00" + jobName
}

// takeForce consumes a pending force flag for a job.
func (r *LocalRunner) takeForce(slug, jobName string) bool {
	key := jobKey(slug, jobName)

	r.mu.Lock()
	defer r.mu.Unlock()

	forced := r.forced[key]
	delete(r.forced, key)

	return forced
}

// Abort only cancels: the run still unwinds through its on_abort and ensure hooks, and gives back its serial slot when it actually ends.
func (r *LocalRunner) Abort(target *Pipeline, runID string) bool {
	r.mu.Lock()
	build, running := r.running[runKey{target.Slug, runID}]
	r.mu.Unlock()

	if running {
		build.cancel(errAborted)
	}

	return running
}

// Running is every run of one pipeline in flight, by job and then run id.
func (r *LocalRunner) Running(slug string) []RunningBuild {
	r.mu.Lock()
	defer r.mu.Unlock()

	builds := []RunningBuild{}

	for key, build := range r.running {
		if key.slug == slug {
			builds = append(builds, RunningBuild{JobName: build.job, RunID: key.runID})
		}
	}

	slices.SortFunc(builds, func(a, b RunningBuild) int {
		return cmp.Or(cmp.Compare(a.JobName, b.JobName), cmp.Compare(a.RunID, b.RunID))
	})

	return builds
}

// AbortQueued drops a job's queued run before it starts, and the force it was queued with.
func (r *LocalRunner) AbortQueued(ctx context.Context, target *Pipeline, jobName string) (bool, error) {
	dropped, err := target.Store.AbortQueuedJob(ctx, jobName)
	if err != nil {
		return false, fmt.Errorf("scheduler: %w", err)
	}

	if dropped {
		r.takeForce(target.Slug, jobName)
	}

	return dropped, nil
}

// AbortQueuedRow drops one queued row, and the job's force only when that row was its ordinary trigger, the one row a force belongs to.
func (r *LocalRunner) AbortQueuedRow(ctx context.Context, target *Pipeline, jobName string, id int64) (bool, error) {
	row, dropped, err := target.Store.AbortQueuedRow(ctx, jobName, id)
	if err != nil {
		return false, fmt.Errorf("scheduler: %w", err)
	}

	if dropped && ordinaryRow(row) {
		r.takeForce(target.Slug, jobName)
	}

	return dropped, nil
}

// Drain runs each pipeline's queue until ctx is canceled. One goroutine per
// pipeline: they share one state database but every query is scoped by pipeline_id, and a slow
// job in one pipeline must not stall another's queue.
func (r *LocalRunner) Drain(ctx context.Context, pipelines []*Pipeline) {
	var wg sync.WaitGroup

	for _, target := range pipelines {
		wg.Add(1)

		go func() {
			defer wg.Done()

			r.DrainPipeline(ctx, target)
		}()
	}

	wg.Wait()
}

// DrainPipeline runs one pipeline's queue with `concurrent` workers.
//
// Workers rather than one loop because a daemon that is mid-build stops
// noticing everything else: the queue this drains is also where a browser
// trigger and an approval release land, and one long agent step used to make
// all of them wait. What it does NOT do is loosen the pipeline's own limits —
// ClaimNextJob admits in a single statement against serial: and
// max_in_flight, so extra workers find nothing to claim rather than running
// what the pipeline forbade.
func (r *LocalRunner) DrainPipeline(ctx context.Context, target *Pipeline) {
	slog.InfoContext(ctx, "web.pipeline.drain_start", "pipeline", target.Slug, "workers", r.concurrent)

	var wg sync.WaitGroup

	for range r.concurrent {
		wg.Add(1)

		go func() {
			defer wg.Done()

			r.drainWorker(ctx, target)
		}()
	}

	wg.Go(func() { r.watchSuperseded(ctx, target) })

	r.mu.Lock()
	r.draining[target.Slug] = target
	r.mu.Unlock()

	wg.Wait()

	r.mu.Lock()
	delete(r.draining, target.Slug)
	r.mu.Unlock()
}

// WatchQueues asks pending once per idle interval for the whole daemon and wakes the workers of the pipelines it names, until ctx ends. Call it before any drain starts: workers park only when a watch exists to wake them.
func (r *LocalRunner) WatchQueues(ctx context.Context, pending func(context.Context) ([]string, error)) (watch func()) {
	r.pending = pending

	return func() {
		ticker := time.NewTicker(r.idle)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.wakePending(ctx)
			}
		}
	}
}

// wakePending fails open: a question that could not be asked wakes every pipeline, which then asks its own queue as it used to.
func (r *LocalRunner) wakePending(ctx context.Context) {
	names, err := r.pending(ctx)
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "web.queue.watch", "error", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if err != nil {
		for _, target := range r.draining {
			target.nudge()
		}

		return
	}

	for _, name := range names {
		if target, held := r.draining[name]; held {
			target.nudge()
		}
	}
}

func (r *LocalRunner) watchSuperseded(ctx context.Context, target *Pipeline) {
	ticker := time.NewTicker(SupersedeInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.supersede(ctx, target)
		}
	}
}

// supersede stops each running build of the pipeline that a newer version of its supersede: group replaced, through the same cancel an abort sends.
func (r *LocalRunner) supersede(ctx context.Context, target *Pipeline) {
	candidates := map[string]string{}

	r.mu.Lock()

	for key, build := range r.running {
		if key.slug == target.Slug && build.supersedable && !build.superseded {
			candidates[key.runID] = build.job
		}
	}

	r.mu.Unlock()

	cfg := target.Config()

	for runID, jobName := range candidates {
		job, err := cfg.FindJob(jobName)
		if err != nil {
			continue
		}

		r.stopIfSuperseded(ctx, target, job, runID)
	}
}

func (r *LocalRunner) stopIfSuperseded(ctx context.Context, target *Pipeline, job *config.Job, runID string) {
	jobName := job.Name

	reason, found, err := pipeline.SupersededBy(ctx, target.Store, job, runID)
	if err != nil {
		slog.WarnContext(ctx, "web.job.supersede_unread", "pipeline", target.Slug, "job", jobName, "run", runID, "error", err)

		return
	}

	if !found {
		return
	}

	key := runKey{target.Slug, runID}

	r.mu.Lock()
	build, running := r.running[key]

	if running {
		build.superseded = true
		r.running[key] = build
	}

	r.mu.Unlock()

	if running {
		slog.InfoContext(ctx, "web.job.superseded", "pipeline", target.Slug, "job", jobName, "run", runID, "by", reason)
		build.cancel(&pipeline.Superseded{Reason: reason, Abort: errAborted})
	}
}

// drainWorker is one worker's loop: claim and run until the queue is empty,
// then back off and try again.
func (r *LocalRunner) drainWorker(ctx context.Context, target *Pipeline) {
	for {
		if ctx.Err() != nil {
			return
		}

		ran := r.DrainOne(ctx, target)
		if ran {
			continue
		}

		// A nil channel is never ready: with a watch the worker parks until woken, without one it polls.
		var poll <-chan time.Time
		if r.pending == nil {
			poll = time.After(r.idle)
		}

		select {
		case <-ctx.Done():
			return
		case <-target.wake:
		case <-poll:
		}
	}
}

// PrepareQueue is the startup recovery `steps web` does, mirrored here so
// recovery happens the same way regardless of which front end drains the
// queue. It is recovery ONLY: what a configuration says about who may run is
// SyncQueueLimits' job, because that has to happen again on every reload while
// this must happen exactly once.
//
// The caller runs this BEFORE starting any drain or poll goroutine, which is
// a requirement rather than a convention: ResetStaleRunning is three
// statements with no transaction around them, and an enqueue landing between
// two of them leaves a row no later poll re-queues.
//
// It recovers unconditionally, which is a statement about deployment rather
// than a shortcut: recovery reads every `running` row as an abandoned
// leftover, and `steps web` is the only daemon there is — so a row it finds
// running at startup belongs to a process that is gone. Two of them against
// one state file would each undo the other, which is the deployment mistake
// the one-process-per-database rule names. It was once answered by a file
// lock this process raced for, and then by --no-watch, which went with the
// separate watcher; see store.ResetStaleRunning for why the lock went.
func PrepareQueue(ctx context.Context, target *Pipeline) {
	err := target.Store.ResetStaleRunning(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "web.reset_stale", "pipeline", target.Slug, "error", err)
	}
}

// SyncQueueLimits mirrors the served configuration's admission rules into the
// tables ClaimNextJob reads.
//
// NOT part of PrepareQueue, though it once was: it belongs to ADOPTING a
// configuration, which happens at startup and at every reload, while recovery
// belongs to starting the process. ResetStaleRunning reads every `running`
// row as an abandoned leftover, which is true once, at startup, and false
// while this process is mid-build. Everything a swap changes about who may
// run — a job joining a serial group, a max_in_flight raised or removed —
// lives in SQL rather than in the Config, so a configuration adopted without
// this serves pages promising a `serial:` the queue goes on ignoring.
func SyncQueueLimits(ctx context.Context, target *Pipeline) {
	cfg := target.Config()

	err := target.Store.SyncJobLimits(ctx, cfg.SerialGroupsByJob(), cfg.MaxInFlightByJob())
	if err != nil {
		slog.ErrorContext(ctx, "web.sync_job_limits", "pipeline", target.Slug, "error", err)
	}
}

// DrainOne claims at most one queued job and runs it. It reports whether it
// ran anything, so the caller knows whether to back off.
func (r *LocalRunner) DrainOne(ctx context.Context, target *Pipeline) bool {
	if !admits(ctx, target) {
		return false
	}

	// Before the claim, never after: a worker waiting here leaves the row
	// pending, so it counts against no max_in_flight, reads as not started,
	// and a restart keeps it rather than reading it as an interrupted build.
	release, ok := r.takeSlot(ctx)
	if !ok {
		return false
	}

	defer release()

	target.claimMu.Lock()
	claim, claimed, err := target.Store.ClaimNextJob(ctx)
	target.claimMu.Unlock()

	if err != nil {
		slog.ErrorContext(ctx, "web.claim", "pipeline", target.Slug, "error", err)

		return false
	}

	if !claimed {
		return false
	}

	// Where there was one row there may be another, and the watch woke only this worker.
	target.nudge()

	r.active.Add(1)
	defer r.active.Add(-1)

	id, jobName := claim.ID, claim.JobName

	// Before anything can finalize the row without running it (a job the config dropped, one the breaker paused), since the claim is what spends a force.
	force := r.base.Force
	if ordinaryRow(claim) {
		force = r.takeForce(target.Slug, jobName) || force
	}

	// One read of the served configuration for the whole claim, threaded from
	// here. Two reads is two configurations: the watcher swaps this pointer
	// under the drain, and a job resolved from one while the plan executes
	// against another is a combination that existed in no file on disk.
	cfg := target.Config()
	// This claim's own ctx: the revision it runs, not the one most recently set.
	ctx = events.WithLogAttrs(ctx, "revision", cfg.Revision.SHA)

	job, err := cfg.FindJob(jobName)
	if err != nil {
		// Detached, like every other finalize here: a job the config no
		// longer names is terminal, and a SIGINT at this instant must not
		// strand the row running with nothing recorded.
		finalize, cancel := r.detached(ctx)
		_ = target.Store.CompleteJob(finalize, id, store.QueueFailed, err)

		cancel()

		return true
	}

	if r.skipIfPaused(ctx, target, job.Name, id, claim.Manual) {
		return true
	}

	r.runAndFinalize(ctx, target, cfg, job, id, force, claim)

	return true
}

// ordinaryRow is a claim of the job's ordinary trigger, the row a force belongs to: a rerun, a pinned trigger and a resume are requests of their own.
func ordinaryRow(claim store.ClaimedJob) bool {
	return claim.RerunOf == "" && claim.Pin == "" && claim.Resume == ""
}

// detached is the context a finalize runs under; see finalizeBound.
func (r *LocalRunner) detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), r.finalizeBound)
}

// finalizePanic makes a panic out of one run cost that run, not the daemon and every pipeline it holds.
func (r *LocalRunner) finalizePanic(ctx context.Context, target *Pipeline, job *config.Job, id int64) {
	recovered := recover()
	if recovered == nil {
		return
	}

	panicErr := fmt.Errorf("recovered from panic running job %q: %v", job.Name, recovered)

	slog.ErrorContext(ctx, "web.job.panic", "pipeline", target.Slug, "job", job.Name, "recovered", recovered, "stack", string(debug.Stack()))

	finalize, cancel := r.detached(ctx)
	defer cancel()

	err := target.Store.CompleteJob(finalize, id, store.QueueFailed, panicErr)
	if err != nil {
		slog.ErrorContext(ctx, "web.job.panic_unrecorded", "pipeline", target.Slug, "job", job.Name, "error", err)
	}
}

// runAndFinalize executes one claimed job and records how it went.
func (r *LocalRunner) runAndFinalize(
	ctx context.Context, target *Pipeline, cfg *config.Config, job *config.Job, id int64, force bool, trigger store.ClaimedJob,
) {
	slog.InfoContext(ctx, "web.job.run", "pipeline", target.Slug, "job", job.Name)

	defer r.finalizePanic(ctx, target, job, id)

	aborted, runErr := r.runJob(ctx, target, cfg, job, force, trigger)

	// Ahead of the interrupted case, which it also is: left running, the next startup re-runs a build somebody stopped. Not the job's own outcome either, so the breaker neither counts nor clears it.
	if runErr != nil && aborted {
		slog.InfoContext(ctx, "web.job.aborted", "pipeline", target.Slug, "job", job.Name)

		finalize, cancel := r.detached(ctx)
		defer cancel()

		err := target.Store.CompleteJob(finalize, id, store.QueueAborted, runErr)
		if err != nil {
			slog.ErrorContext(ctx, "web.complete", "pipeline", target.Slug, "job", job.Name, "error", err)
		}

		return
	}

	// A run the process's own shutdown cut short is not an outcome. Store's
	// CompleteJob says so in its doc comment, and the contract is load-bearing
	// in both directions: the row must stay `running` so the next startup's
	// ResetStaleRunning re-queues it (nothing else would — only a new version
	// change enqueues), and it must not count against the circuit breaker,
	// because an operator pressing ctrl-C is not the job being broken.
	if runErr != nil && interrupted(ctx, runErr) {
		slog.WarnContext(ctx, "web.job.interrupted", "pipeline", target.Slug, "job", job.Name)

		return
	}

	status := store.QueueSucceeded
	if runErr != nil {
		status = store.QueueFailed

		slog.ErrorContext(ctx, "web.run", "pipeline", target.Slug, "job", job.Name, "error", runErr)
	}

	slog.InfoContext(ctx, "web.job.done", "pipeline", target.Slug, "job", job.Name, "status", status)

	finalize, cancel := r.detached(ctx)
	defer cancel()

	err := target.Store.CompleteJob(finalize, id, status, runErr)
	if err != nil {
		slog.ErrorContext(ctx, "web.complete", "pipeline", target.Slug, "job", job.Name, "error", err)
	}

	target.finished(job.Name, runErr)

	// A refused resume ran nothing, so it is no outcome of the job's to count toward holding it.
	if errors.Is(runErr, ErrNotResumable) {
		return
	}

	// An error, not a failure: a worker that would not answer says nothing about the job, and holding it would leave a person releasing it once the worker is back.
	if pipeline.WorkerCaused(runErr) {
		return
	}

	r.recordBreaker(ctx, target, job, runErr)
}

// admits reports whether the pipeline-level breaker lets anything be claimed.
//
// Asked before the claim rather than after it: a paused pipeline admits
// nothing, so a row queued before the pause waits rather than running.
func admits(ctx context.Context, target *Pipeline) bool {
	stopped, err := target.Store.Paused(ctx)
	if err != nil {
		// A shutdown cancelling the drain mid-read is the daemon stopping, not a problem.
		if !interrupted(ctx, err) {
			slog.ErrorContext(ctx, "web.paused", "pipeline", target.Slug, "error", err)
		}

		return false
	}

	return !stopped
}

// interrupted asks the drain, not only the error: a step's own timeout: ends in DeadlineExceeded with the drain live, which is the job answering, and a drain is only ever cancelled, never timed out.
// database/sql rolls a transaction back the moment its context is cancelled, so a store write the shutdown cut mid-transaction reports sql.ErrTxDone, not the cancellation.
func interrupted(drain context.Context, runErr error) bool {
	return drain.Err() != nil && (errors.Is(runErr, context.Canceled) || errors.Is(runErr, sql.ErrTxDone))
}

// skipIfPaused finalizes a queued row for a job the circuit breaker has taken
// out of the rotation, rather than running it — unless a person triggered it: the breaker stops automatic triggers, and a click on a held job is how somebody tries a fix.
func (r *LocalRunner) skipIfPaused(ctx context.Context, target *Pipeline, jobName string, id int64, manual bool) bool {
	paused, err := target.Store.IsJobHeld(ctx, jobName)
	if err != nil {
		slog.WarnContext(ctx, "web.breaker_error", "pipeline", target.Slug, "job", jobName, "error", err)

		return false
	}

	if !paused {
		return false
	}

	if manual {
		return false
	}

	slog.WarnContext(ctx, "web.job.held", "pipeline", target.Slug, "job", jobName,
		"release", "steps jobs release "+jobName+" -p <pipeline>")

	finalize, cancel := r.detached(ctx)
	defer cancel()

	err = target.Store.CompleteJob(finalize, id, store.QueueSkipped, nil)
	if err != nil {
		slog.ErrorContext(ctx, "web.complete", "pipeline", target.Slug, "job", jobName, "error", err)
	}

	return true
}

// recordBreaker advances (or clears) a job's consecutive-failure count and
// says so loudly when the breaker trips.
//
// Loudly is the requirement: the whole point is that somebody should know the
// job stopped, and a daemon's scrollback is where that is least likely to be
// noticed — which is why `steps jobs` exists to be asked afterwards.
func (r *LocalRunner) recordBreaker(ctx context.Context, target *Pipeline, job *config.Job, runErr error) {
	// Detached: the outcome is already terminal, and a SIGINT arriving here
	// must not lose the count a later run reasons about.
	finalize, cancel := r.detached(ctx)
	defer cancel()

	paused, consecutive, err := target.Store.RecordJobOutcome(
		finalize, job.Name, runErr == nil, job.MaxConsecutiveFailures)
	if err != nil {
		slog.WarnContext(ctx, "web.breaker_error", "pipeline", target.Slug, "job", job.Name, "error", err)

		return
	}

	if runErr == nil || job.MaxConsecutiveFailures <= 0 || !paused {
		return
	}

	slog.WarnContext(ctx, "web.job_held",
		"pipeline", target.Slug,
		"job", job.Name,
		"consecutive_failures", consecutive,
		"max_consecutive_failures", job.MaxConsecutiveFailures,
		"release", "steps jobs release "+job.Name+" -p <pipeline>")
}

// runJob executes one job with this pipeline's bus attached, so the run's
// events reach any browser watching it.
func (r *LocalRunner) runJob(
	ctx context.Context, target *Pipeline, cfg *config.Config, job *config.Job, force bool, trigger store.ClaimedJob,
) (bool, error) {
	provider, release, ok := r.providers.take(target.Slug)
	if !ok {
		// Refused rather than inventing a workspace: an unregistered pipeline is a server built by hand, and running somewhere nobody chose is worse than not running.
		return false, fmt.Errorf("scheduler: no workspace provider registered for pipeline %q", target.Slug)
	}

	// Held for the life of the run, so a set that swaps the workspace under this pipeline cannot close the tree this build is materializing into.
	defer release()

	ctx, provider, runID, err := resumeAsked(ctx, target, job, trigger.Resume, provider)
	if err != nil {
		return false, err
	}

	key := runKey{target.Slug, runID}

	runCtx, cancel, end := r.runContext(ctx, target.Slug, job)
	defer end()

	r.mu.Lock()
	r.running[key] = runningBuild{cancel: cancel, job: job.Name, supersedable: ordinaryRow(trigger)}
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		delete(r.running, key)
		r.mu.Unlock()
	}()

	// RunJob finishes its run inline, so a panic would leave the run page saying running forever; the re-panic leaves the queue row to finalizePanic.
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}

		finalize, cancel := r.detached(ctx)
		_ = target.Store.FinishRun(finalize, runID, store.RunFailed)

		cancel()

		panic(recovered)
	}()

	opts := r.base
	opts.Provider, opts.Force, opts.ID, opts.QueueID, opts.Inputs = provider, force, runID, trigger.ID, target.Inputs
	opts.Interrupted = func() bool { return ctx.Err() != nil && !errors.Is(context.Cause(runCtx), errAborted) }

	if trigger.Pin != "" {
		pinned, err := requestPin(r.base.Pinned, trigger.Pin)
		if err != nil {
			return false, err
		}

		opts.Pinned = pinned
	}

	if trigger.RerunOf != "" {
		var err error

		opts.RerunOf, _, err = pipeline.PrepareRerun(runCtx, target.Store, trigger.RerunOf)
		if err != nil {
			return false, fmt.Errorf("scheduler: %w", err)
		}
	}

	// The next version waits on the queue, not in this run — see pipeline.Run.Backlog.
	opts.Backlog = func(ctx context.Context, sets int) {
		err := target.Store.EnqueueJob(ctx, job.Name, fmt.Sprintf("%d more version(s) to build", sets), actor.Backlog().String())
		if err != nil {
			slog.WarnContext(ctx, "web.job.backlog_unqueued", "pipeline", target.Slug, "job", job.Name, "waiting", sets, "error", err)

			return
		}

		target.nudge()
	}

	runErr := pipeline.RunJob(
		events.WithBus(runCtx, target.Bus), cfg, job, target.Store, opts)

	return errors.Is(context.Cause(runCtx), errAborted), runErr
}

// resumeAsked is resume, naming the run the claim builds: the one it continues, or a new one minted here rather than inside RunJob so the run is addressable before it exists (an abort can land during preflight). It refuses where a person asked for the resume. A failed run is one a person asked to resume; only a restart's interrupted run reads aborted. The restart's fallback, a new build from the top, is exactly the cost a person pressing Resume chose to avoid.
func resumeAsked(
	ctx context.Context, target *Pipeline, job *config.Job, runID string, provider workspace.Provider,
) (context.Context, workspace.Provider, string, error) {
	asked := false

	if runID != "" {
		run, found, err := target.Store.FindRunRow(ctx, runID)
		if err != nil {
			// Unread, a person's resume is indistinguishable from a restart's, and the restart's fallback builds from the top: the cost Resume was pressed to avoid.
			return ctx, provider, "", fmt.Errorf("scheduler: run %s: %w", runID, err)
		}

		// A second press can slip in while the first continues the run; once that run succeeds there is nothing left to resume, and continuing it would build it again.
		if found && run.Status == store.RunSucceeded {
			return ctx, provider, "", fmt.Errorf("scheduler: run %s already succeeded: %w", runID, ErrNotResumable)
		}

		asked = found && run.Status == store.RunFailed
	}

	ctx, provider, resumed := resume(ctx, target, job, runID, provider)

	switch {
	case resumed:
		return ctx, provider, runID, nil
	case asked:
		return ctx, provider, "", fmt.Errorf("scheduler: run %s: %w", runID, ErrNotResumable)
	default:
		return ctx, provider, pipeline.NewRunID(), nil
	}
}

// resume continues the run a restart interrupted (#208), reporting false when there is none to continue. One its record cannot vouch for, or whose tree is gone, is built from the top as a new run instead, which is what every restart did before there was a resume.
func resume(
	ctx context.Context, target *Pipeline, job *config.Job, runID string, provider workspace.Provider,
) (context.Context, workspace.Provider, bool) {
	if runID == "" {
		return ctx, provider, false
	}

	resumed, dir, err := pipeline.PrepareResume(pipeline.WithUploads(ctx, job, target.Inputs), target.Store, runID)

	fresh := false
	if err == nil {
		fresh, err = pipeline.CheckResumable(resumed, target.Store, runID, job)
	}

	// A fresh resume's build finished and took its tree with it; any other continues in that tree, so it has to be there.
	if err == nil && !fresh {
		var kept bool

		kept, err = pipeline.TreeKept(ctx, target.Store, runID)
		if err == nil && !kept {
			err = fmt.Errorf("workspace %s is gone", dir)
		}
	}

	if err != nil {
		slog.WarnContext(ctx, "web.job.resume_refused", "pipeline", target.Slug, "job", job.Name, "run", runID, "error", err)

		return ctx, provider, false
	}

	slog.InfoContext(ctx, "web.job.resume", "pipeline", target.Slug, "job", job.Name, "run", runID, "workspace", dir)

	if fresh {
		return resumed, provider, true
	}

	return resumed, provider.Resuming(dir), true
}

// runContext is interruptible: as Concourse means it (see config.Job): only a shutdown waits for a build that did not opt in.
func (r *LocalRunner) runContext(
	drain context.Context, slug string, job *config.Job,
) (context.Context, context.CancelCauseFunc, func()) {
	if job.Interruptible || r.process == nil {
		runCtx, cancel := context.WithCancelCause(drain)

		return runCtx, cancel, func() { cancel(nil) }
	}

	runCtx, cancel := context.WithCancelCause(context.WithoutCancel(drain))
	exited := make(chan struct{})

	stop := context.AfterFunc(drain, func() {
		defer close(exited)

		// A drain ending with the process alive is its pipeline destroyed or renamed, which must not wait out the grace; a shutdown is already visible, since a context is marked done before its descendants are cancelled.
		if r.process.Err() != nil {
			slog.WarnContext(drain, "web.job.shutdown_wait", "pipeline", slug, "job", job.Name, "grace", r.grace)

			// Armed by the shutdown, not at build start, where it would be the shortest job timeout in the product.
			timer := time.NewTimer(r.grace)
			defer timer.Stop()

			select {
			case <-timer.C:
			case <-runCtx.Done():
			}
		}

		cancel(nil)
	})

	return runCtx, cancel, func() {
		cancel(nil)

		// Waited for, so no timer outlives the run it was guarding.
		if !stop() {
			<-exited
		}
	}
}
