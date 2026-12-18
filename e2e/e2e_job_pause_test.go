package e2e

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
)

// TestAPausedJobWaitsWhileTheRestOfThePipelineRuns: steps jobs pause is Concourse's pause-job — one job stops starting builds, its queued one waits rather than being dropped, every other job goes on, and unpause builds what waited. A person's trigger of it is refused, which is where steps leaves Concourse (docs/conformance.md).
func TestAPausedJobWaitsWhileTheRestOfThePipelineRuns(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	built, deployed := filepath.Join(dir, "built.txt"), filepath.Join(dir, "deployed.txt")
	path := filepath.Join(dir, "two.yml")

	err := os.WriteFile(path, []byte(`
jobs:
  - name: build
    plan:
      - task: note
        inputs: []
        run: echo ran >> `+built+`
  - name: deploy
    plan:
      - task: note
        inputs: []
        run: echo ran >> `+deployed+`
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	served := startWebFor(t, path)
	defer served.stop(t)

	name := cli.PipelineName(path)

	jobs := func(verb string) {
		t.Helper()

		err := stepsRun(t, []string{"jobs", verb, "build", "-p", name, "--target", served.target()})
		if err != nil {
			t.Fatalf("steps jobs %s build: %v", verb, err)
		}
	}

	jobs("pause")

	trigger := fmt.Sprintf("http://%s/p/%s/jobs/build/trigger", served.addr, name)
	if status := postEmpty(t, trigger); status != http.StatusConflict {
		t.Errorf("a trigger of a paused job answered %d, want 409", status)
	}

	// What a new version queues while the job is paused.
	enqueueDirectly(t, served.state, name, "build")

	served.trigger(t, name, "deploy")
	waitForLines(t, deployed, 1)

	time.Sleep(drainIdleWindow)

	if got := countLines(t, built); got != 0 {
		t.Fatalf("a paused job ran %d times, want 0", got)
	}

	if !queueHasPending(t, served.state, name) {
		t.Error("the paused job's queued row is gone, so unpausing would build nothing")
	}

	if _, page := served.get(t, "/p/"+name+"/jobs/build/detail"); !strings.Contains(page, "st-paused") || !strings.Contains(page, "/jobs/build/unpause") {
		t.Error("the job's page neither says it is paused nor offers to unpause it")
	}

	requirePausedJobListed(t, name, served.state)

	jobs("unpause")
	waitForLines(t, built, 1)
}

func requirePausedJobListed(t *testing.T, name, state string) {
	t.Helper()

	listed := captureStdout(t, func() {
		err := stepsRun(t, []string{"jobs", "-p", name, "--db", state})
		if err != nil {
			t.Errorf("steps jobs: %v", err)
		}
	})
	if !strings.Contains(listed, "PAUSED JOB") || !strings.Contains(listed, "build") {
		t.Errorf("steps jobs does not list the paused job:\n%s", listed)
	}
}
