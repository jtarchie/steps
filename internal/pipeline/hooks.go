package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jtarchie/steps/internal/agent"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/shell"
)

// hookGracePeriod bounds how long on_abort and ensure hooks may run after the
// job's context has already been canceled (a SIGINT/SIGTERM mid-run): they run
// detached from the canceled context — the same context.WithoutCancel idiom
// internal/trigger uses to finalize an interrupted job — but not forever.
const hookGracePeriod = 60 * time.Second

// hookScope is the context one set of hooks runs in: the config to resolve
// against, the job name, a human-readable label for logging (e.g.
// `job "deploy"` or `step 2 (task "build")`), and the build workspace hook
// steps materialize into.
type hookScope struct {
	stepRunner

	label string
}

// runHooks dispatches the Concourse-style hooks around a guarded outcome:
// on_success/on_failure/on_error/on_abort/ensure, matching Concourse's five
// hook step modifiers and their firing conditions exactly — see
// docs/conformance.md, TestRunHooksRouting and TestRunHooksAbortGracePeriod
// in hooks_test.go, and concourse-ci.org/docs/steps/ ("Hooks"/modifier
// pages).
// baseErr is the guarded work's own result (nil = success). It classifies
// baseErr once (against the job context), runs the single matching on_* hook,
// then always runs ensure last. Hooks are observers: a non-nil baseErr is
// returned unchanged and any hook's own failure is only logged. On a green
// outcome, a failing on_success or ensure hook becomes the returned error
// (on_success wins over ensure), so a broken notification or cleanup can't
// leave a build falsely green.
func runHooks(ctx context.Context, scope hookScope, hooks config.Hooks, baseErr error) error {
	if hooks.Empty() {
		return baseErr
	}

	var promoted error

	switch outcome.Classify(ctx, baseErr) {
	case outcome.Succeeded:
		promoted = runMatchedHook(ctx, scope, "on_success", hooks.OnSuccess)
	case outcome.Failed:
		logIfHookFailed(ctx, scope, "on_failure", runMatchedHook(ctx, scope, "on_failure", hooks.OnFailure))
	case outcome.Errored:
		logIfHookFailed(ctx, scope, "on_error", runMatchedHook(ctx, scope, "on_error", hooks.OnError))
	case outcome.Aborted:
		logIfHookFailed(ctx, scope, "on_abort", runMatchedHook(ctx, scope, "on_abort", hooks.OnAbort))
	}

	ensureErr := runMatchedHook(ctx, scope, "ensure", hooks.Ensure)

	// The guarded work's own failure always wins and is returned unchanged;
	// ensure's failure on that path is only logged. On a green outcome,
	// on_success's failure takes precedence over ensure's.
	if baseErr != nil {
		logIfHookFailed(ctx, scope, "ensure", ensureErr)

		return baseErr
	}

	if promoted != nil {
		logIfHookFailed(ctx, scope, "ensure", ensureErr)

		return promoted
	}

	return ensureErr
}

// runMatchedHook runs one hook step (a no-op for a nil hook), returning its
// outcome. It detaches a grace context when the job context is already
// canceled so on_abort/ensure still run to completion, then recurses so the
// hook's own hooks observe the hook's outcome.
func runMatchedHook(ctx context.Context, scope hookScope, name string, step *config.Step) error {
	if step == nil {
		return nil
	}

	hookCtx := ctx

	if ctx.Err() != nil {
		var cancel context.CancelFunc

		hookCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), hookGracePeriod)
		defer cancel()
	}

	// A hook gets a row of its own in the run's transcript: its own step id,
	// parented on the step or job it guards, with its output, notes and any
	// agent turns hung there. Without one, a step hook's output read as the
	// step printing it, and a job hook's opened a nameless row nothing ever
	// closed. The identity is re-tagged for the same reason the logger is:
	// without it a hook inherits the enclosing step's plan position (or, on a
	// job-level hook, no job at all) and publishes a fix agent's conversation
	// there. The row lives only in the event log — no node, no job_run.
	rowName := hookRowName(name, *step)

	hookCtx = withPutStep(hookCtx, -1)
	hookCtx = withHookLogger(hookCtx, scope.label, name, *step)
	hookCtx = withHookIdentity(hookCtx, scope.jobName, rowName)
	slog.DebugContext(hookCtx, "job.hook")

	started := time.Now()
	mark := publishHookStarted(hookCtx, scope.jobName, rowName)

	// The step id is set even when it is 0, so the enclosing step's is never
	// inherited.
	hookCtx = events.WithStepID(withChildrenOf(hookCtx, mark), mark.id)

	// Built BEFORE the body runs, and handed to it. The label is the identity
	// a placement is recorded under, and a hook has no node hash to be keyed
	// on instead — so the enclosing step's label made an on_failure: and an
	// ensure: on one step the same key, the second upserting over the first.
	// Two machines were acquired and billed and one of them vanished from the
	// record, silently, because an upsert is a success.
	nested := scope.scope(fmt.Sprintf("%s (%s hook)", scope.label, name))

	hookErr := runResolvedHookStep(hookCtx, nested, *step)

	publishHookFinished(hookCtx, scope.jobName, rowName, *step, mark, started, hookErr)

	return runHooks(hookCtx, nested, step.Hooks, hookErr)
}

// runResolvedHookStep is runHookStep under the image resolveStepImage gives
// it: a step's hook runs inside the build, so it may run in a fetched image.
func runResolvedHookStep(ctx context.Context, scope hookScope, step config.Step) error {
	ctx, step, err := resolveStepImage(ctx, scope.cfg, scope.jobName, step)
	if err != nil {
		return err
	}

	// validateVars lets a hook reference a capture; without this it got the literal ((.:name)). A hook is never reused, so whether it read a get's facts does not matter.
	step, _, err = renderStepVars(ctx, step)
	if err != nil {
		return err
	}

	return runHookStep(ctx, scope, step)
}

// runHookStep executes one hook step body with NO merkle hashing and NO store
// recording (the same no-record contract as a task's fix: agent): the
// enclosing step or job records the aggregate outcome. A leaf runs here; a
// block, or a matrix, runs through runHookBlock.
func runHookStep(ctx context.Context, scope hookScope, step config.Step) error {
	ctx = shell.WithoutCommandKey(ctx)

	shouldRun, _, err := evaluateStepGuard(ctx, scope.cfg, step, scope.bw)
	if err != nil {
		return fmt.Errorf("when: %w", err)
	}

	if !shouldRun {
		slog.InfoContext(ctx, "job.skip", "reason", "when", "step", executedStepName(step))

		return nil
	}

	return runUnguardedHookStep(ctx, scope, step)
}

func runUnguardedHookStep(ctx context.Context, scope hookScope, step config.Step) error {
	if len(step.Across) > 0 {
		return runHookBlock(ctx, scope, step, "")
	}

	recordStepExecution(ctx, step)

	kind, ok := step.Kind()
	if !ok {
		return errors.New("unrecognized hook step")
	}

	switch kind {
	case config.StepKindTask:
		return runHookTask(ctx, scope, step)
	case config.StepKindPut:
		return runHookPut(ctx, scope, step)
	case config.StepKindAgent:
		return runHookAgent(ctx, scope, step)
	case config.StepKindTry:
		// A try: hook body tolerates its own failure, exactly as it does in a
		// plan. Without the toleration a `ensure: {try: {put: notify}}` — the
		// use docs/control-flow.md advertises — still turned a green build red
		// via runHooks' promotion of a failed on_success/ensure hook.
		// Resolved and rendered here: the wrapper carries no fields, the step it wraps does.
		return tolerateTryFailure(ctx, scope.jobName, step, 0, runResolvedHookStep(ctx, scope, *step.Try))
	case config.StepKindDo, config.StepKindInParallel, config.StepKindRace, config.StepKindEnsemble:
		return runHookBlock(ctx, scope, step, kind)
	case config.StepKindGet, config.StepKindLoadVar, config.StepKindApproval, config.StepKindAsk:
		// Refused at LoadConfig (config's hookBodyRefusal).
		return fmt.Errorf("%s: is not valid in a hook", kind)
	}

	return nil
}

func runHookTask(ctx context.Context, scope hookScope, step config.Step) error {
	rt, err := scope.cfg.ResolveTask(step)
	if err != nil {
		return fmt.Errorf("task %q: %w", step.Task, err)
	}

	// A hook carrying tags: acquires a machine like any other placed step
	// — on an aws://launch/ worker it launches and bills an instance — and
	// this is the one place an operator would least expect one to be
	// running. Keyed on the scope's label rather than a node hash, because
	// a hook has no node: it must never be skipped for having succeeded
	// before, so it is deliberately outside the merkle chain.
	ctx, placed := withPlacementSink(ctx)

	err = executeTask(ctx, scope.cfg, step, rt, scope.bw, scope.st)

	recordPlacement(ctx, scope.stepRunner, placed, 0, placedStep{name: executedStepName(step), slot: scope.label, node: ""})

	return err
}

func runHookPut(ctx context.Context, scope hookScope, step config.Step) error {
	// Recorded on the same terms as a task hook, keyed on the scope's
	// label because a hook has no node.
	ctx, placed := withPlacementSink(ctx)

	result, facts, err := executePut(ctx, scope.cfg, step, scope.bw)

	recordPlacement(ctx, scope.stepRunner, placed, 0, placedStep{name: step.Put, slot: scope.label, node: ""})

	if err == nil {
		recordPutVersion(ctx, scope.st, step, result, facts, scope.cfg.VersionHistoryLimit())
	}

	return err
}

func runHookAgent(ctx context.Context, scope hookScope, step config.Step) error {
	ctx, placed := withPlacementSink(ctx)

	err := agent.RunHook(ctx, scope.cfg, scope.jobName, step, scope.bw, scope.st, placedAgentRunner(step, agentDeferrable(step)))
	if err == nil {
		err = holdWatchedOutputs(ctx, scope.bw, step.Outputs)
	}

	recordPlacement(ctx, scope.stepRunner, placed, 0, placedStep{name: executedStepName(step), slot: scope.label, node: ""})

	if err != nil {
		return fmt.Errorf("agent hook: %w", err)
	}

	return nil
}

// hookStepIndex is the plan position a hook body's children publish under:
// none, the -1 the hook's own row carries.
const hookStepIndex = -1

// runHookBlock runs a block (or matrix) hook body through the plan's own
// runners, so order, fail_fast, a race's winner, an ensemble's vote and a
// matrix's cells all mean what they mean in a plan. The runner's store is
// swapped for one that keeps the body off the merkle chain (offChainStore).
// The children publish rows of their own under the hook's row, and keep
// their own hooks.
func runHookBlock(ctx context.Context, scope hookScope, step config.Step, kind config.StepKind) error {
	r := scope.stepRunner
	r.st = offChainStore{Store: r.st, slot: scope.label}

	if len(step.Across) > 0 {
		_, err := runAcrossStep(ctx, r, hookStepIndex, step, "")

		return err
	}

	_, err := dispatchContainerKind(ctx, r, kind, hookStepIndex, step, nil, "")

	return err
}

func logIfHookFailed(ctx context.Context, scope hookScope, name string, err error) {
	if err != nil {
		slog.WarnContext(ctx, "job.hook.failed", "scope", scope.label, "hook", name, "error", err.Error())
	}
}

// executedStepName is the bare name of whatever a task/agent/put step ran,
// recorded into the execution log for a job's assert.execution. get steps
// record their resource name separately (see runTriggeredBuild).
func executedStepName(step config.Step) string {
	// Mirrors config.stepName: a computed Label is the step's identity when it
	// has one, so a matrix cell is reported and recorded under the name it is
	// known by rather than the one it resolves through.
	if step.Label != "" {
		return step.Label
	}

	kind, ok := step.Kind()
	if !ok {
		return ""
	}

	switch kind { //nolint:exhaustive // default covers config.StepKindGet, which records its resource name separately
	case config.StepKindTask:
		return step.Task
	case config.StepKindAgent:
		return step.Agent
	case config.StepKindPut:
		return step.Put
	case config.StepKindLoadVar:
		// The var it captures IS its name. Without this the step recorded an
		// empty string, which put a bare "" in the middle of every
		// assert.execution covering a job that loads a var — unwritable as a
		// fixture, and indistinguishable from a step that recorded nothing.
		return step.LoadVar
	case config.StepKindAsk:
		return step.Ask
	case config.StepKindTry:
		return executedStepName(*step.Try)
	default:
		// Every remaining kind is unnamed by construction: a get records its
		// resource name separately, an approval has only a message, and the
		// container kinds never reach here (recordStepExecution returns
		// early — their children record themselves).
		return ""
	}
}

// stepLabel builds a hook scope's label for a plan step.
func stepLabel(i int, step config.Step) string {
	kind, _ := step.Kind()

	switch kind { //nolint:exhaustive // default covers config.StepKindTask and a malformed step alike, both labeled as a task as before
	case config.StepKindGet:
		return fmt.Sprintf("step %d (get %q)", i, step.Get)
	case config.StepKindPut:
		return fmt.Sprintf("step %d (put %q)", i, step.Put)
	case config.StepKindAgent:
		return fmt.Sprintf("step %d (agent %q)", i, step.Agent)
	case config.StepKindTry:
		return fmt.Sprintf("step %d (try %q)", i, executedStepName(*step.Try))
	default: // config.StepKindTask, or a malformed step — label as a task, as before
		return fmt.Sprintf("step %d (task %q)", i, step.Task)
	}
}
