package e2e

import (
	"strings"
	"testing"
)

// TestValidateWarnsOfAnInputOnlyAGuardedStepMakes: the run finds this only when the guard is false, after paying for every step before it.
func TestValidateWarnsOfAnInputOnlyAGuardedStepMakes(t *testing.T) {
	t.Parallel()

	const (
		reviewer = `
  - task: reviewer
    outputs: [review]
    when: "false"
    run: echo approve > review/decision`
		decide = `
  - task: decide
    inputs: [review]
    run: ls review`
		warned = `(decide): input "review" is made only by step "reviewer", which has a when: guard`
	)

	cases := map[string]struct {
		plan string
		want int
	}{
		"unguarded reader": {plan: reviewer + decide, want: 1},
		"said once, at the first reader": {plan: reviewer + decide + `
  - task: again
    inputs: [review]
    run: ls review`, want: 1},
		"renamed on both sides, made inside a guarded block": {plan: `
  - do:
    - task: reviewer
      outputs: [notes]
      output_mapping: {notes: review}
      run: echo approve > notes/decision
    when: "false"
  - task: decide
    inputs: [verdict]
    input_mapping: {verdict: review}
    run: ls verdict`, want: 1},
		"both inside one guarded block, only the maker guarded again": {plan: `
  - do:
    - task: reviewer
      outputs: [review]
      when: "false"
      run: echo approve > review/decision
    - task: decide
      inputs: [review]
      run: ls review
    when: "true"`, want: 1},
		"guarded reader": {plan: reviewer + decide + `
    when: test -s review/decision`},
		"an earlier step always makes it": {plan: `
  - task: guard
    outputs: [review]
    run: "true"` + reviewer + decide},
		"both inside one guarded block": {plan: `
  - do:
    - task: reviewer
      outputs: [review]
      run: echo approve > review/decision
    - task: decide
      inputs: [review]
      run: ls review
    when: "false"`},
		"an if and its else": {plan: reviewer + `
  - task: stand-in
    outputs: [review]
    when: "true"
    run: echo none > review/decision` + decide},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := writePipeline(t, t.TempDir(), "jobs:\n- name: build\n  plan:"+tc.plan)
			stderr := captureStderr(t)

			err := stepsRun(t, []string{"validate", path})
			if err != nil {
				t.Fatalf("validate refused what it should at most warn of: %v", err)
			}

			got := stderr()
			if n := strings.Count(got, "is made only by step"); n != tc.want {
				t.Errorf("%d warnings, want %d:\n%s", n, tc.want, got)
			}

			if tc.want > 0 && !strings.Contains(got, warned) {
				t.Errorf("stderr = %s\nwant it to contain %s", got, warned)
			}
		})
	}
}
