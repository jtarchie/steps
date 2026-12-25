package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

const runEventsFrom = `EXPLAIN QUERY PLAN SELECT e.seq, e.text FROM run_events e JOIN runs r ON r.id = e.run_id WHERE e.run_id = 'r' AND r.pipeline_id = 1 AND `

// TestTheRunPagesReadsUseTheirIndexes: without them each read walks every row of the run, and an agent run's rows are nearly all traffic the tree does not draw (#423).
func TestTheRunPagesReadsUseTheirIndexes(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "fresh.db")

	st, err := OpenStore(path, "app")
	if err != nil {
		t.Fatal(err)
	}

	_ = st.Close()

	for index, filter := range map[string]string{
		"idx_run_events_steps": `e.seq > 0 AND substr(e.type, 1, 6) <> 'agent_' ORDER BY e.seq LIMIT 5`,
		"idx_run_events_turns": `e.step_id = 1 AND e.seq > 0 AND substr(e.type, 1, 6) = 'agent_' ORDER BY e.seq LIMIT 5`,
	} {
		plan := strings.Join(queryStrings(t, path, runEventsFrom+filter), "\n")
		if !strings.Contains(plan, index) {
			t.Errorf("the read does not use %s:\n%s", index, plan)
		}
	}
}

// TestTheRunEventsIndexStepCreatesTheIndexes runs the step by itself, for TestTheRunInputsIndexStepCreatesTheIndex's reason.
func TestTheRunEventsIndexStepCreatesTheIndexes(t *testing.T) {
	t.Parallel()

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = db.Close() }()

	ctx := context.Background()

	_, err = db.ExecContext(ctx, `CREATE TABLE run_events (seq INTEGER, run_id TEXT, type TEXT, step_id INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = tx.Rollback() }()

	err = migrations[53-oldestUpgradable](ctx, tx)
	if err != nil {
		t.Fatal(err)
	}

	var found int

	err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name IN ('idx_run_events_steps', 'idx_run_events_turns')`).Scan(&found)
	if err != nil || found != 2 {
		t.Fatalf("the step to 54 left %d of the two run_events indexes: %v", found, err)
	}
}
