package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/venue"
	"github.com/jtarchie/steps/internal/workspace"
)

// evaluateStepGuard runs a step's when: guard and reports whether the step
// should run, and the first line it printed (redacted, short) for a skipped
// row to show. A step with no guard always runs.
//
// The contract is the exit code and nothing else: 0 runs the step, nonzero
// skips it. A nonzero exit is a legitimate "false" — `grep -q` finding no
// match is the canonical case — so it is never an error. Only a runner-level
// failure (the command could not be started at all: an unusable cwd, a bad
// image, a docker daemon that isn't running) returns an error, which fails the
// step rather than being silently read as "skip". Getting that distinction
// wrong would turn an infrastructure outage into a quietly-skipped pipeline.
//
// The guard runs in the same view the step itself gets: under the step's
// resolved image, in a directory materialized from the step's declared
// inputs, closed WITHOUT Capture so a guard can never publish artifacts — a
// discarded copy is the price of a guard that can read what the step reads.
//
// GuardSpace, not TaskSpace, because the two views differ in exactly one
// respect: an input the build never produced is absent here rather than an
// error. That is the whole point of a guard downstream of another guard —
// see GuardSpace's own doc for why the leniency stops there.
func evaluateStepGuard(ctx context.Context, cfg *config.Config, step config.Step, bw workspace.BuildWorkspace) (bool, string, error) {
	if !step.Guarded() {
		return true, "", nil
	}

	spec, view, err := resolveStepRuntime(cfg, step)
	if err != nil {
		return false, "", err
	}

	spec.Sandbox = spec.Sandbox || defaultGuardFence(step, spec)

	label := executedStepName(step) + "-when"

	space, remote, err := bw.GuardSpace(ctx, label, view.inputs, view.mapping, view.all, onWorker(step, spec.Image))
	if err != nil {
		return false, "", fmt.Errorf("workspace: %w", err)
	}
	defer workspace.CloseSpace(space, label)

	spec.Cwd, spec.RemoteInputs = space.Dir(), remoteInputs(remote)
	// The guard goes wherever the step goes. resolveStepRuntime's own contract
	// is that a guard runs "in the same view the step itself gets", and a
	// guard evaluated here about a step that runs elsewhere would be reading a
	// different machine's answer. Nothing comes back: a guard is closed
	// without Capture, so it has no outputs to fetch.
	spec.WorkerTag = placementTag(step)
	spec.Keep = workspace.Kept(space)

	var (
		stdout, stderr string
		exitCode       int
	)

	// The guard runs on the worker too, so it is re-placed on the same terms
	// the step body is: without this, an eviction during a guard failed the
	// step red while the identical failure two lines later would have been
	// retried, and left the lease bound to the dead machine. The worker is
	// resolved INSIDE the retry, so a re-placement dials the freshly acquired
	// machine rather than the one just forgotten.
	err = withVenueRetry(ctx, step, 0, func(ctx context.Context) (venue.Worker, error) {
		worker, workerErr := workerFor(ctx, step)
		if workerErr != nil {
			return venue.Worker{}, fmt.Errorf("guard for %q: %w", label, workerErr)
		}

		spec.ReusedWarm, spec.Reached = reusedWarm(ctx, step, worker), reachedHook(ctx, step)

		runner, runnerErr := newRunner(worker, spec)
		if runnerErr != nil {
			return worker, runnerErr
		}

		defer shell.CloseRunner(runner, label)
		defer releaseIfReclaimed(ctx, step, runner, worker)

		stdout, stderr, exitCode, runnerErr = shell.RunCaptureFull(ctx, runner, step.When.Run)
		if runnerErr != nil {
			return worker, fmt.Errorf("%w", runnerErr)
		}

		return worker, nil
	})
	if err != nil {
		return false, "", fmt.Errorf("guard command %q could not run: %w", redact.Command(step.When.Run), err)
	}

	// RunCaptureFull reports even a signal-killed process (e.g. from a
	// canceled ctx) as data, not err — so a guard interrupted by shutdown
	// must check ctx itself, rather than reading its exit code as a genuine
	// true/false answer the guard never actually got to give.
	cancelErr := shell.CanceledError(ctx)
	if cancelErr != nil {
		return false, "", fmt.Errorf("guard command %q: %w", redact.Command(step.When.Run), cancelErr)
	}

	slog.DebugContext(ctx, "step.when",
		"step", executedStepName(step),
		"command", redact.Command(step.When.Run),
		"exit_code", exitCode,
		"stdout", redact.Command(stdout),
		"stderr", redact.Command(stderr),
	)

	return exitCode == 0, guardSaid(redact.SecretsFrom(ctx), stderr, stdout), nil
}

// defaultGuardFence is config.fenceGuards' default at run time: a guard with nowhere of its own runs sandboxed here, and plainly where it runs in an image, on a worker, or on a machine with no OS sandbox, where the fence lists it instead — never the error an explicit sandbox: true is there.
func defaultGuardFence(step config.Step, spec shell.RunnerSpec) bool {
	return step.GuardSandbox && spec.Image == "" && spec.ContainerImage == "" && placementTag(step) == "" && shell.SandboxAvailable() == nil
}

// noteSkippedOutputs tells the build which artifacts a false guard left unmade, each under the step that would have made it: a block's are its children's.
func noteSkippedOutputs(cfg *config.Config, step config.Step, bw workspace.BuildWorkspace) {
	for _, child := range nestedSteps(step) {
		noteSkippedOutputs(cfg, child, bw)
	}

	if step.Ask != "" {
		bw.NoteSkipped(step.Ask, step.Ask)
	}

	name := executedStepName(step)
	if step.Get != "" {
		name = step.Get
	}

	for _, artifact := range (&landings{cfg: cfg}).carried(step).writes {
		bw.NoteSkipped(artifact, name)
	}
}

// nestedSteps is what a block or a try: wraps, hooks aside; nil for a step that runs itself.
func nestedSteps(step config.Step) []config.Step {
	switch kind, _ := step.Kind(); kind {
	case config.StepKindTry:
		return []config.Step{*step.Try}
	case config.StepKindDo:
		return step.Do
	case config.StepKindInParallel:
		return step.InParallel.Steps
	case config.StepKindRace:
		return step.Race.Steps
	case config.StepKindEnsemble:
		return step.Ensemble.Agents
	case config.StepKindGet, config.StepKindTask, config.StepKindPut, config.StepKindAgent,
		config.StepKindLoadVar, config.StepKindApproval, config.StepKindAsk:
	}

	return nil
}

// guardPrintedMax bounds what a skipped row quotes: one line, enough for an error.
const guardPrintedMax = 160

// guardSaid is the first non-blank line a guard printed, stderr first, masked and then cut to guardPrintedMax — masked first, so the cut cannot leave half a secret that no longer matches: a guard the sandbox refused says so there ("Operation not permitted") rather than reading as a quiet false.
func guardSaid(secrets *redact.Secrets, stderr, stdout string) string {
	for _, text := range []string{stderr, stdout} {
		for line := range strings.Lines(text) {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}

			line = redact.Command(secrets.String(line))
			if runes := []rune(line); len(runes) > guardPrintedMax {
				line = string(runes[:guardPrintedMax]) + "…"
			}

			return line
		}
	}

	return ""
}

// guardInputs is the read half of the view a guard runs in, resolved the same
// way the step's own runner resolves it. The step's declared names alone are
// NOT that view: a task's inputs may come from the tasks: entry it references
// rather than from the step, input_mapping renames each one onto the plan
// artifact it actually draws from, and a put's `inputs: all` names none of
// them. Reading the declared names instead handed such a guard an empty
// directory and a silent, permanent false.
type guardInputs struct {
	inputs  []string
	mapping map[string]string
	all     bool
}

// resolveStepRuntime returns how a step's own work would execute — image,
// env:, user: — and which inputs it would see, so its guard runs in the same
// environment over the same files. A guard that needs a tool only the image
// has, or a credential only env: passes through, must find it. Each step kind
// resolves the same way its runner does: a task through ResolveTask (step
// values overriding the tasks: entry), an agent through
// ResolveAgentInvocation, and a put from its resource type (a put step may set
// none of them itself). Cwd is left to the caller, which is the only part a
// guard supplies for itself.
func resolveStepRuntime(cfg *config.Config, step config.Step) (shell.RunnerSpec, guardInputs, error) {
	kind, _ := step.Kind()

	switch kind { //nolint:exhaustive // default covers load_var, approval, blocks, get and a malformed step alike — nothing to resolve but declared inputs
	case config.StepKindTask:
		rt, err := cfg.ResolveTask(step)
		if err != nil {
			return shell.RunnerSpec{}, guardInputs{}, fmt.Errorf("resolve task: %w", err)
		}

		return withIsolation(shell.RunnerSpec{Image: rt.Image, Env: rt.Env, Workdir: shell.BuildDir(step.Task)}, rt.Isolation()),
			guardInputs{inputs: rt.Inputs, mapping: rt.InputMapping}, nil
	case config.StepKindAgent:
		ri, err := cfg.ResolveAgentInvocation(step)
		if err != nil {
			return shell.RunnerSpec{}, guardInputs{}, fmt.Errorf("resolve agent: %w", err)
		}

		// An agent step's own space is staged from the step's declared inputs
		// with no mapping (see internal/agent's prepareAgentStep), so this is
		// the whole of its view.
		return withIsolation(shell.RunnerSpec{Image: ri.Image, Env: ri.Env, Workdir: shell.BuildDir(step.Agent)}, ri.Isolation()),
			guardInputs{inputs: step.InputNames()}, nil
	case config.StepKindTry:
		return resolveStepRuntime(cfg, *step.Try)
	case config.StepKindPut:
		return putGuardRuntime(cfg, step)
	default:
		// A load_var: reads its file from exactly its declared inputs (runLoadVarStep's TaskSpace); returning none handed its guard an empty directory and a permanent false (#262).
		return shell.RunnerSpec{Sandbox: step.Sandboxed()}, guardInputs{inputs: step.InputNames()}, nil
	}
}

// putGuardRuntime is a put's guard runtime: its resource type's, plus a block's sandbox: true (config.fenceBlocks), which reaches the guard and never the out.
func putGuardRuntime(cfg *config.Config, step config.Step) (shell.RunnerSpec, guardInputs, error) {
	resource, err := cfg.FindResource(step.PutResourceName())
	if err != nil {
		return shell.RunnerSpec{}, guardInputs{}, fmt.Errorf("resolve put: %w", err)
	}

	resourceType, err := cfg.FindResourceType(resource.Type)
	if err != nil {
		return shell.RunnerSpec{}, guardInputs{}, fmt.Errorf("resolve put: %w", err)
	}

	spec := withIsolation(shell.RunnerSpec{Image: resourceType.Image, ContainerImage: resourceType.ContainerImage, Env: resourceType.Env, Workdir: shell.PutDir}, resourceType.Isolation())
	spec.Sandbox = spec.Sandbox || step.Sandboxed()

	return spec, guardInputs{inputs: step.InputNames(), all: step.InputsAll()}, nil
}
