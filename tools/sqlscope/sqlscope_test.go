package sqlscope_test

import (
	"strings"
	"testing"

	"github.com/jtarchie/steps/tools/sqlscope"
)

// unscopedByDesign is every statement in each driver allowed to touch a pipeline-scoped table without naming pipeline_id, keyed by a fragment of it, with the reason that is safe. An entry that excuses nothing fails the test, so the list cannot outlive the code it describes. One list per driver, because each writes its own SQL.
var unscopedByDesign = map[string]map[string]string{
	"../../internal/store/sqlite": { //nolint:gosec // G101: SQL that names a tokens table, not a credential
		"WHERE id NOT IN (SELECT client_id FROM oauth_tokens) ORDER BY":                                "a full table drops its oldest client holding no grant in ANY pipeline; clients and tokens are store.Accounts', daemon-level",
		"(SELECT COUNT(*) FROM runs) + (SELECT COUNT(*) FROM nodes)":                                   "freshlyCreated asks whether the FILE is empty, which is a question about every pipeline at once",
		"LEFT JOIN pipeline_revisions v ON v.id = p.current_revision_id":                               "Reader.Pipelines lists every pipeline in the file; the join is one row per pipeline through its own RESTRICTed revision id",
		"JOIN pipeline_revisions r ON r.id = p.current_revision_id":                                    "CurrentRevision is scoped by WHERE p.id = ?, the pipelines row itself, and reaches the revision through that row's own foreign key",
		"WHERE content_hash NOT IN (SELECT content_hash FROM nodes)":                                   "node_content is global, keyed by a hash of the content, and its sweep must stay pipeline-blind or the RESTRICT fires (see pruneNodeContent)",
		"AND NOT EXISTS (SELECT 1 FROM nodes n WHERE n.content_hash = node_content.content_hash)":      "a prune's sweep is narrowed to the content hashes it freed, but whether another pipeline still names one is the same pipeline-blind question pruneNodeContent asks (see pruneFreedContent)",
		"DELETE FROM activity WHERE id <= (SELECT id FROM activity ORDER BY id DESC LIMIT 1 OFFSET ?)": "the activity log is one per database, capped by count across every pipeline, so its trim is daemon-wide by design and deletes only the oldest entries",
		"AND id NOT IN (SELECT client_id FROM oauth_tokens)":                                           "a client's eviction asks whether ANY grant, in any pipeline, still holds it; tokens are daemon-level (store.Accounts), pipeline_id is what a grant names, not a scope",
		"DELETE FROM oauth_tokens WHERE expires_at <= ? OR revoked_at IS NOT NULL":                     "the sweep of ended tokens is daemon-wide by design: tokens are store.Accounts', and an ended token is dead whatever pipeline it named",
		"UPDATE oauth_tokens SET revoked_at = ? WHERE token_hash = ?":                                  "a token is found and revoked by its digest, which is unique across the daemon; tokens are store.Accounts', not a pipeline handle's",
	},
	"../../internal/store/postgres": { //nolint:gosec // G101: SQL that names a tokens table, not a credential
		"WHERE id NOT IN (SELECT client_id FROM oauth_tokens) ORDER BY":                                 "a full table drops its oldest client holding no grant in ANY pipeline; clients and tokens are store.Accounts', daemon-level",
		"LEFT JOIN pipeline_revisions v ON v.id = p.current_revision_id":                                "Reader.Pipelines lists every pipeline in the schema; the join is one row per pipeline through its own RESTRICTed revision id",
		"JOIN pipeline_revisions r ON r.id = p.current_revision_id":                                     "CurrentRevision is scoped by WHERE p.id = $1, the pipelines row itself, and reaches the revision through that row's own foreign key",
		"AND NOT EXISTS (SELECT 1 FROM nodes n WHERE n.content_hash = c.content_hash)":                  "node_content is global, keyed by a hash of the content, and its sweep must stay pipeline-blind or the RESTRICT fires (see pruneNodeContent)",
		"DELETE FROM activity WHERE id <= (SELECT id FROM activity ORDER BY id DESC LIMIT 1 OFFSET $1)": "the activity log is one per database, capped by count across every pipeline, so its trim is daemon-wide by design and deletes only the oldest entries",
		"AND id NOT IN (SELECT client_id FROM oauth_tokens)":                                            "a client's eviction asks whether ANY grant, in any pipeline, still holds it; tokens are daemon-level (store.Accounts), pipeline_id is what a grant names, not a scope",
		"DELETE FROM oauth_tokens WHERE expires_at <= $1 OR revoked_at IS NOT NULL":                     "the sweep of ended tokens is daemon-wide by design: tokens are store.Accounts', and an ended token is dead whatever pipeline it named",
		"UPDATE oauth_tokens SET revoked_at = $1 WHERE token_hash = $2":                                 "a token is found and revoked by its digest, which is unique across the daemon; tokens are store.Accounts', not a pipeline handle's",
	},
}

// A query without a pipeline_id predicate is the bug CLAUDE.md names: merkle hashes do not fold in the pipeline, so an unscoped cache read lets one pipeline skip work another one did.
func TestEveryStoreStatementOnAScopedTableNamesThePipeline(t *testing.T) {
	for dir, excused := range unscopedByDesign {
		t.Run(dir, func(t *testing.T) {
			report, err := sqlscope.Check(dir)
			if err != nil {
				t.Fatal(err)
			}

			readEnough(t, report)

			used := map[string]bool{}

			for _, finding := range report.Findings {
				if !excuse(finding, excused, used) {
					t.Errorf("%s: a statement on %s names no pipeline_id. Scope it, or add it to unscopedByDesign with the reason it is safe:\n%s", finding.Pos, finding.Table, finding.SQL)
				}
			}

			for fragment := range excused {
				if !used[fragment] {
					t.Errorf("unscopedByDesign[%q] excuses nothing any more — delete it", fragment)
				}
			}
		})
	}
}

// readEnough holds the report to floors just under the smaller driver (39 tables created, 22 scoped, 6 run-scoped, 200-odd statements); Check itself refuses a CREATE TABLE it did not parse, so these catch the walk going quiet as a whole.
func readEnough(t *testing.T, report sqlscope.Report) {
	t.Helper()

	if report.Created < 38 || report.Tables < 21 || report.RunTables < 5 || report.Statements < 200 {
		t.Fatalf("read %d created tables, %d scoped, %d run-scoped and %d statements: the source walk has stopped working, and an empty report would pass for a clean one", report.Created, report.Tables, report.RunTables, report.Statements)
	}
}

// excuse reports whether a finding is one of the excused, marking which.
func excuse(finding sqlscope.Finding, excused map[string]string, used map[string]bool) bool {
	ok := false

	for fragment := range excused {
		if strings.Contains(finding.SQL, fragment) {
			used[fragment], ok = true, true
		}
	}

	return ok
}

// The fixture is the permanent form of the sabotage: it holds the checker to catching a plain unscoped statement and one split by concatenation, and to leaving a scoped statement and an unscoped TABLE alone.
func TestCheckFindsExactlyTheUnscopedStatements(t *testing.T) {
	report, err := sqlscope.Check("testdata/unscoped")
	if err != nil {
		t.Fatal(err)
	}

	got := make([]string, 0, len(report.Findings))
	for _, finding := range report.Findings {
		got = append(got, finding.Table+": "+finding.SQL)
	}

	want := []string{
		"nodes: SELECT COUNT(*) FROM nodes WHERE hash = ?",
		"nodes: DELETE FROM nodes WHERE hash IN ( ? )",
		"run_steps: INSERT INTO run_steps (run_id, step_name) VALUES (?, ?)",
		"late: DELETE FROM late WHERE id = ?",
		"migrated: UPDATE migrated SET name = ?",
	}

	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A table whose DDL moved where the parse does not reach (a .sql file here) would have every statement on it pass unchecked; Check refuses rather than report clean.
func TestCheckRefusesATableItCannotRead(t *testing.T) {
	_, err := sqlscope.Check("testdata/moved")
	if err == nil || !strings.Contains(err.Error(), "hidden (in testdata/moved/schema.sql)") {
		t.Fatalf("Check over a .sql-held table = %v, want an error naming hidden in schema.sql", err)
	}
}
