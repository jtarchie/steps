package pipeline

// Resumable runs: continue a failed job from the step that failed, rather than
// from the beginning.

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync/atomic"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/merkle"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/workspace"
)

// resumeState is what a run needs to know to skip what a previous attempt
// already did.
type resumeState struct {
	// id identifies this run, printed on failure so it can be resumed.
	id string
	// done names the passes a previous attempt of this run already
	// completed, by the build they ran in, their index within it, and which pass through that index.
	done map[doneKey]doneStep
	// resuming is true when this run continues a previous one.
	resuming bool
	// refetch is set when the build of the run being resumed finished, so
	// only the job's own steps failed: no get keeps its artifact then (see
	// CheckResumable).
	refetch bool
	// rerunOf is the recorded run this one re-runs (Run.RerunOf).
	rerunOf string
	// forkedFrom is the run a replay forked, which kept what each put of the
	// steps it restores recorded (see keptPutVersion).
	forkedFrom string
	// nextStepID mints display-tree ids for this run (see steptree.go).
	// Atomic because a fan-out block starts its cells concurrently.
	nextStepID atomic.Int64
}

type resumeKey struct{}

// doneKey is a step's position: an index is relative to the walk it ran in,
// and the walk after a get counts from 0 again, so it names a step only
// together with the walk's build id.
type doneKey struct {
	build string
	index int
	// visit is which pass through index, from 1: a backward route records one row per pass, and a resume replays them in order.
	visit int
}

// doneStep is a step a previous attempt finished: its name, the node it left for the next step to chain from (empty when it made none, or was recorded before hashes were kept), and the routing key it produced (empty when it executed nothing, or was recorded before outcomes were kept).
type doneStep struct {
	name    string
	hash    string
	outcome string
}

// foldRunSteps indexes a run's recorded steps for alreadyDone.
func foldRunSteps(steps []store.RunStep) map[doneKey]doneStep {
	done := make(map[doneKey]doneStep, len(steps))
	for _, step := range steps {
		done[doneKey{step.BuildID, step.Index, step.Visit}] = doneStep{name: step.Name, hash: step.Hash, outcome: step.Outcome}
	}

	return done
}

func withResume(ctx context.Context, state *resumeState) context.Context {
	return context.WithValue(ctx, resumeKey{}, state)
}

func resumeFrom(ctx context.Context) *resumeState {
	state, _ := ctx.Value(resumeKey{}).(*resumeState)

	return state
}

// alreadyDone reports whether a previous attempt of this run finished the
// visit-th pass through a step of one build.
func (r *resumeState) alreadyDone(build string, index, visit int) (doneStep, bool) {
	if r == nil || !r.resuming {
		return doneStep{}, false
	}

	step, ok := r.done[doneKey{build, index, visit}]

	return step, ok
}

// progressedPast reports whether a previous attempt of this run completed a
// step of build after index — which a get at index needs no more: that step
// proves the fetch succeeded, and it may have changed what was fetched.
func (r *resumeState) progressedPast(build string, index int) bool {
	if r == nil || !r.resuming {
		return false
	}

	for key := range r.done {
		if key.build == build && key.index > index {
			return true
		}
	}

	return false
}

// resumeFacets is what CheckResumable reads: the run, its steps, and the
// builds it was created with.
type resumeFacets interface {
	runLookup
	store.Versions
}

// CheckResumable refuses, before anything runs, a resume whose kept tree is
// gone while its build still has work left — a get kept rather than fetched
// again needs the artifact the skipped steps changed. It reports fresh when
// the build finished and only the job's own steps failed (a hook, an
// assertion): a green build's tree is removed, so there is nothing to keep,
// and the gets fetch again into a new tree rather than the removed one the
// row still names.
//
// It can refuse falsely, loudly: a chain skip (a cache hit records only the
// step it hit on) leaves a step unrecorded, so a finished build reads as unfinished.
func CheckResumable(ctx context.Context, st resumeFacets, runID string, job *config.Job) (bool, error) {
	run, err := findRun(ctx, st, runID)
	if err != nil {
		return false, err
	}

	steps, err := st.CompletedRunSteps(ctx, runID)
	if err != nil {
		return false, err //nolint:wrapcheck // CompletedRunSteps already names the run
	}

	inputs, err := st.RunInputs(ctx, runID)
	if err != nil {
		return false, fmt.Errorf("could not read what run %q was created with: %w", runID, err)
	}

	inputs = withoutBoundInputs(inputs, job)

	done := foldRunSteps(steps)
	build := triggeredBuild(runID)

	err = refuseMovedSteps(runID, steps, build, remainderSteps(job))
	if err != nil {
		return false, err
	}

	err = refuseSkippedSenders(runID, done, job)
	if err != nil {
		return false, err
	}

	err = refuseLostInputs(ctx, st, runID, inputs, done, job)
	if err != nil {
		return false, err
	}

	if len(inputs) > 0 && buildFinished(done, build, remainderSteps(job)) {
		if state := resumeFrom(ctx); state != nil {
			state.refetch = true
		}

		return true, nil
	}

	return false, refuseMissingWorkspace(ctx, st, run, done, build)
}

// remainderSteps is the plan a triggered build records against, indexed from zero again.
func remainderSteps(job *config.Job) []config.Step {
	_, remainder := buildStart(job)

	return remainder
}

// buildStart is the plan position where the build opens and the steps it then walks, -1 when nothing opens one. The first get a check resolves opens it and the build walks what follows; an in_parallel: holding such a get opens it too, and the build walks from the block itself. A get after a put fetches in place wherever it sits.
func buildStart(job *config.Job) (int, []config.Step) {
	bound := boundGetNames(job)

	for i, step := range job.Plan {
		if step.Get != "" && !bound[step.Get] {
			return i, job.Plan[i+1:]
		}

		if holdsCheckedGet(step, bound) {
			return i, job.Plan[i:]
		}
	}

	return -1, nil
}

// holdsCheckedGet reports whether step is an in_parallel: with a get in it that a check, not a put, picks the version of.
func holdsCheckedGet(step config.Step, bound map[string]bool) bool {
	return len(checkedGetsIn(step, bound)) > 0
}

// checkedGetsIn is the gets inside an in_parallel: step that a check picks the version of, in plan order; none for any other step.
func checkedGetsIn(step config.Step, bound map[string]bool) []config.Step {
	if step.Get != "" {
		return []config.Step{}
	}

	return slices.DeleteFunc(config.Job{Plan: []config.Step{step}}.BuildGets(), func(get config.Step) bool { return bound[get.Get] })
}

// buildFinished reports whether the passes recorded for build walk off the end of steps when replayed the way the walk replays them: each pass routes on the outcome it recorded, so a to: jump that left a step unvisited does not read as unfinished work. A get records nothing and is stepped over.
func buildFinished(done map[doneKey]doneStep, build string, steps []config.Step) bool {
	_, unfinished := firstUnfinished(done, build, steps)

	return !unfinished
}

// firstUnfinished is the step a resume of build would run first: the walk buildFinished describes, stopped at the first pass nothing recorded.
func firstUnfinished(done map[doneKey]doneStep, build string, steps []config.Step) (int, bool) {
	passes := map[int]int{}

	for i := 0; i >= 0 && i < len(steps); {
		step := steps[i]
		if step.Get != "" {
			i++

			continue
		}

		passes[i]++

		finished, ok := done[doneKey{build, i, passes[i]}]
		if !ok {
			return i, true
		}

		i = replayedNext(steps, i, step, finished.outcome)
	}

	return 0, false
}

func keptIn(steps []store.RunStep, build string) int {
	kept := 0

	for _, step := range steps {
		if step.BuildID == build {
			kept++
		}
	}

	return kept
}

// ResumePoint is what a resume of a failed run would do, for a person deciding whether to press it: the step it picks up at, and how many finished passes it keeps. ok is false when a resume would gain nothing (no finished step to keep, or nothing left unfinished in the build) or would be refused: CheckResumable's answer for a build with work left, read once because a failed run's page asks on every poll.
func ResumePoint(ctx context.Context, st store.Runs, run store.RunRow, job *config.Job) (string, int, bool) {
	if run.Status != store.RunFailed || run.Workspace == "" {
		return "", 0, false
	}

	steps, err := st.CompletedRunSteps(ctx, run.ID)
	if err != nil {
		return "", 0, false
	}

	build := triggeredBuild(run.ID)

	kept := keptIn(steps, build)
	if kept == 0 {
		return "", 0, false
	}

	plan := remainderSteps(job)
	if refuseMovedSteps(run.ID, steps, build, plan) != nil {
		return "", 0, false
	}

	at, unfinished := firstUnfinished(foldRunSteps(steps), build, plan)
	if !unfinished || at >= len(plan) {
		return "", 0, false
	}

	if !continuable(ctx, st, run) {
		return "", 0, false
	}

	return plan[at].DisplayName(), kept, true
}

// replayedNext is where the walk went after step i produced outcome, by the plan's routes: i+1 unless outcome names a target.
func replayedNext(steps []config.Step, i int, step config.Step, outcome string) int {
	if outcome == "" || !step.Routes() {
		return i + 1
	}

	target, ok := step.RouteFor(outcome)
	if !ok {
		return i + 1
	}

	if target == config.RouteTargetNext {
		return i + 1
	}

	if index, found := indexOfStep(steps, target); found {
		return index
	}

	return i + 1
}

// refuseLostInputs refuses, before the run is put back in flight, the resume resumeInputSets would refuse after: a build that kept steps but recorded no inputs, or one whose recorded version history has since pruned.
func refuseLostInputs(ctx context.Context, st store.Versions, runID string, inputs []store.RunInput, done map[doneKey]doneStep, job *config.Job) error {
	if len(inputs) == 0 {
		return refuseUnrecordedBuild(&resumeState{id: runID, done: done})
	}

	history, err := loadResourceHistory(ctx, st, job)
	if err != nil {
		return fmt.Errorf("could not read the history run %q resumes against: %w", runID, err)
	}

	_, err = recordedInputSet(ctx, runID, inputs, history)

	return err
}

// refuseMovedSteps refuses a resume whose finished steps no longer sit where the plan puts them: the replay skips by position, so a step inserted before them would be credited as done without running. An edit that leaves them in place, like a fix to the step that failed, resumes.
func refuseMovedSteps(runID string, steps []store.RunStep, build string, plan []config.Step) error {
	for _, step := range steps {
		if step.BuildID != build || step.Name == "" {
			continue
		}

		now := ""
		if step.Index < len(plan) {
			now = executedStepName(plan[step.Index])
		}

		if now != step.Name {
			return fmt.Errorf("cannot resume run %q: the step it finished at position %d was %q and the pipeline now has %q there — start a new run", runID, step.Index, step.Name, now)
		}
	}

	return nil
}

// planSegment is one walk a run records its steps against: the plan before the first get under the run's id, the remainder after it under its build's.
type planSegment struct {
	build string
	plan  []config.Step
}

func planSegments(runID string, job *config.Job) []planSegment {
	if first, remainder := buildStart(job); first >= 0 {
		return []planSegment{{runID, job.Plan[:first]}, {triggeredBuild(runID), remainder}}
	}

	return []planSegment{{runID, job.Plan}}
}

// refuseSkippedSenders refuses a resume that would run a context: from: reader after skipping the step it reads: an agent's decision is held only by the attempt that made it (agent.RecordOutcome), so the reader would be handed nothing.
func refuseSkippedSenders(runID string, done map[doneKey]doneStep, job *config.Job) error {
	reader, sender := skippedSender(runID, done, job)
	if reader == "" {
		return nil
	}

	return fmt.Errorf("cannot resume run %q: %q reads context from %q, which the resume would skip and whose decision only the earlier attempt held — start a new run", runID, reader, sender)
}

// skippedSender is the first reader a walk of done would run whose sender it skips, and that sender; "" when there is none.
func skippedSender(runID string, done map[doneKey]doneStep, job *config.Job) (string, string) {
	segments := planSegments(runID, job)
	finished := finishedNames(segments, done)

	var reader, sender string

	for _, segment := range segments {
		at, unfinished := firstUnfinished(done, segment.build, segment.plan)
		if !unfinished {
			continue
		}

		for _, step := range segment.plan[at:] {
			eachStepIn(step, func(candidate config.Step) {
				for _, from := range candidate.FromSenders() {
					if reader == "" && finished[from] {
						reader, sender = executedStepName(candidate), from
					}
				}
			})
		}
	}

	return reader, sender
}

// finishedNames is every step a resume would skip, by name, nested ones included.
func finishedNames(segments []planSegment, done map[doneKey]doneStep) map[string]bool {
	finished := map[string]bool{}

	for _, segment := range segments {
		for key := range done {
			if key.build == segment.build && key.index < len(segment.plan) {
				eachStepIn(segment.plan[key.index], func(step config.Step) { finished[executedStepName(step)] = true })
			}
		}
	}

	return finished
}

// eachStepIn calls fn for step and every step it runs: a try: body, a block's steps, and its hooks.
func eachStepIn(step config.Step, fn func(config.Step)) {
	fn(step)

	if step.Try != nil {
		eachStepIn(*step.Try, fn)
	}

	for _, branch := range merkle.ContainerBranches(step) {
		eachStepIn(branch, fn)
	}

	_ = step.Hooks.Each(func(_ string, hook *config.Step) error {
		eachStepIn(*hook, fn)

		return nil
	})
}

// refuseMissingWorkspace refuses a resume that would keep artifacts from a
// tree that is no longer there.
func refuseMissingWorkspace(ctx context.Context, st store.Runs, run store.RunRow, done map[doneKey]doneStep, build string) error {
	runID, root := run.ID, run.Workspace
	kept := false

	for key := range done {
		if key.build == build {
			kept = true

			break
		}
	}

	if !kept || root == "" {
		return nil
	}

	tree, there, err := keptTree(ctx, st, run)
	if err != nil {
		return fmt.Errorf("cannot resume run %q: %w", runID, err)
	}

	if !there {
		return fmt.Errorf("cannot resume run %q: its workspace %s is gone — start a new run with --pin <field>=<value> to rebuild that version", runID, root)
	}

	gone, err := workspace.ShelvedGone(root, []byte(tree.Holds))
	if err != nil {
		return fmt.Errorf("cannot resume run %q: %w", runID, err)
	}

	if gone != "" {
		return fmt.Errorf("cannot resume run %q: artifact %q, filed in the store when %s failed, is no longer in the store — start a new run with --pin <field>=<value> to rebuild that version", runID, gone, root)
	}

	return nil
}

// runIDChars is how much of a crypto/rand base32 string a run id keeps.
//
// It was 8, which is 40 bits, under a comment claiming runs "never" collide —
// a probability argument stated as a guarantee. At 40 bits the birthday bound
// is about 1% at 149,000 retained runs and 12% at 525,600, which is a
// one-minute poll for a year, and `run_history: 0` (no limit) is a documented
// setting. 16 chars is 80 bits, where the same numbers are unreachable.
//
// Widening is not what makes this safe — StartRun refusing an id some run
// already holds is. This only makes the refusal something nobody ever sees.
const runIDChars = 16

// NewRunID mints an identifier for a run.
//
// Random rather than sequential so two runs of the same job — including
// concurrent ones under `steps web` — do not have to coordinate to differ.
// A collision is not prevented here and is not claimed to be: it is refused
// by StartRun, which inserts rather than upserts precisely so that an
// improbable event is an error instead of a silent takeover.
func NewRunID() string {
	return rand.Text()[:runIDChars]
}

// newRunState is a fresh run under id.
func newRunState(id string) *resumeState {
	return &resumeState{id: id, done: map[doneKey]doneStep{}}
}

// runLookup is a run read that can also name the pipeline it read: Meta beside
// Runs, because a run id is globally unique while the lookup is scoped, so the
// pipeline is the fact that explains a miss ("no run X in pipeline Y" versus
// "no run X anywhere", which are different bugs to chase).
type runLookup interface {
	store.Meta
	store.Runs
}

// PrepareResume loads a previous run so this one can continue it, and reports
// the workspace to reuse.
//
// Resuming is NOT the merkle cache. The cache asks "has this content succeeded
// before", which is deliberately never true for a put or an agent — those have
// side effects and are non-deterministic. Resuming asks something narrower and
// answerable for exactly those steps: "did THIS run already do this one". That
// distinction is the whole feature. An agent step is not repeatable, so
// re-running it does not reproduce the reviewed output — it produces a
// different one, which makes a restart lossy as well as expensive.
func PrepareResume(ctx context.Context, st resumeLookup, runID string) (context.Context, string, error) {
	run, err := findRun(ctx, st, runID)
	if err != nil {
		return ctx, "", err
	}

	done, err := st.CompletedRunSteps(ctx, runID)
	if err != nil {
		return ctx, "", err //nolint:wrapcheck // CompletedRunSteps already names the run
	}

	minted, err := st.MaxStepID(ctx, runID)
	if err != nil {
		return ctx, "", err //nolint:wrapcheck // MaxStepID already names the run
	}

	slog.InfoContext(ctx, "run.resume", "run", runID, "job", run.JobName, "completed_steps", len(done))

	state := &resumeState{id: runID, done: foldRunSteps(done), resuming: true}

	// Past every id the earlier attempts minted: the run page folds rows by id, so a reused one draws this attempt's step inside that one's.
	state.nextStepID.Store(minted)

	return withResume(ctx, state), run.Workspace, nil
}

// resumeLookup is what PrepareResume reads: the run, and the ids its events already carry.
type resumeLookup interface {
	runLookup
	store.Events
}

// ResumeJobName is the job a recorded run belongs to, so `--resume` alone
// selects the right one.
func ResumeJobName(ctx context.Context, st runLookup, runID string) (string, error) {
	run, err := findRun(ctx, st, runID)
	if err != nil {
		return "", err
	}

	return run.JobName, nil
}

// reportResumable prints how to continue a failed run, and where its files
// are.
//
// Both halves matter. Without the id there is nothing to resume; without the
// directory an operator cannot see the work that survived — and the files a
// step had just written when it failed are the most useful thing to look at.
//
// To the terminal and not the run's record: both are directions for the shell
// that ran the job, and the web page — which draws the record — has Retry for
// the first and no filesystem for the second.
func reportResumable(ctx context.Context, runID string, bw workspace.BuildWorkspace) {
	out := events.Stdout(ctx)

	_, _ = fmt.Fprintf(out, "run: %s  (resume with: steps run <pipeline> --resume %s)\n", runID, runID)

	// A failed run with nothing left in its tree has none: what it made waits in the store or on its workers.
	_, err := os.Stat(bw.Root())
	if err == nil {
		_, _ = fmt.Fprintf(out, "run: %s  workspace kept at %s\n", runID, bw.Root())
	}
}

// forceKey types the context value carrying --force.
type forceKey struct{}

// withForce records that this run was asked to re-run everything.
//
// RunJob's skipCache only bypasses the chain-skip planner, which is enough for
// every step that consults `skippable`. An across: cell does not — it asks the
// store about its own node hash directly, which is what gives a matrix
// per-cell caching — so it needs the flag itself, or `--force` and `steps
// test` would print `skip: <cell> (unchanged)` for every cell and evaluate
// none of their asserts.
func withForce(ctx context.Context, force bool) context.Context {
	if !force {
		return ctx
	}

	return context.WithValue(ctx, forceKey{}, true)
}

// forced reports whether this run must re-run everything.
func forced(ctx context.Context) bool {
	force, _ := ctx.Value(forceKey{}).(bool)

	return force
}

// recordRunIdentity writes the row every event, history entry and resume of
// this run keys on — minting it, or putting an existing one back in flight.
//
// The two are different acts and are no longer one upsert. The error is
// RETURNED rather than logged, which is the point: a mint that collides with
// an id some run already holds used to take that row over silently, and a
// bookkeeping write nobody checks is exactly how that stayed invisible. A run
// that cannot establish its own identity has nowhere to record what it does,
// so there is nothing useful for it to go on and do.
//
// The revision comes from the CONFIG this run was handed, never from the store
// handle: this write happens long after the caller took that config — past
// placement, leases, image pulls and preflight — and a daemon that reloaded
// in between would otherwise stamp a configuration this run never executed.
//
// It is re-interned here rather than trusted to still be in the table, and for
// the same window: a reload adopting a newer configuration sweeps every
// revision no run references yet, which is exactly what this one is until the
// line below runs. Without this the row resolves to NULL and the run that was
// executing across the edit — the one whose configuration anybody would want —
// is the only one that records none. The upsert is idempotent, so the common
// case pays one statement against a row that is already there.
func recordRunIdentity(
	ctx context.Context, st recordRunStore, resume *resumeState, jobName, workspaceRoot string, revision config.Revision, queueID int64,
) error {
	if revision.Recorded() {
		err := st.RecordRevision(ctx, revision.SHA, revision.Source, revision.Includes)
		if err != nil {
			return fmt.Errorf("job %q: %w", jobName, err)
		}
	}

	if resume.resuming {
		err := st.ResumeRun(ctx, resume.id, workspaceRoot, revision.SHA)
		if err != nil {
			return fmt.Errorf("job %q: %w", jobName, err)
		}

		return nil
	}

	err := st.StartRun(ctx, store.NewRun{ID: resume.id, JobName: jobName, Workspace: workspaceRoot, ConfigSHA: revision.SHA, QueueID: queueID, CreatedBy: actor.From(ctx).String()})
	if err != nil {
		return fmt.Errorf("job %q: %w", jobName, err)
	}

	if resume.rerunOf != "" {
		err = st.RecordRunRerun(ctx, resume.id, resume.rerunOf)
		if err != nil {
			return fmt.Errorf("job %q: %w", jobName, err)
		}
	}

	return nil
}

// resumeInputSets replaces a resume's freshly resolved set with the one the
// run was created with, binding every get to the version its record holds —
// fixed gets and pins included. This is fly rerun-build's
// AdoptRerunInputsAndPipes: a rerun copies every row of the original build's
// build_resource_config_version_inputs and starts from them, never from what
// the check reports now. It is also what makes the build's completed steps
// trustworthy: they are its only if the set binds what it was created with.
//
// A recorded version no longer in the resource's history — version_history:
// pruned it — leaves nothing to rebuild; Concourse marks the rerun aborted
// ("chosen version of input X not available") rather than choose another,
// and so does this, before anything runs. A build that completed steps but
// recorded no inputs is refused the same way: its record cannot be placed, so
// nothing may be skipped on its behalf. A run that failed before its first get
// has no record and resolves as a new run would, taking and recording as it
// goes.
//
// The read is NOT best-effort, unlike the write that fills the table: a resume
// that cannot tell which versions it is continuing would silently select the
// wrong ones — or none, which is the false green this whole path exists to
// remove.
func resumeInputSets(ctx context.Context, st store.Versions, job *config.Job, resolution setResolution, history *resourceHistory) (setResolution, error) {
	state := resumeFrom(ctx)
	if state == nil || !state.resuming {
		return resolution, nil
	}

	inputs, err := st.RunInputs(ctx, state.id)
	if err != nil {
		return setResolution{}, fmt.Errorf("could not read what run %q was created with: %w", state.id, err)
	}

	inputs = withoutBoundInputs(inputs, job)

	if len(inputs) == 0 {
		return resolution, refuseUnrecordedBuild(state)
	}

	set, err := recordedInputSet(ctx, state.id, inputs, history)
	if err != nil {
		return setResolution{}, err
	}

	resolution.sets = []merkle.InputSet{set}
	resolution.recorded = true

	return resolution, nil
}

// refuseUnrecordedBuild refuses a resume when the build completed steps but
// what it was created with was not recorded — the steps before the first get
// are the bare run id's and bind nothing, so they are not the question.
func refuseUnrecordedBuild(state *resumeState) error {
	build := triggeredBuild(state.id)

	for key := range state.done {
		if key.build == build {
			return fmt.Errorf(
				"cannot resume run %q: it completed steps but what it was created with was not recorded — start a new run", state.id)
		}
	}

	return nil
}

// recordedInputSet rebuilds the run's set from its record, refusing a version
// the resource's history no longer holds.
func recordedInputSet(ctx context.Context, runID string, bindings []store.RunInput, history *resourceHistory) (merkle.InputSet, error) {
	set := merkle.InputSet{}

	for _, binding := range bindings {
		version, err := store.DecodeVersion(binding.Version)
		if err != nil {
			return nil, fmt.Errorf("cannot resume run %q: its recorded %s version: %w", runID, binding.Resource, err)
		}

		// An upload is never in the history, and is still the folder the run was sent while the one-off keeps it.
		if !history.holds(binding.Resource, binding.Version) && !isUploadedVersion(ctx, binding.Resource, version) {
			return nil, fmt.Errorf(
				"cannot resume run %q: it was created with %s %s, which is no longer in the resource's history — start a new run",
				runID, binding.Resource, binding.Version)
		}

		set[binding.Input] = version
	}

	return set, nil
}

// triggeredBuild is the build id run_steps files the steps after a run's get
// under — the bare run id is the steps before it, and both walks count from 0.
func triggeredBuild(runID string) string {
	return runID + "#0"
}

// findRun reads the run a --resume or --replay names, turning "this pipeline
// does not have it" into the error the operator needs to see.
//
// The store reports absence as ok=false rather than an error because most of
// its callers render "no such run" as a page; the three callers here are all
// a command that cannot proceed, and the pipeline is named because run ids are
// globally unique while the lookup is scoped — asking the wrong pipeline of a
// shared state file is the way this fails.
func findRun(ctx context.Context, st runLookup, runID string) (store.RunRow, error) {
	run, ok, err := st.FindRunRow(ctx, runID)
	if err != nil {
		return store.RunRow{}, err //nolint:wrapcheck // the store names the run
	}

	if !ok {
		return store.RunRow{}, fmt.Errorf("no run %q was recorded for pipeline %q", runID, st.Pipeline())
	}

	return run, nil
}

// recordRunStore is what stamping a run's identity writes: the revision it ran and the run row itself.
type recordRunStore interface {
	store.Revisions
	store.Runs
}
