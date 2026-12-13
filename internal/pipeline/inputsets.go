package pipeline

// Input sets: which versions one build binds, for every get in the plan.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/merkle"
	rsrc "github.com/jtarchie/steps/internal/resource"
)

// setResolution is everything the planner and the executor need to agree on:
// the sets themselves, which resources fan out, and — when there are no sets
// — why.
type setResolution struct {
	// sets, in build order. One per unconsumed step of the widest every-get;
	// exactly one for a plan with no every-get at all. Empty means nothing
	// to build.
	sets []merkle.InputSet
	// everyInputs names the gets that fan out, so the executor knows whose
	// cursor each set advances.
	everyInputs []everyInput
	// resources names the resource behind every get, fixed or fanning, so a
	// build's record can say which resource each binding is a version of.
	resources map[string]string
	// recorded is true when the sets are the builds a resumed run was
	// created with (resumeInputSets), which the run already took and recorded
	// when it created them, or a replay copied from the run it forked.
	recorded bool
	// rerun is true when the one set is a build being re-run (rerunInputSets):
	// recorded under the new run, like any build, but taking nothing, since
	// the original took these versions when it was created.
	rerun bool
	// blocking names resources that could bind nothing at all — no
	// unconsumed version, no held version — which is what stops sets being
	// built and what the "no versions" report should say.
	blocking []string
	// superseded counts the waiting versions supersede: dropped because a newer one of the same group waits behind them.
	superseded int
}

// everyInput is one fanning get: the name it binds under in a set, and the
// resource whose cursor its binding advances. The two differ when a get
// aliases a resource (get: x, resource: y), and conflating them is how a
// second get of the same resource lost its own version.
type everyInput struct {
	input    string
	resource string
}

// resolveInputSets computes the input sets ONE run will build, Concourse's
// way: each every-get advances one step per set through its unconsumed
// versions, in lockstep with its siblings; a get whose versions run out
// HOLDS — at its last unconsumed from this round, else at the newest version
// its cursor has already covered. Non-every gets bind their single resolved
// version into every set.
//
// The hold rule is what makes the common case right, not just the edge.
// Updates rarely arrive in matched pairs; the steady state is one resource
// moving at a time. b2 arriving alone means a has zero unconsumed and b has
// one — exactly one set, (a@held, b2); a2 arriving later gives (a2, b@held).
// The diagonal (a1,b1),(a2,b2),(a3,b3-held) is the same rule applied when
// several inputs happen to have backlogs at once.
//
// Resolution goes through the SAME cache the planner and executor share, so
// a set is made of exactly the versions either would have resolved alone —
// reimplementing selection here is how hashes would drift.
func resolveInputSets(
	ctx context.Context, cfg *config.Config, plan []config.Step, pinned map[string]string,
	cache *rsrc.Cache, cursor *versionCursor, history *resourceHistory,
) (setResolution, error) {
	inputs, resolution, err := gatherInputs(ctx, cfg, plan, pinned, cache, cursor, history)
	if err != nil {
		return setResolution{}, err
	}

	resolution.sets = assembleSets(inputs, resolution)

	return resolution, nil
}

// setInputs is the raw material sets are assembled from.
type setInputs struct {
	fixed      merkle.InputSet
	unconsumed map[string][]map[string]any
	held       map[string]map[string]any
}

func gatherInputs(
	ctx context.Context, cfg *config.Config, plan []config.Step, pinned map[string]string,
	cache *rsrc.Cache, cursor *versionCursor, history *resourceHistory,
) (setInputs, setResolution, error) {
	inputs := setInputs{
		fixed:      merkle.InputSet{},
		unconsumed: map[string][]map[string]any{},
		held:       map[string]map[string]any{},
	}

	var resolution setResolution

	for i := range plan {
		if plan[i].Get == "" {
			continue
		}

		err := gatherOneInput(ctx, cfg, plan[i], pinned, cache, cursor, history, &inputs, &resolution)
		if err != nil {
			return setInputs{}, setResolution{}, err
		}
	}

	err := refuseUntakenPin(inputs.fixed, pinned)
	if err != nil {
		return setInputs{}, setResolution{}, err
	}

	return inputs, resolution, nil
}

// refuseUntakenPin fails a pinned run none of whose gets took the pin. A get
// whose versions do not carry the pinned fields is passed over rather than
// failed, so a misspelled field would otherwise build the latest of
// everything and call it the pinned version. A plan with no get has nothing to
// take one.
func refuseUntakenPin(fixed merkle.InputSet, pinned map[string]string) error {
	if len(pinned) == 0 || len(fixed) == 0 {
		return nil
	}

	for _, version := range fixed {
		if rsrc.MatchesPin(version, pinned) {
			return nil
		}
	}

	fields := slices.Sorted(maps.Keys(pinned))

	return fmt.Errorf("no version matches pin %v: no get in this job has versions with the field(s) %s", pinned, strings.Join(fields, ", "))
}

func gatherOneInput(
	ctx context.Context, cfg *config.Config, step config.Step, pinned map[string]string,
	cache *rsrc.Cache, cursor *versionCursor, history *resourceHistory,
	inputs *setInputs, resolution *setResolution,
) error {
	res, _, versions, err := cache.ResolveVersionsCached(ctx, cfg, step, pinned)
	if err != nil {
		return err //nolint:wrapcheck // ResolveVersions names the get
	}

	if resolution.resources == nil {
		resolution.resources = map[string]string{}
	}

	resolution.resources[step.Get] = res.Name

	// A CLI pin collapses every-mode to a single named version (see
	// resource.ResolveVersions), so a pinned run builds exactly one set and —
	// via the existing take exemption — consumes nothing.
	if bindsOneVersion(step, pinned, cache) {
		// Narrowing to one version is SelectVersion's job and it errors on an
		// empty list, so this list has an entry; say so rather than index
		// into the promise.
		if len(versions) == 0 {
			return fmt.Errorf("get %q: resolved to no version", step.Get)
		}

		inputs.fixed[step.Get] = versions[len(versions)-1]

		return nil
	}

	for _, prior := range resolution.everyInputs {
		if prior.resource == res.Name {
			// Also guarded at load; kept here because a silent second cursor
			// over one resource is the failure mode.
			return fmt.Errorf(
				"get %q: two version: every gets resolve to resource %q, which would share one cursor", step.Get, res.Name)
		}
	}

	resolution.everyInputs = append(resolution.everyInputs, everyInput{input: step.Get, resource: res.Name})

	if step.Supersede != "" {
		var dropped int

		versions, dropped = newestPerGroup(versions, step.Supersede)
		resolution.superseded += dropped
	}

	inputs.unconsumed[step.Get] = versions

	if len(versions) == 0 {
		hold := cursor.heldVersion(res.Name, history.get(res.Name))
		if hold == nil {
			resolution.blocking = append(resolution.blocking, res.Name)

			return nil
		}

		inputs.held[step.Get] = hold
	}

	return nil
}

// assembleSets pairs the gathered inputs into build order: set i binds each
// every-get's i-th unconsumed version, holding when a shorter input runs out.
func assembleSets(inputs setInputs, resolution setResolution) []merkle.InputSet {
	if len(resolution.everyInputs) == 0 {
		return []merkle.InputSet{inputs.fixed}
	}

	setCount := 0
	for _, versions := range inputs.unconsumed {
		setCount = max(setCount, len(versions))
	}

	// Nothing unconsumed anywhere is idle, not an error; an input that can
	// bind nothing at all blocks the fan-out and is named.
	if setCount == 0 || len(resolution.blocking) > 0 {
		return nil
	}

	sets := make([]merkle.InputSet, 0, setCount)
	for i := range setCount {
		sets = append(sets, assembleOneSet(inputs, resolution.everyInputs, i))
	}

	return sets
}

// assembleOneSet binds set i: fixed versions everywhere, and per every-get
// its i-th unconsumed version — holding at the last one, or at the held
// fallback, when it runs out.
func assembleOneSet(inputs setInputs, everyInputs []everyInput, i int) merkle.InputSet {
	set := merkle.InputSet{}

	for input, version := range inputs.fixed {
		set[input] = version
	}

	for _, every := range everyInputs {
		versions := inputs.unconsumed[every.input]

		switch {
		case i < len(versions):
			set[every.input] = versions[i]
		case len(versions) > 0:
			set[every.input] = versions[len(versions)-1]
		default:
			set[every.input] = inputs.held[every.input]
		}
	}

	return set
}

// heldVersion is where an exhausted every-get holds: the newest candidate its
// cursor has already covered — Concourse's `check_order <=` fallback, which
// degrades gracefully when the exact marked version has been pruned.
//
// candidates is the same list resolution would choose from (green-filtered
// for a passed:-gated resource, so a held version has passed too). The
// cache's filtered entry cannot answer this: it has, by construction,
// removed exactly the versions the fallback needs.
func (c *versionCursor) heldVersion(resourceName string, candidates []map[string]any) map[string]any {
	if c == nil {
		return nil
	}

	mark := c.marks[resourceName]
	orders := c.orders[resourceName]

	var (
		best      map[string]any
		bestOrder int64
	)

	for _, version := range candidates {
		key, ok := encodeVersion(version)
		if !ok {
			continue
		}

		order, known := orders[key]
		if !known || order > mark {
			continue
		}

		if best == nil || order > bestOrder {
			best, bestOrder = version, order
		}
	}

	return best
}

// blockingReport names what stops a fan-out, for the "no versions" message.
func (r setResolution) blockingReport() string {
	return strings.Join(r.blocking, ", ")
}

// bindsOneVersion is every get but an unpinned version: every one; an upload is one version however the step asks.
func bindsOneVersion(step config.Step, pinned map[string]string, cache *rsrc.Cache) bool {
	mode, _ := rsrc.VersionMode(step)

	return mode != rsrc.ModeEvery || len(pinned) > 0 || cache.Uploaded(step.Get)
}
