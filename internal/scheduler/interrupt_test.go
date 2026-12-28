package scheduler

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/pipeline"
)

// An interrupted run was never a failure verdict, so the task's on_failure: must not fire; hooks run detached from the cancelled context, so a misread would show. Not parallel: drainable's runner.
func TestAnInterruptedTaskNeverFiresOnFailure(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	failed := filepath.Join(dir, "failed")

	runner, target, st := drainable(t, dir, fmt.Sprintf(`
defaults:
  preflight:
    disabled: true
jobs:
  - name: build
    interruptible: true
    plan:
      - task: work
        inputs: []
        run: touch %s; sleep 30
        on_failure:
          task: noticed
          inputs: []
          run: touch %s
`, started, failed))

	drain, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := drainInBackground(drain, runner, target)

	waitForFile(t, started)
	cancel()
	waitForDrain(t, done, 20*time.Second)

	if got := queueStatuses(t, st); got != "running" {
		t.Errorf("queue = %q, want running: an interrupted build is the next start's to re-queue", got)
	}

	_, err := os.Stat(failed)
	if err == nil {
		t.Error("on_failure fired for an interrupted run")
	}
}

// A non-interruptible run's grace is armed by a shutdown, not at start: armed at start it was a ceiling on every build.
func TestARunHasNoDeadlineUntilShutdown(t *testing.T) {
	t.Parallel()

	runner := NewLocalRunner(nil, pipeline.Run{}, 1)
	runner.StopWith(t.Context())

	runCtx, _, end := runner.runContext(t.Context(), "demo", &config.Job{Name: "build"})
	defer end()

	if deadline, has := runCtx.Deadline(); has {
		t.Errorf("a healthy daemon gave the run a deadline of %s", deadline)
	}
}
