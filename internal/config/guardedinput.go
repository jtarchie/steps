package config

import (
	"fmt"
	"maps"
)

// guardedView is what is known of each artifact at one point in a plan: made is there whatever the guards said, and maybe names the one guarded step that would have made it.
type guardedView struct {
	made  map[string]bool
	maybe map[string]string
}

func (v guardedView) make(artifact string) {
	v.made[artifact] = true
	delete(v.maybe, artifact)
}

// GuardedInputs warns rather than refuses: an unguarded step reading what only a when: step makes fails when that guard is false, which may be a branch the author knows never happens.
func (c *Config) GuardedInputs() []string {
	var warnings []string

	for _, job := range c.Jobs {
		view := guardedView{made: map[string]bool{}, maybe: map[string]string{}}

		for i, step := range job.Plan {
			warnings = append(warnings, c.guardedInputs(job.stepLabel(i), step, view)...)
		}
	}

	return warnings
}

// guardedInputs reports step's reads and applies its writes to view. A guarded step is taken to have tested for what it reads, so inside it everything uncertain outside counts as made.
func (c *Config) guardedInputs(label string, step Step, view guardedView) []string {
	if !step.Guarded() {
		return c.unguardedInputs(label, step, view)
	}

	inner := guardedView{made: maps.Clone(view.made), maybe: map[string]string{}}
	for artifact := range view.maybe {
		inner.made[artifact] = true
	}

	makers := map[string]string{}
	warnings := c.unguardedInputs(label, step, inner)
	c.EachMade(step, func(artifact, maker string) { makers[artifact] = maker })

	for artifact, maker := range makers {
		if view.made[artifact] {
			continue
		}

		// Two guarded steps making one artifact is how an if/else is written, and whether their guards cover every case is not knowable here.
		if _, second := view.maybe[artifact]; second {
			view.make(artifact)
		} else {
			view.maybe[artifact] = maker
		}
	}

	return warnings
}

func (c *Config) unguardedInputs(label string, step Step, view guardedView) []string {
	var warnings []string

	for _, artifact := range c.artifactsRead(step) {
		maker, uncertain := view.maybe[artifact]
		if !uncertain {
			continue
		}

		warnings = append(warnings, fmt.Sprintf("%s (%s): input %q is made only by step %q, which has a when: guard; if that guard is false this step fails. Give this step a when: too, or have an earlier step that always runs list %q in its outputs:",
			label, stepName(step), artifact, maker, artifact))

		// Said once: past this step the artifact was there, or the job had already failed.
		view.make(artifact)
	}

	nested := false

	for _, spec := range stepKinds {
		if spec.children == nil {
			continue
		}

		for i, child := range spec.children(&step) {
			nested = true
			warnings = append(warnings, c.guardedInputs(spec.childLabel(label, i), *child, view)...)
		}
	}

	if !nested {
		c.EachMade(step, func(artifact, _ string) { view.make(artifact) })
	}

	return warnings
}

// artifactsRead is what a step's own directory is staged from, by plan-artifact name. A do:'s inputs: reach only its guard, and a put's inputs: all takes what there is.
func (c *Config) artifactsRead(step Step) []string {
	var read []string

	for _, axis := range step.Across {
		if axis.Runtime() {
			read = append(read, axis.SourceArtifact())
		}
	}

	if step.Do != nil || step.InputsAll() {
		return read
	}

	if step.Task != "" {
		task, err := c.ResolveTask(step)
		if err != nil {
			return read // ValidateArtifactFlow names it
		}

		return append(read, mapArtifacts(task.Inputs, task.InputMapping)...)
	}

	return append(read, step.InputNames()...)
}

// EachMade calls fn for every artifact step makes when it runs, with the step that makes it: a block's are its children's.
func (c *Config) EachMade(step Step, fn func(artifact, maker string)) {
	for _, artifact := range c.madeItself(step) {
		maker := stepName(step)
		if maker == "" {
			maker = artifact // a get or an ask: is known by what it makes
		}

		fn(artifact, maker)
	}

	for _, spec := range stepKinds {
		if spec.children == nil {
			continue
		}

		for _, child := range spec.children(&step) {
			c.EachMade(*child, fn)
		}
	}
}

func (c *Config) madeItself(step Step) []string {
	switch kind, _ := step.Kind(); kind {
	case StepKindGet:
		return []string{step.Get}
	case StepKindAsk:
		return []string{step.Ask}
	case StepKindAgent:
		return step.Outputs
	case StepKindTask:
		task, err := c.ResolveTask(step)
		if err != nil {
			return nil // ValidateArtifactFlow names it
		}

		return mapArtifacts(task.Outputs, task.OutputMapping)
	case StepKindPut, StepKindLoadVar, StepKindApproval, StepKindTry, StepKindDo, StepKindInParallel, StepKindRace, StepKindEnsemble:
		// None makes an artifact itself; a block's children do.
	}

	return nil
}
