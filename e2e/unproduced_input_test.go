package e2e

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestAnInputASkippedStepNeverMadeNamesThatStep: the error was an lstat of the daemon's own artifacts directory, which read as a step running on the wrong machine rather than as an earlier when: that was false.
func TestAnInputASkippedStepNeverMadeNamesThatStep(t *testing.T) {
	t.Parallel()

	const decide = `
  - task: decide
    inputs: [review]
    run: ls review
`

	cases := map[string]struct{ plan, want string }{
		"task": {
			plan: `
  - task: reviewer
    outputs: [review]
    when: "false"
    run: echo approve > review/decision` + decide,
			want: `input "review": artifact "review" was never produced: step "reviewer", which outputs it, was skipped (when: guard was false)`,
		},
		"renamed output, nested in a guarded block": {
			plan: `
  - do:
    - try:
        in_parallel:
        - task: reviewer
          outputs: [notes]
          output_mapping: {notes: review}
          run: echo approve > notes/decision
    when: "false"` + decide,
			want: `step "reviewer", which outputs it, was skipped (when: guard was false)`,
		},
		"a tolerated failure is not a skip": {
			plan: `
  - try:
      task: reviewer
      outputs: [review]
      run: exit 1` + decide,
			want: `artifact "review" was never produced in this build: the step that outputs it did not run or did not finish`,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := writePipeline(t, t.TempDir(), "jobs:\n- name: build\n  plan:"+tc.plan)

			err := stepsRun(t, []string{"run", path, "--job", "build"})
			if err == nil {
				t.Fatal("the run passed, want the missing input to fail it")
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v\nwant it to contain %s", err, tc.want)
			}

			if strings.Contains(err.Error(), string(filepath.Separator)+"artifacts"+string(filepath.Separator)) {
				t.Errorf("error names the daemon's own directory: %v", err)
			}
		})
	}
}
