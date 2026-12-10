package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store/sqlite"
)

// One worker and the job's one max_in_flight slot are exactly what block the newer build behind the older one, so stopping it cannot wait on the newer build's claim. max_consecutive_failures: 1 is the breaker check: counted as a failure, the superseded build would hold the job and the newer one, an automatic trigger, would never run.
func TestANewerVersionOfTheSamePullRequestSupersedesTheRunningBuild(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	versions := filepath.Join(dir, "versions.json")
	started := filepath.Join(dir, "started")
	built := filepath.Join(dir, "built")

	writePipelineFile(t, versions, `[{"number":"7","sha":"a1"}]`)

	path := writePipeline(t, dir, `
resource_types:
- name: prs
  config:
    check: cat `+versions+`
    in: echo {{ .version.sha | shellquote }} > sha
resources:
- name: pr
  type: prs
  source: {}
jobs:
- name: test
  max_consecutive_failures: 1
  plan:
  - get: pr
    trigger: true
    version: every
    supersede: number
  - task: run
    inputs: [pr]
    run: |
      sha=$(cat pr/sha)
      touch `+started+`-$sha
      [ "$sha" = a1 ] && sleep 60
      echo $sha >> `+built+`
`)

	served := startWebFor(t, path, "--interval", "200ms")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)

	waitForFile(t, started+"-a1")

	older := newestRun(t, served.state, name, "test")

	writePipelineFile(t, versions, `[{"number":"7","sha":"a1"},{"number":"7","sha":"b2"}]`)

	waitForRunStatus(t, served.state, name, older.ID, "superseded")
	waitForFile(t, started+"-b2")
	waitForQueueSuccess(t, served.state, name, 1)

	if got := readTrimmed(t, built); got != "b2" {
		t.Errorf("built = %q, want only b2: the superseded build ran to the end", got)
	}

	if got := jobFinishedText(t, served.state, name, older.ID); !strings.Contains(got, "superseded") || !strings.Contains(got, "b2") {
		t.Errorf("the superseded run's outcome says %q, want it to name the newer version b2", got)
	}

	served.stop(t)
}

// The get sits in an in_parallel: branch, which validation and the queue's dedup already accept; the running-build check must find it there too.
func TestSupersedeOnAGetInAnInParallelBranchStopsTheRunningBuild(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	versions := filepath.Join(dir, "versions.json")
	started := filepath.Join(dir, "started")

	writePipelineFile(t, versions, `[{"number":"7","sha":"a1"}]`)

	path := writePipeline(t, dir, `
resource_types:
- name: prs
  config:
    check: cat `+versions+`
    in: echo {{ .version.sha | shellquote }} > sha
resources:
- name: pr
  type: prs
  source: {}
jobs:
- name: test
  plan:
  - in_parallel:
    - get: pr
      trigger: true
      version: every
      supersede: number
  - task: run
    inputs: [pr]
    run: |
      sha=$(cat pr/sha)
      touch `+started+`-$sha
      if [ "$sha" = a1 ]; then sleep 60; fi
`)

	served := startWebFor(t, path, "--interval", "200ms")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)

	waitForFile(t, started+"-a1")

	older := newestRun(t, served.state, name, "test")

	writePipelineFile(t, versions, `[{"number":"7","sha":"a1"},{"number":"7","sha":"b2"}]`)

	waitForRunStatus(t, served.state, name, older.ID, "superseded")
	waitForFile(t, started+"-b2")
	waitForQueueSuccess(t, served.state, name, 1)

	served.stop(t)
}

// A main-branch job sharing the resource has no supersede: and must build every version to the end.
func TestAJobWithoutSupersedeBuildsEveryVersion(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	versions := filepath.Join(dir, "versions.json")
	started := filepath.Join(dir, "started")
	release := filepath.Join(dir, "release")
	built := filepath.Join(dir, "built")

	writePipelineFile(t, versions, `[{"number":"7","sha":"a1"}]`)

	path := writePipeline(t, dir, `
resource_types:
- name: prs
  config:
    check: cat `+versions+`
    in: echo {{ .version.sha | shellquote }} > sha
resources:
- name: pr
  type: prs
  source: {}
jobs:
- name: test
  plan:
  - get: pr
    trigger: true
    version: every
  - task: run
    inputs: [pr]
    run: |
      sha=$(cat pr/sha)
      touch `+started+`-$sha
      while [ ! -f `+release+` ]; do sleep 0.1; done
      echo $sha >> `+built+`
`)

	served := startWebFor(t, path, "--interval", "200ms")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)

	waitForFile(t, started+"-a1")

	writePipelineFile(t, versions, `[{"number":"7","sha":"a1"},{"number":"7","sha":"b2"}]`)
	waitForVersionCount(t, served.state, name, "pr", 2)

	// Three of the superseder's one-second ticks, so a job it wrongly watched would have been stopped by now.
	time.Sleep(3 * time.Second)

	err := os.WriteFile(release, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	waitForQueueSuccess(t, served.state, name, 2)

	if got := readTrimmed(t, built); got != "a1\nb2" {
		t.Errorf("built = %q, want both versions built in order", got)
	}

	served.stop(t)
}

func waitForVersionCount(t *testing.T, state, name, resource string, want int) {
	t.Helper()

	st := waitForStore(t, state, name)
	defer func() { _ = st.Close() }()

	deadline := time.Now().Add(30 * time.Second)

	for time.Now().Before(deadline) {
		versions, err := st.ResourceVersionsJSON(t.Context(), resource)
		if err != nil {
			t.Fatal(err)
		}

		if len(versions) >= want {
			return
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("%s never recorded %d versions", resource, want)
}

func jobFinishedText(t *testing.T, state, name, runID string) string {
	t.Helper()

	st, err := sqlite.OpenExisting(state, name)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = st.Close() }()

	rows, err := st.RunEvents(t.Context(), runID, 0, 10000)
	if err != nil {
		t.Fatal(err)
	}

	for _, row := range rows {
		if row.Type == events.TypeJobFinished {
			return row.Text
		}
	}

	return ""
}
