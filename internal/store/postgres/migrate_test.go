package postgres

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

//go:embed testdata/v0.1.0.sql
var v010 string

// loadV010 is a database steps v0.1.0 wrote, rows and all.
func loadV010(t *testing.T, rows ...string) string {
	t.Helper()

	rawURL := newDatabase(t)

	conn, err := rawDB(t, rawURL).Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.Close() }()

	_, err = conn.ExecContext(t.Context(), "CREATE SCHEMA steps; SET search_path = steps;\n"+v010+strings.Join(rows, ""))
	if err != nil {
		t.Fatalf("loading the fixture: %v", err)
	}

	return rawURL
}

// TestV010UpgradesToTheFreshSchema is what every migration answers to: a schema steps v0.1.0 wrote, opened by this build, is the schema a fresh database gets, with its rows still in it.
func TestV010UpgradesToTheFreshSchema(t *testing.T) {
	t.Parallel()

	old := loadV010(t)
	st := openStore(t, old, "app")

	placements, err := st.RunPlacements(context.Background(), "R1")
	if err != nil || len(placements) != 1 || placements[0].Address != "ssh://box" || placements[0].BytesSent != 4096 {
		t.Errorf("v0.1.0's placement after the upgrade = %+v (%v), want its row kept", placements, err)
	}

	assertV010JobIsRetirable(t, st)
	assertV010SetterIsUnknown(t, st)

	fresh := newDatabase(t)
	openStore(t, fresh, "app")

	if got, want := schemaOf(t, old), schemaOf(t, fresh); !slices.Equal(got, want) {
		t.Errorf("the upgraded schema is not the fresh one:\nupgraded only: %v\nfresh only:    %v", missingFrom(got, want), missingFrom(want, got))
	}
}

// TestTheUpgradeFoldsStepBlobsIntoTheCacheIndex: the --artifact-store index an older steps kept per pipeline becomes the machine-wide cache index, so a mirrored output is still found by its action key.
func TestTheUpgradeFoldsStepBlobsIntoTheCacheIndex(t *testing.T) {
	t.Parallel()

	old := loadV010(t)

	_, err := rawDB(t, old).ExecContext(t.Context(),
		`INSERT INTO steps.step_blobs (pipeline_id, action_key, output, digest) VALUES (1, 'key-1', 'out', 'aaa'), (1, 'key-1', 'logs', 'bbb')`)
	if err != nil {
		t.Fatal(err)
	}

	st := openStore(t, old, "app")

	got, err := st.CacheEntry(context.Background(), store.CacheStep, "key-1")
	if err != nil || len(got) != 2 || got["out"].Digest != "aaa" || got["logs"].Digest != "bbb" {
		t.Errorf("key-1 after the upgrade = %v (%v), want both mirrored outputs", got, err)
	}
}

// TestTheUpgradeMarksTheOneOffsTheNameUsedTo: as sqlite's, only the daemon-minted shape becomes a one-off.
func TestTheUpgradeMarksTheOneOffsTheNameUsedTo(t *testing.T) {
	t.Parallel()

	old := loadV010(t, `
INSERT INTO pipelines (name, path) VALUES ('one-off.abcdefgh2345', 'a.yml'), ('one-off.mine', 'b.yml'), ('one-off.ABCDEFGH2345', 'c.yml'), ('one-off.abcdefgh23456', 'd.yml'), ('one-off.abcdefgh2341', 'e.yml'), ('one-offxabcdefgh2345', 'f.yml');`)

	st := openStore(t, old, "app")

	rows, err := st.Reader().Pipelines(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	var marked []string

	for _, row := range rows {
		if row.OneOff {
			marked = append(marked, row.Name)
		}
	}

	if !slices.Equal(marked, []string{"one-off.abcdefgh2345"}) {
		t.Errorf("one-offs after the upgrade = %v, want only the daemon-minted name", marked)
	}
}

// TestEveryVersionHasItsMigration: schemaVersion and the step list are two facts about one thing.
func TestEveryVersionHasItsMigration(t *testing.T) {
	t.Parallel()

	if got := oldestUpgradable + len(migrations); got != schemaVersion {
		t.Errorf("%d migrations from %d reach %d, but schemaVersion is %d", len(migrations), oldestUpgradable, got, schemaVersion)
	}
}

// TestOpenReaderLeavesTheUpgradeToAWriter: a command that only reads must not rewrite the schema, and says what will.
func TestOpenReaderLeavesTheUpgradeToAWriter(t *testing.T) {
	t.Parallel()

	rawURL := loadV010(t)

	_, err := OpenReader(rawURL)
	if !errors.Is(err, store.ErrSchemaVersion) || !strings.Contains(err.Error(), "upgrades it") {
		t.Fatalf("OpenReader = %v, want the upgrade left to a writer", err)
	}

	if got := queryInt(t, rawDB(t, rawURL), `SELECT version FROM steps.schema_version`); got != oldestUpgradable {
		t.Errorf("schema_version after a read = %d, want it untouched", got)
	}
}

// schemaOf is the steps schema as the catalog describes it — columns, constraints, indexes, triggers, the stamp — rather than as the DDL was written.
func schemaOf(t *testing.T, rawURL string) []string {
	t.Helper()

	db := rawDB(t, rawURL)

	facts := queryStrings(t, db, `
		SELECT 'column ' || table_name || '.' || column_name || ' ' || data_type || ' null=' || is_nullable || ' default=' || COALESCE(column_default, '') || ' identity=' || is_identity
			FROM information_schema.columns WHERE table_schema = 'steps'
		UNION ALL SELECT 'constraint ' || conrelid::regclass::text || ' ' || conname || ' ' || pg_get_constraintdef(oid)
			FROM pg_constraint WHERE connamespace = 'steps'::regnamespace
		UNION ALL SELECT 'index ' || indexname || ' ' || indexdef FROM pg_indexes WHERE schemaname = 'steps'
		UNION ALL SELECT 'trigger ' || tgrelid::regclass::text || ' ' || pg_get_triggerdef(t.oid)
			FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid WHERE c.relnamespace = 'steps'::regnamespace AND NOT t.tgisinternal
		UNION ALL SELECT 'function ' || proname || ' ' || prosrc FROM pg_proc WHERE pronamespace = 'steps'::regnamespace
		UNION ALL SELECT 'version ' || version FROM steps.schema_version`)

	slices.Sort(facts)

	return facts
}

func queryStrings(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()

	rows, err := db.QueryContext(t.Context(), query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}

	defer func() { _ = rows.Close() }()

	var out []string

	for rows.Next() {
		var value string

		err = rows.Scan(&value)
		if err != nil {
			t.Fatal(err)
		}

		out = append(out, value)
	}

	err = rows.Err()
	if err != nil {
		t.Fatal(err)
	}

	return out
}

func missingFrom(have, other []string) []string {
	return slices.DeleteFunc(slices.Clone(have), func(fact string) bool { return slices.Contains(other, fact) })
}

// assertV010JobIsRetirable: the upgrade files the jobs older rows already name, so a run recorded before the parent tables existed is kept by the upgrade and still goes with its job.
// assertV010SetterIsUnknown: a pipeline set before setters were recorded has none, which is not the empty actor.
func assertV010SetterIsUnknown(t *testing.T, st store.Store) {
	t.Helper()

	by, err := st.Provenance(context.Background())
	if err != nil || by.SetByKnown {
		t.Errorf("v0.1.0's pipeline after the upgrade reads its setter as %+v (%v), want unknown", by, err)
	}
}

func assertV010JobIsRetirable(t *testing.T, st store.Store) {
	t.Helper()

	ctx := context.Background()

	runs, err := st.ListRuns(ctx, "build", 0)
	if err != nil || len(runs) != 1 {
		t.Fatalf("v0.1.0's runs of build after the upgrade = %+v (%v), want its one run kept", runs, err)
	}

	err = st.RetireAbsent(ctx, nil, nil)
	if err != nil {
		t.Fatalf("RetireAbsent: %v", err)
	}

	runs, err = st.ListRuns(ctx, "build", 0)
	if err != nil || len(runs) != 0 {
		t.Errorf("v0.1.0's runs of build after its job was retired = %+v (%v), want none: the upgrade left the run with no job row to cascade from", runs, err)
	}
}
