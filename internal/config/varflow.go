package config

import (
	"fmt"
	"maps"
	"strings"
)

// validateVars rejects a ((name)) that nothing will ever supply, a ((.:name))
// no earlier step captured, and a malformed load_var: step.
//
// Catching it at load is the whole point: an unresolved var otherwise reaches
// a shell command as the literal text `((repo_uri))`, which fails somewhere
// far from the mistake.
//
// A ((.:name)) is a load_var:'s value or a get's facts, and counts as produced
// only where the run GUARANTEES it was captured, because anywhere else the
// literal text is exactly what arrives:
//   - sequential steps (the plan, a do: block) see what ran before them;
//   - concurrent branches see only what preceded the block, since whether one
//     branch sees another's capture is a race; after the block, an
//     in_parallel: (which succeeds only when every branch did) yields every
//     branch's captures, while a race: or ensemble: yields only those common
//     to all branches, since any one of them may be the one that won;
//   - a try: body's captures stay inside it, since the try succeeds whether or
//     not the body did;
//   - a step with a when: guard yields nothing it captured, itself or nested:
//     a false guard skips it green, so the plan goes on without the capture.
//     Its own on_success still sees them, since a skipped step fires no hooks.
//     Guard a do: around the load_var: and its consumers instead, so the
//     consumers are skipped with it;
//   - an across: step's captures stay in the cell that made them, Concourse's
//     scope for a cell;
//   - hooks see what preceded the step, and on_success also what the step
//     captured; nothing a hook captures escapes it.
func (c *Config) validateVars() error {
	for _, job := range c.Jobs {
		err := job.visitSteps(validateLoadVarStep)
		if err != nil {
			return err
		}

		flow, err := newVarFlow(job)
		if err != nil {
			return err
		}

		produced := varSet{}

		for i := range job.Plan {
			produced, err = flow.check(job.stepLabel(i), &job.Plan[i], produced)
			if err != nil {
				return err
			}
		}

		err = flow.hooks(job.Hooks, varSet{}, produced, func(name string) string {
			return fmt.Sprintf("%s %s hook", job.label(), name)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

type varSet map[string]bool

func (s varSet) union(other varSet) varSet {
	out := make(varSet, len(s)+len(other))
	maps.Copy(out, s)
	maps.Copy(out, other)

	return out
}

func (s varSet) with(names ...string) varSet {
	out := make(varSet, len(s)+len(names))
	for name := range s {
		out[name] = true
	}

	for _, name := range names {
		out[name] = true
	}

	return out
}

// varFlow is what a job's checks need to word an error: the names a
// load_var:, a get or a put anywhere in the job goes by.
type varFlow struct {
	loadVars, gets, puts varSet
}

// newVarFlow names a job's captures and refuses two of one name in one scope:
// the job's plan is one scope, and each across: step's body another, as each
// cell's values are its own.
func newVarFlow(job Job) (*varFlow, error) {
	flow := &varFlow{loadVars: varSet{}, gets: varSet{}, puts: varSet{}}

	scopes := func(_ string, step *Step, scope map[string]string) (map[string]string, map[string]string) {
		if len(step.Across) > 0 {
			return map[string]string{}, scope
		}

		return scope, scope
	}

	err := walkJob(job, map[string]string{}, scopes, flow.name)

	return flow, err
}

// nameCapture files a load_var:'s or an ask:'s name, refusing one the scope already has: a free-text ask: captures nothing, but its artifact is named too.
func (f *varFlow) nameCapture(label string, step *Step, scope map[string]string) error {
	kind, name := "load_var", step.LoadVar
	if step.Ask != "" {
		kind, name = "ask", step.Ask
	}

	f.loadVars[name] = true

	if earlier, taken := scope[name]; taken {
		return fmt.Errorf("%s: %s %q is already the name of %s in this plan; a ((.:%s)) names one value, so give each capture its own name",
			label, kind, name, earlier, name)
	}

	scope[name] = "an earlier " + kind + ":"

	return nil
}

// name files what a step names in its scope, refusing a capture whose name
// the scope already has.
func (f *varFlow) name(label string, step *Step, scope map[string]string) error {
	switch kind, _ := step.Kind(); kind {
	case StepKindLoadVar, StepKindAsk:
		return f.nameCapture(label, step, scope)
	case StepKindGet:
		f.gets[step.Get] = true

		if earlier, taken := scope[step.Get]; taken && earlier != "a get" {
			return fmt.Errorf("%s: get %q is already the name of %s in this plan; ((.:%s)) would name both, so rename one", label, step.Get, earlier, step.Get)
		}

		scope[step.Get] = "a get"
	case StepKindPut:
		f.puts[step.Put] = true
	case StepKindTask, StepKindAgent, StepKindTry, StepKindInParallel, StepKindRace, StepKindEnsemble, StepKindApproval, StepKindDo:
		// Captures nothing and names nothing a ((.:name)) could mean.
	}

	return nil
}

// check checks one step and everything nested in it against the captures
// available when it starts, and returns those available once it has
// succeeded. Labels follow walkStepTree's, so an error names the same place
// every other validator would.
func (f *varFlow) check(label string, step *Step, before varSet) (varSet, error) {
	err := f.checkStep(label, step, before)
	if err != nil {
		return nil, err
	}

	after, err := f.nested(label, step, before, before.with(ownCaptures(step)...))
	if err != nil {
		return nil, err
	}

	// Unguarded captures: a guard-skipped step fires no hooks, so a running on_success ran after them.
	err = f.hooks(step.Hooks, before, after, func(name string) string {
		return fmt.Sprintf("%s (%s hook)", label, name)
	})
	if err != nil {
		return nil, err
	}

	// A false when: skips the step green, so its captures are not guaranteed past it (#262); a cell's are its own.
	if step.Guarded() || len(step.Across) > 0 {
		return before, nil
	}

	return after, nil
}

// ownCaptures is the ((.:name)) roots a step itself produces.
func ownCaptures(step *Step) []string {
	switch kind, _ := step.Kind(); kind {
	case StepKindLoadVar:
		return []string{step.LoadVar}
	case StepKindGet:
		return []string{step.Get}
	case StepKindAsk:
		// Free text is never captured: a person's words substituted into a run: would be a shell command they wrote.
		if len(step.Options) > 0 {
			return []string{step.Ask}
		}
	case StepKindTask, StepKindPut, StepKindAgent, StepKindTry, StepKindInParallel, StepKindRace, StepKindEnsemble, StepKindApproval, StepKindDo:
		// A put's facts are not a later step's to read, as in Concourse.
	}

	return nil
}

// nested checks what a step holds — a try: body, a block's branches, a do:'s
// steps — and returns what is available once they have succeeded.
func (f *varFlow) nested(label string, step *Step, before, after varSet) (varSet, error) {
	if step.Try != nil {
		_, err := f.check(label+" (try)", step.Try, before)
		if err != nil {
			return nil, err
		}
	}

	after, err := f.branches(label, step, before, after)
	if err != nil {
		return nil, err
	}

	for i := range step.Do {
		after, err = f.check(fmt.Sprintf("%s (do step %d)", label, i), &step.Do[i], after)
		if err != nil {
			return nil, err
		}
	}

	return after, nil
}

// branches checks a concurrent block's branches, each from what preceded the
// block, and adds what the block yields once it has succeeded to after.
func (f *varFlow) branches(label string, step *Step, before, after varSet) (varSet, error) {
	kind, branches := branchesOf(step)

	var joined varSet

	for i, branch := range branches {
		out, err := f.check(fmt.Sprintf("%s (%s branch %d)", label, kind, i), branch, before)
		if err != nil {
			return nil, err
		}

		joined = joinBranch(kind, joined, out, i == 0)
	}

	return after.union(joined), nil
}

// hooks checks hooks against what preceded their step, giving on_success
// alone what the step captured.
func (f *varFlow) hooks(hooks Hooks, before, after varSet, label func(name string) string) error {
	return hooks.Each(func(name string, hook *Step) error {
		seen := before

		switch name {
		case "on_success":
			seen = after
		case "on_pending":
			if before[PendingCapture] {
				return fmt.Errorf("%s: a capture named %q would be hidden by the park's ((.:%s.*)) here; rename it", label(name), PendingCapture, PendingCapture)
			}

			seen = before.with(PendingCapture)
		}

		_, err := f.check(label(name), hook, seen)

		return err
	})
}

// joinBranch folds one branch's captures into what its block yields: all of
// them for in_parallel:, only the common ones for a block whose outcome is
// whichever branch won.
func joinBranch(kind StepKind, joined, branch varSet, first bool) varSet {
	if first {
		return branch
	}

	if kind == StepKindInParallel {
		return branch.union(joined)
	}

	common := varSet{}

	for name := range joined {
		if branch[name] {
			common[name] = true
		}
	}

	return common
}

// checkStep rejects references a step makes to vars nothing supplies.
//
// The field list must match what Step.RenderLocalVars actually substitutes,
// or a reference passes validation and then reaches the outside world
// verbatim: a `((version))` in a put's params: was neither rejected here nor
// rendered there, so the resource's out: published a release literally named
// "((version))".
func (f *varFlow) checkStep(label string, step *Step, produced varSet) error {
	for _, field := range varFields(step) {
		err := f.checkText(label, field.name, *field.value, produced)
		if err != nil {
			return err
		}
	}

	// params: is a free-form mapping rather than a field, so it is walked
	// rather than listed.
	for _, text := range stringsInValue(step.Params) {
		err := f.checkText(label, "params", text, produced)
		if err != nil {
			return err
		}

		// A get's params are part of which fetch it is, settled before the plan runs; only a step that runs in place is rendered.
		if step.Get != "" && strings.Contains(text, localVarOpen) {
			return fmt.Errorf("%s: get %q params has %q; a get's params are not filled in at run time, so a ((.:name)) there would reach the resource as that text", label, step.Get, text)
		}
	}

	return nil
}

// checkText checks one value's ((name)) and ((.:name)) references.
func (f *varFlow) checkText(label, field, text string, produced varSet) error {
	if names := UnresolvedVars(text); len(names) > 0 {
		name := names[0]
		root, _, _ := strings.Cut(name, ".")

		// A --var may share a get's name, so this says both rather than guessing which was meant.
		if f.loadVars[root] || f.gets[root] {
			return fmt.Errorf("%s: %s references ((%s)), which is not passed with --var/--vars-file; a value the run captured is read as ((.:%s)), Concourse's spelling for it", label, field, name, name)
		}

		return fmt.Errorf("%s: %s references ((%s)), which is not passed with --var/--vars-file", label, field, name)
	}

	return f.checkLocalRefs(label, field, text, produced)
}

// checkLocalRefs checks one value's ((.:name)) references against what is produced.
func (f *varFlow) checkLocalRefs(label, field, text string, produced varSet) error {
	if bad := malformedLocalRef(text); bad != "" {
		return fmt.Errorf("%s: %s has %q, which is not a ((.:name)) or ((.:name.field)) reference", label, field, bad)
	}

	for _, ref := range LocalRefs(text) {
		if ref.Root == PendingCapture {
			err := checkPendingRef(label, field, ref, produced)
			if err != nil {
				return err
			}

			continue
		}

		switch {
		case produced[ref.Root]:
			continue
		case f.puts[ref.Root] && !f.gets[ref.Root] && !f.loadVars[ref.Root]:
			return fmt.Errorf("%s: %s references %s, but a put's facts are not available to later steps (as in Concourse, only a get's are)", label, field, ref)
		default:
			return fmt.Errorf("%s: %s references %s, which no load_var: or get: earlier in this plan produces", label, field, ref)
		}
	}

	return nil
}

// varField is one string field a var may appear in, addressed in place so
// RenderLocalVars can substitute through it.
type varField struct {
	name  string
	value *string
}

// varFields lists a step's substitutable string fields, so validation
// (checkStep) and run-time rendering (Step.RenderLocalVars) cannot drift
// apart. Adding a field here is what makes it both checked and rendered.
func varFields(step *Step) []varField {
	fields := make([]varField, 0, 4+len(step.Messages))
	fields = append(fields,
		varField{"run", &step.Run},
		varField{"image", &step.Image},
		varField{"dir", &step.Dir},
		varField{"file", &step.VarFile},
		varField{"question", &step.Question},
	)

	for i := range step.Messages {
		fields = append(fields, varField{fmt.Sprintf("messages[%d]", i), &step.Messages[i]})
	}

	// A release's approval names the version it would publish.
	if step.Approval != nil {
		fields = append(fields, varField{"approval.message", &step.Approval.Message})
	}

	return fields
}
