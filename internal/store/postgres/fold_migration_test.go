package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

// TestTheFoldStepCarriesEachRowToItsOwnParent runs the step to 39 by itself, as sqlite's does and for its reasons.
func TestTheFoldStepCarriesEachRowToItsOwnParent(t *testing.T) {
	t.Parallel()

	db := rawDB(t, newDatabase(t))

	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.Close() }()

	_, err = conn.ExecContext(t.Context(), `CREATE SCHEMA fold; SET search_path = fold;
CREATE TABLE pipelines (id BIGINT PRIMARY KEY);
CREATE TABLE jobs (pipeline_id BIGINT NOT NULL REFERENCES pipelines(id), name TEXT NOT NULL, PRIMARY KEY (pipeline_id, name));
CREATE TABLE resources (pipeline_id BIGINT NOT NULL REFERENCES pipelines(id), name TEXT NOT NULL, PRIMARY KEY (pipeline_id, name));
CREATE TABLE job_concurrency (pipeline_id BIGINT, job_name TEXT, max_in_flight INTEGER);
CREATE TABLE job_breaker (pipeline_id BIGINT, job_name TEXT, consecutive INTEGER, paused_at TIMESTAMPTZ);
CREATE TABLE job_pauses (pipeline_id BIGINT, job_name TEXT, paused_at TIMESTAMPTZ);
CREATE TABLE resource_configs (pipeline_id BIGINT, resource_name TEXT, config_hash TEXT, filed_at TIMESTAMPTZ);
CREATE TABLE resource_checks (pipeline_id BIGINT, resource_name TEXT, version_json TEXT, checked_at TIMESTAMPTZ);
CREATE TABLE resource_check_errors (pipeline_id BIGINT, resource_name TEXT, message TEXT, failed_at TIMESTAMPTZ);
INSERT INTO pipelines (id) VALUES (1), (2);
INSERT INTO jobs (pipeline_id, name) VALUES (1, 'build'), (2, 'build'), (1, 'idle');
INSERT INTO resources (pipeline_id, name) VALUES (1, 'repo'), (2, 'repo'), (1, 'idle');
INSERT INTO job_concurrency VALUES (1, 'build', 3);
INSERT INTO job_breaker VALUES (1, 'build', 4, '2026-10-01T12:00:00Z');
INSERT INTO job_pauses VALUES (1, 'build', '2026-10-02T12:00:00Z');
INSERT INTO resource_configs VALUES (1, 'repo', 'h1', '2026-10-03T12:00:00Z');
INSERT INTO resource_checks VALUES (1, 'repo', '{"ref":"a"}', '2026-10-04T12:00:00Z');
INSERT INTO resource_check_errors VALUES (1, 'repo', 'boom', '2026-10-05T12:00:00Z');
`+migrations[38-oldestUpgradable])
	if err != nil {
		t.Fatal(err)
	}

	if got, want := queryStrings(t, db, "SELECT format('%s %s %s %s %s %s', pipeline_id, name, max_in_flight, consecutive, held_at IS NOT NULL, paused_at IS NOT NULL) FROM fold.jobs ORDER BY pipeline_id, name"), []string{
		"1 build 3 4 t t",
		"1 idle  0 f f",
		"2 build  0 f f",
	}; !slices.Equal(got, want) {
		t.Errorf("jobs after the fold:\n got %q\nwant %q", got, want)
	}

	if got, want := queryStrings(t, db, "SELECT format('%s %s %s %s %s %s %s %s', pipeline_id, name, config_hash, filed_at IS NOT NULL, checked_version_json, checked_at IS NOT NULL, check_error, check_failed_at IS NOT NULL) FROM fold.resources ORDER BY pipeline_id, name"), []string{
		`1 idle  f  f  f`,
		`1 repo h1 t {"ref":"a"} t boom t`,
		`2 repo  f  f  f`,
	}; !slices.Equal(got, want) {
		t.Errorf("resources after the fold:\n got %q\nwant %q", got, want)
	}

	if left := queryStrings(t, db, "SELECT table_name FROM information_schema.tables WHERE table_schema = 'fold' AND table_name NOT IN ('pipelines', 'jobs', 'resources')"); len(left) != 0 {
		t.Errorf("the fold left %v behind", left)
	}
}

// TestTheUpgradeKeepsWhatTheFoldedTablesHeld: as sqlite's, the rows are read back through the store.
func TestTheUpgradeKeepsWhatTheFoldedTablesHeld(t *testing.T) {
	t.Parallel()

	old := loadV010(t, `
INSERT INTO job_concurrency (pipeline_id, job_name, max_in_flight) VALUES (1, 'deploy', 2);
INSERT INTO job_breaker (pipeline_id, job_name, consecutive, paused_at) VALUES (1, 'deploy', 3, '2026-10-01T12:00:00Z');
INSERT INTO resource_checks (pipeline_id, resource_name, version_json, checked_at) VALUES (1, 'repo', '{"ref":"a"}', '2026-10-01T12:00:00Z');
INSERT INTO resource_check_errors (pipeline_id, resource_name, message, failed_at) VALUES (1, 'repo', 'boom', '2026-10-01T12:00:00Z');`)

	st := openStore(t, old, "app")

	assertFoldedRowsSurvived(context.Background(), t, st)

	if got := queryStrings(t, rawDB(t, old), "SELECT max_in_flight FROM steps.jobs WHERE name = 'deploy'"); !slices.Equal(got, []string{"2"}) {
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
