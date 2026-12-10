package sqlite

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// Two runs started in one instant are ordered newest-inserted first, as ListRuns and the Postgres driver's seq order them, rather than by whatever the plan happened to scan.
func TestRunsUsingNodeBreaksATieByInsertion(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	st := mustOpenStore(t, filepath.Join(t.TempDir(), "state.db"))

	defer func() { _ = st.Close() }()

	for _, id := range []string{"run-b", "run-z", "run-a"} {
		err := st.StartRun(ctx, store.NewRun{ID: id, JobName: "job", Workspace: "/tmp/ws"})
		if err != nil {
			t.Fatal(err)
		}

		err = st.AppendRunEvent(ctx, store.RunEventRow{RunID: id, Type: "step_started", StepName: "s", Hash: "h", At: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
	}

	_, err := st.db.ExecContext(ctx, `UPDATE runs SET started_at = '2026-01-01T00:00:00.000000000Z'`)
	if err != nil {
		t.Fatal(err)
	}

	runs, err := st.RunsUsingNode(ctx, "h", 0)
	if err != nil {
		t.Fatal(err)
	}

	got := make([]string, 0, len(runs))
	for _, run := range runs {
		got = append(got, run.ID)
	}

	if want := []string{"run-a", "run-z", "run-b"}; !slices.Equal(got, want) {
		t.Errorf("RunsUsingNode = %v, want %v", got, want)
	}
}

// Entries last used in one instant are evicted by key, as the Postgres driver does, so which of them survives a prune does not depend on the order they were filed in.
func TestCacheIndexPruneBreaksATieByKey(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	st := mustOpenStore(t, filepath.Join(t.TempDir(), "state.db"))

	defer func() { _ = st.Close() }()

	for _, key := range []string{"a", "b", "c"} {
		_, err := st.RecordCacheEntry(ctx, store.CacheStep, key, map[string]store.CachedTree{"out": {Digest: key}}, 10)
		if err != nil {
			t.Fatal(err)
		}
	}

	_, err := st.db.ExecContext(ctx, `UPDATE cache_entries SET used_at = '2026-01-01T00:00:00.000000000Z'`)
	if err != nil {
		t.Fatal(err)
	}

	released, err := st.RecordCacheEntry(ctx, store.CacheStep, "d", map[string]store.CachedTree{"out": {Digest: "d"}}, 3)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(released, []string{"c"}) {
		t.Errorf("the prune released %v, want [c]: of three tied entries, the two lowest keys stay", released)
	}
}
