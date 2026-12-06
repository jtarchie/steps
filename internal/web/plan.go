package web

import (
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/runview"
)

// planStep is one top-level step of a job's plan that a run has not reached: what it is and what it is called, as the configuration names it, since no event has named it yet.
type planStep struct {
	Kind string
	Name string
	// Steps is how many steps a block holds (do:, in_parallel:, race:, ensemble:); zero for a leaf.
	Steps int
	// Expands is an across: whose values are read from a file when it runs, so how many cells it will run is not known until then.
	Expands bool
}

// attachPlan lists the job's top-level steps the run has not reached, only for a run of the configuration now served (an older plan is unknowable, see agentDialValues); a running run skips positions behind its furthest row, which a route jumped, and hooks are never plan positions.
func attachPlan(view *runView, cfg *config.Config, jobName, runSHA string) {
	if cfg == nil || cfg.Revision.SHA == "" || runSHA != cfg.Revision.SHA {
		return
	}

	job, err := cfg.FindJob(jobName)
	if err != nil {
		return
	}

	reached, furthest := reachedPositions(view.Steps)
	running := view.Running()

	for i, step := range job.Plan {
		if reached[i] || (running && i < furthest) {
			continue
		}

		view.Unreached = append(view.Unreached, describePlanStep(step))
	}

	view.PlanTotal = len(job.Plan)
	view.PlanReached = min(len(reached), len(job.Plan))
}

// reachedPositions is every plan position a row stands for, and the furthest of them (-1 for none).
func reachedPositions(steps []*runview.Step) (map[int]bool, int) {
	reached := map[int]bool{}

	for _, step := range steps {
		if step.ParentID == 0 {
			claimPositions(step, 0, reached)
		}
	}

	furthest := -1
	for position := range reached {
		furthest = max(furthest, position)
	}

	return reached, furthest
}

// claimPositions records the plan positions step's row and the rows under it stand for. It is attachStepConfig's arithmetic: a top-level row's position is base plus its index, and a get publishes the rest of the plan as its children, their indexes counted from the step after it.
func claimPositions(step *runview.Step, base int, reached map[int]bool) {
	if step.Kind == "hook" {
		return
	}

	reached[base+step.Index] = true

	if step.Kind != "get" {
		return
	}

	for _, child := range step.Children {
		claimPositions(child, base+step.Index+1, reached)
	}
}

func describePlanStep(step config.Step) planStep {
	inner := step.Unwrap()
	kind, _ := step.Kind()
	described := planStep{Kind: string(kind), Name: inner.DisplayName()}

	innerKind, _ := inner.Kind()
	switch innerKind {
	case config.StepKindInParallel:
		described.Steps = len(inner.InParallel.Steps)
	case config.StepKindRace:
		described.Steps = len(inner.Race.Steps)
	case config.StepKindEnsemble:
		described.Steps = len(inner.Ensemble.Agents)
	case config.StepKindDo:
		described.Steps = len(inner.Do)
	case config.StepKindGet, config.StepKindTask, config.StepKindPut, config.StepKindAgent, config.StepKindTry,
		config.StepKindLoadVar, config.StepKindApproval, config.StepKindAsk:
	}

	for _, across := range step.Across {
		if across.FromFile != "" {
			described.Expands = true
		}
	}

	return described
}
