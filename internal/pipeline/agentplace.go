package pipeline

// Putting an agent step on the machine its tags: name.

import (
	"context"
	"fmt"
	"time"

	"github.com/jtarchie/steps/internal/agent"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/venue"
)

// placedAgentRunner is the factory internal/agent builds its runner through, carrying the one thing that package deliberately cannot know: which machine a tag resolves to. Everything else on the spec is the agent's own and arrives already filled in, and an untagged step still ends at shell.NewRunner by the route a task takes. hold leaves the step's outputs on its worker when the step ends: only a caller that then records them as held (holdRemoteOutputs) may ask, or its capture files an empty directory.
func placedAgentRunner(step config.Step, hold bool) agent.RunnerFactory {
	return func(ctx context.Context, spec shell.RunnerSpec) (shell.Runner, error) {
		worker, placed, err := placeAgentSpec(ctx, step, spec)
		if err != nil {
			return nil, err
		}

		placed.DeferFetch = hold

		runner, err := newRunner(worker, placed)
		if err != nil {
			return nil, fmt.Errorf("agent %q: %w", step.Agent, err)
		}

		// Read when the step is recorded, after internal/agent has finished with and closed the runner: the session dials lazily and counts bytes as it goes, so no earlier moment has the whole facts.
		watchPlacement(ctx, runner)

		// Unlabelled: prepareAgentStep labels what this hands back, and doing it here only to have it replaced would read as the display name mattering when nothing ever sees it.
		return runner, nil
	}
}

// placeAgentSpec adds what the agent could not know to the spec it built.
//
// Separated from the dialling so the crossing itself can be read and tested: the worst bug of the venue work was a lease that resolved a worker nothing ever dialled, sitting between two halves that were each well covered. This is where the mapping and the runner meet, and a spec leaving here without the worker on it is a step that runs on the wrong machine and reports success.
func placeAgentSpec(ctx context.Context, step config.Step, spec shell.RunnerSpec) (venue.Worker, shell.RunnerSpec, error) {
	tag := placementTag(step)

	for attempt := 0; ; attempt++ {
		worker, err := workerFor(ctx, step)
		if err != nil {
			return venue.Worker{}, spec, err
		}

		// Asked here, before the conversation spends anything (#381), and only here: the session dials at the first tool call, where re-placing would replay the model's turns and what its tools did off the machine, so spec.ReusedWarm stays nil.
		reason, gone := "", false
		if ask := reusedWarm(ctx, step, worker); ask != nil {
			reason, gone = ask(ctx)
		}

		if !gone {
			spec.WorkerTag = tag

			return worker, spec, nil
		}

		evicted := fmt.Errorf("%w (kept warm, reclaimed while idle: %s)", venue.ErrEvicted, reason)

		stop := replacementRefusal(ctx, tag, attempt, 0, time.Time{})
		if stop != "" {
			return venue.Worker{}, spec, fmt.Errorf("%w (%s)", evicted, stop)
		}

		leasesFrom(ctx).Abandon(tag, worker)
		notef(ctx, "worker for tag %s was reclaimed; placing the agent on a fresh one", tag)
	}
}
