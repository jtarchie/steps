package pipeline

// task: — running a command, with the assert:/fix: variants of "did it work".

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/agent"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/merkle"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/retry"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/venue"
	"github.com/jtarchie/steps/internal/workspace"
)

// runTaskStep hashes step against parentHash and, unless that hash is
// skippable, runs it.
func runTaskStep(ctx context.Context, r stepRunner, i int, step config.Step, skippable map[string]bool, parentHash string) (stepResult, error) {
	rt, err := r.cfg.ResolveTask(step)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d: %w", i, err)
	}

	content, err := merkle.TaskNodeContent(r.cfg, step, rt)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (task %q): %w", i, rt.Name, err)
	}

	hash, err := merkle.HashNode(merkle.NodeKindTask, content, parentHash)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (task %q): %w", i, rt.Name, err)
	}

	if skippable[hash] {
		slog.InfoContext(ctx, "job.skip", "task", rt.Name, "reason", "cached", "hash", hash)

		return stepResult{hash: parentHash, nodeHash: hash, disposition: stepChainSkipped}, nil
	}

	slog.DebugContext(ctx, "job.step", "task", rt.Name, "command", redact.Command(rt.Run))

	// The name the step is KNOWN by, which for an across: cell is its labelled
	// identity rather than the task it resolves through — so the run line, the
	// recorded node, and the skip line on the next run all say the same thing.
	name := executedStepName(step)

	node := merkle.Node{Hash: hash, ParentHash: parentHash, Kind: merkle.NodeKindTask, StepIndex: i, Resource: name, Content: content}

	req, err := taskCacheRequest(content, step, rt)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (task %q): %w", i, rt.Name, err)
	}

	cached, err := reuseStep(ctx, r, step, req, node)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (task %q): %w", i, rt.Name, err)
	}

	if cached.Hit {
		return stepResult{hash: hash, nodeHash: hash, disposition: stepCacheHit}, nil
	}

	res, err := runPlaced(ctx, r, node, name, noResult(func(ctx context.Context) error {
		err := executeTask(ctx, r.cfg, step, rt, r.bw, r.st)
		if err != nil {
			return fmt.Errorf("step %d (task %q): %w", i, rt.Name, err)
		}

		return nil
	}))
	if err != nil {
		return res, err
	}

	// After the node is recorded, so a run that could not record its own
	// outcome does not leave behind an entry claiming the work is done.
	workspace.SaveStepCache(ctx, r.bw, cached.Key, req)

	return res, nil
}

// executeTask materializes a task's (isolated or shared) working directory,
// runs its command with retries and timeout, and captures its declared
// outputs — with no merkle/store recording. Shared by runTaskStep (which
// records the aggregate outcome) and hook execution (where the enclosing
// step/job records it).
func executeTask(
	ctx context.Context, cfg *config.Config, step config.Step,
	rt config.ResolvedTask, bw workspace.BuildWorkspace, st agent.StepStore,
) error {
	// A cell of a collecting matrix captures each output under its own
	// coordinates (findings -> findings/alpha) instead of the plain name, so
	// N cells share one declared artifact without clobbering each other. An
	// ordinary step passes its mapping through unchanged.
	outputMapping := config.CollectedOutputMapping(rt.Outputs, rt.OutputMapping, step.OutputSubdir)

	space, remote, err := placedTaskSpace(ctx, bw, step, rt, outputMapping)
	if err != nil {
		return fmt.Errorf("task %q: %w", rt.Name, err)
	}
	defer workspace.CloseSpace(space, rt.Name)
	defer attachTaskCaches(ctx, bw, step, space, rt)()

	// A shell command cannot be handed a synthetic tool result, so a task that
	// declared context: from: gets each demanded decision as a file it can
	// read (config.UpstreamPath). Written before the command runs, and only
	// for senders that have actually run.
	err = deliverUpstreamFiles(ctx, space.Dir(), step)
	if err != nil {
		return fmt.Errorf("task %q: %w", rt.Name, err)
	}

	// The venue retry wraps the attempts: loop rather than sitting inside it:
	// a worker reclaimed underneath the step is re-placed on a fresh machine
	// with the author's attempts: budget untouched. A new runner per venue
	// attempt, because the machine is a different one.
	// The budget the author was promised: attempts: x timeout:, exactly as
	// docs/attempts-timeout.md states it. Re-placement must not multiply a
	// step's wall clock behind their back, so it bounds every venue attempt
	// together rather than being re-granted per machine.
	budget, err := stepBudget(step, rt.Timeout)
	if err != nil {
		return fmt.Errorf("task %q: %w", rt.Name, err)
	}

	// What the worker kept of the outputs, read off the runner that finished
	// the step and recorded AFTER Capture: a capture supersedes any record a
	// worker held under the name, and the hold then replaces the local copy.
	var (
		held   map[string]string
		holder string
	)

	err = withVenueRetry(ctx, step, budget, func(ctx context.Context) (venue.Worker, error) {
		// One runner for every attempt, not one per attempt. A retry is a
		// second go at the SAME workspace: locally that falls out of the
		// directory simply persisting, but a venue session owns a remote
		// scratch and uploads the tree when it opens, so a per-attempt
		// session would re-upload the ORIGINAL tree and lose whatever the
		// last attempt wrote outside its declared outputs. A task that marks
		// progress on disk to skip work it has already done would then pass
		// here and loop forever on a worker.
		ctx, dialed, runner, runnerErr := placedTaskRunner(ctx, step, rt, space, remote)
		if runnerErr != nil {
			return dialed, runnerErr
		}

		defer shell.CloseRunner(runner, rt.Name)

		// After the attempts, whatever they decided: a step that SUCCEEDED on
		// a machine being reclaimed still leaves a lease bound to it, and the
		// next step on the tag would open a session against a host that is
		// about to die.
		defer releaseIfReclaimed(ctx, step, runner, dialed)

		// After the attempts too, and for the same reason: a session dials
		// lazily and counts bytes as it goes, so the facts about the machine
		// are only whole once the step is finished with it.
		defer notePlacement(ctx, runner)

		clearReports := betweenAttempts(runner, step.TestReports)

		runErr := retryWithTimeout(ctx, step.Attempts, rt.Timeout, func(attempt, total int) {
			events.AttemptNote(ctx, fmt.Sprintf("task: %s (attempt %d/%d)", executedStepName(step), attempt, total), attempt, total)
			slog.InfoContext(ctx, "job.task.attempt", "task", executedStepName(step), "attempt", attempt, "total_attempts", total)
		}, func(attemptCtx context.Context) error {
			clearReports(attemptCtx)

			err := runTaskCommand(attemptCtx, cfg, runner, rt, space.Dir(), st)

			// Before the runner closes: a placed step's reports never come home with its outputs, so only its open session can still reach them.
			readTestReports(attemptCtx, runner, step.TestReports, err)

			// An eviction ends the attempts loop rather than spending it. The
			// machine is gone: every remaining attempt would redial a dead
			// host, print a "(attempt N/M)" line for it, and bill the author
			// for a flakiness that is not theirs — which is the whole thing
			// the venue retry exists to prevent.
			if endsAttempts(ctx, step, err) {
				return retry.Stop(err)
			}

			return err
		})
		if runErr != nil {
			return dialed, runErr
		}

		held, holder, _ = venue.HeldOf(runner)

		return dialed, nil
	})
	if err != nil {
		return fmt.Errorf("task %q: %w", rt.Name, err)
	}

	err = captureHeld(ctx, space.Capture)
	if err != nil {
		return fmt.Errorf("task %q: %w", rt.Name, err)
	}

	err = holdRemoteOutputs(ctx, bw, rt.Outputs, outputMapping, held, holder)
	if err != nil {
		return fmt.Errorf("task %q: %w", rt.Name, err)
	}

	return nil
}

// stepBudget is the total wall clock a step was promised: its timeout: once
// per attempt it was granted. Zero means unbounded, as an absent timeout:
// always has.
func stepBudget(step config.Step, timeout string) (time.Duration, error) {
	parsed, err := config.ParseTimeout(timeout)
	if err != nil {
		return 0, err //nolint:wrapcheck // the caller names the step
	}

	if parsed <= 0 {
		return 0, nil
	}

	return parsed * time.Duration(max(config.AttemptCount(step.Attempts), 1)), nil
}

// taskRunner builds the runner a task's attempts share, reporting which
// machine it dials so an eviction can name what to forget.
func taskRunner(ctx context.Context, step config.Step, rt config.ResolvedTask, space workspace.StepSpace, remote map[string]shell.RemoteInput) (venue.Worker, shell.Runner, error) {
	workspaceDir := space.Dir()

	// Fetch is the step's declared outputs: what a worker sends back after
	// every command, so the local tree matches before an assert: reads it.
	worker, err := workerFor(ctx, step)
	if err != nil {
		// Bare: both of this function's error sites are already prefixed by
		// its caller, and wrapping here produced `task "x": task "x": ...`.
		return venue.Worker{}, nil, err
	}

	runner, err := newRunner(worker, withIsolation(shell.RunnerSpec{Image: rt.Image, Cwd: workspaceDir, Workdir: shell.BuildDir(step.Task), Env: rt.Env,
		WorkerTag: placementTag(step), Fetch: rt.Outputs, ReusedWarm: reusedWarm(ctx, step, worker), Reached: reachedHook(ctx, step),
		// Untagged too: an image: step runs on the implicit local: worker, and whatever reads an output on this machine pulls it home then (steps#259).
		DeferFetch:   deferrable(step, rt),
		RemoteInputs: remote,
		InputDigests: inputDigests(space),
		Caches:       taskCacheKeys(ctx, step.Task, rt.Caches),
		CacheTTLs:    taskCacheTTLs(ctx, step.Task, rt.Caches),
		// The same postmortem, on the machine that actually ran the step: a
		// worker's scratch is the remote half of the step directory, and a
		// flag whose whole purpose is having the files afterwards would stop
		// at the machine boundary without this. Asked of the workspace rather
		// than read from the flag, because the workspace is what actually
		// decided whether this step's directory survives.
		Keep: workspace.Kept(space)}, rt.Isolation()))
	if err != nil {
		return worker, nil, fmt.Errorf("task %q: %w", rt.Name, err)
	}

	return worker, runner.WithLabel(rt.Name), nil
}

// placedTaskRunner resolves the step's secrets after placement and before the first command: a short-lived credential should not age through a spot launch, and the run's memo makes a re-placement reuse the value rather than prompt again.
func placedTaskRunner(ctx context.Context, step config.Step, rt config.ResolvedTask, space workspace.StepSpace, remote map[string]shell.RemoteInput) (context.Context, venue.Worker, shell.Runner, error) {
	dialed, runner, err := taskRunner(ctx, step, rt, space, remote)
	if err != nil {
		return ctx, dialed, nil, err
	}

	ctx = shell.WithParamEnv(ctx, rt.Params)

	ctx, err = withStepSecrets(ctx, rt.Secrets)
	if err != nil {
		shell.CloseRunner(runner, rt.Name)

		return ctx, dialed, nil, fmt.Errorf("task %q: %w", rt.Name, err)
	}

	return ctx, dialed, runner, nil
}

// runTaskCommand runs a task's run: command. Without an assert: or fix:, it
// streams output live and any nonzero exit is a hard failure.
func runTaskCommand(
	ctx context.Context, cfg *config.Config, runner shell.Runner,
	rt config.ResolvedTask, workspaceDir string, st agent.StepStore,
) error {
	switch {
	case rt.Fix != nil:
		return runFixTask(ctx, cfg, runner, rt, workspaceDir, st)
	case rt.Assert != nil:
		return runAssertedTask(ctx, runner, rt, workspaceDir)
	}

	// Recorded whether or not the command succeeds: a failing step is the one whose output is wanted, and the error below is "command %q failed: exit status N" with no trace of what it said on its way out.
	ctx, recorder := recordTaskOutput(ctx, rt.Name)
	err := shell.RunReattachable(ctx, runner.WithLabel(""), rt.Run)
	recorder.finish(ctx)

	if err != nil {
		return fmt.Errorf("task %q: %w", rt.Name, classifyRunError(ctx, err))
	}

	return nil
}

// classifyRunError decides what a failed command means. A canceled context
// (job abort) or per-attempt timeout propagates as-is; only a genuine nonzero
// exit is a task-level Failure. Order matters: a killed process is also an
// *exec.ExitError, so it would otherwise be misread as a real failure.
func classifyRunError(ctx context.Context, err error) error {
	cancelErr := shell.CanceledError(ctx)
	if cancelErr != nil {
		return cancelErr //nolint:wrapcheck // the caller names the task; this only classifies
	}

	// Before the exit check: a reclaimed worker signals the command, which
	// reports as an exit, and reading that as the step's own verdict fired
	// on_failure for a machine the cloud took away. Classified as
	// infrastructure once the venue retry has given up on re-placing it.
	if errors.Is(err, venue.ErrEvicted) {
		return err
	}

	if shell.IsExitError(err) {
		return outcome.Fail(err) //nolint:wrapcheck // Fail only marks the classification
	}

	return err
}

// runFixTask runs a task with a fix: agent: capture the output, and when the
// run misses the step's own success criteria invoke the fix agent (seeded
// with that verdict and output, and given the task itself as a rerun tool),
// then re-run the command once and judge that. A run that already passes
// never constructs the agent.
//
// The trigger and the verdict are the same question — taskVerdict — asked
// before and after the repair. Asking the first one with a different rule is
// what let a declared fix: bind nothing: gated on the exit code alone, a task
// whose assert: was the real criterion got repaired when it had already
// passed (and went red when the repair worked), and got no repair at all when
// it failed while exiting 0.
func runFixTask(
	ctx context.Context, cfg *config.Config, runner shell.Runner,
	rt config.ResolvedTask, workspaceDir string, st agent.StepStore,
) error {
	stdout, stderr, exitCode, err := runCaptured(ctx, runner, rt)
	if err != nil {
		return err
	}

	failure := taskVerdict(rt, stdout, exitCode, workspaceDir)
	if failure == nil {
		return finishTask(rt, stdout, exitCode, workspaceDir, "")
	}

	notef(ctx, "task %q failed (%s); invoking fix agent %q", rt.Name, failure, rt.Fix.Agent)

	// The fix agent is a dispatch point like any other, so it records — without
	// this a job's assert.execution reads [check] whether the fix ran or the
	// task passed first try, which is the one difference a fix: fixture exists
	// to pin. It lands BEFORE the task's own entry because entries are recorded
	// as each thing completes and the fix agent finishes inside the task step,
	// the same ordering that puts a step ahead of its hooks.
	recordExecution(ctx, rt.Fix.Agent)

	// The step that invoked it, so the fix conversation's own turns and tool
	// calls publish under it rather than nowhere (see agent.RunFix).
	jobName, stepIndex := currentStepRef(ctx)

	// Without the task's secrets: nobody granted them to the fix agent, and every tool it runs (its rerun of the task included) reads the context's env, prints into its transcript and answers to the model.
	fixCtx := shell.WithSecretEnv(ctx, nil)

	err = agent.RunFix(fixCtx, cfg, jobName, stepIndex, rt, st, taskFailureOutput(failure, stdout, stderr, exitCode), workspaceDir, runner)
	if err != nil {
		return fmt.Errorf("fix agent %q: %w", rt.Fix.Agent, err)
	}

	// Verdict: re-run the command (its run:, not its fix:) and judge that.
	stdout, _, exitCode, err = runCaptured(ctx, runner, rt)
	if err != nil {
		return err
	}

	return finishTask(rt, stdout, exitCode, workspaceDir,
		fmt.Sprintf("still failing after fix agent %q", rt.Fix.Agent))
}

// taskVerdict judges a completed run by the step's own success criteria: its
// assert: when the task declared one, its exit code otherwise. nil means the
// run passed.
//
// Separate from finishTask because runFixTask has to ask the question before
// it publishes anything — a repair decided by a different rule than the one
// that grades the result is a repair aimed at the wrong target.
func taskVerdict(rt config.ResolvedTask, stdout string, exitCode int, workspaceDir string) error {
	if rt.Assert != nil {
		return assertMismatch(rt.Assert, stdout, exitCode, workspaceDir)
	}

	if exitCode != 0 {
		return fmt.Errorf("exit status %d", exitCode)
	}

	return nil
}

// finishTask turns the step's verdict on a completed run into the step's
// error; runCaptured already published the run's output.
//
// attribution, when set, names what already tried and failed to make this run
// pass, so a step its fixer could not rescue does not read like a step that
// never had one. That distinction is the first thing an operator wants from a
// red build of a feature that costs money per invocation.
func finishTask(rt config.ResolvedTask, stdout string, exitCode int, workspaceDir, attribution string) error {
	failure := taskVerdict(rt, stdout, exitCode, workspaceDir)
	if failure == nil {
		return nil
	}

	if attribution != "" {
		failure = fmt.Errorf("%s: %w", attribution, failure)
	}

	return fmt.Errorf("task %q: %w", rt.Name, outcome.Fail(failure))
}

// runAssertedTask runs rt.Run capturing its output, then judges it against
// rt.Assert. workspaceDir is where assert.files: entries are checked — the
// task's own working directory, read before the caller (executeTask) captures
// it into the artifact store.
func runAssertedTask(ctx context.Context, runner shell.Runner, rt config.ResolvedTask, workspaceDir string) error {
	stdout, _, exitCode, err := runCaptured(ctx, runner, rt)
	if err != nil {
		return err
	}

	// What the assert names in an output the worker kept is not on this machine to read: the rest is judged here, then that from a copy of just those files.
	held, _, _ := venue.HeldOf(runner)
	here, there := splitAssert(*rt.Assert, held)

	local := rt
	local.Assert = &here

	err = finishTask(local, stdout, exitCode, workspaceDir, "")
	if err != nil || (len(there.Files) == 0 && len(there.Shape) == 0) {
		return err
	}

	copied, err := copyHeldFiles(ctx, runner, slices.Concat(there.Files, slices.Collect(maps.Keys(there.Shape))))
	if err != nil {
		return fmt.Errorf("task %q: assert: reading the step's container: %w", rt.Name, err)
	}

	defer func() { _ = os.RemoveAll(copied) }()

	return finishTask(config.ResolvedTask{Name: rt.Name, Assert: &there}, "", 0, copied, "")
}

// splitAssert divides an assert's files: and shape: entries by where their output is: there for one the worker kept, here for the rest and for everything else the assert says.
func splitAssert(assert config.Assert, held map[string]string) (here, there config.Assert) {
	here = assert
	here.Files, here.Shape = nil, nil

	for _, file := range assert.Files {
		if _, kept := held[topSegment(file)]; kept {
			there.Files = append(there.Files, file)
		} else {
			here.Files = append(here.Files, file)
		}
	}

	for file, expr := range assert.Shape {
		side := &here
		if _, kept := held[topSegment(file)]; kept {
			side = &there
		}

		if side.Shape == nil {
			side.Shape = map[string]string{}
		}

		side.Shape[file] = expr
	}

	return here, there
}

func topSegment(rel string) string {
	first, _, _ := strings.Cut(path.Clean(rel), "/")

	return first
}

// maxHeldAssertBytes caps one file copied out of a step's container to be judged here; an assert names a manifest, not a payload.
const maxHeldAssertBytes = 16 << 20

// copyHeldFiles lays the named files of outputs that stay on the step's worker (steps#412) out in a temporary directory as the step's own would have them, so the checks here judge them unchanged: a directory as a directory, an empty file empty, a missing one absent. The caller removes it.
func copyHeldFiles(ctx context.Context, runner shell.Runner, files []string) (string, error) {
	dir, err := os.MkdirTemp("", "steps-assert-")
	if err != nil {
		return "", fmt.Errorf("%w", err)
	}

	// Read-only, so the venue brings nothing home for it.
	ctx = shell.ReadOnly(ctx)
	runner = runner.WithLabel("")

	for _, file := range files {
		quoted := "'" + strings.ReplaceAll(file, "'", `'\''`) + "'"
		dst := filepath.Join(dir, filepath.FromSlash(file))

		kind, err := shell.RunCapture(ctx, runner, fmt.Sprintf("if [ -d %[1]s ]; then echo d; elif [ -e %[1]s ]; then echo f; else echo m; fi", quoted))
		if err != nil {
			return dir, err //nolint:wrapcheck // the caller names the task
		}

		switch strings.TrimSpace(string(kind)) {
		case "m":
			continue
		case "d":
			err = os.MkdirAll(dst, 0o750)
		default:
			err = copyHeldFile(ctx, runner, quoted, dst)
		}

		if err != nil {
			return dir, fmt.Errorf("%s: %w", file, err)
		}
	}

	return dir, nil
}

func copyHeldFile(ctx context.Context, runner shell.Runner, quoted, dst string) error {
	body, err := shell.RunCapture(ctx, runner, fmt.Sprintf("head -c %d %s", maxHeldAssertBytes+1, quoted))
	if err != nil {
		return err //nolint:wrapcheck // the caller names the file
	}

	if len(body) > maxHeldAssertBytes {
		return fmt.Errorf("%w of %d bytes for an assert to read from a worker", errFileTooLarge, maxHeldAssertBytes)
	}

	err = os.MkdirAll(filepath.Dir(dst), 0o750)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	return os.WriteFile(dst, body, 0o600) //nolint:wrapcheck // the caller names the file
}

// runCaptured runs rt.Run buffering both streams for the verdict while
// recording and streaming them as a plain task does, and returns the exit
// code as data. The record is published here, before any verdict, so a
// mismatch never hides the output that missed it.
//
// A signal-killed process — from a canceled ctx — is reported as data too, not
// as err, so the cancellation is checked here rather than left for the caller
// to misread as a genuine nonzero verdict.
func runCaptured(ctx context.Context, runner shell.Runner, rt config.ResolvedTask) (stdout, stderr string, exitCode int, err error) {
	ctx, recorder := recordTaskOutput(ctx, rt.Name)
	stdout, stderr, exitCode, err = shell.RunCaptureFullLimitedStreamed(ctx, runner.WithLabel(""), rt.Run, 0, "")
	recorder.finish(ctx)

	if err != nil {
		return "", "", 0, fmt.Errorf("task %q: %w", rt.Name, err)
	}

	cancelErr := shell.CanceledError(ctx)
	if cancelErr != nil {
		return "", "", 0, fmt.Errorf("task %q: %w", rt.Name, cancelErr)
	}

	// Before an assert records it or a fix: agent is shown it: a model must never see a secret the step printed.
	secrets := redact.SecretsFrom(ctx)

	return secrets.String(stdout), secrets.String(stderr), exitCode, nil
}

// assertMismatch returns a reason when captured stdout/exit code/output files
// don't satisfy assert, or nil when they match. Code is exact; Stdout is a
// substring test; Files and Shape are checked against workspaceDir.
func assertMismatch(assert *config.Assert, stdout string, exitCode int, workspaceDir string) error {
	if assert.Code != nil && *assert.Code != exitCode {
		return fmt.Errorf("assert.code: want %d, got %d", *assert.Code, exitCode)
	}

	if assert.Stdout != nil && !strings.Contains(stdout, *assert.Stdout) {
		return fmt.Errorf("assert.stdout: output does not contain %q", *assert.Stdout)
	}

	err := config.AssertFilesMismatch(assert.Files, workspaceDir)
	if err != nil {
		//nolint:wrapcheck // the message is already an assert.* mismatch reason; wrapping would only repeat the field name
		return err
	}

	//nolint:wrapcheck // same: AssertShapeMismatch already phrases the reason as an assert.shape mismatch
	return config.AssertShapeMismatch(assert.Shape, workspaceDir)
}

// taskFailureOutput formats a failed run's verdict, exit code and streams
// into the text seeded into the fix agent's prompt.
//
// The verdict is named separately from the exit code because with an assert:
// they are different facts: a command can exit 0 and still have failed the
// step, and a fixer told only the exit code would be repairing something the
// step never asked about.
func taskFailureOutput(reason error, stdout, stderr string, exitCode int) string {
	var b strings.Builder

	fmt.Fprintf(&b, "failure: %s\n", reason)
	fmt.Fprintf(&b, "exit code: %d\n", exitCode)

	if stdout != "" {
		b.WriteString("stdout:\n")
		b.WriteString(stdout)
		b.WriteString("\n")
	}

	if stderr != "" {
		b.WriteString("stderr:\n")
		b.WriteString(stderr)
		b.WriteString("\n")
	}

	return b.String()
}
