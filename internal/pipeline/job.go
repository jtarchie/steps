package pipeline

// A job run's lifecycle: validate, preflight, walk the plan, dispatch job
// hooks, and report what it spent.

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/agent"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/merkle"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/redact"
	rsrc "github.com/jtarchie/steps/internal/resource"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/usage"
	"github.com/jtarchie/steps/internal/venue"
	"github.com/jtarchie/steps/internal/workspace"
)

// WorkerReleaseTimeout bounds giving a machine back. Its own budget, and not
// the job's: a cancelled job is exactly when an instance left running would
// be worst, and the release has to outlive the cancellation that triggered it.
const WorkerReleaseTimeout = 15 * time.Minute

// RunJob executes job's plan steps in order, as opts describes — see Run;
// when cfg.Workspace is nil, opts.Provider is the shared,
// single-mutable-directory implementation.
//
// Before executing anything, it statically validates every task/agent/put
// step's declared inputs (see config.ValidateArtifactFlow — always runs, even
// under --force) and plans every chain the job's steps could resolve to
// (resolving get versions but running nothing), checking the store for chains
// that already succeeded with identical content so that already-run
// get/task work can be skipped entirely. put steps are never skipped — see
// runSteps. opts.Force bypasses only the chain-skip planning and re-runs
// everything, though results are still recorded as usual.
func RunJob(ctx context.Context, cfg *config.Config, job *config.Job, st store.Store, opts Run) (err error) {
	provider := opts.Provider

	// A run identifies itself so a failure can be continued rather than
	// restarted, and so every log line below — including this one — can be
	// correlated to one invocation. Minted first, before validation or
	// preflight even run: a run that fails before its first step is still a
	// run somebody may want to trace.
	resume := resumeFrom(ctx)
	if resume == nil {
		resume = newRunState(cmp.Or(opts.ID, NewRunID()))
		ctx = withResume(ctx, resume)
	}

	resume.rerunOf = opts.RerunOf

	ctx = WithUploads(ctx, job, opts.Inputs)

	skipCache := rerunSkipsCache(opts)

	// Publish the run's identity where packages that cannot import this one
	// can still stamp it on their events — internal/agent, tagging every
	// conversation turn with the run it belongs to.
	ctx = events.WithRunID(ctx, resume.id)
	ctx = withKeptOutputs(ctx, st, resume.id)
	ctx = withRunLedger(ctx, st, resume.id)

	ctx = shell.WithBuildMetadata(ctx, shell.BuildMetadata{
		RunID: resume.id, JobName: job.Name, PipelineName: cfg.Name, PipelineRevision: cfg.Revision.SHA, URL: opts.ExternalURL,
	})
	ctx = venue.WithLiveTaskCaches(ctx, cfg.Name, LiveTaskCacheKeys(cfg), LiveTaskCacheTTLs(cfg))
	ctx = withResumption(ctx, st, opts)
	ctx = withRunSecrets(ctx)

	// internal/agent reads these off the context, the same way approval: does.
	ctx = agent.WithAnswerDB(ctx, opts.AnswerDB)
	ctx = agent.WithAnswerSeeds(ctx, opts.Answers)
	ctx = agent.WithParkAnnouncer(ctx, announceQuestion)

	ctx = withRunLogger(ctx, cfg, resume.id, job.Name)

	// Before validation, leases, images and preflight, each of which can refuse the run before it publishes a single event.
	ctx = events.StartRun(ctx, job.Name)

	defer func() {
		status, text := runOutcome(ctx, err)
		events.EndRun(ctx, status, text)
	}()

	// After EndRun's defer, so the watch has stopped before the run's last event.
	defer watchHostSleep(ctx, opts.hostSleepTicks)()

	// Registered after EndRun's defer so it runs first: the span status, the queue row, the daemon log and the terminal all read this error, and only the run's ctx knows what to mask.
	defer func() { err = redact.SecretsFrom(ctx).Error(err) }()

	slog.InfoContext(ctx, "job.run", "steps", len(job.Plan))

	err = validateJob(ctx, cfg, job)
	if err != nil {
		return err
	}

	ctx, releaseWorkers := withJobLeases(ctx)

	// Handed the ctx as it stands when the job ends, not as it stood here.
	defer func() { releaseWorkers(ctx) }()

	ctx, holders := withRunHolders(ctx)
	ctx, failedBuilds := withFailedBuilds(ctx)
	ctx = workspace.WithHolds(ctx, workspace.Holds{Pull: pullHeld, Claim: claimHeld, Read: readHeld, Compose: composeHeld})

	// One register of step decisions per job run, for context: from: readers.
	// Installed here rather than in runSteps because the build a get triggers
	// re-enters runSteps, and a decision made before the get is still this
	// run's.
	ctx = agent.WithOutcomes(ctx)

	err = prepareImages(ctx, cfg, job.Name)
	if err != nil {
		return err
	}

	// Once per run, before preflight and planning, so every step, build and worker of it runs the one digest each tag named.
	ctx = checkTagImages(ctx, cfg, st, job.Name, shellDaemon{}, true)
	cfg = pinTypeImages(ctx, cfg)

	bw, err := provider.NewBuild(ctx, job.Name)
	if err != nil {
		return fmt.Errorf("job %q: %w", job.Name, err)
	}

	err = bw.RestoreHeld(ledgerFrom(ctx), restoredPull(ctx))
	if err != nil {
		return fmt.Errorf("job %q: %w", job.Name, err)
	}

	// Retention, registered BEFORE the event bus so it runs AFTER closeBus has
	// flushed: what links a node to a run is an event naming its hash, and
	// pruning while events were still queued would let a resumed run's older
	// nodes look unreferenced.
	//
	// At the end of every build rather than on a timer, because a watch process
	// may never idle, and the moment one run finishes is the moment its
	// predecessors became prunable.
	defer pruneHistory(ctx, st, cfg, job.Name, resume.id)

	// Every run records its own story, whether or not anything is watching.
	ctx, closeBus := attachEventBus(ctx, st)
	defer closeBus()

	err = recordRunIdentity(ctx, st, resume, job.Name, bw.Root(), cfg.Revision, opts.QueueID)
	if err != nil {
		return err
	}

	jobStarted := time.Now()

	publishJobStarted(ctx, job.Name)

	// Carry an execution log through this invocation so a job's assert.execution
	// can self-verify what ran (plan steps and hooks). The dispatch points and
	// runHookStep append to it; nothing outside pipeline touches it.
	log := &execLog{}
	ctx = withExecLog(ctx, log)

	ctx = withRunContext(ctx, job, skipCache, refreshesStepCache(opts))

	// Remember which versions this run fetched or put, so a successful job
	// can mark them green for any downstream job's passed: constraint. A
	// fetch happens inside a triggered build, which installs its own record
	// over this one (runTriggeredBuild); this outer one collects what a
	// put-only job publishes.
	ctx, fetched := withBuildVersions(ctx)

	// Account for what this job's agent steps spend, and enforce the job's
	// cumulative ceiling if it set one. Installed here, not per step, because
	// a job budget is by definition the sum across steps.
	//
	// A RESUMED run continues from what its earlier attempts already spent
	// (agent_usage, keyed by the run id this invocation reuses). Starting at
	// zero would make budget: a per-attempt ceiling wearing the name of a
	// per-run one, and buy another full allowance on every resume.
	spend := usage.NewResumedRun(jobBudgetTokens(job), priorSpend(ctx, st, resume))
	ctx = usage.With(ctx, spend)

	defer reportJobUsage(ctx, spend)

	runner := stepRunner{cfg: cfg, jobName: job.Name, bw: bw, st: st}

	// Everything from here on has a workspace to run job-level hooks in, so
	// funnel preflight, planning and execution into one outcome and dispatch
	// the job's hooks around it. Pre-workspace failures above fire no hooks —
	// there's nowhere for a job-level hook to run yet. Job hooks fire on every
	// invocation past this point, cached or not; they are never hashed or
	// skipped. Concourse has no job-level hook construct to compare against
	// (its hooks are step modifiers) — see docs/conformance.md.
	//
	// Preflight sits inside the run rather than before it. Refusing earlier
	// left no run at all: under `steps web` a dead model or a tool the server
	// stopped exposing was a failed queue row and a log line — nothing red,
	// no on_error, no Retry — and a refusal is the one outcome nobody is
	// watching for. An unmarked error classifies as errored, which is right:
	// the machinery said no before any step could.
	runErr := runJobPlan(withPendingHook(ctx, runner.scope(fmt.Sprintf("job %q", job.Name)), job.Hooks.OnPending), runner, job, opts, skipCache, preflight(ctx, cfg, job))

	finalErr := runHooks(ctx, runner.scope(fmt.Sprintf("job %q", job.Name)), job.Hooks, runErr)

	// A job assert is the final word: it runs after hooks so the log includes
	// them. A mismatch fails the job regardless, and is never itself cleared.
	finalErr = judgeJob(opts.builds, job, log, finalErr)
	if finalErr != nil {
		// Keep the workspace on failure rather than destroying it: the files a
		// step had just written when it failed are the most useful thing to
		// look at, and they are what a resume continues from.
		// An interrupted run keeps its trees as they are: the restart resumes it at once, and filing would only hold up the shutdown.
		if !interruptedByShutdown(ctx, opts, finalErr) {
			failedBuilds.shelve(ctx, bw)
			bestEffort(ctx, "FinishRun", st.FinishRun(context.WithoutCancel(ctx), resume.id, failedStatus(ctx, finalErr)))
			releasePreviousFailure(ctx, st, job.Name, resume.id)
		}

		publishJobFinished(ctx, job.Name, jobStarted, finalErr)
		reportResumable(ctx, resume.id, bw)

		return finalErr
	}

	workspace.CloseBuild(bw, job.Name)

	// Only a success: a failed run's tree is kept for --resume, which reads what it held.
	holders.unpin(ctx, resume.id)

	bestEffort(ctx, "FinishRun", st.FinishRun(context.WithoutCancel(ctx), resume.id, store.RunSucceeded))

	publishJobFinished(ctx, job.Name, jobStarted, nil)

	recordPassedVersions(ctx, st, job.Name, fetched.runBuildID(resume.id), fetched)
	releasePreviousFailure(ctx, st, job.Name, resume.id)

	slog.InfoContext(ctx, "job.done")

	return nil
}

// judgeJob applies the job's assert:, unless BuildEveryVersion is judging it
// over every run of the job.
func judgeJob(builds *jobBuilds, job *config.Job, log *execLog, planErr error) error {
	if deferJobAssert(builds, log) {
		return planErr
	}

	return checkJobAssert(job, log, planErr)
}

// interruptedByShutdown leaves the run running for the restart to resume: a deploy stopping the daemon is not the build's outcome, as Concourse's build tracker picks an orphaned build back up.
func interruptedByShutdown(ctx context.Context, opts Run, err error) bool {
	return opts.Interrupted != nil && outcome.Classify(ctx, err) == outcome.Aborted && opts.Interrupted()
}

// failedStatus is Concourse's split: somebody stopping a build is not the build saying no, and a reader deciding whether to look for a bug has to tell them apart.
func failedStatus(ctx context.Context, err error) store.RunStatus {
	if outcome.Classify(ctx, err) == outcome.Aborted && outcome.Superseded(ctx) {
		return store.RunSuperseded
	}

	switch outcome.Classify(ctx, err) {
	case outcome.Aborted:
		return store.RunAborted
	case outcome.Errored:
		return store.RunErrored
	case outcome.Succeeded, outcome.Failed:
		return store.RunFailed
	default:
		return store.RunFailed
	}
}

// withRunContext installs the per-invocation switches the runners several frames down read off the context: --force, which has to reach the runners that keep their own cache rather than consulting the chain index (across: cells), load_var: scoping, since a value says nothing about the next run, and the job's wall-clock ceiling.
func withRunContext(ctx context.Context, job *config.Job, skipCache, refresh bool) context.Context {
	if refresh {
		ctx = withoutStepCacheLookups(ctx)
	}

	// The instant every agent pin in this job is judged against, so a long
	// job cannot have a fallback expire out from under its later steps.
	ctx = agent.WithRunBoundary(ctx)
	ctx = withForce(ctx, skipCache)
	ctx = withRunVars(ctx)

	return withJobDeadline(ctx, job)
}

// prepareImages validates the Docker daemon and warms every image the
// pipeline names, BEFORE preflight — which asks docker questions of its own
// (a containerized CLI agent is probed by running its image). Probing first
// meant that probe hit an unvalidated daemon and an unpulled image, so a
// missing daemon was reported as "this image cannot run the cli" and a cold
// image was pulled inside the 30s probe timeout instead of here.
//
// Present images are a local inspect, so a warm run — including every
// subsequent job under `steps web` — costs nothing.
func prepareImages(ctx context.Context, cfg *config.Config, jobName string) error {
	// A PLACED containerized step needs nothing of this machine at all now.
	// It used to need the docker BINARY, because the container was started by
	// this machine's docker CLI aimed at the worker's daemon through the
	// forwarded socket, and a missing binary had to be found before a machine
	// was acquired and billed and the tree pushed. The container is created
	// over the socket directly, so a daemonless — and now docker-less —
	// orchestrator running placed steps is simply a working arrangement, and
	// there is nothing left to check ahead of time.
	if !cfg.UsesImages() {
		return nil
	}

	err := shell.ValidateDocker(ctx)
	if err != nil {
		return fmt.Errorf("job %q: image: configured but docker is unavailable: %w", jobName, err)
	}

	// Reclaim containers a previous run was SIGKILLed before it could remove.
	// Best-effort and silent when there is nothing to do.
	shell.SweepOrphanedContainers(ctx, "")

	pullCtx, err := rsrc.WithTypePullLogins(ctx, cfg)
	if err != nil {
		return fmt.Errorf("job %q: %w", jobName, err)
	}

	err = shell.PrepareImages(pullCtx, imagesToPrepare(cfg))
	if err != nil {
		return fmt.Errorf("job %q: %w", jobName, err)
	}

	return nil
}

// imagesToPrepare are the pipeline's local images plus the holder image their volumes are filled through, so its first pull is startup cost rather than a step's timeout: (#246).
func imagesToPrepare(cfg *config.Config) []string {
	// UsesImages rather than Images: a step whose tag became a hidden image resource pulls its digest when it runs, and its tree still needs the holder.
	if !cfg.UsesImages() {
		return nil
	}

	return append(cfg.Images(), venue.HolderImage)
}

// runJobPlan plans (unless skipCache) and runs a job's steps, returning the
// aggregate outcome that job-level hooks dispatch on. A planning failure
// classifies as errored (job on_error); a step failure carries whatever
// classification its producing site marked it with.
//
// refused is preflight's answer, returned only once the run's inputs are taken: a refused run that recorded none left its version looking unbuilt, and a passed: job was released again on every poll (steps#446).
func runJobPlan(ctx context.Context, r stepRunner, job *config.Job, opts Run, skipCache bool, refused error) error {
	walk, err := takeInputs(ctx, r, job, opts, skipCache)

	switch {
	case refused != nil:
		if err != nil {
			slog.WarnContext(ctx, "job.refused_inputs_untaken", "job", job.Name, "error", err)
		}

		return refused
	case err != nil:
		return err
	}

	return runSteps(withPutRecords(ctx, job), walk, job.Plan)
}

// takeInputs chooses the versions this run builds, plans it over them and records them as taken.
func takeInputs(ctx context.Context, r stepRunner, job *config.Job, opts Run, skipCache bool) (planWalk, error) {
	pinned := opts.Pinned

	// Whatever triggered this run, its resources are re-checked first — see
	// refreshResourceHistory. Best-effort by design: the resolution below
	// builds from recorded history either way.
	refreshResourceHistory(ctx, r.cfg, r.st, job)
	filePinnedVersions(ctx, r.cfg, r.st, job, pinned)

	// From reading what the job has taken to taking this build's set — see
	// cursorLocks.
	unlock := lockJobCursor(r.cfg.Name, job.Name)
	locked := true

	defer func() {
		if locked {
			unlock()
		}
	}()

	inputs, err := resolveJobInputs(ctx, r.cfg, r.st, job, pinned, opts.ReopenTaken)
	if err != nil {
		return planWalk{}, err
	}

	cursor, history, cache := inputs.cursor, inputs.history, inputs.cache

	resolution, waiting := oneBuild(opts.setIndex, inputs.resolution)

	resolvedSets()

	// A resume rebuilds the builds the run it continues was created with,
	// and nothing else. This is fly rerun-build: Concourse re-runs a build
	// against build_resource_config_version_inputs — every version that
	// build began with — rather than against whatever is newest, and it does
	// not disturb any other build's progress. --force only skips the cache;
	// it never re-opens a taken version.
	resolution, err = resumeInputSets(ctx, r.st, job, resolution, history)
	if err != nil {
		return planWalk{}, fmt.Errorf("job %q: %w", job.Name, err)
	}

	resolution, err = rerunInputSets(ctx, r.st, job, resolution, history)
	if err != nil {
		return planWalk{}, fmt.Errorf("job %q: %w", job.Name, err)
	}

	runBuild := ""
	replaying := false

	if resume := resumeFrom(ctx); resume != nil {
		runBuild = resume.id
		replaying = resume.forkedFrom != ""
	}

	// A replay is asked for to run its step again, and a get it restores hashes as the source's did, so a green source's chain would skip the whole build.
	skippable, replay, err := planJob(ctx, r.cfg, r.st, job, pinned, cache, resolution, skipCache || replaying)
	if err != nil {
		return planWalk{}, err
	}

	takeBuild(ctx, r.st, job.Name, cursor, resolution, len(pinned) > 0, waiting, opts.Backlog)

	// ponytail: a waiting version supersede: drops leaves only this line, never a run of its own; record it as a superseded run if people want to see it on the board.
	if resolution.superseded > 0 && len(resolution.sets) > 0 {
		slog.InfoContext(ctx, "job.superseded_waiting", "job", job.Name, "dropped", resolution.superseded)
	}

	unlock()
	locked = false

	return planWalk{
		stepRunner:      r,
		pinned:          pinned,
		provider:        opts.Provider,
		skippable:       skippable,
		chains:          replay,
		cache:           cache,
		cursor:          cursor,
		resolution:      resolution,
		allowGetTrigger: true,
		build:           runBuild,
	}, nil
}

// planJob plans the chains the build could resolve to and reports which
// already succeeded. --force (skipCache) skips nothing but still plans: a
// forced run that fails must forget the chains it could have completed (see
// forgetUnfinishedChains). It never failed on planning, so it still does not.
func planJob(
	ctx context.Context, cfg *config.Config, st store.Cache, job *config.Job, pinned map[string]string,
	cache *rsrc.Cache, resolution setResolution, skipCache bool,
) (map[string]bool, [][]string, error) {
	if skipCache {
		chains, err := merkle.PlanChains(ctx, cfg, job.Name, job.Plan, pinned, cache, resolution.sets)
		if err != nil {
			slog.WarnContext(ctx, "job.plan_failed", "job", job.Name, "error", err)

			return map[string]bool{}, nil, nil
		}

		return map[string]bool{}, chainHashes(chains), nil
	}

	chains, skippable, err := planSkippable(ctx, cfg, st, job, pinned, cache, resolution)
	if err != nil {
		return nil, nil, err
	}

	return skippable, chainHashes(chains), nil
}

// validateJob refuses a plan that cannot be carried out before anything runs
// or is checked, rather than letting it fail partway through.
func validateJob(ctx context.Context, cfg *config.Config, job *config.Job) error {
	err := ValidateWorkerPlacement(ctx, cfg, job)
	if err != nil {
		return err
	}

	err = config.ValidateArtifactFlow(cfg, job)
	if err != nil {
		return fmt.Errorf("job %q: %w", job.Name, err)
	}

	return nil
}

// withJobLeases installs one set of venue leases per job, with resource
// placement under them so every check, in: and out: — including the checks
// planning resolves versions with — lands where a run's would. A worker that
// has to be acquired is paid for by the first placed step and given back by
// the returned release, however the job ends. The release runs under a
// context of its own, because a cancelled job is exactly when a machine left
// running would be worst.
func withJobLeases(ctx context.Context) (context.Context, func(context.Context)) {
	return placedScope(ctx, (*venue.Registry).Leases)
}

// jobInputs is what planning a job and running it both start from. Read ONCE
// before planning, so the planner and the executor judge the same set.
type jobInputs struct {
	cursor     *versionCursor
	history    *resourceHistory
	cache      *rsrc.Cache
	resolution setResolution
}

// resolveJobInputs is the one sequence RunJob and Explain both resolve a
// job's versions through. Two copies of it drifted once: plan resolved by
// running the live check while the run read stored versions, so its hashes
// and verdicts described a run that would never happen.
func resolveJobInputs(
	ctx context.Context, cfg *config.Config, st store.Versions, job *config.Job, pinned map[string]string, reopenTaken bool,
) (jobInputs, error) {
	// --force skips the cache only; the cursor keeps filtering and recording
	// (#145).
	cursor, err := loadVersionCursor(ctx, st, job, !reopenTaken)
	if err != nil {
		return jobInputs{}, fmt.Errorf("job %q: %w", job.Name, err)
	}

	history, err := loadResourceHistory(ctx, st, job)
	if err != nil {
		return jobInputs{}, fmt.Errorf("job %q: %w", job.Name, err)
	}

	// Scoped to this one invocation (never shared across concurrent ones —
	// see resource.NewCache) and threaded into both plan-time and run-time
	// get resolution, so a get's check runs at most once per job run.
	cache := rsrc.NewCache(rsrc.WithConsumed(cursor.has), rsrc.WithResolvedVersions(history.resolvable), rsrc.WithUploaded(uploadedVersions(ctx)))

	// One set per unconsumed step of the widest every-get, each binding EVERY
	// get's version — the lockstep pairing per-get recursion cannot express.
	// Computed unconditionally (--force skips planning, but the walk still
	// fans out over these), then walked identically by planner and executor.
	resolution, err := resolveInputSets(ctx, cfg, checkedPlan(job), pinned, cache, cursor, history)
	if err != nil {
		return jobInputs{}, fmt.Errorf("job %q: %w", job.Name, err)
	}

	return jobInputs{cursor: cursor, history: history, cache: cache, resolution: resolution}, nil
}

// planSkippable plans every chain resolution could build and reports which
// nodes already succeeded with identical content.
func planSkippable(
	ctx context.Context, cfg *config.Config, st store.Cache, job *config.Job, pinned map[string]string,
	cache *rsrc.Cache, resolution setResolution,
) ([]merkle.Chain, map[string]bool, error) {
	chains, err := merkle.PlanChains(ctx, cfg, job.Name, job.Plan, pinned, cache, resolution.sets)
	if err != nil {
		return nil, nil, fmt.Errorf("job %q: planning: %w", job.Name, err)
	}

	skippable, err := buildSkippableIndex(ctx, st, job.Name, chains)
	if err != nil {
		return nil, nil, fmt.Errorf("job %q: %w", job.Name, err)
	}

	return chains, skippable, nil
}

// pruneHistory trims what this job has accumulated: runs past the cap, with
// their events, steps, usage and transcripts, and the trigger-queue rows for
// work already finished.
//
// Best-effort and deliberately so. A database that could not be trimmed is not
// a reason to fail a build that already succeeded — the failure is logged, the
// next build tries again, and the only cost of a missed pass is the bytes it
// would have freed.
//
// Runs on a detached context: a canceled or timed-out job is exactly the one
// whose history is worth bounding, and the ambient context is already done by
// the time this fires.
// keepRunID is this build's own run, which retention must never delete — see
// store.Prune, where a resumed run reaped itself.
func pruneHistory(ctx context.Context, st store.Pruning, cfg *config.Config, jobName, keepRunID string) {
	runs, green := cfg.RunRetention(jobName)

	err := st.Prune(context.WithoutCancel(ctx), store.Retention{
		JobName:          jobName,
		Runs:             runs,
		MinimumSucceeded: green,
		TriggerQueue:     store.DefaultTriggerQueueHistory,
	}, keepRunID)
	if err != nil {
		slog.WarnContext(ctx, "store.prune", "job", jobName, "error", err)
	}
}

// recordChainSucceeded records the leaf of a fully-executed chain as
// succeeded, unless the chain is unskippable (see merkle.UncacheableReason): it is
// never skipped, so a job_runs row for it would be unused.
func recordChainSucceeded(ctx context.Context, r stepRunner, rootHash string, chainUnskippable bool) error {
	if chainUnskippable {
		return nil
	}

	err := r.st.RecordChainSucceeded(ctx, r.jobName, rootHash)
	if err != nil {
		return fmt.Errorf("job %q: %w", r.jobName, err)
	}

	return nil
}

// stepBudgetTokens is an across: block's token ceiling, and jobBudgetTokens a
// job's cumulative one; 0 means none.
//
// Private here rather than exported from config: the agent and job ceilings
// are read through private helpers there and a private one here, and
// exporting an accessor for this one alone both commits config's public API
// for a single entity and leaves two nil-checks to drift apart.
func stepBudgetTokens(step config.Step) int {
	if step.Budget == nil {
		return 0
	}

	return step.Budget.Tokens
}

func jobBudgetTokens(job *config.Job) int {
	if job.Budget == nil {
		return 0
	}

	return job.Budget.Tokens
}

// priorSpend is what earlier attempts of this run already spent, for a resumed
// run; 0 for a fresh one.
//
// Best-effort by design: a store that cannot answer must not stop the run.
// Failing open costs at most one budget's overshoot on a resume, where failing
// closed would refuse to continue work that has already been paid for.
func priorSpend(ctx context.Context, st store.Usage, resume *resumeState) int {
	if st == nil || resume == nil || !resume.resuming {
		return 0
	}

	spent, err := st.RunTokensSpent(ctx, resume.id)
	if err != nil {
		slog.WarnContext(ctx, "run.resume.prior_spend_unavailable", "run", resume.id, "error", err,
			"detail", "the job budget will start from zero for this attempt")

		return 0
	}

	if spent > 0 {
		slog.InfoContext(ctx, "run.resume.prior_spend", "run", resume.id, "tokens", spent)
	}

	return spent
}

// reportJobUsage prints what a job's agent steps cost, with the per-step
// breakdown. It runs whether or not a budget was set and whether or not the
// job succeeded: seeing "341,204 tokens across 4 agent steps" is what tells an
// operator which ceilings are even sensible to set. A job with no agent steps
// prints nothing.
func reportJobUsage(ctx context.Context, run *usage.Run) {
	steps := run.Steps()
	prior := run.Prior()

	if len(steps) == 0 && prior == 0 {
		return
	}

	total := run.Total()

	// The per-step lines below are THIS attempt's, so a resumed run says what
	// the earlier attempts contributed rather than printing a total the
	// listed steps do not add up to.
	var report strings.Builder

	if prior > 0 {
		fmt.Fprintf(&report, "usage: %s tokens across %d agent step(s) this attempt, %s total for the run (%s from earlier attempts)",
			humanCount(total-prior), len(steps), humanCount(total), humanCount(prior))
	} else {
		fmt.Fprintf(&report, "usage: %s tokens across %d agent step(s)", humanCount(total), len(steps))
	}

	for _, step := range steps {
		fmt.Fprintf(&report, "\n  %-16s %s", step.Step, humanCount(step.Total))
	}

	events.UsageNote(ctx, report.String())

	fields := []any{"total_tokens", total, "agent_steps", len(steps)}
	if prior > 0 {
		fields = append(fields, "prior_tokens", prior, "attempt_tokens", total-prior)
	}

	if budget := run.Budget(); budget > 0 {
		fields = append(fields, "budget_tokens", budget)
	}

	slog.InfoContext(ctx, "job.usage", fields...)
}

// humanCount renders a token count with thousands separators, since the
// numbers involved are large enough that 341204 and 3412040 read alike.
func humanCount(n int) string {
	digits := strconv.Itoa(n)
	if len(digits) <= 3 {
		return digits
	}

	var out strings.Builder

	for i, r := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out.WriteByte(',')
		}

		out.WriteRune(r)
	}

	return out.String()
}
