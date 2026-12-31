package postgres

import (
	"context"
	"database/sql"
	"fmt"
)

// oldestUpgradable is the schema steps v0.1.0 shipped. Anything older predates migrations, and its answer is still DROP SCHEMA.
const oldestUpgradable = 14

// migrations[i] takes a schema at oldestUpgradable+i to the next version. APPEND ONLY: a step that has reached main has run on somebody's database, so a mistake in one is fixed by the next. TestV010UpgradesToTheFreshSchema holds the sum of them to the schema a fresh database gets.
//
//nolint:gochecknoglobals // a fact about the schema, not state
var migrations = []string{
	`ALTER TABLE run_placements DROP COLUMN fstype, DROP COLUMN fs_free`,
	`CREATE TABLE credentials (
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    sealed      BYTEA NOT NULL,
    PRIMARY KEY (pipeline_id, name)
)`,
	`ALTER TABLE run_placements ADD COLUMN volume_bytes BIGINT`,
	`ALTER TABLE run_steps ADD COLUMN hash TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE run_steps
    ADD COLUMN visit INTEGER NOT NULL DEFAULT 1,
    ADD COLUMN outcome TEXT NOT NULL DEFAULT '',
    DROP CONSTRAINT run_steps_pkey,
    ADD PRIMARY KEY (run_id, build_id, step_index, visit)`,
	`CREATE INDEX idx_run_inputs_version ON run_inputs(resource_name, version_json)`,
	`CREATE TABLE pause_all (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    paused_at TIMESTAMPTZ NOT NULL
)`,
	`CREATE TABLE run_step_outputs (
    run_id  TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    step_id BIGINT NOT NULL,
    n       INTEGER NOT NULL,
    seq     INTEGER NOT NULL,
    chunk   BYTEA NOT NULL,
    PRIMARY KEY (run_id, step_id, n, seq)
)`,
	`ALTER TABLE trigger_queue ADD COLUMN pin TEXT;
DROP INDEX idx_trigger_queue_pending_job;
CREATE UNIQUE INDEX idx_trigger_queue_pending_job
    ON trigger_queue(pipeline_id, job_name) WHERE status = 'pending' AND rerun_of IS NULL AND run_id IS NULL AND pin IS NULL;
CREATE UNIQUE INDEX idx_trigger_queue_pending_pin
    ON trigger_queue(pipeline_id, job_name, pin) WHERE status = 'pending' AND pin IS NOT NULL AND run_id IS NULL`,
	`ALTER TABLE run_placements ADD COLUMN image_digest TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE oauth_tokens ADD COLUMN grant_kind TEXT NOT NULL DEFAULT 'export' CHECK (grant_kind IN ('export', 'read'))`,
	`ALTER TABLE resource_versions ADD COLUMN metadata TEXT NOT NULL DEFAULT ''`,
	`CREATE TABLE resource_configs (
    pipeline_id   BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    config_hash   TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, resource_name)
)`,
	`ALTER TABLE approvals ADD COLUMN notified_at TIMESTAMPTZ;
ALTER TABLE questions ADD COLUMN notified_at TIMESTAMPTZ`,
	`ALTER TABLE oauth_tokens ADD COLUMN pipeline_id BIGINT REFERENCES pipelines(id) ON DELETE CASCADE;
UPDATE oauth_tokens t SET pipeline_id = p.id FROM pipelines p WHERE p.name = t.pipeline;
DELETE FROM oauth_tokens WHERE grant_kind = 'export' AND pipeline_id IS NULL;
DROP INDEX idx_oauth_tokens_grant;
ALTER TABLE oauth_tokens DROP COLUMN pipeline;
CREATE INDEX idx_oauth_tokens_grant ON oauth_tokens(client_id, actor, pipeline_id, export);
CREATE INDEX idx_oauth_tokens_pipeline ON oauth_tokens(pipeline_id)`,
	`CREATE TABLE cache_entries (
    kind    TEXT NOT NULL CHECK (kind IN ('step', 'resource')),
    key     TEXT NOT NULL,
    used_at TIMESTAMPTZ NOT NULL,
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
    SELECT 'step', action_key, now() FROM step_blobs GROUP BY action_key;
INSERT INTO cache_entry_trees (kind, key, name, digest)
    SELECT DISTINCT ON (action_key, output) 'step', action_key, output, digest FROM step_blobs ORDER BY action_key, output, seq DESC;
DROP TABLE step_blobs`,
	`ALTER TABLE pipelines ADD COLUMN one_off BOOLEAN NOT NULL DEFAULT false;
UPDATE pipelines SET one_off = true WHERE name ~ '^one-off\.[a-z2-7]{12}$'`,
	`ALTER TABLE questions ADD COLUMN step_key TEXT NOT NULL DEFAULT '';
DROP INDEX idx_questions_memo;
CREATE UNIQUE INDEX idx_questions_memo ON questions(run_id, memo_key) WHERE step_key = '';
CREATE INDEX idx_questions_run ON questions(run_id, step_key);
CREATE UNIQUE INDEX idx_questions_step
    ON questions(run_id, step_key) WHERE step_key <> '' AND (status IN ('pending', 'answered') OR answer <> '')`,
	`CREATE TABLE jobs (
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    retired     BOOLEAN NOT NULL DEFAULT false,
    PRIMARY KEY (pipeline_id, name)
);
CREATE TABLE resources (
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, name)
);
INSERT INTO jobs (pipeline_id, name)
    SELECT pipeline_id, job_name FROM nodes
    UNION SELECT pipeline_id, job_name FROM job_runs
    UNION SELECT pipeline_id, job_name FROM trigger_queue
    UNION SELECT pipeline_id, job_name FROM job_versions
    UNION SELECT pipeline_id, job_name FROM job_version_cursor
    UNION SELECT pipeline_id, job_name FROM runs
    UNION SELECT pipeline_id, job_name FROM job_concurrency
    UNION SELECT pipeline_id, job_name FROM job_serial_groups
    UNION SELECT pipeline_id, job_name FROM job_breaker;
INSERT INTO resources (pipeline_id, name)
    SELECT pipeline_id, resource_name FROM resource_configs
    UNION SELECT pipeline_id, resource_name FROM resource_checks
    UNION SELECT pipeline_id, resource_name FROM resource_check_errors
    UNION SELECT pipeline_id, resource_name FROM resource_versions
    UNION SELECT pipeline_id, resource_name FROM job_version_cursor;
ALTER TABLE nodes ADD FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE job_runs ADD FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE trigger_queue ADD FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE job_versions ADD FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE job_version_cursor ADD FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE runs ADD FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE job_concurrency ADD FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE job_serial_groups ADD FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE job_breaker ADD FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE resource_configs ADD FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE resource_checks ADD FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE resource_check_errors ADD FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE resource_versions ADD FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE job_version_cursor ADD FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE;
CREATE INDEX idx_job_version_cursor_resource ON job_version_cursor(pipeline_id, resource_name);
` + ensureParents + ensureParentsFolded,
	`ALTER TABLE pipelines ADD COLUMN set_by TEXT, ADD COLUMN renamed_by TEXT, ADD COLUMN renamed_at TIMESTAMPTZ`,
	`ALTER TABLE resource_configs ADD COLUMN filed_at TIMESTAMPTZ`,
	`CREATE TABLE run_trees (
    run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    tree   TEXT NOT NULL,
    filed  BOOLEAN NOT NULL DEFAULT FALSE,
    holds  TEXT NOT NULL,
    PRIMARY KEY (run_id, tree)
)`,
	`ALTER TABLE cache_entry_trees ADD COLUMN inline BYTEA`,
	`CREATE TABLE job_pauses (
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name    TEXT NOT NULL,
    paused_at   TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (pipeline_id, job_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE TRIGGER ensure_job BEFORE INSERT ON job_pauses FOR EACH ROW EXECUTE FUNCTION ensure_job()`,
	`ALTER TABLE jobs ADD COLUMN max_in_flight INTEGER, ADD COLUMN consecutive INTEGER NOT NULL DEFAULT 0, ADD COLUMN held_at TIMESTAMPTZ, ADD COLUMN paused_at TIMESTAMPTZ;
UPDATE jobs j SET max_in_flight = c.max_in_flight FROM job_concurrency c WHERE c.pipeline_id = j.pipeline_id AND c.job_name = j.name;
UPDATE jobs j SET consecutive = b.consecutive, held_at = b.paused_at FROM job_breaker b WHERE b.pipeline_id = j.pipeline_id AND b.job_name = j.name;
UPDATE jobs j SET paused_at = p.paused_at FROM job_pauses p WHERE p.pipeline_id = j.pipeline_id AND p.job_name = j.name;
DROP TABLE job_concurrency, job_breaker, job_pauses;
ALTER TABLE resources ADD COLUMN config_hash TEXT, ADD COLUMN filed_at TIMESTAMPTZ, ADD COLUMN checked_version_json TEXT, ADD COLUMN checked_at TIMESTAMPTZ, ADD COLUMN check_error TEXT, ADD COLUMN check_failed_at TIMESTAMPTZ;
UPDATE resources r SET config_hash = c.config_hash, filed_at = c.filed_at FROM resource_configs c WHERE c.pipeline_id = r.pipeline_id AND c.resource_name = r.name;
UPDATE resources r SET checked_version_json = c.version_json, checked_at = c.checked_at FROM resource_checks c WHERE c.pipeline_id = r.pipeline_id AND c.resource_name = r.name;
UPDATE resources r SET check_error = e.message, check_failed_at = e.failed_at FROM resource_check_errors e WHERE e.pipeline_id = r.pipeline_id AND e.resource_name = r.name;
DROP TABLE resource_configs, resource_checks, resource_check_errors`,
	`CREATE INDEX IF NOT EXISTS idx_run_events_steps ON run_events(run_id, seq) WHERE substr(type, 1, 6) <> 'agent_';
CREATE INDEX IF NOT EXISTS idx_run_events_turns ON run_events(run_id, step_id, seq) WHERE substr(type, 1, 6) = 'agent_'`,
	`DROP TABLE node_transcripts;
ALTER TABLE run_step_outputs ADD COLUMN zipped BOOLEAN NOT NULL DEFAULT FALSE`,
	`CREATE TABLE job_built_versions (
    pipeline_id   BIGINT NOT NULL,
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
    pipeline_id   BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    delivery_key  TEXT NOT NULL,
    seen_at       TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (pipeline_id, resource_name, delivery_key),
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX idx_webhook_seen_at ON webhook_seen(pipeline_id, resource_name, seen_at);
INSERT INTO job_built_versions (pipeline_id, job_name, resource_name, version_json)
SELECT DISTINCT r.pipeline_id, r.job_name, i.resource_name, i.version_json FROM run_inputs i JOIN runs r ON r.id = i.run_id
JOIN resource_versions v ON v.pipeline_id = r.pipeline_id AND v.resource_name = i.resource_name AND v.version_json = i.version_json`,
}

// migrate brings a schema from found to schemaVersion inside the caller's transaction, which also holds the schema lock — so a failed step leaves it exactly as it was, Postgres DDL being transactional.
func migrate(ctx context.Context, tx *sql.Tx, found int) error {
	for version := found; version < schemaVersion; version++ {
		_, err := tx.ExecContext(ctx, migrations[version-oldestUpgradable])
		if err != nil {
			return fmt.Errorf("could not upgrade the schema from %d to %d (it is unchanged): %w", version, version+1, err)
		}
	}

	_, err := tx.ExecContext(ctx, `UPDATE schema_version SET version = $1`, schemaVersion)
	if err != nil {
		return fmt.Errorf("could not stamp the schema version: %w", err)
	}

	return nil
}
