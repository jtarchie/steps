package e2e

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestRouteNextOffTheEndOfThePlanDoesNotPanic drives the whole runner over the
// shape the unit tests could not reach: `to: { failure: next }` on the LAST
// step of a plan.
//
// The route resolves one past the end — where an unrouted final step goes
// anyway — and the two places that then wanted to look up "the step routed to"
// both indexed the slice. Both were a hard panic, taking the process down on a
// pipeline whose last outcome says nothing more than "carry on". The route also
// has to CONSUME the failure, or a job that said to keep going still exits red.
func TestRouteNextOffTheEndOfThePlanDoesNotPanic(t *testing.T) {
	t.Parallel()

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: j
  plan:
  - task: probe
    inputs: []
    run: exit 1
    to:
      failure: next
`)

	mustRun(t, path)
}

// repairLoop is a judge (unit) and a worker (repair) that jumps back to it: unit passes once repair has run good times. failure is how unit reaches repair.
func repairLoop(t *testing.T, good int, failure string) (string, string, string) {
	t.Helper()

	dir := t.TempDir()
	repairs, tests := filepath.Join(dir, "repairs.log"), filepath.Join(dir, "tests.log")

	return writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: build
  plan:
  - task: unit
    run: |
      echo tested >> %[2]s
      touch %[1]s
      test "$(wc -l < %[1]s)" -ge %[3]d
    to: { success: ship, failure: %[4]s }
  - task: repair
    run: echo repaired >> %[1]s
    to: { success: unit }
    max_visits: 2
  - task: ship
    run: echo shipped
`, repairs, tests, good, failure)), repairs, tests
}

// max_visits: 2 used to fail the job the moment the second repair finished, with nothing having looked at it.
func TestTheLastRepairIsTestedBeforeTheLoopGivesUp(t *testing.T) {
	t.Parallel()

	path, repairs, tests := repairLoop(t, 2, "repair")

	mustRun(t, "run", path, "--job", "build")
	assertLineCount(t, repairs, 2)
	assertLineCount(t, tests, 3)
}

// The limit still holds: no third repair, and the job says both that it ran out and why the loop had not ended. A resume tests once more and buys no repair.
func TestALoopOutOfVisitsFailsOnTheJudgesFailure(t *testing.T) {
	t.Parallel()

	for _, failure := range []string{"repair", "next"} {
		path, repairs, tests := repairLoop(t, 9, failure)

		var err error

		out := captureStdout(t, func() { err = stepsRun(t, []string{"run", path, "--job", "build"}) })
		if err == nil || !strings.Contains(err.Error(), `step "repair" exceeded max_visits 2: `) || !strings.Contains(err.Error(), "unit") {
			t.Fatalf("failure: %s: err = %v, want the limit and unit's failure", failure, err)
		}

		assertLineCount(t, repairs, 2)
		assertLineCount(t, tests, 3)

		err = stepsRun(t, []string{"run", path, "--resume", resumeID(t, out)})
		if err == nil || !strings.Contains(err.Error(), "exceeded max_visits 2") {
			t.Errorf("failure: %s: resume = %v, want the same limit", failure, err)
		}

		assertLineCount(t, repairs, 2)
		assertLineCount(t, tests, 4)
	}
}

// A tolerated failure carries on into the spent step in declaration order, with no route to refuse.
func TestFallingIntoASpentStepIsTheLimitToo(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	repairs := filepath.Join(dir, "repairs.log")

	path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: build
  timeout: 20s
  plan:
  - try:
      task: unit
      run: exit 1
    to: { success: ship }
  - task: repair
    run: echo repaired >> %s
    to: { success: unit }
    max_visits: 2
  - task: ship
    run: echo shipped
`, repairs))

	err := stepsRun(t, []string{"run", path, "--job", "build"})
	if err == nil || !strings.Contains(err.Error(), `step "repair" exceeded max_visits 2`) {
		t.Errorf("err = %v, want the limit", err)
	}

	assertLineCount(t, repairs, 2)
}
