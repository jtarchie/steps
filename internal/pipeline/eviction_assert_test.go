package pipeline

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jtarchie/steps/internal/venue"
)

// An assert:ed task runs its command as data, so its eviction arrives through runCaptured rather than the plain run path: it must still spend no attempts and fire on_error, not on_failure.
func TestAnEvictedAssertedTaskIsNotItsVerdict(t *testing.T) {
	commands := reclaimPlacedSteps(t)

	dir := t.TempDir()
	ctx, cfg, provider, st, _ := borrowedRunWith(t, `
jobs:
- name: build
  plan:
  - do:
    - task: doomed
      tags: [gpu]
      attempts: 5
      run: echo never-finishes
      assert: { code: 0 }
    on_failure:
      task: note
      run: echo failed > `+filepath.Join(dir, "on-failure.txt")+`
    on_error:
      task: note
      run: echo errored > `+filepath.Join(dir, "on-error.txt")+`
`, gpuWorker)

	var err error

	_ = captureStdout(t, func() { err = RunJob(ctx, cfg, &cfg.Jobs[0], st, Run{Provider: provider}) })
	if !errors.Is(err, venue.ErrEvicted) {
		t.Fatalf("RunJob = %v, want the eviction", err)
	}

	if got := commands.Load(); got != 1 {
		t.Errorf("the reclaimed machine was sent %d commands, want 1: the eviction was billed to the author's attempts:", got)
	}

	_, statErr := os.Stat(filepath.Join(dir, "on-error.txt"))
	if statErr != nil {
		t.Errorf("on_error did not fire: %v", statErr)
	}

	_, statErr = os.Stat(filepath.Join(dir, "on-failure.txt"))
	if statErr == nil {
		t.Error("on_failure fired for a machine the cloud took away")
	}
}
