package sqlite

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

//go:embed testdata/v0.1.0.sql
var v010 string

// TestV010UpgradesToTheFreshSchema is what every migration answers to: a database steps v0.1.0 wrote, opened by this build, is the schema a fresh database gets, with its rows still in it and a copy of the original beside it.
func TestV010UpgradesToTheFreshSchema(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	old := filepath.Join(dir, "old.db")

	execFile(t, old, v010)

	st, err := OpenStore(old, "app")
	if err != nil {
		t.Fatalf("opening the v0.1.0 database: %v", err)
	}

	placements, err := st.RunPlacements(ctx, "R1")
	if err != nil || len(placements) != 1 || placements[0].Address != "ssh://box" || placements[0].BytesSent != 4096 {
		t.Errorf("v0.1.0's placement after the upgrade = %+v (%v), want its row kept", placements, err)
	}

	assertV010JobIsRetirable(t, st)
	assertV010SetterIsUnknown(t, st)

	_ = st.Close()

	fresh := filepath.Join(dir, "fresh.db")

	st, err = OpenStore(fresh, "app")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	_ = st.Close()

	if got, want := schemaOf(t, old), schemaOf(t, fresh); !slices.Equal(got, want) {
		t.Errorf("the upgraded schema is not the fresh one:\nupgraded only: %v\nfresh only:    %v", missingFrom(got, want), missingFrom(want, got))
	}

	if broken := queryStrings(t, old, "PRAGMA foreign_key_check"); len(broken) > 0 {
		t.Errorf("the upgrade left rows breaking their foreign keys: %v", broken)
	}

	assertBackedUp(t, old+".v28.bak")
}

// assertBackedUp: the v0.1.0 file as it was, as private as the database.
func assertBackedUp(t *testing.T, backup string) {
	t.Helper()

	if got := queryStrings(t, backup, "PRAGMA user_version"); !slices.Equal(got, []string{"28"}) {
		t.Errorf("backup user_version = %v, want the v0.1.0 file as it was", got)
	}

	info, err := os.Stat(backup)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("backup = %v (%v), want it as private as the database", info, err)
	}
}

// TestTheUpgradeFoldsStepBlobsIntoTheCacheIndex: the --artifact-store index an older steps kept per pipeline becomes the machine-wide cache index, so a mirrored output is still found by its action key.
func TestTheUpgradeFoldsStepBlobsIntoTheCacheIndex(t *testing.T) {
	t.Parallel()

	old := filepath.Join(t.TempDir(), "old.db")
	execFile(t, old, v010+`
INSERT INTO step_blobs (pipeline_id, action_key, output, digest) VALUES (1, 'key-1', 'out', 'aaa'), (1, 'key-1', 'logs', 'bbb');`)

	st, err := OpenStore(old, "app")
	if err != nil {
		t.Fatalf("opening the v0.1.0 database: %v", err)
	}

	defer func() { _ = st.Close() }()

	got, err := st.CacheEntry(context.Background(), store.CacheStep, "key-1")
	if err != nil || len(got) != 2 || got["out"].Digest != "aaa" || got["logs"].Digest != "bbb" {
		t.Errorf("key-1 after the upgrade = %v (%v), want both mirrored outputs", got, err)
	}
}

// TestTheUpgradeMarksTheOneOffsTheNameUsedTo: before the column a daemon-minted one-off was told only by its name, one-off. and twelve lowercase base32 characters, and a set under the prefix was refused; any other name stays a pipeline somebody set, since a one-off misread as one is polled where the reverse would be deleted.
func TestTheUpgradeMarksTheOneOffsTheNameUsedTo(t *testing.T) {
	t.Parallel()

	old := filepath.Join(t.TempDir(), "old.db")
	execFile(t, old, v010+`
INSERT INTO pipelines (name, path) VALUES ('one-off.abcdefgh2345', 'a.yml'), ('one-off.mine', 'b.yml'), ('one-off.ABCDEFGH2345', 'c.yml'), ('one-off.abcdefgh23456', 'd.yml'), ('one-off.abcdefgh2341', 'e.yml'), ('one-offxabcdefgh2345', 'f.yml');`)

	st, err := OpenStore(old, "app")
	if err != nil {
		t.Fatalf("opening the v0.1.0 database: %v", err)
	}

	defer func() { _ = st.Close() }()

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

// TestOpenReaderLeavesTheUpgradeToAWriter: a command that only reads must not rewrite the file, and says what will.
func TestOpenReaderLeavesTheUpgradeToAWriter(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.db")
	execFile(t, path, v010)

	_, err := OpenReader(path)
	if !errors.Is(err, store.ErrSchemaVersion) || !strings.Contains(err.Error(), "upgrades it") {
		t.Fatalf("OpenReader = %v, want the upgrade left to a writer", err)
	}

	if got := queryStrings(t, path, "PRAGMA user_version"); !slices.Equal(got, []string{"28"}) {
		t.Errorf("user_version after a read = %v, want it untouched", got)
	}
}

func execFile(t *testing.T, path, script string) {
	t.Helper()

	err := createPrivate(path)
	if err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = db.Close() }()

	_, err = db.ExecContext(context.Background(), script)
	if err != nil {
		t.Fatalf("loading the fixture: %v", err)
	}
}

func queryStrings(t *testing.T, path, query string) []string {
	t.Helper()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = db.Close() }()

	rows, err := db.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}

	defer func() { _ = rows.Close() }()

	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}

	var out []string

	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))

		for i := range values {
			pointers[i] = &values[i]
		}

		err = rows.Scan(pointers...)
		if err != nil {
			t.Fatal(err)
		}

		out = append(out, strings.TrimSuffix(strings.TrimPrefix(fmt.Sprint(values), "["), "]"))
	}

	err = rows.Err()
	if err != nil {
		t.Fatal(err)
	}

	return out
}

// schemaOf is the file's schema as facts that do not depend on how it was written: each table's columns, keys and indexes, sorted. A migrated table keeps its CREATE text with the edits applied, so comparing that text would fail on whitespace and comments.
func schemaOf(t *testing.T, path string) []string {
	t.Helper()

	var facts []string

	for _, row := range queryStrings(t, path, "SELECT type, name, tbl_name FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY name") {
		fields := strings.Fields(row)
		kind, name, table := fields[0], fields[1], fields[2]

		switch kind {
		case "table":
			for _, column := range queryStrings(t, path, fmt.Sprintf("SELECT name, type, \"notnull\", dflt_value, pk, hidden FROM pragma_table_xinfo('%s')", name)) {
				facts = append(facts, "column "+name+": "+column)
			}

			for _, key := range queryStrings(t, path, fmt.Sprintf(`SELECT "table", "from", "to", on_update, on_delete FROM pragma_foreign_key_list('%s')`, name)) {
				facts = append(facts, "foreign key "+name+": "+key)
			}
		case "index":
			unique := queryStrings(t, path, fmt.Sprintf(`SELECT "unique", partial FROM pragma_index_list('%s') WHERE name = '%s'`, table, name))
			columns := queryStrings(t, path, fmt.Sprintf("SELECT name, desc FROM pragma_index_xinfo('%s') WHERE key", name))
			facts = append(facts, fmt.Sprintf("index %s on %s %v: %v", name, table, unique, columns))
		default:
			facts = append(facts, kind+" "+name+" on "+table)
		}
	}

	facts = append(facts, "user_version "+strings.Join(queryStrings(t, path, "PRAGMA user_version"), ""))
	slices.Sort(facts)

	return facts
}

func missingFrom(have, other []string) []string {
	return slices.DeleteFunc(slices.Clone(have), func(fact string) bool { return slices.Contains(other, fact) })
}

// TestEveryWriterUpgradesAV010File: `steps web` with nobody signing in reaches the file first through Identity, and its reader refuses a file no writer has upgraded — so a writer that skipped the upgrade left the daemon unable to start on the very file it was told would be upgraded.
func TestEveryWriterUpgradesAV010File(t *testing.T) {
	t.Parallel()

	for name, open := range map[string]func(path string) error{
		"OpenStore": func(path string) error {
			st, err := OpenStore(path, "app")
			if err == nil {
				_ = st.Close()
			}

			return err
		},
		"OpenAccounts": func(path string) error {
			accounts, err := OpenAccounts(path)
			if err == nil {
				_ = accounts.Close()
			}

			return err
		},
		"Identity": func(path string) error {
			_, err := Identity(context.Background(), path)

			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "state.db")
			execFile(t, path, v010)

			err := open(path)
			if err != nil {
				t.Fatalf("%s on a v0.1.0 file: %v", name, err)
			}

			if got := queryStrings(t, path, "PRAGMA user_version"); !slices.Equal(got, []string{strconv.Itoa(schemaVersion)}) {
				t.Errorf("user_version after %s = %v, want %d", name, got, schemaVersion)
			}
		})
	}
}

// TestAFailedBackupKeepsTheOlderOne: the sweep of older copies runs only after the new one is whole, so a full disk or an unwritable target leaves the previous safety net in place.
func TestAFailedBackupKeepsTheOlderOne(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.db")
	execFile(t, path, v010)

	older := path + ".v27.bak"

	err := os.WriteFile(older, []byte("older"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	blocker := backupPath(path, 28) + ".tmp"

	err = os.MkdirAll(filepath.Join(blocker, "x"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	st, err := OpenStore(path, "app")
	if err == nil {
		_ = st.Close()

		t.Fatal("OpenStore succeeded though the backup could not be created")
	}

	got, err := os.ReadFile(older) //nolint:gosec // a path this test built
	if err != nil || string(got) != "older" {
		t.Errorf("the older backup was lost to a failed new one: %q, %v", got, err)
	}
}

// TestABackupSweepTouchesOnlyItsOwnFile: the sweep that keeps only the newest copy must not refuse a path holding a glob metacharacter, nor take a neighbouring database's copies with it.
func TestABackupSweepTouchesOnlyItsOwnFile(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "team[a]")
	path := filepath.Join(dir, "state.db")

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	execFile(t, path, v010)

	stale, neighbour := path+".v27.bak", filepath.Join(dir, "state.db.v2.db.v28.bak")

	for _, file := range []string{stale, neighbour} {
		err = os.WriteFile(file, nil, 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	st, err := OpenStore(path, "app")
	if err != nil {
		t.Fatalf("OpenStore under %q: %v", dir, err)
	}

	_ = st.Close()

	_, err = os.Stat(stale)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the older backup of this file survived: %v", err)
	}

	_, err = os.Stat(neighbour)
	if err != nil {
		t.Errorf("a neighbouring database's backup was removed: %v", err)
	}

	assertBackedUp(t, path+".v28.bak")
}

// A file already at the current schema is not backed up on open: upgrade is for older files, and a copy of every database each time steps started would fill the disk beside it.
func TestOpeningACurrentDatabaseTakesNoBackup(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")

	for range 2 {
		st, err := OpenStore(path, "app")
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}

		_ = st.Close()
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".bak") {
			t.Errorf("opening a current database left %q beside it", entry.Name())
		}
	}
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

// TestAnUpgradeToleratesAReferenceAlreadyBroken: the check after the steps compares with what the file came with, so a row an older steps left dangling does not refuse a daemon its start.
func TestAnUpgradeToleratesAReferenceAlreadyBroken(t *testing.T) {
	t.Parallel()

	old := filepath.Join(t.TempDir(), "old.db")

	// execFile's connection enforces nothing, as sqlite does by default.
	execFile(t, old, v010+"\nINSERT INTO run_steps (run_id, build_id, step_index, step_name) VALUES ('ghost', 'ghost', 0, 'compile');")

	st, err := OpenStore(old, "app")
	if err != nil {
		t.Fatalf("opening a v0.1.0 database with a dangling row: %v", err)
	}

	_ = st.Close()
}

// TestBrokenReferencesCountsDanglingRows: the upgrade's only witness to a step that dropped a parent, since its steps run unenforced.
func TestBrokenReferencesCountsDanglingRows(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.db")

	execFile(t, path, `CREATE TABLE parent (id TEXT PRIMARY KEY);
CREATE TABLE child (parent_id TEXT NOT NULL REFERENCES parent(id) ON DELETE CASCADE);
INSERT INTO child (parent_id) VALUES ('ghost'), ('phantom');`)

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = db.Close() }()

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = tx.Rollback() }()

	broken, err := brokenReferences(context.Background(), tx)
	if err != nil || broken != 2 {
		t.Errorf("brokenReferences = %d (%v), want the 2 dangling rows", broken, err)
	}
}
