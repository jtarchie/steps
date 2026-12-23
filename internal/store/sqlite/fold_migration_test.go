package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

// TestTheFoldStepCarriesEachRowToItsOwnParent runs the step to 53 by itself, over all six tables it folds: v0.1.0 has only four of them, and a copy that matched on the name alone would hand one pipeline's pause to another's job of the same name.
func TestTheFoldStepCarriesEachRowToItsOwnParent(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "old.db")

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	_, err = tx.ExecContext(ctx, `CREATE TABLE pipelines (id INTEGER PRIMARY KEY);
CREATE TABLE jobs (pipeline_id INTEGER NOT NULL REFERENCES pipelines(id), name TEXT NOT NULL, PRIMARY KEY (pipeline_id, name));
CREATE TABLE resources (pipeline_id INTEGER NOT NULL REFERENCES pipelines(id), name TEXT NOT NULL, PRIMARY KEY (pipeline_id, name));
CREATE TABLE job_concurrency (pipeline_id INTEGER, job_name TEXT, max_in_flight INTEGER);
CREATE TABLE job_breaker (pipeline_id INTEGER, job_name TEXT, consecutive INTEGER, paused_at TEXT);
CREATE TABLE job_pauses (pipeline_id INTEGER, job_name TEXT, paused_at TEXT);
CREATE TABLE resource_configs (pipeline_id INTEGER, resource_name TEXT, config_hash TEXT, filed_at TEXT);
CREATE TABLE resource_checks (pipeline_id INTEGER, resource_name TEXT, version_json TEXT, checked_at TEXT);
CREATE TABLE resource_check_errors (pipeline_id INTEGER, resource_name TEXT, message TEXT, failed_at TEXT);
INSERT INTO pipelines (id) VALUES (1), (2);
INSERT INTO jobs (pipeline_id, name) VALUES (1, 'build'), (2, 'build'), (1, 'idle');
INSERT INTO resources (pipeline_id, name) VALUES (1, 'repo'), (2, 'repo'), (1, 'idle');
INSERT INTO job_concurrency VALUES (1, 'build', 3);
INSERT INTO job_breaker VALUES (1, 'build', 4, '2026-10-01T12:00:00Z');
INSERT INTO job_pauses VALUES (1, 'build', '2026-10-02T12:00:00Z');
INSERT INTO resource_configs VALUES (1, 'repo', 'h1', '2026-10-03T12:00:00Z');
INSERT INTO resource_checks VALUES (1, 'repo', '{"ref":"a"}', '2026-10-04T12:00:00Z');
INSERT INTO resource_check_errors VALUES (1, 'repo', 'boom', '2026-10-05T12:00:00Z');`)
	if err != nil {
		t.Fatal(err)
	}

	err = migrations[52-oldestUpgradable](ctx, tx)
	if err != nil {
		t.Fatal(err)
	}

	err = tx.Commit()
	if err != nil {
		t.Fatal(err)
	}

	_ = db.Close()

	if got, want := queryStrings(t, path, "SELECT pipeline_id, name, max_in_flight, consecutive, held_at, paused_at FROM jobs ORDER BY pipeline_id, name"), []string{
		"1 build 3 4 2026-10-01T12:00:00Z 2026-10-02T12:00:00Z",
		"1 idle <nil> 0 <nil> <nil>",
		"2 build <nil> 0 <nil> <nil>",
	}; !slices.Equal(got, want) {
		t.Errorf("jobs after the fold:\n got %q\nwant %q", got, want)
	}

	if got, want := queryStrings(t, path, "SELECT pipeline_id, name, config_hash, filed_at, checked_version_json, checked_at, check_error, check_failed_at FROM resources ORDER BY pipeline_id, name"), []string{
		`1 idle <nil> <nil> <nil> <nil> <nil> <nil>`,
		`1 repo h1 2026-10-03T12:00:00Z {"ref":"a"} 2026-10-04T12:00:00Z boom 2026-10-05T12:00:00Z`,
		`2 repo <nil> <nil> <nil> <nil> <nil> <nil>`,
	}; !slices.Equal(got, want) {
		t.Errorf("resources after the fold:\n got %q\nwant %q", got, want)
	}

	if left := queryStrings(t, path, "SELECT name FROM sqlite_master WHERE name LIKE 'job\\_%' ESCAPE '\\' OR name LIKE 'resource\\_%' ESCAPE '\\'"); len(left) != 0 {
		t.Errorf("the fold left %v behind", left)
	}
}

// TestTheUpgradeKeepsWhatTheFoldedTablesHeld: a v0.1.0 file's hold, limit, cursor and check error are read back through the store, which is the half the step alone cannot show: that the columns it fills are the ones the queries read.
func TestTheUpgradeKeepsWhatTheFoldedTablesHeld(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	old := filepath.Join(t.TempDir(), "old.db")

	execFile(t, old, v010+`
INSERT INTO job_concurrency (pipeline_id, job_name, max_in_flight) VALUES (1, 'deploy', 2);
INSERT INTO job_breaker (pipeline_id, job_name, consecutive, paused_at) VALUES (1, 'deploy', 3, '2026-10-01T12:00:00Z');
INSERT INTO resource_checks (pipeline_id, resource_name, version_json, checked_at) VALUES (1, 'repo', '{"ref":"a"}', '2026-10-01T12:00:00.000000000Z');
INSERT INTO resource_check_errors (pipeline_id, resource_name, message, failed_at) VALUES (1, 'repo', 'boom', '2026-10-01T12:00:00Z');`)

	st, err := OpenStore(old, "app")
	if err != nil {
		t.Fatalf("opening the v0.1.0 database: %v", err)
	}

	assertFoldedRowsSurvived(ctx, t, st)

	_ = st.Close()

	if got := queryStrings(t, old, "SELECT max_in_flight FROM jobs WHERE name = 'deploy'"); !slices.Equal(got, []string{"2"}) {
		t.Errorf("deploy's max_in_flight after the upgrade = %v, want 2", got)
	}
}

func assertFoldedRowsSurvived(ctx context.Context, t *testing.T, st store.Store) {
	t.Helper()

	held, heldErr := st.HeldJobs(ctx)
	checked, found, checkedErr := st.LastChecked(ctx, "repo")
	failing, failingErr := st.CheckErrors(ctx)

	err := errors.Join(heldErr, checkedErr, failingErr)
	if err != nil || len(held) != 1 || len(failing) != 1 || !found {
		t.Fatalf("after the upgrade: held %+v, checked %+v (found %v), failing %+v (%v); want one of each", held, checked, found, failing, err)
	}

	got := fmt.Sprintf("%s %d %v | %s %v | %s %s", held[0].Name, held[0].Consecutive, held[0].HeldAt.IsZero(), checked.Version, checked.CheckedAt.IsZero(), failing[0].Name, failing[0].Message)
	if want := `deploy 3 false | {"ref":"a"} false | repo boom`; got != want {
		t.Errorf("after the upgrade = %s, want %s", got, want)
	}
}
