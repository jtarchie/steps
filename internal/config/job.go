package config

// A job: its plan, and the walks over the steps and hooks in it.

import (
	"fmt"
	"strconv"
)

// Job is a named sequence of steps to run.
type Job struct {
	Name  string `yaml:"name"`
	Plan  []Step `yaml:"plan"`
	Hooks Hooks  `yaml:",inline"`
	// Tags places every step in the plan and every job-level hook on one
	// worker, the way a step's own tags: places that step (see Step.Tags). A
	// do: or in_parallel: block's tags:, a get/put's resource tags:, or the
	// step's own override it — never union with it. Resolved onto each step at
	// load (resolveTags). Never hashed: placement, not content, see Step.Tags.
	Tags []string `yaml:"tags,omitempty"`
	// Assert, on a job, names the ordered set of task/agent/hook names the
	// job's run must have produced (see Assert). A match clears the plan's
	// failure; a mismatch fails the job. Never hashed.
	Assert *Assert `yaml:"assert,omitempty"`
	// Budget caps what every agent step in this job may spend TOGETHER (see
	// Budget). A cumulative ceiling, so the step that trips it is rarely the
	// one that cost the most. Never hashed.
	Budget *Budget `yaml:"budget,omitempty"`
	// Timeout is a wall-clock deadline for the whole job (e.g. "45m"), the
	// same ceiling Budget is in the other unit. Empty means none.
	//
	// Checked BETWEEN steps, never interrupting one. A step keeps its own
	// timeout:, and this decides whether the NEXT one starts — so the two
	// compose instead of racing, and a job never reports a deadline breach for
	// a step that was actually still making progress. The cost is that the job
	// can overrun by at most one step's duration, which is the honest price of
	// not cutting work off mid-flight.
	//
	// It FAILS the job rather than degrading, unlike an across: block's
	// budget:. Same reasoning as the token ceiling here: a job-level limit is a
	// backstop against a run that has gone wrong, and the thing you want then
	// is to stop and say so. Degrading belongs on the block whose width nobody
	// knew when they wrote the pipeline.
	//
	// Never hashed — an operational limit, like every other.
	Timeout string `yaml:"timeout,omitempty"`
	// Serial states that two builds of this job must never run at once —
	// max_in_flight: 1 in Concourse's older spelling. It matters because an
	// unset job is UNLIMITED (see EffectiveMaxInFlight): serial:/serial_groups:
	// force the effective value to 1, and setting max_in_flight: beside either
	// is a load error (checkJobMaxInFlight).
	Serial bool `yaml:"serial,omitempty"`
	// SerialGroups names locks this job holds while it runs. Two jobs sharing
	// a group never run at the same time, which is what stops two different
	// deploy jobs mutating one target concurrently.
	SerialGroups []string `yaml:"serial_groups,omitempty"`
	// MaxConsecutiveFailures holds this job's automatic triggers under `steps web` once it has
	// failed this many triggered RUNS in a row, until someone releases it or a run passes.
	//
	// It counts runs, not the attempts: retries inside one — conflating them
	// would trip the breaker on ordinary flakiness a retry would have
	// absorbed, which is the opposite of the intent. 0 (the default) means no
	// breaker.
	MaxConsecutiveFailures int `yaml:"max_consecutive_failures,omitempty"`
	// MaxInFlight caps how many builds of this job run at once under
	// `steps web`. Mirrors Concourse's job-level max_in_flight
	// (concourse-ci.org/docs/jobs/), including that serial:/serial_groups:
	// take precedence by forcing the effective value to 1.
	//
	// 0/unset is unlimited, as in Concourse — bounded in practice by
	// `steps web --max-concurrent`, which is the worker pool this runner
	// has instead of Concourse's workers.
	//
	// The same word appears on an across: step meaning cell concurrency.
	// That is Concourse's own overload, not one invented here, and the two
	// live on different things: a job field and a step field.
	MaxInFlight int `yaml:"max_in_flight,omitempty"`
	// Concourse's interruptible: and its default of false: a `steps web` shutdown waits (bounded) for this job's running build, because a deploy half-applied by a daemon restart is the case it exists for, while `steps run` is a person at a terminal and ctrl-C there means now (internal/scheduler's LocalRunner.runContext).
	Interruptible bool `yaml:"interruptible,omitempty"`
	// BuildLogRetention is Concourse's job-level retention policy, overriding
	// defaults.run_history: for this job alone. Never hashed: it bounds what a
	// build leaves behind, not what a step does.
	BuildLogRetention *BuildLogRetention `yaml:"build_log_retention,omitempty"`
	// Line is the job's source line in the pipeline file, filled in after
	// decoding (see stampLines). Never written in YAML and never hashed.
	Line int `yaml:"-"`
}

// visitHookSteps calls fn for every hook step reachable from a job (each plan
// step's hooks, recursively, and each job-level hook) — but NOT the plan steps
// themselves, so a validator can treat hook steps differently from plan steps.
func (j Job) visitHookSteps(fn func(label string, step *Step) error) error {
	jobLabel := fmt.Sprintf("job %q", j.Name)

	for i := range j.Plan {
		err := j.Plan[i].Hooks.Each(func(name string, hook *Step) error {
			return visitStepTree(fmt.Sprintf("%s (%s hook)", j.stepLabel(i), name), hook, fn)
		})
		if err != nil {
			return err
		}
	}

	return j.Hooks.Each(func(name string, hook *Step) error {
		return visitStepTree(fmt.Sprintf("%s %s hook", jobLabel, name), hook, fn)
	})
}

// VisitSteps exposes the step walk to callers outside this package, so a rule
// enforced elsewhere covers hooks, try: bodies and concurrent branches exactly
// as a rule written here does. Exported for the placement check, which needs
// the step tree but reads its answer from the invocation rather than from the
// pipeline.
func (j Job) VisitSteps(fn func(label string, step *Step) error) error {
	return j.visitSteps(fn)
}

// visitSteps calls fn for every step reachable from a job: each plan step,
// each job-level hook, and recursively every hook carried by any of those
// steps. label is a human-readable path such as
// `job "deploy" step 2 (on_failure hook)`, so a validator's error message
// points at the exact step. Used to give hook steps identical treatment to
// plan steps in the image/artifact/fix validators below.
func (j Job) visitSteps(fn func(label string, step *Step) error) error {
	return walkJob(j, struct{}{}, carryNothing, dropCarried(fn))
}

// walkJob is visitSteps carrying a value down each step tree (see
// walkStepTree). Plan steps and job-level hooks all start from carried.
func walkJob[T any](j Job, carried T, pass func(string, *Step, T) (T, T), fn func(string, *Step, T) error) error {
	jobLabel := j.label()

	for i := range j.Plan {
		err := walkStepTree(stepLabelIn(jobLabel, i, j.Plan[i].Line), &j.Plan[i], carried, pass, fn)
		if err != nil {
			return err
		}
	}

	return j.Hooks.Each(func(name string, step *Step) error {
		return walkStepTree(fmt.Sprintf("%s %s hook", jobLabel, name), step, carried, pass, fn)
	})
}

func (j Job) label() string {
	return fmt.Sprintf("job %q", j.Name)
}

func (j Job) stepLabel(i int) string {
	return stepLabelIn(j.label(), i, j.Plan[i].Line)
}

// stepLabelIn is stepLabel under a job label already built: a walk makes one for every plan step, whether or not anything reads it.
func stepLabelIn(jobLabel string, i, line int) string {
	return jobLabel + " step " + strconv.Itoa(i) + lineSuffix(line)
}

// FindJob returns the job with the given name, or an error if not found.
func (c *Config) FindJob(name string) (*Job, error) {
	job := lookup(c.Jobs, name, func(j Job) string { return j.Name })
	if job != nil {
		return job, nil
	}

	return nil, fmt.Errorf("no job named %q (available: %v)", name, c.JobNames())
}

// JobNames returns the names of every job in the pipeline, in declaration
// order, for use in "which job?" error messages.
func (c *Config) JobNames() []string {
	names := make([]string, 0, len(c.Jobs))
	for _, j := range c.Jobs {
		names = append(names, j.Name)
	}

	return names
}

// AgentNames lists every agent this job's plan invokes — plan steps, hook
// steps, any task's fix: agent, and any sub-agent granted inline on a step —
// in plan order, deduplicated.
//
// It exists for preflight, whose whole point is to check only what THIS job
// needs: a pipeline with ten agents whose job uses two must probe two.
// Sub-agents granted on an agents: entry rather than inline are expanded by
// the caller, which has the Config needed to resolve them.
func (j Job) AgentNames() []string {
	var names []string

	seen := map[string]bool{}

	add := func(name string) {
		if name == "" || seen[name] {
			return
		}

		seen[name] = true
		names = append(names, name)
	}

	_ = j.visitSteps(func(_ string, step *Step) error {
		add(step.Agent)

		if step.Fix != nil {
			add(step.Fix.Agent)
		}

		for _, spec := range step.Tools {
			add(spec.Agent) // a sub-agent grant is another model this job reaches
		}

		return nil
	})

	return names
}

// BuildLogRetention is how many of one job's runs steps keeps, spelled as
// Concourse spells it (concourse-ci.org/docs/jobs/#build_log_retention).
//
// Concourse's days: is deliberately absent: the state database is bounded by
// count, and an age window keeps every run inside it however many there are.
// A reaped run is deleted whole — row, events, steps, usage — where Concourse
// keeps the build row and drops its logs.
type BuildLogRetention struct {
	// Builds is how many runs to keep, newest first. Omitted falls back to
	// defaults.run_history:; 0 keeps everything.
	Builds *int `yaml:"builds,omitempty"`
	// MinimumSucceededBuilds keeps the newest this-many succeeded runs even
	// when they are older than Builds. They count TOWARD Builds rather than on
	// top of it, as Concourse's own example has it, so a job that has gone red
	// keeps its last green run in place of its oldest red one.
	MinimumSucceededBuilds int `yaml:"minimum_succeeded_builds,omitempty"`
}
