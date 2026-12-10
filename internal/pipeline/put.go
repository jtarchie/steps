package pipeline

// put: — handing a step's inputs to a resource's out: command.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/merkle"
	rsrc "github.com/jtarchie/steps/internal/resource"
	"github.com/jtarchie/steps/internal/retry"
	"github.com/jtarchie/steps/internal/venue"
	"github.com/jtarchie/steps/internal/workspace"
)

// findPutTarget resolves a put step's resource and its type together, since
// neither is usable without the other. The error is unwrapped; each caller
// adds its own context.
func findPutTarget(cfg *config.Config, name string) (*config.Resource, *config.ResourceType, error) {
	resource, err := cfg.FindResource(name)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // callers wrap with their own step/put context
	}

	resourceType, err := cfg.FindResourceType(resource.Type)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // callers wrap with their own step/put context
	}

	return resource, resourceType, nil
}

// putLabel is a put's terminal line: its name, and the resource it publishes
// to when resource: renamed it, so a failed publish names its target.
func putLabel(step config.Step) string {
	if target := step.PutResourceName(); target != step.Put {
		return fmt.Sprintf("%s (resource: %s)", step.Put, target)
	}

	return step.Put
}

// runPutStep hashes and always runs step (put steps are never skipped).
func runPutStep(ctx context.Context, r stepRunner, i int, step config.Step, parentHash string) (stepResult, error) {
	resource, resourceType, err := findPutTarget(r.cfg, step.PutResourceName())
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (put %q): %w", i, step.Put, err)
	}

	content, err := merkle.PutNodeContent(r.cfg, step, *resourceType, resource.HashedEnv(), resource.Source, step.Params, step.InputNames(), step.InputsAll())
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (put %q): %w", i, step.Put, err)
	}

	hash, err := merkle.HashNode(merkle.NodeKindPut, content, parentHash)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (put %q): %w", i, step.Put, err)
	}

	slog.DebugContext(ctx, "job.step", "step", step.Put, "resource", step.PutResourceName())

	if step.PutResourceName() != step.Put {
		notef(ctx, "put: %s", putLabel(step))
	}

	node := merkle.Node{Hash: hash, ParentHash: parentHash, Kind: merkle.NodeKindPut, StepIndex: i, Resource: step.DisplayName(), Content: content}

	var (
		result map[string]any
		facts  []events.Fact
	)

	res, err := runPlaced(ctx, r, node, step.Put, func(ctx context.Context) (map[string]any, error) {
		var putErr error

		result, facts, putErr = executePut(ctx, r.cfg, step, r.bw)
		if putErr != nil {
			return nil, fmt.Errorf("step %d (put %q): %w", i, step.Put, putErr)
		}

		return result, nil
	})
	if err != nil {
		recordPut(ctx, r.st, step, putFailed, nil)

		return res, err
	}

	recordPutVersion(ctx, r.st, step, result, facts, r.cfg.VersionHistoryLimit())
	recordPut(ctx, r.st, step, putRecorded, result)

	return res, nil
}

// executePut materializes a put step's input view, runs its resource's out:
// command with retries and timeout, and returns the produced version — with
// no merkle/store recording. Shared by runPutStep and hook execution, which each record
// the version it returns. A
// nonzero out: exit is marked as a task-level failure so hook dispatch
// classifies it as failed; a resource lookup or workspace error stays
// unmarked → errored.
func executePut(ctx context.Context, cfg *config.Config, step config.Step, bw workspace.BuildWorkspace) (map[string]any, []events.Fact, error) {
	// Named here, not left to the caller: runHookStep's put branch adds no
	// context of its own, so an unwrapped lookup failure reaches a reader as a
	// bare "no resource type named x" with nothing saying it came from a put.
	resource, resourceType, err := findPutTarget(cfg, step.PutResourceName())
	if err != nil {
		return nil, nil, fmt.Errorf("put %q: %w", step.Put, err)
	}

	space, remote, err := placedPutSpace(ctx, bw, step, *resourceType)
	if err != nil {
		return nil, nil, fmt.Errorf("put %q: %w", step.Put, err)
	}
	defer workspace.CloseSpace(space, step.Put)

	ctx = withRemoteInputs(ctx, remote)

	// Once, outside the retries: every attempt and re-placement reads the
	// same versions, and none of them needs anything on disk to do it.
	inputs := putInputs(ctx, step)

	var (
		result map[string]any
		facts  []events.Fact
	)

	// The venue retry wraps the attempts: loop, as a task's does — see
	// runPlacedStage.
	retryErr := runPlacedStage(ctx, step, func(ctx context.Context) error {
		return retryWithTimeout(ctx, step.Attempts, step.Timeout, func(attempt, total int) {
			events.AttemptNote(ctx, fmt.Sprintf("put: %s (attempt %d/%d)", putLabel(step), attempt, total), attempt, total)
			slog.InfoContext(ctx, "job.put.attempt", "put", step.Put, "attempt", attempt, "total_attempts", total)
		}, func(attemptCtx context.Context) error {
			runCtx, recorder := recordResourceOutput(attemptCtx, resourceType.Name+" out")
			runCtx, collected := rsrc.CollectFacts(runCtx)
			runResult, runErr := rsrc.RunOut(runCtx, rsrc.Call{Config: cfg, Type: *resourceType, Resource: *resource, Params: step.Params, Inputs: inputs, Dir: space.Dir()})
			recorder.finish(attemptCtx)

			if runErr != nil {
				// An eviction ends the attempts loop rather than spending
				// it — the machine is gone, and the venue retry re-places.
				if errors.Is(runErr, venue.ErrEvicted) {
					return retry.Stop(runErr)
				}

				// Classified against the ATTEMPT's context, so a per-attempt
				// timeout is told apart from a real nonzero out:.
				return classifyRunError(attemptCtx, runErr)
			}

			result, facts = runResult, collected()

			return nil
		})
	})
	if retryErr != nil {
		return nil, nil, fmt.Errorf("put %q: %w", step.Put, retryErr)
	}

	if result == nil {
		notef(ctx, "put: %s (no version)", putLabel(step))
	} else {
		notef(ctx, "put: %s (version: %s)", putLabel(step), versionText(result))
	}

	sayFacts(ctx, facts, true)

	return result, facts, nil
}
