package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// oldestUpgradable is the schema steps v0.1.0 shipped. Anything older predates migrations, and its answer is still deleting the file.
const oldestUpgradable = 28

// migrations[i] takes a file at oldestUpgradable+i to the next version. APPEND ONLY: a step that has reached main has run on somebody's database, so a mistake in one is fixed by the next. TestV010UpgradesToTheFreshSchema holds the sum of them to the schema a fresh file gets.
//
//nolint:gochecknoglobals // a fact about the schema, not state
var migrations = []func(ctx context.Context, tx *sql.Tx) error{
	execStep(`ALTER TABLE run_placements DROP COLUMN fstype;
ALTER TABLE run_placements DROP COLUMN fs_free;`),
	execStep(`CREATE TABLE credentials (
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    sealed      BLOB NOT NULL,
    PRIMARY KEY (pipeline_id, name)
);`),
	execStep(`ALTER TABLE run_placements ADD COLUMN volume_bytes INTEGER;`),
	execStep(`ALTER TABLE run_steps ADD COLUMN hash TEXT NOT NULL DEFAULT '';`),
	execStep(`CREATE TABLE run_steps_v33 (
    run_id     TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    build_id   TEXT NOT NULL,
    step_index INTEGER NOT NULL,
    step_name  TEXT NOT NULL,
    hash       TEXT NOT NULL DEFAULT '',
    visit      INTEGER NOT NULL DEFAULT 1,
    outcome    TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (run_id, build_id, step_index, visit)
);
INSERT INTO run_steps_v33 (run_id, build_id, step_index, step_name, hash)
    SELECT run_id, build_id, step_index, step_name, hash FROM run_steps ORDER BY rowid;
DROP TABLE run_steps;
ALTER TABLE run_steps_v33 RENAME TO run_steps;`),
	execStep(`CREATE INDEX idx_run_inputs_version ON run_inputs(resource_name, version_json)`),
	execStep(`CREATE TABLE pause_all (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    paused_at TEXT NOT NULL
);`),
	execStep(`CREATE TABLE run_step_outputs (
    run_id  TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    step_id INTEGER NOT NULL,
    n       INTEGER NOT NULL,
    seq     INTEGER NOT NULL,
    chunk   BLOB NOT NULL,
    PRIMARY KEY (run_id, step_id, n, seq)
);`),
	execStep(`ALTER TABLE trigger_queue ADD COLUMN pin TEXT;
DROP INDEX idx_trigger_queue_pending_job;
CREATE UNIQUE INDEX idx_trigger_queue_pending_job
    ON trigger_queue(pipeline_id, job_name) WHERE status = 'pending' AND rerun_of IS NULL AND run_id IS NULL AND pin IS NULL;
CREATE UNIQUE INDEX idx_trigger_queue_pending_pin
    ON trigger_queue(pipeline_id, job_name, pin) WHERE status = 'pending' AND pin IS NOT NULL AND run_id IS NULL;`),
	execStep(`ALTER TABLE run_placements ADD COLUMN image_digest TEXT NOT NULL DEFAULT '';`),
	execStep(`ALTER TABLE oauth_tokens ADD COLUMN grant_kind TEXT NOT NULL DEFAULT 'export' CHECK (grant_kind IN ('export', 'read'));`),
	execStep(`ALTER TABLE resource_versions ADD COLUMN metadata TEXT NOT NULL DEFAULT '';`),
	execStep(`CREATE TABLE resource_configs (
    pipeline_id   INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    config_hash   TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, resource_name)
);`),
	execStep(`ALTER TABLE approvals ADD COLUMN notified_at TEXT;
ALTER TABLE questions ADD COLUMN notified_at TEXT;`),
	execStep(`ALTER TABLE oauth_tokens ADD COLUMN pipeline_id INTEGER REFERENCES pipelines(id) ON DELETE CASCADE;
UPDATE oauth_tokens SET pipeline_id = (SELECT p.id FROM pipelines p WHERE p.name = oauth_tokens.pipeline);
DELETE FROM oauth_tokens WHERE grant_kind = 'export' AND pipeline_id IS NULL;
DROP INDEX idx_oauth_tokens_grant;
ALTER TABLE oauth_tokens DROP COLUMN pipeline;
CREATE INDEX idx_oauth_tokens_grant ON oauth_tokens(client_id, actor, pipeline_id, export);
CREATE INDEX idx_oauth_tokens_pipeline ON oauth_tokens(pipeline_id);`),
	execStep(`CREATE TABLE cache_entries (
    kind    TEXT NOT NULL CHECK (kind IN ('step', 'resource')),
    key     TEXT NOT NULL,
    used_at TEXT NOT NULL,
    PRIMARY KEY (kind, key)
);
CREATE TABLE cache_entry_trees (
    kind      TEXT NOT NULL,
    key       TEXT NOT NULL,
    name      TEXT NOT NULL,
    tree_name TEXT NOT NULL DEFAULT '',
    digest    TEXT NOT NULL,
    holder    TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (kind, key, name),
    FOREIGN KEY (kind, key) REFERENCES cache_entries(kind, key) ON DELETE CASCADE
);
CREATE INDEX idx_cache_entries_used ON cache_entries(kind, used_at);
INSERT INTO cache_entries (kind, key, used_at)
    SELECT 'step', action_key, strftime('%Y-%m-%dT%H:%M:%S.000000000Z', 'now') FROM step_blobs GROUP BY action_key;
INSERT OR IGNORE INTO cache_entry_trees (kind, key, name, digest)
    SELECT 'step', action_key, output, digest FROM step_blobs ORDER BY rowid DESC;
DROP TABLE step_blobs;`),
	execStep(`ALTER TABLE pipelines ADD COLUMN one_off INTEGER NOT NULL DEFAULT 0;
UPDATE pipelines SET one_off = 1 WHERE name GLOB 'one-off.[a-z2-7][a-z2-7][a-z2-7][a-z2-7][a-z2-7][a-z2-7][a-z2-7][a-z2-7][a-z2-7][a-z2-7][a-z2-7][a-z2-7]';`),
	execStep(`ALTER TABLE questions ADD COLUMN step_key TEXT NOT NULL DEFAULT '';
DROP INDEX idx_questions_memo;
CREATE UNIQUE INDEX idx_questions_memo ON questions(run_id, memo_key) WHERE step_key = '';
CREATE INDEX idx_questions_run ON questions(run_id, step_key);
CREATE UNIQUE INDEX idx_questions_step
    ON questions(run_id, step_key) WHERE step_key <> '' AND (status IN ('pending', 'answered') OR answer <> '');`),
	execStep(rebuildV47),
	execStep(`ALTER TABLE pipelines ADD COLUMN set_by TEXT;
ALTER TABLE pipelines ADD COLUMN renamed_by TEXT;
ALTER TABLE pipelines ADD COLUMN renamed_at TEXT;`),
	execStep(`ALTER TABLE resource_configs ADD COLUMN filed_at TEXT;`),
	execStep(`CREATE TABLE run_trees (
    run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    tree   TEXT NOT NULL,
    filed  INTEGER NOT NULL DEFAULT 0,
    holds  TEXT NOT NULL,
    PRIMARY KEY (run_id, tree)
) WITHOUT ROWID;`),
	execStep(`ALTER TABLE cache_entry_trees ADD COLUMN inline BLOB;`),
	execStep(`CREATE TABLE job_pauses (
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name    TEXT NOT NULL,
    paused_at   TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, job_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);` + ensureJobPausesParent),
	execStep(`ALTER TABLE jobs ADD COLUMN max_in_flight INTEGER;
ALTER TABLE jobs ADD COLUMN consecutive INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN held_at TEXT;
ALTER TABLE jobs ADD COLUMN paused_at TEXT;
UPDATE jobs SET max_in_flight = c.max_in_flight FROM job_concurrency AS c WHERE c.pipeline_id = jobs.pipeline_id AND c.job_name = jobs.name;
UPDATE jobs SET consecutive = b.consecutive, held_at = b.paused_at FROM job_breaker AS b WHERE b.pipeline_id = jobs.pipeline_id AND b.job_name = jobs.name;
UPDATE jobs SET paused_at = p.paused_at FROM job_pauses AS p WHERE p.pipeline_id = jobs.pipeline_id AND p.job_name = jobs.name;
DROP TABLE job_concurrency;
DROP TABLE job_breaker;
DROP TABLE job_pauses;
ALTER TABLE resources ADD COLUMN config_hash TEXT;
ALTER TABLE resources ADD COLUMN filed_at TEXT;
ALTER TABLE resources ADD COLUMN checked_version_json TEXT;
ALTER TABLE resources ADD COLUMN checked_at TEXT;
ALTER TABLE resources ADD COLUMN check_error TEXT;
ALTER TABLE resources ADD COLUMN check_failed_at TEXT;
UPDATE resources SET config_hash = c.config_hash, filed_at = c.filed_at FROM resource_configs AS c WHERE c.pipeline_id = resources.pipeline_id AND c.resource_name = resources.name;
UPDATE resources SET checked_version_json = c.version_json, checked_at = c.checked_at FROM resource_checks AS c WHERE c.pipeline_id = resources.pipeline_id AND c.resource_name = resources.name;
UPDATE resources SET check_error = e.message, check_failed_at = e.failed_at FROM resource_check_errors AS e WHERE e.pipeline_id = resources.pipeline_id AND e.resource_name = resources.name;
DROP TABLE resource_configs;
DROP TABLE resource_checks;
DROP TABLE resource_check_errors;`),
	execStep(`CREATE INDEX IF NOT EXISTS idx_run_events_steps ON run_events(run_id, seq) WHERE substr(type, 1, 6) <> 'agent_';
CREATE INDEX IF NOT EXISTS idx_run_events_turns ON run_events(run_id, step_id, seq) WHERE substr(type, 1, 6) = 'agent_';`),
	execStep(`DROP TABLE node_transcripts;
ALTER TABLE run_step_outputs ADD COLUMN zipped INTEGER NOT NULL DEFAULT 0;
UPDATE nodes SET created_at = substr(created_at, 1, 19) || '.000000000Z' WHERE length(created_at) = 20;
UPDATE job_versions SET recorded_at = substr(recorded_at, 1, 19) || '.000000000Z' WHERE length(recorded_at) = 20;
UPDATE agent_usage SET created_at = substr(created_at, 1, 19) || '.000000000Z' WHERE length(created_at) = 20;
UPDATE run_placements SET created_at = substr(created_at, 1, 19) || '.000000000Z' WHERE length(created_at) = 20;
UPDATE approvals SET requested_at = substr(requested_at, 1, 19) || '.000000000Z' WHERE length(requested_at) = 20;
UPDATE approvals SET decided_at = substr(decided_at, 1, 19) || '.000000000Z' WHERE length(decided_at) = 20;
UPDATE approvals SET notified_at = substr(notified_at, 1, 19) || '.000000000Z' WHERE length(notified_at) = 20;
UPDATE questions SET notified_at = substr(notified_at, 1, 19) || '.000000000Z' WHERE length(notified_at) = 20;
UPDATE jobs SET held_at = substr(held_at, 1, 19) || '.000000000Z' WHERE length(held_at) = 20;
UPDATE resources SET check_failed_at = substr(check_failed_at, 1, 19) || '.000000000Z' WHERE length(check_failed_at) = 20;`),
	execStep(`CREATE TABLE job_built_versions (
    pipeline_id   INTEGER NOT NULL,
    job_name      TEXT NOT NULL,
    resource_name TEXT NOT NULL,
    version_json  TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, job_name, resource_name, version_json),
    FOREIGN KEY (pipeline_id, resource_name, version_json)
        REFERENCES resource_versions(pipeline_id, resource_name, version_json) ON DELETE CASCADE,
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX idx_job_built_versions_version ON job_built_versions(pipeline_id, resource_name, version_json);
CREATE TABLE webhook_seen (
    pipeline_id   INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    delivery_key  TEXT NOT NULL,
    seen_at       TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, resource_name, delivery_key),
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX idx_webhook_seen_at ON webhook_seen(pipeline_id, resource_name, seen_at);
INSERT INTO job_built_versions (pipeline_id, job_name, resource_name, version_json)
SELECT DISTINCT r.pipeline_id, r.job_name, i.resource_name, i.version_json FROM run_inputs i JOIN runs r ON r.id = i.run_id
JOIN resource_versions v ON v.pipeline_id = r.pipeline_id AND v.resource_name = i.resource_name AND v.version_json = i.version_json;`),
}

// ensureJobPausesParent is ensureParents for job_pauses, apart because that text is frozen; migration 52 runs this one, and 53 drops the table.
const ensureJobPausesParent = `
CREATE TRIGGER IF NOT EXISTS ensure_parents_job_pauses BEFORE INSERT ON job_pauses BEGIN
    INSERT INTO jobs (pipeline_id, name) SELECT NEW.pipeline_id, NEW.job_name
        WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE pipeline_id = NEW.pipeline_id AND name = NEW.job_name);
END;
`

func execStep(statements string) func(ctx context.Context, tx *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, statements)

		return err //nolint:wrapcheck // upgrade names the step
	}
}

// upgrade brings a file an older steps wrote to schemaVersion, one committed transaction after a backup beside it. A file at the current version, a new one, and one too old to upgrade are left for checkSchemaVersion to judge. acquirePools calls it under poolsMu, so two handles opening one old file at once do not both back it up and migrate; another process is the one-steps-per-database rule's to prevent.
func upgrade(ctx context.Context, db *sql.DB, path string) error {
	found, err := readSchemaVersion(ctx, db, path)
	if err != nil || found < oldestUpgradable || found >= schemaVersion {
		return err
	}

	err = backup(ctx, db, path, found)
	if err != nil {
		return err
	}

	// One connection for the whole upgrade, with foreign keys off on it: a step that rebuilds a table drops the old one, and with enforcement on that DROP cascades into every row referencing it. The pragma is a no-op inside a transaction, so it is set around this one, and what the steps left is checked before the commit instead.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("could not upgrade state db %q: %w", path, err)
	}

	defer func() { _ = conn.Close() }()

	_, err = conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	if err != nil {
		return fmt.Errorf("could not upgrade state db %q: %w", path, err)
	}

	// The connection goes back to the pool, so enforcement goes back on whatever happened; its own context, since a cancelled upgrade is exactly when this must still run.
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON") }()

	return migrateOn(ctx, conn, path, found)
}

// migrateOn runs the steps from found and stamps the result, in one transaction on the connection upgrade prepared.
func migrateOn(ctx context.Context, conn *sql.Conn, path string, found int) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not upgrade state db %q: %w", path, err)
	}

	defer func() { _ = tx.Rollback() }()

	brokenBefore, err := brokenReferences(ctx, tx)
	if err != nil {
		return err
	}

	for version := found; version < schemaVersion; version++ {
		err = migrations[version-oldestUpgradable](ctx, tx)
		if err != nil {
			return fmt.Errorf("could not upgrade state db %q from schema %d to %d (it is unchanged; the copy taken before is %s): %w",
				path, version, version+1, backupPath(path, found), err)
		}
	}

	// Compared with what the file came with, never with zero: a row an older steps left dangling is not this upgrade's to refuse a daemon its start over.
	brokenAfter, err := brokenReferences(ctx, tx)
	if err != nil {
		return err
	}

	if brokenAfter > brokenBefore {
		return fmt.Errorf("could not upgrade state db %q (it is unchanged; the copy taken before is %s): %w: %d rows now name a row that does not exist",
			path, backupPath(path, found), errBrokenReference, brokenAfter-brokenBefore)
	}

	err = writeVersion(ctx, tx, path)
	if err != nil {
		return err
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("could not upgrade state db %q: %w", path, err)
	}

	return nil
}

// brokenReferences counts the rows naming a parent they do not have. The steps run with enforcement off, so nothing else would say one of them broke a reference.
func brokenReferences(ctx context.Context, tx *sql.Tx) (int, error) {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return 0, fmt.Errorf("could not check foreign keys: %w", err)
	}

	defer func() { _ = rows.Close() }()

	broken := 0
	for rows.Next() {
		broken++
	}

	err = rows.Err()
	if err != nil {
		return 0, fmt.Errorf("could not check foreign keys: %w", err)
	}

	return broken, nil
}

var errBrokenReference = errors.New("the upgrade broke a reference")

// backup copies the file as it is before an upgrade, owner-only like the file itself, replacing the copy an earlier upgrade left: the newest is the one a failed upgrade needs.
func backup(ctx context.Context, db *sql.DB, path string, version int) error {
	target := backupPath(path, version)
	// Built beside the target and renamed in, so a same-version copy from an earlier attempt survives until this one is whole.
	building := target + ".tmp"

	_ = os.Remove(building)

	// VACUUM INTO takes an empty file, so this one is created first and keeps the mode it is created with.
	err := createPrivate(building)
	if err != nil {
		return err
	}

	_, err = db.ExecContext(ctx, "VACUUM INTO ?", building)
	if err != nil {
		_ = os.Remove(building)

		return fmt.Errorf("could not back up %q before upgrading it: %w", path, err)
	}

	// Only now are the older copies expendable. Not filepath.Glob: a path holding [ or * is a pattern there, refused or matching another file's backups.
	dir, base := filepath.Split(path)

	entries, err := os.ReadDir(cmp.Or(dir, "."))
	if err != nil {
		return fmt.Errorf("could not list the backups of %q: %w", path, err)
	}

	for _, entry := range entries {
		if !isBackupOf(entry.Name(), base) {
			continue
		}

		stale := filepath.Join(dir, entry.Name())

		err = os.Remove(stale)
		if err != nil {
			return fmt.Errorf("could not remove the older backup %q: %w", stale, err)
		}
	}

	err = os.Rename(building, target)
	if err != nil {
		return fmt.Errorf("could not finish the backup of %q: %w", path, err)
	}

	return nil
}

// isBackupOf reports name is <base>.v<digits>.bak, so state.db's sweep leaves state.db.v2.db's backups alone.
func isBackupOf(name, base string) bool {
	version, ok := strings.CutPrefix(name, base+".v")
	if !ok {
		return false
	}

	version, ok = strings.CutSuffix(version, ".bak")
	if !ok {
		return false
	}

	_, err := strconv.Atoi(version)

	return err == nil
}

func backupPath(path string, version int) string {
	return fmt.Sprintf("%s.v%d.bak", path, version)
}
