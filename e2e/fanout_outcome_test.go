package e2e

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/store"
)

// A branch the job's deadline kept from starting did not succeed, so the block it belongs to did not either: its on_success must not fire. The first branch's sleep is a guaranteed overrun of the one-second deadline, not a timing assertion.
func TestJobTimeoutFailsAParallelBlockItCut(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	log := filepath.Join(dir, "hook.log")

	path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: fan
  timeout: 1s
  plan:
  - in_parallel:
      limit: 1
      steps:
      - task: overruns
        inputs: []
        run: sleep 2
      - task: never-admitted
        inputs: []
        run: "true"
    on_success:
      task: celebrate
      run: echo on_success >> %[1]s
    on_failure:
      task: mourn
      run: echo on_failure >> %[1]s
`, log))

	err := stepsRun(t, []string{path})
	if err == nil {
		t.Fatal("the job succeeded; a passed deadline must fail it")
	}

	if got := outcome.ExitCode(err); got != outcome.ExitFailed {
		t.Errorf("exit code %d, want %d: a job timeout is a failure", got, outcome.ExitFailed)
	}

	if got := readFileString(t, log); strings.TrimSpace(got) != "on_failure" {
		t.Errorf("block hooks fired %q, want only on_failure: a branch never started is not a success", got)
	}
}

// The same for an across: matrix, serial walk and max_in_flight: walk alike.
func TestJobTimeoutFailsAnAcrossItCut(t *testing.T) {
	t.Parallel()

	for name, width := range map[string]string{"serial": "", "concurrent": "    max_in_flight: 2\n"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			log := filepath.Join(dir, "hook.log")

			path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: fan
  timeout: 1s
  plan:
  - across:
    - var: cell
      values: [a, b, c]
%[2]s    task: "work-{{ .vars.cell }}"
    inputs: []
    run: sleep 2
    on_success:
      task: celebrate
      run: echo on_success >> %[1]s
`, log, width))

			if stepsRun(t, []string{path}) == nil {
				t.Fatal("the job succeeded; a passed deadline must fail it")
			}

			assertNoFile(t, log)
		})
	}
}

// fail_fast cancelling a sibling is the block's own doing, not infrastructure: the block failed because a branch said no, so on_failure fires rather than on_error, the job exits as failed rather than aborted, and the cancelled sibling is recorded aborted. The failing branch waits for the sibling to have started, so the sibling is cancelled mid-run rather than never admitted.
func TestFailFastCancelledSiblingDoesNotErrorTheBlock(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	log := filepath.Join(dir, "hook.log")
	started := filepath.Join(dir, "started")

	path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: build
  plan:
  - in_parallel:
      fail_fast: true
      steps:
      - task: failer
        inputs: []
        run: while [ ! -f %[2]s ]; do sleep 0.05; done; exit 1
      - task: waiter
        inputs: []
        run: touch %[2]s; while true; do sleep 0.05; done
    on_failure:
      task: mourn
      run: echo on_failure >> %[1]s
    on_error:
      task: panic
      run: echo on_error >> %[1]s
`, log, started))

	err := stepsRun(t, []string{path})
	if err == nil {
		t.Fatal("the job succeeded with a failing branch")
	}

	if got := outcome.ExitCode(err); got != outcome.ExitFailed {
		t.Errorf("exit code %d, want %d: the block failed, nobody aborted the run; err: %v", got, outcome.ExitFailed, err)
	}

	if got := readFileString(t, log); strings.TrimSpace(got) != "on_failure" {
		t.Errorf("block hooks fired %q, want only on_failure", got)
	}

	nodes, err := openStoreFor(t, path).ListNodes(context.Background(), "build", 100)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]store.NodeStatus{"failer": store.NodeFailed, "waiter": store.NodeAborted}
	for _, node := range nodes {
		if status, ok := want[node.Resource]; ok {
			if node.Status != status {
				t.Errorf("%s recorded %s, want %s", node.Resource, node.Status, status)
			}

			delete(want, node.Resource)
		}
	}

	if len(want) > 0 {
		t.Errorf("no node recorded for %v", want)
	}
}

// A do: block is one plan step, so the plan walk never looks at the deadline between its children; the block must.
func TestJobTimeoutStopsADoBlock(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker := filepath.Join(dir, "second.log")

	path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: seq
  timeout: 1s
  plan:
  - do:
    - task: overruns
      inputs: []
      run: sleep 2
    - task: never-starts
      inputs: []
      run: echo ran >> %[1]s
`, marker))

	err := stepsRun(t, []string{path})
	if err == nil {
		t.Fatal("the job succeeded; a passed deadline must fail it")
	}

	if got := outcome.ExitCode(err); got != outcome.ExitFailed {
		t.Errorf("exit code %d, want %d", got, outcome.ExitFailed)
	}

	assertNoFile(t, marker)
}
