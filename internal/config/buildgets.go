package config

import "fmt"

// BuildGets is every get a build fetches, in plan order: the plan's own and those in an in_parallel: block, however deep. Concourse's JobConfig.Inputs walks the whole plan the same way, so each is an input whose version is picked before the build starts. A get after a put is among them; PutBindings says which.
func (j Job) BuildGets() []Step {
	var gets []Step

	eachBuildGet(j.Plan, func(step *Step) { gets = append(gets, *step) })

	return gets
}

func eachBuildGet(steps []Step, fn func(*Step)) {
	for i := range steps {
		if steps[i].Get != "" {
			fn(&steps[i])
		} else if steps[i].InParallel != nil && len(steps[i].Across) == 0 {
			eachBuildGet(steps[i].InParallel.Steps, fn)
		}
	}
}

// HoldsBuildGet reports whether step is an in_parallel: block with a get somewhere in its branches.
func (s Step) HoldsBuildGet() bool {
	held := false

	eachBuildGet([]Step{s}, func(*Step) { held = held || s.Get == "" })

	return held
}

// validateGetPlacement refuses a get the build would never fetch: one under a race: or an across:, or in an in_parallel: that itself sits inside a block the build's inputs are not read through. A get directly in a do: or a try: is refused by those blocks' own rules, with their own wording.
func (c *Config) validateGetPlacement() error {
	for _, job := range c.Jobs {
		fetched := map[*Step]bool{}

		eachBuildGet(job.Plan, func(step *Step) { fetched[step] = true })

		for _, position := range planPositions(job) {
			step := position.step
			if step.Get == "" || fetched[step] || len(position.within) < 2 {
				continue
			}

			if kind := unfetchedUnder(position.within[:len(position.within)-1]); kind != "" {
				return fmt.Errorf(
					"%s: get %q is inside a %s block, where the build cannot fetch it: a get is an input of the build, picked before it starts, and is valid as a plan step or in an in_parallel: block that is itself a plan step (or nested only in other in_parallel: blocks); move the get out of the %s",
					position.label, step.Get, kind, kind)
			}
		}
	}

	return nil
}

// unfetchedUnder names the outermost of blocks the build's inputs are not read through, "" when a do: or try: directly holds the get, which has its own refusal.
func unfetchedUnder(blocks []*Step) string {
	if parent := blocks[len(blocks)-1]; parent.Do != nil || parent.Try != nil {
		return ""
	}

	for _, block := range blocks {
		if len(block.Across) > 0 {
			return "across"
		}

		if block.InParallel == nil {
			kind, _ := block.Kind()

			return string(kind)
		}
	}

	return ""
}
