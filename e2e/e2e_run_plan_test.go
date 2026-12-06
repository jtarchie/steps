package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
)

// A run's page draws the steps it has not reached yet, so a reader can see how much is left: while the first step runs the other three are listed as not yet run and the head says one of four; when that step fails they stay, listed as not reached, and a block that has not started is one row that says how many steps it holds.
func TestARunPageDrawsThePlanItHasNotReached(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	release := filepath.Join(dir, "release")

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
  - task: gate
    inputs: []
    run: |
      touch `+started+`
      while [ ! -f `+release+` ]; do sleep 0.1; done
      exit 1
  - task: compile
    inputs: []
    run: "true"
  - in_parallel:
    - task: unit
      inputs: []
      run: "true"
    - task: lint
      inputs: []
      run: "true"
  - task: deploy
    inputs: []
    run: "true"
`)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)
	// Runs before the stop above: a failed assertion must not leave gate waiting and the daemon unable to stop.
	defer func() { _ = os.WriteFile(release, nil, 0o600) }()

	name := cli.PipelineName(path)

	served.trigger(t, name, "build")
	waitForFile(t, started)

	runID := newestRun(t, served.state, name, "build").ID
	page := "/p/" + name + "/runs/" + runID

	_, running := served.get(t, page)

	pending := between(t, running, `id="run-pending"`, `</section>`)
	for _, want := range []string{"3 steps not yet run", "compile", "in_parallel", "2 steps", "deploy"} {
		if !strings.Contains(pending, want) {
			t.Errorf("while gate runs, the pending section lacks %q:\n%s", want, pending)
		}
	}

	if strings.Contains(pending, "gate") {
		t.Errorf("the pending section lists the step that is running:\n%s", pending)
	}

	if progress := between(t, running, `id="run-progress"`, `</span></span>`); !strings.Contains(progress, "1 of 4 steps") {
		t.Errorf("the head does not count the plan: %q", progress)
	}

	err := os.WriteFile(release, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	waitForRunStatus(t, served.state, name, runID, "failed")

	_, failed := served.get(t, page)

	unreached := between(t, failed, `id="run-pending"`, `</section>`)
	for _, want := range []string{"3 steps not reached", "compile", "deploy"} {
		if !strings.Contains(unreached, want) {
			t.Errorf("after gate failed, the section lacks %q:\n%s", want, unreached)
		}
	}

	served.stop(t)
}
