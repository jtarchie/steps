package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestTheV55StepKeepsWhatItReformats: an output stored before compression still reads, and a whole-second timestamp becomes the fixed-width layout the rest of its column now gets, so the two order as text.
func TestTheV55StepKeepsWhatItReformats(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")

	execFile(t, path, v010)

	asV54(t, path, `
INSERT INTO run_step_outputs (run_id, step_id, n, seq, chunk) VALUES ('R1', 1, 0, 0, CAST('from before' AS BLOB));
INSERT INTO approvals (pipeline_id, job_name, message, status, requested_at) VALUES (1, 'build', 'ship?', 'pending', '2026-10-16T12:00:00Z');`)

	st, err := OpenStore(path, "app")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = st.Close() }()

	var whole strings.Builder

	_, err = st.StepOutput(ctx, "R1", 1, 0, func(chunk []byte) error {
		whole.Write(chunk)

		return nil
	})
	if err != nil || whole.String() != "from before" {
		t.Errorf("an output stored before 55 reads %q (%v), want it as it was", whole.String(), err)
	}

	if got := queryStrings(t, path, "SELECT requested_at FROM approvals"); !slices.Equal(got, []string{"2026-10-16T12:00:00.000000000Z"}) {
		t.Errorf("a whole-second timestamp became %v, want sortableNano", got)
	}
}

// asV54 walks a v0.1.0 file to version 54, runs script on it there, and takes the last step.
func asV54(t *testing.T, path, script string) {
	t.Helper()

	ctx := context.Background()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = db.Close() }()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = tx.Rollback() }()

	for version := oldestUpgradable; version < 55; version++ {
		if version == 54 {
			_, err = tx.ExecContext(ctx, script)
			if err != nil {
				t.Fatal(err)
			}
		}

		err = migrations[version-oldestUpgradable](ctx, tx)
		if err != nil {
			t.Fatalf("the step from %d: %v", version, err)
		}
	}

	err = writeVersion(ctx, tx, path)
	if err != nil {
		t.Fatal(err)
	}

	err = tx.Commit()
	if err != nil {
		t.Fatal(err)
	}
}

// TestEveryStoredTimestampIsSortable: one column left at whole seconds orders wrongly against the rest, and nothing about reading it says so.
func TestEveryStoredTimestampIsSortable(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	st := mustOpenStore(t, path)

	defer func() { _ = st.Close() }()

	syntheticBuild(ctx, t, st, "build", 1)

	_, err := st.RequestApproval(ctx, "build", "ship?")
	if err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}

	for _, column := range queryStrings(t, path, `SELECT m.name, c.name FROM sqlite_master m, pragma_table_info(m.name) c
		WHERE m.type = 'table' AND c.name LIKE '%\_at' ESCAPE '\'`) {
		table, name, _ := strings.Cut(column, " ")

		short := queryStrings(t, path, "SELECT "+name+" FROM "+table+" WHERE "+name+" LIKE '____-__-__T%' AND length("+name+") = 20")
		if len(short) > 0 {
			t.Errorf("%s.%s holds whole seconds: %v", table, name, short)
		}
	}
}

// TestAKeptOutputIsStoredCompressed: command output is the largest thing a run keeps besides its agents' turns, and it shrinks about eightfold.
func TestAKeptOutputIsStoredCompressed(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := mustOpenStore(t, filepath.Join(t.TempDir(), "state.db"))

	defer func() { _ = st.Close() }()

	syntheticBuild(ctx, t, st, "build", 1)

	output := strings.Repeat("ok  	example.test/pkg	0.01s\n", 2_000)

	err := st.AppendStepOutput(ctx, runIDFor(st, 1), 1, 0, 0, []byte(output))
	if err != nil {
		t.Fatal(err)
	}

	var stored int

	err = st.db.QueryRowContext(ctx, "SELECT LENGTH(chunk) FROM run_step_outputs").Scan(&stored)
	if err != nil || stored == 0 || stored*8 > len(output) {
		t.Errorf("%d bytes of output are stored as %d (%v), want an eighth or less", len(output), stored, err)
	}
}
