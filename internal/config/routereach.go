package config

import "fmt"

// routeEdges returns the positions the walk can move to after the step at segPos, where len(segment) means "past the end": the plan carried on out of this segment. It mirrors internal/pipeline's applyRouting rather than the field docs, because an edge missing here is a load error on a pipeline that works. So it errs toward MORE edges: a failure nothing catches ends the job and is no edge, but every way the runtime can fall through is one.
func routeEdges(step Step, segPos int, pos map[string]int) []int {
	next := segPos + 1
	edges := make([]int, 0, len(step.To)+1)

	// A guard skip moves on in declaration order whatever the routes say, and a try: does the same for a failure (or an infrastructure error) no route consumed.
	fallsThrough := step.When != nil || step.Try != nil

	verdicts := step.VerdictRoutes()
	for _, route := range verdicts {
		// A bare verdict is recorded and the plan carries on.
		if route.Target == "" {
			fallsThrough = true
		}
	}

	// Outside verdict mode a success always goes somewhere: its to: target, or the next step. In verdict mode there is no plain success — a step that emitted no verdict failed.
	_, routesSuccess := step.To["success"]
	if len(verdicts) == 0 && !routesSuccess {
		fallsThrough = true
	}

	if fallsThrough {
		edges = append(edges, next)
	}

	for _, entry := range step.RouteEntries() {
		if entry.Target == RouteTargetNext {
			edges = append(edges, next)

			continue
		}

		// validateRouteTargets has already refused a target that does not resolve.
		target, ok := pos[entry.Target]
		if ok {
			edges = append(edges, target)
		}
	}

	return edges
}

// CanFinishWithout reports whether a walk standing at from can reach the end of steps without running without again. By the graph, as the load check is: whether a command will exit 0 is not known here.
func CanFinishWithout(steps []Step, from, without int) bool {
	pos := make(map[string]int, len(steps))

	for i := range steps {
		name := stepName(steps[i])
		if _, taken := pos[name]; !taken && name != "" {
			pos[name] = i
		}
	}

	return reachableFrom(from, len(steps)+1, func(at int) []int {
		if at == len(steps) || at == without {
			return nil
		}

		return routeEdges(steps[at], at, pos)
	})[len(steps)]
}

// validateSegmentReachability refuses the two routing shapes the YAML alone proves are mistakes: a step no walk can arrive at, and a step from which no walk leaves the segment — a loop max_visits: can only end by failing the job (steps#346). Graph only: it never guesses whether a command exits 0, so a step whose only way out is a success it will never produce is not this check's business.
func validateSegmentReachability(job Job, segment []int, pos map[string]int) error {
	end := len(segment)
	forward := make([][]int, end)
	backward := make([][]int, end+1)

	for segPos, idx := range segment {
		forward[segPos] = routeEdges(job.Plan[idx], segPos, pos)
		for _, to := range forward[segPos] {
			backward[to] = append(backward[to], segPos)
		}
	}

	arrives := reachableFrom(0, end+1, func(at int) []int {
		if at == end {
			return nil
		}

		return forward[at]
	})
	leaves := reachableFrom(end, end+1, func(at int) []int { return backward[at] })

	// The loop first: a closed loop strands whatever follows it, and naming the stranded step would send the author to the symptom. Its LAST member is the one named, because that step cannot fall through (the step after it would be in the loop too), so its routes are what close the loop; an earlier member may route nothing at all.
	for segPos := end - 1; segPos >= 0; segPos-- {
		idx := segment[segPos]
		if arrives[segPos] && !leaves[segPos] {
			return fmt.Errorf("job %q step %d (%s): every outcome from here routes back into a loop no outcome leaves, so the job can only end in failure once max_visits runs out; give one outcome a target outside the loop, or %s", job.Name, idx, describeStep(job.Plan[idx]), RouteTargetNext)
		}
	}

	// Only the first: a step reachable solely through a dead one is the same mistake.
	for segPos, idx := range segment {
		if !arrives[segPos] {
			return fmt.Errorf("job %q step %d (%s): nothing routes here and the step before it never carries on into it (a failure no route catches ends the job), so it can never run; route an outcome here, or remove it", job.Name, idx, describeStep(job.Plan[idx]))
		}
	}

	return nil
}

// reachableFrom marks every position a walk from start can arrive at over edges, start included.
func reachableFrom(start, size int, edges func(int) []int) []bool {
	seen := make([]bool, size)
	seen[start] = true
	queue := []int{start}

	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]

		for _, to := range edges(at) {
			if !seen[to] {
				seen[to] = true
				queue = append(queue, to)
			}
		}
	}

	return seen
}

// describeStep names a step for an error: its kind and, when it has one, the name a route would use. A block has no name, so its kind and the plan index beside it are what identify it.
func describeStep(step Step) string {
	kind, _ := step.Kind()

	name := stepName(step)
	if name == "" {
		return string(kind)
	}

	return fmt.Sprintf("%s %q", kind, name)
}
