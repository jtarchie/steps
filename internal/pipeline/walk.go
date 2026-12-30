package pipeline

// Walking a plan: deciding what each step is, running it, and advancing.

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jtarchie/steps/internal/agent"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/merkle"
	rsrc "github.com/jtarchie/steps/internal/resource"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/workspace"
)

// planWalk is one pass over a list of plan steps: the runner they execute
// through, what a get step needs to resolve and fan out with, and the position
// the walk advances. It is passed BY VALUE into runSteps, so a triggered
// build's remainder walks its own copy.
type planWalk struct {
	stepRunner

	pinned    map[string]string
	provider  workspace.Provider
	skippable map[string]bool
	// chains is the node hashes of what skippable was built from, kept to
	// name the node each step a chain skip swallows would have run under.
	chains [][]string
	cache  *rsrc.Cache
	cursor *versionCursor

	// resolution is the run's input sets — computed once, before planning,
	// and where triggerBuild takes this build's set from.
	resolution setResolution

	// assigned is the current triggered build's input set: which version
	// every get in the remainder binds. Nil outside a triggered build.
	assigned merkle.InputSet

	// allowGetTrigger is false inside a triggered build's remainder, where a
	// get fetches into the existing workspace instead of fanning out again.
	allowGetTrigger bool

	// build names the build this walk's steps belong to, for the resume
	// record: "<run>#0" inside the triggered build, the bare run id before
	// the first get.
	build string

	index int
	// rows is what index is short of the position a step's row is published at: a build opened at an in_parallel: has no get to hang its rows under, so they sit beside the plan's earlier rows and count on from them.
	rows int
	// offset is the plan position of steps[0]: a triggered build's remainder
	// counts from 0 again, and a get after a put names its put by plan step.
	offset           int
	parentHash       string
	chainUnskippable bool
	// cellReuseOff is chainUnskippable or a volatile: step upstream: see withoutCellReuse.
	cellReuseOff bool

	// passes counts how many times the walk has recorded each step index, guard skips included: a resume replays the recorded passes in that order, and this is how it knows which one comes next.
	passes map[int]int
	// visits counts how many times each step index has executed this walk,
	// bounding a to:-driven backward loop. Per-walk, so each triggered build
	// (and each version under get: version: every) gets its own max_visits
	// budget.
	visits map[int]int
	// lastJump marks a step that routed back with its last visit spent, for a loop that may still end without it: the plan reaching it again is what exceeds max_visits.
	lastJump map[int]bool
}

// runSteps executes steps in order. A `get` step triggers the build of the
// version this run was created with — see runTriggeredBuild — and always
// terminates this loop, since it delegates the rest of the plan to it.
// Every other step is handled by runNonGetStep. Only a task or a block is
// looked up in skippable; whether its chain could be skipped at all is
// merkle.UncacheableReason's call.
func runSteps(ctx context.Context, w planWalk, steps []config.Step) error {
	w.index, w.visits, w.passes, w.lastJump = 0, map[int]int{}, map[int]int{}, map[int]bool{}

	// A manual index loop (not range) so a to: transition can set the next
	// index — forward to skip ahead, or backward to loop.
	for w.index < len(steps) {
		// Between steps, never during one: the step that was running has
		// finished and kept its work, and this decides only whether another
		// starts. See deadline.go.
		err := jobDeadlinePassed(ctx, w.jobName)
		if err != nil {
			return err
		}

		step := steps[w.index]

		if starts, err := w.startsBuild(ctx, step, steps); starts {
			return err
		}

		if step.Get != "" {
			done, err := w.fetchInPlace(ctx, step, steps)
			if done {
				w.forgetUnfinishedChains(ctx, err)

				return err
			}

			continue
		}

		done, err := w.runStep(ctx, step, steps)
		if done {
			w.forgetUnfinishedChains(ctx, err)

			return err
		}
	}

	// Once more after the last step. The check above runs BEFORE a step, so a
	// deadline that passed during the final one — or during a fan-out that
	// stopped admitting cells because of it — would otherwise never be looked
	// at again, and the job would report success having overrun.
	err := jobDeadlinePassed(ctx, w.jobName)
	if err != nil {
		return err
	}

	return recordChainSucceeded(ctx, w.stepRunner, w.parentHash, w.chainUnskippable)
}

// startsBuild opens the run's build at step when step is what starts one, and runs the rest of the plan inside it: the first get a check resolves, or an in_parallel: holding such a get when no get above it has. A get after a put fetches in place wherever it sits: no check chose its version, so it starts no build.
func (w *planWalk) startsBuild(ctx context.Context, step config.Step, steps []config.Step) (bool, error) {
	if !w.allowGetTrigger {
		return false, nil
	}

	if _, follows := putBindingFor(ctx, step); step.Get != "" && !follows {
		return true, w.triggerBuild(ctx, step, steps[w.index+1:])
	}

	if holdsCheckedGet(step, putRecordsFrom(ctx).bound()) {
		return true, w.buildFromBlock(ctx, steps[w.index:])
	}

	return false, nil
}

// forgetUnfinishedChains drops, once the walk has failed, every chain it could
// still have completed: those through parentHash, the last step that ran.
// Forgetting only the failed node is not enough — the index is keyed by a
// chain's LEAF, so a failure anywhere before the leaf would leave the older
// success standing for the next run to skip on.
func (w *planWalk) forgetUnfinishedChains(ctx context.Context, err error) {
	if err == nil {
		return
	}

	ctx = context.WithoutCancel(ctx)

	for _, chain := range w.chains {
		if len(chain) == 0 || (w.parentHash != "" && !slices.Contains(chain, w.parentHash)) {
			continue
		}

		bestEffort(ctx, "ForgetChain", w.st.ForgetChain(ctx, w.jobName, chain[len(chain)-1]))
	}
}

// runStep runs one non-get step through execution, routing
// and chain-unskippable folding, advancing the walk. It returns done=true to
// end the walk — with a nil error for a chain skip.
func (w *planWalk) runStep(ctx context.Context, step config.Step, steps []config.Step) (bool, error) {
	// A step this run already finished is skipped outright. This is narrower
	// than the merkle cache and answerable where the cache is not: an agent
	// step is never content-cacheable, but "this run already ran it" is a
	// fact, and re-running it would produce a DIFFERENT answer rather than
	// the reviewed one.
	//
	// It lives HERE, in the plan walk, and not in runNonGetStep — which the
	// concurrent block runners also call, with the enclosing BLOCK's index.
	// Recorded from there, one succeeding branch marked the whole block done,
	// and a resume skipped the block including the branch that had failed,
	// exiting 0 having re-attempted nothing.
	ctx = withPutStep(ctx, w.offset+w.index)

	res, resumed := w.skipCompleted(ctx, step)

	var err error

	if resumed {
		err = w.keepBlockGets(ctx, step)
	} else {
		keyed := shell.WithCommandKey(w.cellReuseContext(ctx), fmt.Sprintf("%s.%d.%d", w.build, w.index, w.passes[w.index]))
		res, err = runNonGetStep(withBranchGets(keyed, w), w.stepRunner, w.rows+w.index, step, w.skippable, w.parentHash)
	}

	if spendsVisit(res) {
		w.visits[w.index]++
	}

	outcome := recordableOutcome(ctx, res, err)

	// Under the step's own id, so the route note hangs on the row that made the decision rather than above the transcript.
	nextIndex, _, err, exhaustedErr := applyRouting(events.WithStepID(ctx, res.stepID), steps, w.index, step, res.disposition, res.verdict, err, w.visits, w.lastJump)
	if exhaustedErr != nil {
		return true, exhaustedErr
	}

	// Last, so a try: wrapper's to: has already routed on the real outcome and
	// the wrapper's hooks have already observed it.
	err = tolerateTryFailure(ctx, w.jobName, step, res.stepID, err)
	if err != nil {
		return true, err
	}

	// The plan carried on into it in declaration order; a route there was already refused.
	if w.lastJump[nextIndex] {
		return true, exhausted(steps[nextIndex], nil)
	}

	// After routing and toleration, which are what decide whether a failure was the end of this run or a pass the plan carried on from: recorded earlier, a to: failure route's step was re-run on resume.
	if !resumed {
		recordCompletedStep(ctx, w.st, w.build, w.index, w.passes[w.index], step, res.hash, outcome)
	}

	if res.disposition == stepChainSkipped {
		w.reportChainSkipped(ctx, res.nodeHash, w.index+1, steps[w.index+1:])

		return true, nil
	}

	// The note says which step made the chain uncacheable, so it is that step's, as the route note is.
	unskippable, err := foldStepUnskippable(events.WithStepID(ctx, res.stepID), w.cfg, step, w.chainUnskippable)
	if err != nil {
		return true, err
	}

	w.chainUnskippable = unskippable
	w.foldCellReuse(step)

	if res.hash != "" {
		w.parentHash = res.hash
	}

	w.index = nextIndex

	return false, nil
}

type branchGetsKey struct{}

// withBranchGets hands the walk to the in_parallel: branches under ctx, which are run by index with no walk of their own and need its input set to fetch a get.
func withBranchGets(ctx context.Context, w *planWalk) context.Context {
	return context.WithValue(ctx, branchGetsKey{}, w)
}

// fetchBranchGet fetches a get branch through the walk that reached its block.
func fetchBranchGet(ctx context.Context, step config.Step, blockHash string) error {
	w, ok := ctx.Value(branchGetsKey{}).(*planWalk)
	if !ok {
		return fmt.Errorf("get %q: an in_parallel: outside the plan cannot fetch", step.Get)
	}

	return w.fetchBranch(ctx, step, blockHash)
}

// cellReuseContext is ctx for the walk's next step: without cell reuse once the chain before it holds what its hash cannot see.
func (w *planWalk) cellReuseContext(ctx context.Context) context.Context {
	if w.cellReuseOff {
		return withoutCellReuse(ctx)
	}

	return ctx
}

// foldCellReuse turns cell reuse off for the rest of the walk once the chain is unskippable or step held a volatile: one.
func (w *planWalk) foldCellReuse(step config.Step) {
	w.cellReuseOff = w.cellReuseOff || w.chainUnskippable || holdsVolatile(step)
}

// skipCompleted skips a plan step a previous attempt of this run already
// finished. It reports whether it skipped, and the result that attempt left, for runStep to carry on from as though the step had just run.
func (w *planWalk) skipCompleted(ctx context.Context, step config.Step) (stepResult, bool) {
	resume := resumeFrom(ctx)

	w.passes[w.index]++

	finished, done := resume.alreadyDone(w.build, w.index, w.passes[w.index])
	if !done || resume == nil {
		return stepResult{}, false
	}

	name := finished.name

	notef(ctx, "skip: %s (already succeeded)", name)
	slog.InfoContext(ctx, "job.skip", "index", w.index, "build", w.build, "reason", "resume", "step", name)
	recordExecution(ctx, name)

	// ponytail: nothing links a run to a put's output, so a resumed run cannot
	// re-record it; the gate stays shut rather than opening on a guess. Only
	// a direct put: is detected, not one nested in a skipped block. Upgrade:
	// a run_outputs table (DDL + schemaVersion bump) read here.
	if step.Put != "" {
		warnf(ctx, "resume: put %s ran in an earlier attempt; its version is not recorded as passed for %s", step.Put, w.jobName)
		slog.WarnContext(ctx, "job.resume_put_unrecorded", "put", step.Put, "job", w.jobName)
	}

	return stepResult{hash: finished.hash, disposition: stepResumed, verdict: finished.outcome}, true
}

// spendsVisit reports whether res counts against max_visits. A cache hit
// counts for the same reason it advances parentHash: the step produced its
// result. (No cacheable step routes, so nothing reads this count today — but a
// visit that means "the plan moved through here" must not depend on whether
// the work was paid for twice.) A replayed pass counts when it recorded an
// outcome, so a loop resumes with the budget it had left rather than a fresh one.
func spendsVisit(res stepResult) bool {
	switch res.disposition {
	case stepRan, stepCacheHit:
		return true
	case stepResumed:
		return res.verdict != ""
	case stepChainSkipped, stepGuardSkipped:
		return false
	}

	return false
}

// recordableOutcome is the routing key a pass that executed produced, for its resume record; empty for a pass that executed nothing, which routes on nothing and spends no visit when replayed.
func recordableOutcome(ctx context.Context, res stepResult, err error) string {
	if res.disposition != stepRan && res.disposition != stepCacheHit {
		return ""
	}

	key, _ := outcomeKey(ctx, err, res.verdict)

	return key
}

// reportChainSkipped announces the steps a chain-skip swallowed. firstIndex is
// the plan index of the first of them, so each is published under the position
// it holds in the plan.
//
// They are published, not only printed: a transcript that shows the step where
// the cache hit and then simply STOPS reads as a truncated run. It only names
// steps from their config — it never resolves a get step's version or does any
// of the work runSteps is skipping, so it can't reintroduce the resource
// checks caching exists to avoid.
//
// Each carries the node it replayed, so a later failed run compared against
// this one still has a hash to compare — without it, running an unchanged job
// twice left every step past the skip point unmarkable. No step here sits
// behind a when: — a guard makes its chain unskippable — and hooks are never
// published from here, so a hash always names a step's own node.
func (w *planWalk) reportChainSkipped(ctx context.Context, skipped string, firstIndex int, steps []config.Step) {
	hashes := replayedHashes(w.chains, skipped, len(steps))

	for offset, step := range steps {
		name := eventStepName(step)
		if name == "" {
			continue
		}

		slog.InfoContext(ctx, "job.skip", "index", firstIndex+offset, "step", name, "reason", "chain")
		publishStepSkipped(ctx, w.jobName, firstIndex+offset, step, markStep(ctx), hashes[offset], skipReason(stepChainSkipped))
	}
}

// recordStepOutcome registers an agent step's decision under the name it is
// known by, so a later step that declared context: from: can be handed it.
func recordStepOutcome(ctx context.Context, step config.Step, out agentOutcome) {
	if out.verdict == "" {
		return
	}

	agent.RecordOutcome(ctx, executedStepName(step), agent.Upstream{Verdict: out.verdict, Note: out.note, Response: out.response})
}

// recordCompletedStep marks one pass of a plan step as one a resume will not repeat.
//
// Only a pass the plan carried on from: a failure that ended the run is exactly the one a resume must run again, while one a to: route or a try: consumed is recorded with that outcome so the resume carries on the same way.
// And on PLAN steps only — the concurrent block runners call runNonGetStep
// with the enclosing block's index, so recording from there marked a whole
// block done the moment any one branch succeeded.
func recordCompletedStep(ctx context.Context, st store.Runs, build string, i, visit int, step config.Step, hash, outcome string) {
	resume := resumeFrom(ctx)
	if resume == nil || capturesVar(step) {
		return
	}

	bestEffort(ctx, "RecordRunStep", st.RecordRunStep(context.WithoutCancel(ctx), resume.id, store.RunStep{BuildID: build, Index: i, Visit: visit, Name: executedStepName(step), Hash: hash, Outcome: outcome}))
}

// capturesVar reports whether step, or a step it runs, captures a ((.:name)) the plan reads after it: a value lives only in the attempt that captured it, so a resume runs such a step again rather than skip it. An ask: counts whatever it captures: run again, it finds the answer its row holds rather than asking. A matrix's captures end with it.
func capturesVar(step config.Step) bool {
	if len(step.Across) > 0 {
		return false
	}

	if step.LoadVar != "" || step.Ask != "" || (step.Try != nil && capturesVar(*step.Try)) {
		return true
	}

	return slices.ContainsFunc(merkle.ContainerBranches(step), capturesVar)
}

// runNonGetStep runs a non-get step and dispatches its hooks around the
// outcome. A skipped (merkle-cached) step fires no hooks — it did not run, so
// there is nothing for its observers to react to. When a green step is failed
// by its own on_success/ensure hook, its node is re-recorded with that
// outcome; the chain skip index needs nothing, since the failing walk forgets
// every chain through the step (forgetUnfinishedChains).
func runNonGetStep(ctx context.Context, r stepRunner, i int, step config.Step, skippable map[string]bool, parentHash string) (stepResult, error) {
	started := time.Now()

	mark := publishStepStarted(ctx, r.jobName, i, step)

	// Carried so the frames that hold a command's captured output can publish
	// it against the right step (see withStepIdentity). get steps never reach
	// here — they stamp their own inside get.go, where the get's identity can
	// be kept off the remainder of the plan it triggers.
	ctx = withStepIdentity(ctx, r.jobName, i, step)
	ctx = withStepLogger(ctx, i, step)

	// Every block kind reaches its children through this dispatch, so one
	// scope here is the whole display tree: an across:'s cells, a try:'s
	// wrapped step, an in_parallel:'s branches all report this step as their
	// container without any of those runners knowing the tree exists.
	ctx = withChildrenOf(ctx, mark)

	// And the same id where a package that cannot import this one can read
	// it: internal/agent stamps it on every turn of the conversation this
	// step is about to have.
	ctx = events.WithStepID(ctx, mark.id)

	ctx = withPendingHook(ctx, r.scope(stepLabel(i, step)), step.Hooks.OnPending)

	ctx, own := withOwnNode(ctx)

	res, err := dispatchNonGetStep(ctx, r, i, step, skippable, parentHash)

	if res.disposition == stepGuardSkipped {
		recordPutsSkipped(ctx, step)
	}

	// A step whose outputs were reused counts as executed, even though no
	// command or conversation ran: its artifacts are in place and the plan
	// continued exactly as if it had run, so a fixture's assert.execution must
	// read the same on a cold cache and a warm one. (A resume-skipped step
	// records itself for the same reason — see skipCompleted. A when: guard
	// and a chain skip do not, because there the step genuinely produced
	// nothing.)
	//
	// Recorded before hooks so a job's assert.execution reads
	// [step, its hooks...].
	if res.disposition == stepRan || res.disposition == stepCacheHit {
		recordStepExecution(ctx, step)
	}

	// A skip and a run are different events, not one event with a flag: the
	// whole point of the transcript is that a replayed step is visibly
	// distinct from a step that paid to execute.
	published := res.published()

	// A hook body's child names no node, because none was recorded: a hash
	// here would link its row to a node page that does not exist.
	if r.offChain() {
		published = ""
	}

	if res.disposition == stepRan {
		publishStepFinished(ctx, r.jobName, i, step, mark, published, started, err)
	} else {
		publishStepSkipped(ctx, r.jobName, i, step, mark, published, res.skipText())
	}

	res.stepID = mark.id

	// Neither kind of skip fires hooks: the step did not run, so it has no
	// outcome for its observers to react to.
	if res.disposition != stepRan || step.Hooks.Empty() {
		return res, err
	}

	final := runHooks(ctx, r.scope(stepLabel(i, step)), step.Hooks, err)
	if err == nil && final != nil {
		own.failedBy(ctx, r, final)

		return stepResult{verdict: res.verdict, note: res.note, stepID: mark.id}, final
	}

	return res, final
}

// runsInPlace is the runner of a kind that never fans out over across:, nil for the rest, which are dispatched once across: has had its say.
func runsInPlace(kind config.StepKind) func(context.Context, stepRunner, int, config.Step, string) (stepResult, error) {
	switch kind {
	case config.StepKindLoadVar:
		return runLoadVarStep
	case config.StepKindApproval:
		return runApprovalStep
	case config.StepKindAsk:
		return runAskStep
	case config.StepKindGet, config.StepKindTask, config.StepKindPut, config.StepKindAgent, config.StepKindTry,
		config.StepKindInParallel, config.StepKindRace, config.StepKindEnsemble, config.StepKindDo:
	}

	return nil
}

// dispatchNonGetStep dispatches a non-get step — the kinds that, unlike get,
// run in place and return a single new parentHash rather than delegating the
// remainder of the plan. It first evaluates the step's when: guard (see
// evaluateStepGuard): a false guard skips only this step. stepChainSkipped is
// only ever returned for a cache-matched task or block; which steps can never
// be chain-skipped is merkle.UncacheableReason's call.
func dispatchNonGetStep(ctx context.Context, r stepRunner, i int, step config.Step, skippable map[string]bool, parentHash string) (stepResult, error) {
	ctx, step, err := resolveStepImage(ctx, r.cfg, r.jobName, step)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d: %w", i, err)
	}

	shouldRun, said, err := evaluateStepGuard(ctx, r.cfg, step, r.bw)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (when): %w", i, err)
	}

	if !shouldRun {
		slog.InfoContext(ctx, "job.skip", "reason", "when", "step", executedStepName(step), "said", said)
		r.cfg.EachMade(step, r.bw.NoteSkipped)

		return stepResult{hash: parentHash, disposition: stepGuardSkipped, guardSaid: said}, nil
	}

	ctx, step, err = renderForRun(ctx, r, step)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d: %w", i, err)
	}

	kind, ok := step.Kind()

	if run := runsInPlace(kind); run != nil {
		return run(ctx, r, i, step, parentHash)
	}

	// across: is a MODIFIER, not a kind: the step it sits on is still a task
	// (or a put, or an agent), it just runs once per combination. Checking it
	// before dispatching on the kind is what keeps it off Step.Kind()'s table,
	// where it would read as a second kind on every step that uses it.
	if len(step.Across) > 0 {
		return runAcrossStep(ctx, r, i, step, parentHash)
	}

	if !ok {
		return stepResult{}, unrecognizedStep(i)
	}

	return dispatchByKind(ctx, r, kind, i, step, skippable, parentHash)
}

// renderForRun substitutes what the run captured into a step before anything
// hashes or executes it, since a captured value changes what the step runs. A
// get's facts are only known once the run is under way, so no earlier run's
// result may stand in for a step reading them. An image a value named is
// checked once it is known.
func renderForRun(ctx context.Context, r stepRunner, step config.Step) (context.Context, config.Step, error) {
	step, readsFacts, err := renderStepVars(ctx, step)
	if err != nil {
		return ctx, step, err
	}

	if readsFacts {
		ctx = withoutReuse(ctx)
	}

	return ctx, step, refuseRenderedArtifactImage(r.cfg, r.jobName, step)
}

// dispatchByKind routes a resolved non-get step to its runner. Split from the
// guard evaluation above purely to stay inside the complexity budget; the
// kinds it handles are the whole non-get set, which `exhaustive` enforces.
func dispatchByKind(
	ctx context.Context, r stepRunner, kind config.StepKind, i int, step config.Step,
	skippable map[string]bool, parentHash string,
) (stepResult, error) {
	switch kind { //nolint:exhaustive // default covers config.StepKindGet — this is only called for non-get steps
	case config.StepKindTask:
		return runTaskStep(ctx, r, i, step, skippable, parentHash)
	case config.StepKindPut:
		return runPutStep(ctx, r, i, step, parentHash)
	case config.StepKindAgent:
		return runAgentStep(ctx, r, i, step, parentHash)
	default:
		return dispatchContainerKind(ctx, r, kind, i, step, skippable, parentHash)
	}
}

// runAgentStep runs an agent step and registers what it decided, for any later
// step that declared context: { from: { <this step>: ... } }. The decision is
// recorded even when the run failed: a later visit of a revise loop reads the
// verdict that sent it back, and a failed step simply has no verdict.
func runAgentStep(ctx context.Context, r stepRunner, i int, step config.Step, parentHash string) (stepResult, error) {
	out, err := executeAgentStep(ctx, r, i, step, parentHash)

	recordStepOutcome(ctx, step, out)

	res := stepResult{hash: out.hash, nodeHash: out.hash, verdict: out.verdict, note: out.note}
	if err != nil {
		res.hash = ""

		return res, fmt.Errorf("agent step: %w", err)
	}

	if out.cached {
		res.disposition = stepCacheHit
	}

	return res, nil
}

// dispatchContainerKind dispatches the block kinds — the ones that run other
// steps rather than doing work themselves. Split from dispatchByKind so
// neither switch has to carry both halves.
func dispatchContainerKind(
	ctx context.Context, r stepRunner, kind config.StepKind, i int, step config.Step,
	skippable map[string]bool, parentHash string,
) (stepResult, error) {
	// ContainerNode reads any other kind as in_parallel: and would dereference its missing block.
	if kind == config.StepKindGet {
		return stepResult{}, unrecognizedStep(i)
	}

	node, err := merkle.ContainerNode(r.cfg, step, kind, i, parentHash)
	if err != nil {
		return stepResult{}, err //nolint:wrapcheck // ContainerNode already names the step and its kind
	}

	// A block whose branches are all cacheable is a chain node like a task,
	// and a chain through it that already succeeded is skipped from here.
	if skippable[node.Hash] {
		slog.InfoContext(ctx, "job.skip", "kind", kind, "reason", "cached", "hash", node.Hash)

		return stepResult{hash: parentHash, nodeHash: node.Hash, disposition: stepChainSkipped}, nil
	}

	// The plan's node leaves most blocks unnamed; the recorded one names the step as executed.
	node.Resource = executedStepName(step)

	switch kind { //nolint:exhaustive // the leaf kinds are handled by dispatchByKind; default catches config.StepKindGet, which never reaches here
	case config.StepKindTry:
		return runTryStep(ctx, r, i, step, node)
	case config.StepKindInParallel:
		return runParallelStep(ctx, r, i, step, node)
	case config.StepKindDo:
		return runDoStep(ctx, r, i, step, node)
	case config.StepKindRace:
		return runRaceStep(ctx, r, i, step, node)
	case config.StepKindEnsemble:
		return runEnsembleStep(ctx, r, i, step, node)
	default: // config.StepKindGet — dispatchNonGetStep is only called for non-get steps
		return stepResult{}, unrecognizedStep(i)
	}
}

func unrecognizedStep(i int) error {
	return fmt.Errorf("step %d: unrecognized step kind", i)
}
