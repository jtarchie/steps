package e2e

// End-to-end coverage for fail_fast: on an across: step (#350): the first failing cell stops the matrix, as Concourse's across step does.

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/store"
)

// A serial matrix under fail_fast: true stops after its first failing cell; without it every cell runs, which is the default this must not move.
func TestAcrossFailFastStopsTheSerialWalk(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		failFast string
		ran      int
	}{
		"fail_fast": {failFast: "    fail_fast: true\n", ran: 1},
		"default":   {failFast: "", ran: 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			log := filepath.Join(dir, "ran.log")

			path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: fan
  plan:
  - across:
    - var: cell
      values: [a, b, c]
%[2]s    task: "check-{{ .vars.cell }}"
    inputs: []
    run: |
      echo {{ .vars.cell }} >> %[1]s
      test "{{ .vars.cell }}" != a
`, log, tc.failFast))

			err := stepsRun(t, []string{path})
			if err == nil {
				t.Fatal("run succeeded with a failing cell")
			}

			if got := outcome.ExitCode(err); got != outcome.ExitFailed {
				t.Errorf("exit code %d, want %d; err: %v", got, outcome.ExitFailed, err)
			}

			assertLineCount(t, log, tc.ran)
		})
	}
}

// Under max_in_flight: a failing cell cancels its running sibling and keeps the pending one from starting. The cancelled sibling is recorded aborted and the matrix is as failed as the cell that failed it: on_failure fires, not on_error, and the job exits failed, not aborted. The failing cell waits for the sibling to have started, so the sibling is cancelled mid-run rather than never admitted; the third cell waits on a slot neither frees until the first has failed.
func TestAcrossFailFastCancelsRunningCells(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	hooks := filepath.Join(dir, "hook.log")
	started := filepath.Join(dir, "started")
	pending := filepath.Join(dir, "pending.log")

	path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: fan
  plan:
  - across:
    - var: cell
      values: [a, b, c]
    max_in_flight: 2
    fail_fast: true
    task: "work-{{ .vars.cell }}"
    inputs: []
    run: |
      case {{ .vars.cell }} in
        a) while [ ! -f %[2]s ]; do sleep 0.05; done; exit 1 ;;
        b) touch %[2]s; while true; do sleep 0.05; done ;;
        c) echo ran >> %[3]s ;;
      esac
    on_failure:
      task: mourn
      run: echo on_failure >> %[1]s
    on_error:
      task: panic
      run: echo on_error >> %[1]s
`, hooks, started, pending))

	err := stepsRun(t, []string{path})
	if err == nil {
		t.Fatal("the job succeeded with a failing cell")
	}

	if got := outcome.ExitCode(err); got != outcome.ExitFailed {
		t.Errorf("exit code %d, want %d: the matrix failed, nobody aborted the run; err: %v", got, outcome.ExitFailed, err)
	}

	if got := readFileString(t, hooks); strings.TrimSpace(got) != "on_failure" {
		t.Errorf("matrix hooks fired %q, want only on_failure", got)
	}

	assertNoFile(t, pending)

	nodes, err := openStoreFor(t, path).ListNodes(context.Background(), "fan", 100)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]store.NodeStatus{"work-a": store.NodeFailed, "work-b": store.NodeAborted}
	for _, node := range nodes {
		if node.Resource == "work-c" {
			t.Errorf("work-c recorded %s; a pending cell must never start under fail_fast", node.Status)
		}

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
