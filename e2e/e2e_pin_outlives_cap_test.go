package e2e

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/store/sqlite"
)

// TestAQueuedPinOutlivesTheVersionHistoryCap: a queued trigger pinned to a version keeps that version through version_history:, however many newer ones land before the trigger is claimed — or the run it was promised cannot be built.
func TestAQueuedPinOutlivesTheVersionHistoryCap(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	path := writePipeline(t, dir, `
defaults:
  version_history: 1

resources:
- name: push
  type: webhook
  source:
    provider: github
    secret_env: STEPS_TEST_UNSET_SECRET
    version:
      sha: 'payload.after'
jobs:
- name: triage
  plan:
  - get: push
  - task: note
    inputs: [push]
    run: cat push/version.json
`)

	state := filepath.Join(dir, "daemon.db")
	name := cli.PipelineName(path)

	deliver := func(sha string) {
		t.Helper()

		captured := filepath.Join(dir, sha+".http")
		writeCaptured(t, captured, "POST / HTTP/1.1\nX-GitHub-Event: push\nX-GitHub-Delivery: "+sha+"\nContent-Type: application/json\n\n{\"after\":\""+sha+"\"}\n")

		err := stepsRun(t, []string{"run", path, "--db", state, "--deliver", "push=" + captured})
		if err != nil {
			t.Fatalf("steps run --deliver %s: %v", sha, err)
		}
	}

	deliver("aaa")

	st, err := sqlite.OpenStore(state, name)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}

	// What `steps runs trigger --pin sha=aaa` queues, left unclaimed while newer deliveries land.
	_, err = st.EnqueuePinnedJob(t.Context(), "triage", "trigger, pinned (test)", `{"sha":"aaa"}`, "")
	_ = st.Close()

	if err != nil {
		t.Fatalf("EnqueuePinnedJob: %v", err)
	}

	deliver("bbb")
	deliver("ccc")

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	waitForQueueSuccess(t, served.state, name, 1)
	served.stop(t)

	st, err = sqlite.OpenStore(served.state, name)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}

	defer func() { _ = st.Close() }()

	got := runVersions(t, st, "triage", "push")
	if len(got) != 4 || len(got[0]) != 1 || !strings.Contains(got[0][0], `"aaa"`) {
		t.Fatalf("runs were created with %q, newest first; want the pinned run on aaa", got)
	}
}
