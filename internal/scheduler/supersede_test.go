package scheduler

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/pipeline"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/sqlite"
	"github.com/jtarchie/steps/internal/workspace"
)

func TestSupersedeStopsAnOrdinaryRunAndLeavesAPinnedOne(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		enqueue func(t *testing.T, st store.Store)
		want    store.RunStatus
	}{
		{"ordinary", func(t *testing.T, st store.Store) {
			t.Helper()

			err := st.EnqueueJob(t.Context(), "test", "test", "")
			if err != nil {
				t.Fatal(err)
			}
		}, store.RunSuperseded},
		{"pinned", func(t *testing.T, st store.Store) {
			t.Helper()

			_, err := st.EnqueuePinnedJob(t.Context(), "test", "test", `{"sha":"a1"}`, "")
			if err != nil {
				t.Fatal(err)
			}
		}, store.RunAborted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner, target, st, versions := supersedePipeline(t)
			tc.enqueue(t, st)

			done := make(chan struct{})

			go func() {
				defer close(done)

				runner.DrainOne(context.Background(), target)
			}()

			runID := runningJobRunID(t, st, "test")
			waitForRunInputs(t, st, runID)

			writeFile(t, versions, `[{"number":"7","sha":"a1"},{"number":"7","sha":"b2"}]`)

			_, err := st.RecordVersions(t.Context(), "pr", []map[string]any{{"number": "7", "sha": "a1"}, {"number": "7", "sha": "b2"}}, 0)
			if err != nil {
				t.Fatal(err)
			}

			runner.supersede(t.Context(), target)

			// A run the superseder left alone is stopped by a person instead, so both cases end.
			if tc.want == store.RunAborted {
				runner.Abort(target, runID)
			}

			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("the run never returned")
			}

			assertStoppedCleanly(t, st)
			assertRunStatus(t, st, runID, tc.want)
		})
	}
}

func supersedePipeline(t *testing.T) (*LocalRunner, *Pipeline, store.Store, string) {
	t.Helper()

	dir := t.TempDir()
	versions := filepath.Join(dir, "versions.json")
	path := filepath.Join(dir, "demo.yml")

	writeFile(t, versions, `[{"number":"7","sha":"a1"}]`)
	writeFile(t, path, `
resource_types:
  - name: prs
    config:
      check: cat `+versions+`
      in: echo ok > ok
resources:
  - name: pr
    type: prs
    source: {}
jobs:
  - name: test
    max_consecutive_failures: 1
    plan:
      - get: pr
        version: every
        supersede: number
      - task: slow
        inputs: []
        timeout: 60s
        run: sleep 30
`)

	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	st, err := sqlite.OpenStore(filepath.Join(dir, ".steps", "state.db"), "test")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	t.Cleanup(func() { _ = st.Close() })

	provider, err := workspace.NewProvider(t.Context(), nil, false)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	t.Cleanup(func() { _ = provider.Close() })

	target := NewPipeline("demo", cfg, st, events.New(nil))

	PrepareQueue(t.Context(), target)

	return NewLocalRunner(map[string]workspace.Provider{"demo": provider}, pipeline.Run{}, 1), target, st, versions
}

func runningJobRunID(t *testing.T, st store.Runs, job string) string {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)

	for time.Now().Before(deadline) {
		runs, err := st.ListRuns(t.Context(), job, 1)
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}

		if len(runs) == 1 {
			return runs[0].ID
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("the job never recorded a run")

	return ""
}

func waitForRunInputs(t *testing.T, st store.Versions, runID string) {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)

	for time.Now().Before(deadline) {
		inputs, err := st.RunInputs(t.Context(), runID)
		if err != nil {
			t.Fatal(err)
		}

		if len(inputs) > 0 {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("the run never recorded its inputs")
}
