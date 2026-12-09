package config

import (
	"strings"
	"testing"
)

// TestSegmentReachability pins the edge model validateSegmentReachability walks against what internal/pipeline's applyRouting does. The accepted shapes matter as much as the refused ones: each is a way the runtime falls through that a stricter model would turn into a load error on a working pipeline.
func TestSegmentReachability(t *testing.T) {
	t.Parallel()

	task := func(name string, to map[string]string) Step {
		step := Step{Task: name, Run: "true", To: to}
		if to != nil {
			step.MaxVisits = 2
		}

		return step
	}
	away := map[string]string{"success": "end", "failure": "end"}

	cases := map[string]struct {
		plan []Step
		want string
	}{
		"both outcomes routed past a step strand it": {
			plan: []Step{task("a", away), task("dead", nil), task("end", nil)},
			want: `step 1 (task "dead"): nothing routes here`,
		},
		"every verdict routed past a step strands it": {
			plan: []Step{
				{Agent: "judge", Verdicts: []VerdictRoute{{Name: "yes", Target: "end"}, {Name: "no", Target: "end"}}},
				task("dead", nil),
				task("end", nil),
			},
			want: `step 1 (task "dead"): nothing routes here`,
		},
		"a stranded block is named by its kind": {
			plan: []Step{task("a", away), {InParallel: &InParallel{Steps: []Step{task("x", nil)}}}, task("end", nil)},
			want: `step 1 (in_parallel): nothing routes here`,
		},
		"only the first stranded step is reported": {
			plan: []Step{task("a", away), task("dead", nil), task("also-dead", nil), task("end", nil)},
			want: `step 1 (task "dead")`,
		},
		"a when: guard skip falls into the next step": {
			plan: []Step{
				{Task: "a", Run: "true", When: &WhenSpec{}, To: away},
				task("only-when-skipped", nil),
				task("end", nil),
			},
		},
		"a try: carries on past a failure no route consumed": {
			plan: []Step{
				{Try: &Step{Task: "a", Run: "true"}, To: map[string]string{"success": "end"}},
				task("after-failure", nil),
				task("end", nil),
			},
		},
		"a bare verdict carries on": {
			plan: []Step{
				{Agent: "judge", Verdicts: []VerdictRoute{{Name: "yes", Target: "end"}, {Name: "unsure"}}},
				task("after-unsure", nil),
				task("end", nil),
			},
		},
		"next reaches the step after, block or not": {
			plan: []Step{
				{Agent: "judge", Verdicts: []VerdictRoute{{Name: "yes", Target: RouteTargetNext}, {Name: "no", Target: "end"}}},
				{InParallel: &InParallel{Steps: []Step{task("x", nil)}}},
				task("end", nil),
			},
		},
		"a loop with a verdict that leaves it": {
			plan: []Step{
				task("draft", nil),
				{Agent: "critic", MaxVisits: 3, Verdicts: []VerdictRoute{{Name: "approve", Target: RouteTargetNext}, {Name: "revise", Target: "draft"}, {Name: "failure", Target: "draft"}}},
				task("publish", nil),
			},
		},
		"a loop left by an unrouted success": {
			plan: []Step{task("a", nil), task("b", map[string]string{"failure": "a"})},
		},
		"a loop every outcome stays inside": {
			plan: []Step{
				task("draft", nil),
				{Agent: "critic", MaxVisits: 3, Verdicts: []VerdictRoute{{Name: "revise", Target: "draft"}, {Name: "reject", Target: "draft"}}},
				task("publish", nil),
			},
			want: `step 1 (agent "critic"): every outcome from here routes back into a loop`,
		},
		"the loop is named by the step whose routes close it": {
			plan: []Step{
				task("a", nil),
				task("b", nil),
				task("c", map[string]string{"success": "b", "failure": "a"}),
			},
			want: `step 2 (task "c"): every outcome from here routes back into a loop`,
		},
		"a step that only routes to itself": {
			plan: []Step{task("spin", map[string]string{"success": "spin", "failure": "spin"})},
			want: `step 0 (task "spin"): every outcome from here routes back into a loop`,
		},
		"a closed loop on a side branch, stranding nothing": {
			plan: []Step{
				task("a", map[string]string{"success": "end", "failure": "trap"}),
				task("trap", map[string]string{"success": "trap", "failure": "trap"}),
				task("end", nil),
			},
			want: `step 1 (task "trap"): every outcome from here routes back into a loop`,
		},
		"a closed loop nothing reaches is reported as stranded": {
			plan: []Step{
				task("a", away),
				task("trap", map[string]string{"success": "trap", "failure": "trap"}),
				task("end", nil),
			},
			want: `step 1 (task "trap"): nothing routes here`,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			segment := make([]int, len(tc.plan))
			for i := range segment {
				segment[i] = i
			}

			err := validateSegment(Job{Name: "j", Plan: tc.plan}, segment)

			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("a shape the runtime can walk was refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("want an error containing %q, got: %v", tc.want, err)
			}
		})
	}
}
