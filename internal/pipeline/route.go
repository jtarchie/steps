package pipeline

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/merkle"
	"github.com/jtarchie/steps/internal/outcome"
)

// outcomeKey collapses a step's result into the single string a to: map is
// keyed by. This is the routing extension seam: an agent's emitted verdict, or
// the binary success/failure of a task/put/verdict-less agent, and (later, with
// no change elsewhere) a task's raw exit code, all become a key here.
//
// An Errored (infrastructure) or Aborted (ctx-canceled) step is NOT routable —
// it produces no key, so the error propagates and fails/aborts the job exactly
// as today. This is what stops a to.failure loop from spinning during a
// SIGINT shutdown or masking a docker/transport outage.
func outcomeKey(ctx context.Context, stepErr error, verdict string) (key string, routable bool) {
	if verdict != "" {
		return verdict, true
	}

	switch outcome.Classify(ctx, stepErr) {
	case outcome.Succeeded:
		return "success", true
	case outcome.Failed:
		return "failure", true
	case outcome.Errored, outcome.Aborted:
		return "", false
	default:
		return "", false
	}
}

// resolveTransition decides where the plan goes after the step at position i in
// steps produced stepErr (and, for an agent, verdict). visits[i] is how many
// times step i has ALREADY executed this run — the caller increments it on a
// stepRan disposition before calling this, so a backward route that would push
// executions past step.MaxVisits exhausts instead, unless the plan can still
// finish without step i: that jump is step i's last, and lastJump remembers it.
//
// It returns routed=false (nextIndex/key unused) when the step has no to:, or
// its outcome isn't routable, or no to: key matches — in every such case the
// caller keeps today's behavior (fall through on success, fail the job on
// failure). When it routes on a failure, the caller must CONSUME the error
// (set it nil) so the job doesn't also fail — see runSteps. key is the
// outcome key the transition actually matched (a verdict, or "success"/
// "failure"); runSteps surfaces it into the routed-to step's Handoff (see
// internal/agent's Handoff.RouteKey) rather than discarding it as before.
func resolveTransition(ctx context.Context, steps []config.Step, i int, step config.Step, stepErr error, verdict string, visits map[int]int, lastJump map[int]bool) (nextIndex int, routed bool, key string, exhaustedErr error) {
	if !step.Routes() {
		return 0, false, "", nil
	}

	matchedKey, routable := outcomeKey(ctx, stepErr, verdict)
	if !routable {
		return 0, false, "", nil
	}

	// A verdict the author declared but gave no target — the classify-and-carry-on
	// spelling — routes nowhere, exactly like an unmatched key: the plan falls
	// through in declaration order and the verdict stays on the record.
	target, ok := step.RouteFor(matchedKey)
	if !ok {
		return 0, false, "", nil
	}

	// The reserved positional target: continue in declaration order. It still
	// ROUTES rather than falling through — a to: failure: next means "carry on
	// anyway", which only works if the caller consumes the error the way it
	// does for any other route.
	if target == config.RouteTargetNext {
		if lastJump[i+1] {
			return 0, false, "", exhausted(steps[i+1], stepErr)
		}

		return i + 1, true, matchedKey, nil
	}

	targetIndex, found := indexOfStep(steps, target)
	if !found {
		// Load-time validation guarantees the target resolves within the
		// segment, so this is a defensive belt — treat an unresolvable target
		// as "don't route" rather than crash.
		return 0, false, "", nil
	}

	exhaustedErr = spendJump(steps, i, step, targetIndex, stepErr, visits, lastJump)
	if exhaustedErr != nil {
		return 0, false, "", exhaustedErr
	}

	return targetIndex, true, matchedKey, nil
}

// spendJump charges the jump from step i to target against max_visits, and is the job's failure when there is none left to take.
func spendJump(steps []config.Step, i int, step config.Step, target int, stepErr error, visits map[int]int, lastJump map[int]bool) error {
	if target <= i && visits[i] >= step.MaxVisits {
		// A when: guard may skip the step on the way back in, so its loop has no last pass to name.
		if step.When != nil || !config.CanFinishWithout(steps, target, i) {
			return exhausted(step, nil)
		}

		lastJump[i] = true
	}

	if lastJump[target] {
		return exhausted(steps[target], stepErr)
	}

	return nil
}

// exhausted is the job failure of a loop out of visits. The failure that sent the plan back is quoted, not wrapped: it is why the loop did not end, but the job's own failure is the limit.
func exhausted(step config.Step, cause error) error {
	err := fmt.Errorf("step %q exceeded max_visits %d", executedStepName(step), step.MaxVisits)
	if cause != nil {
		err = fmt.Errorf("%w: %v", err, cause) //nolint:errorlint // quoted on purpose
	}

	return outcome.Fail(err) //nolint:wrapcheck // the intended failure marker, not an opaque external error
}

// applyRouting computes the index of the next step after step i executed with
// outcome stepErr (and verdict), and consumes the error when the step routes
// on it. It returns the default i+1 (and routedKey="") when the step has no
// to: or didn't run, so a routing-free plan behaves exactly as a straight
// line. A backward route past max_visits yields exhaustedErr (a job-level
// failure) instead of routing. routedKey is non-empty only when the step
// actually routed; the walk discards it, and only tests read it.
func applyRouting(ctx context.Context, steps []config.Step, i int, step config.Step, disposition stepDisposition, verdict string, stepErr error, visits map[int]int, lastJump map[int]bool) (nextIndex int, routedKey string, consumedErr, exhaustedErr error) {
	replayed := disposition == stepResumed && verdict != ""
	if !step.Routes() || (disposition != stepRan && !replayed) {
		return i + 1, "", stepErr, nil
	}

	target, routed, key, exhaustedErr := resolveTransition(ctx, steps, i, step, stepErr, verdict, visits, lastJump)
	if exhaustedErr != nil {
		return 0, "", stepErr, exhaustedErr
	}

	if routed {
		reportRoute(ctx, steps, i, step, target, key, visits, replayed)

		return target, key, nil, nil // consume the outcome — the job does not also fail
	}

	return i + 1, "", stepErr, nil
}

// reportRoute prints the jump a to:/verdicts: transition just took.
//
// Routing was entirely invisible: the computation happened here and said
// nothing, so a loop looked like a step repeating for no reason, and the first
// hint that jumping was even involved was "exceeded max_visits" at the end.
//
// The counter tracks the ROUTING step, not the target: max_visits bounds how
// many times this step may execute (see resolveTransition), so its own count
// against its own bound is the number that says how close the loop is to
// exhausting.
func reportRoute(ctx context.Context, steps []config.Step, i int, step config.Step, target int, key string, visits map[int]int, replayed bool) {
	from, to := executedStepName(step), routeTargetName(steps, target)

	progress := fmt.Sprintf("visit %d", visits[i])
	if step.MaxVisits > 0 {
		progress = fmt.Sprintf("visit %d/%d", visits[i], step.MaxVisits)
	}

	if replayed {
		progress += ", replayed"
	}

	events.RouteNote(ctx, fmt.Sprintf("route: %s --%s--> %s (%s)", from, key, to, progress), to)
	slog.InfoContext(ctx, "job.route", "from", from, "key", key, "to", to, "visit", visits[i], "max_visits", step.MaxVisits, "replayed", replayed)
}

// foldStepUnskippable ORs step's own unskippability into chainUnskippable in
// one call, keeping runSteps's own branch count down. On the false->true
// transition it prints why, once — the point at which the rest of this chain
// stopped being cacheable. Whether it is is merkle.UncacheableReason's call,
// the same one the planner makes; this only says so. That a when: guard or a
// to: route silently disables caching downstream used to produce no output at
// all: the user saw steps re-running and had to infer the rule.
func foldStepUnskippable(ctx context.Context, cfg *config.Config, step config.Step, chainUnskippable bool) (bool, error) {
	reason, err := merkle.UncacheableReason(cfg, step)
	if err != nil {
		return chainUnskippable, err //nolint:wrapcheck // merkle's "resolve task: …" is the text the run has always reported
	}

	unskippable := reason != ""

	if unskippable && !chainUnskippable {
		name := executedStepName(step)
		if kind, ok := step.Kind(); name == "" && ok {
			name = string(kind)
		}

		notef(ctx, "note: %s makes this chain uncacheable (%s)", name, reason)
		slog.DebugContext(ctx, "job.uncacheable", "step", name, "reason", reason)
	}

	return chainUnskippable || unskippable, nil
}

// routeTargetName names the step a route landed on, for the log line.
//
// `to: next` on the LAST step of a segment resolves one past the end, which is
// the same place an unrouted final step goes. That is a legal destination and
// not a step, so it is named rather than indexed — a bare steps[target] here
// panics on exactly the pipeline whose last outcome says "just carry on".
func routeTargetName(steps []config.Step, target int) string {
	if target >= len(steps) {
		return "end of plan"
	}

	return executedStepName(steps[target])
}

// indexOfStep returns the position of the step named name (its task/put/agent
// value) in steps, searching the single segment slice runSteps is handed.
//
// It asks config.Step.DisplayName rather than executedStepName because a jump
// target is resolved against exactly the names LOAD TIME validated (see
// config.stepName and segmentPositions). The two differ for load_var:, which
// records the var it captures in the execution log but is not a routable step
// — matching it here would let `to: {failure: report}` land on a `load_var:
// report` sitting earlier in the segment instead of the task of that name the
// loader resolved it to, and a backward jump to it fails the job on
// max_visits.
func indexOfStep(steps []config.Step, name string) (int, bool) {
	for i := range steps {
		if steps[i].DisplayName() == name {
			return i, true
		}
	}

	return 0, false
}
