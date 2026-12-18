package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestTheJobPausesStepFilesAJobNobodyRan runs the migration step by itself, as TestThePauseAllStepCreatesTheTable does and for its reason: a step that left out the trigger would refuse the pause of a job with no run yet, on upgraded files only.
func TestTheJobPausesStepFilesAJobNobodyRan(t *testing.T) {
	t.Parallel()

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "old.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = db.Close() }()

	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `CREATE TABLE pipelines (id INTEGER PRIMARY KEY);
CREATE TABLE jobs (pipeline_id INTEGER NOT NULL REFERENCES pipelines(id), name TEXT NOT NULL, PRIMARY KEY (pipeline_id, name));
INSERT INTO pipelines (id) VALUES (1);`)
	if err != nil {
		t.Fatal(err)
	}

	err = migrations[51-oldestUpgradable](ctx, tx)
	if err != nil {
		t.Fatal(err)
	}

	_, err = tx.ExecContext(ctx, `INSERT INTO job_pauses (pipeline_id, job_name, paused_at) VALUES (1, 'never-ran', 'now')`)
	if err != nil {
		t.Fatalf("the step to 52 cannot pause a job with no run: %v", err)
	}
}
