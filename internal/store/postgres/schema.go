package postgres

// schemaVersion is stamped into the schema_version table and checked on open.
//
// BUMP IT whenever the DDL below changes in a way an existing schema cannot
// satisfy — a new column, a new NOT NULL, a changed key — and append the step
// that takes a schema there to migrations (migrate.go). From 14, the version
// steps v0.1.0 shipped, it is a migration counter; below it, a detector whose
// answer was DROP SCHEMA.
//
// 38 added job_pauses, as sqlite's 52 did.
// 37 added cache_entry_trees.inline, as sqlite's 51 did.
// 36 added run_trees, as sqlite's 50 did.
//
// 35 added resource_configs.filed_at, as sqlite's 49 did.
//
// 34 added pipelines.set_by, renamed_by and renamed_at, as sqlite's 48 did.
//
// 33 added jobs and resources and the references to them, as sqlite's 47 did.
//
// 31 added questions.step_key and idx_questions_step, as sqlite's 45 did.
//
// 28 replaced oauth_tokens.pipeline with pipeline_id, as sqlite's 42 did.
//
// 27 added approvals.notified_at and questions.notified_at, as sqlite's 41 did.
//
// 24 added run_placements.image_digest, as sqlite's 38 did.
//
// 23 added trigger_queue.pin, as sqlite's 37 did.
//
// 22 added run_step_outputs, as sqlite's 36 did.
//
// 21 added pause_all, as sqlite's 35 did.
//
// 20 indexed run_inputs(resource_name, version_json), as sqlite's 34 did.
//
// 19 rekeyed run_steps per visit and added outcome, as sqlite's 33 did.
//
// 18 added run_steps.hash, as sqlite's 32 did.
//
// 17 added run_placements.volume_bytes, as sqlite's 31 did.
//
// 16 added credentials, as sqlite's 30 did.
//
// 15 dropped run_placements.fstype and fs_free, as sqlite's 29 did.
//
// Its own counter, not the sqlite one: the two schemas are written separately
// and change separately.
//
// 7 added trigger_queue.run_id, the run a claimed row started, which a restart resumes.
//
// 6 added identity, which this driver creates only alongside the rest of the schema.
const schemaVersion = 38

// schema is the sqlite driver's schema in Postgres's own terms; the reason each
// table and column exists is written there (internal/store/sqlite/schema.go)
// and not repeated. What differs, and why:
//
//   - Every table sqlite orders by rowid carries seq, an identity column, since
//     Postgres has no insertion order of its own. Retention's count caps and
//     every "newest first" tie-break read it.
//   - Timestamps are timestamptz. Ties within a microsecond are broken by seq
//     or id, which is what sortableNano's fixed width did for sqlite's TEXT.
//   - Every foreign key's child columns are indexed: Postgres, unlike sqlite,
//     does not need one to enforce a key, and without one every cascading
//     delete scans the child table.
//   - version_json stays TEXT rather than jsonb. It is a KEY, compared byte
//     for byte, and jsonb normalizes (and refuses \u0000).
//   - pipelines.current_revision_id is added after pipeline_revisions exists:
//     the two reference each other, and Postgres resolves a reference when it
//     is declared.
//
// The columns that deliberately reference nothing — nodes.parent_hash,
// job_runs.root_hash, run_events.parent_step_id and agent_usage.step_id —
// stay that way, for the reasons sqlite's schema gives.
//
// Table names are unqualified: every connection's search_path is this
// driver's schema and nothing else (see connConfig).
const schema = `
CREATE TABLE IF NOT EXISTS schema_version (
    version INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS pipelines (
    id   BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    path TEXT NOT NULL,
    current_revision_id BIGINT,
    paused_at TIMESTAMPTZ,
    set_at    TIMESTAMPTZ,
    one_off   BOOLEAN NOT NULL DEFAULT false,
    set_by     TEXT,
    renamed_by TEXT,
    renamed_at TIMESTAMPTZ
);

-- What every job- and resource-named table cascades off; see sqlite's schema.
CREATE TABLE IF NOT EXISTS jobs (
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    retired     BOOLEAN NOT NULL DEFAULT false,
    PRIMARY KEY (pipeline_id, name)
);

CREATE TABLE IF NOT EXISTS resources (
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, name)
);

CREATE TABLE IF NOT EXISTS identity (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    owner     TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS pause_all (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    paused_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS pipeline_revisions (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    sha         TEXT NOT NULL,
    source      TEXT NOT NULL,
    loaded_at   TIMESTAMPTZ NOT NULL,
    UNIQUE (pipeline_id, sha)
);

ALTER TABLE pipelines ADD CONSTRAINT pipelines_current_revision_id_fkey
    FOREIGN KEY (current_revision_id) REFERENCES pipeline_revisions(id) ON DELETE RESTRICT;
CREATE INDEX IF NOT EXISTS idx_pipelines_revision ON pipelines(current_revision_id);

CREATE TABLE IF NOT EXISTS revision_includes (
    revision_id BIGINT NOT NULL REFERENCES pipeline_revisions(id) ON DELETE CASCADE,
    path        TEXT NOT NULL,
    -- BYTEA: the sha covers these bytes, and a script need not be UTF-8.
    content     BYTEA NOT NULL,
    PRIMARY KEY (revision_id, path)
);

CREATE TABLE IF NOT EXISTS node_content (
    content_hash TEXT PRIMARY KEY,
    content      TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS nodes (
    seq         BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    hash        TEXT NOT NULL,
    -- No foreign key: a container node is recorded after the children that
    -- hashed under it. See the sqlite schema.
    parent_hash TEXT,
    kind        TEXT NOT NULL,
    job_name    TEXT NOT NULL,
    resource    TEXT NOT NULL,
    step_index  INTEGER NOT NULL,
    content_hash TEXT NOT NULL REFERENCES node_content(content_hash) ON DELETE RESTRICT,
    result      TEXT,
    status      TEXT NOT NULL,
    error       TEXT,
    created_at  TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (pipeline_id, hash),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_nodes_job ON nodes(pipeline_id, job_name, seq);
CREATE INDEX IF NOT EXISTS idx_nodes_content_hash ON nodes(content_hash);

-- root_hash references nothing: a chain may end in a container, which has no
-- node, and cascading the skip index off node retention would re-run work
-- that succeeded. See the sqlite schema.
CREATE TABLE IF NOT EXISTS job_runs (
    seq         BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name   TEXT NOT NULL,
    root_hash  TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, job_name, root_hash),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

-- The cache index, machine-wide on purpose; see the sqlite schema.
CREATE TABLE IF NOT EXISTS cache_entries (
    kind    TEXT NOT NULL CHECK (kind IN ('step', 'resource')),
    key     TEXT NOT NULL,
    used_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (kind, key)
);

CREATE TABLE IF NOT EXISTS cache_entry_trees (
    kind      TEXT NOT NULL,
    key       TEXT NOT NULL,
    name      TEXT NOT NULL,
    tree_name TEXT NOT NULL DEFAULT '',
    digest    TEXT NOT NULL,
    holder    TEXT NOT NULL DEFAULT '',
    inline    BYTEA,
    PRIMARY KEY (kind, key, name),
    FOREIGN KEY (kind, key) REFERENCES cache_entries(kind, key) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_cache_entries_used ON cache_entries(kind, used_at);

CREATE TABLE IF NOT EXISTS resource_configs (
    pipeline_id   BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    config_hash   TEXT NOT NULL,
    -- When this configuration was filed: where the resource's history here begins. NULL on a row filed before schema 35.
    filed_at      TIMESTAMPTZ,
    PRIMARY KEY (pipeline_id, resource_name),
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS resource_checks (
    pipeline_id   BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    version_json  TEXT NOT NULL,
    checked_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (pipeline_id, resource_name),
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS resource_check_errors (
    pipeline_id   BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    message       TEXT NOT NULL,
    failed_at     TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (pipeline_id, resource_name),
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS resource_versions (
    pipeline_id   BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    version_json  TEXT NOT NULL,
    check_order   BIGINT NOT NULL,
    from_check    BOOLEAN NOT NULL DEFAULT FALSE,
    metadata      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (pipeline_id, resource_name, version_json),
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_resource_versions_order
    ON resource_versions(pipeline_id, resource_name, check_order);

CREATE TABLE IF NOT EXISTS job_versions (
    seq           BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    pipeline_id   BIGINT NOT NULL,
    job_name      TEXT NOT NULL,
    resource_name TEXT NOT NULL,
    version_json  TEXT NOT NULL,
    recorded_at   TIMESTAMPTZ NOT NULL,
    build_id      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (pipeline_id, job_name, resource_name, version_json),
    FOREIGN KEY (pipeline_id, resource_name, version_json)
        REFERENCES resource_versions(pipeline_id, resource_name, version_json) ON DELETE CASCADE,
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_job_versions_version ON job_versions(pipeline_id, resource_name, version_json);

CREATE TABLE IF NOT EXISTS webhook_deliveries (
    pipeline_id   BIGINT NOT NULL,
    resource_name TEXT NOT NULL,
    version_json  TEXT NOT NULL,
    body          BYTEA NOT NULL,
    headers_json  TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, resource_name, version_json),
    FOREIGN KEY (pipeline_id, resource_name, version_json)
        REFERENCES resource_versions(pipeline_id, resource_name, version_json) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS job_version_cursor (
    pipeline_id   BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name      TEXT NOT NULL,
    resource_name TEXT NOT NULL,
    check_order   BIGINT NOT NULL,
    PRIMARY KEY (pipeline_id, job_name, resource_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE,
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_job_version_cursor_resource ON job_version_cursor(pipeline_id, resource_name);

CREATE TABLE IF NOT EXISTS runs (
    seq        BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    id         TEXT PRIMARY KEY,
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name   TEXT NOT NULL,
    workspace  TEXT NOT NULL,
    status     TEXT NOT NULL,
    started_at TIMESTAMPTZ NOT NULL,
    finished_at TIMESTAMPTZ,
    parent_run_id TEXT REFERENCES runs(id) ON DELETE SET NULL,
    rerun_of       TEXT REFERENCES runs(id) ON DELETE SET NULL,
    revision_id BIGINT REFERENCES pipeline_revisions(id) ON DELETE RESTRICT,
    created_by  TEXT NOT NULL DEFAULT '',
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_runs_job_started ON runs(pipeline_id, job_name, started_at);
CREATE INDEX IF NOT EXISTS idx_runs_started ON runs(pipeline_id, started_at);
CREATE INDEX IF NOT EXISTS idx_runs_parent ON runs(parent_run_id);
CREATE INDEX IF NOT EXISTS idx_runs_rerun_of ON runs(rerun_of);
CREATE INDEX IF NOT EXISTS idx_runs_revision ON runs(revision_id);

CREATE TABLE IF NOT EXISTS trigger_queue (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name    TEXT NOT NULL,
    reason      TEXT NOT NULL,
    manual      BOOLEAN NOT NULL DEFAULT FALSE,
    rerun_of    TEXT REFERENCES runs(id) ON DELETE CASCADE,
    run_id      TEXT REFERENCES runs(id) ON DELETE SET NULL,
    requested_by TEXT NOT NULL DEFAULT '',
    pin         TEXT,
    status      TEXT NOT NULL,
    enqueued_at TIMESTAMPTZ NOT NULL,
    started_at  TIMESTAMPTZ,
    finished_at TIMESTAMPTZ,
    error       TEXT,
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_trigger_queue_pending_job
    ON trigger_queue(pipeline_id, job_name) WHERE status = 'pending' AND rerun_of IS NULL AND run_id IS NULL AND pin IS NULL;
-- A pinned trigger builds what it names, so it is its own pending row; the same pin asked twice is still one.
CREATE UNIQUE INDEX IF NOT EXISTS idx_trigger_queue_pending_pin
    ON trigger_queue(pipeline_id, job_name, pin) WHERE status = 'pending' AND pin IS NOT NULL AND run_id IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_trigger_queue_pending_rerun
    ON trigger_queue(pipeline_id, rerun_of) WHERE status = 'pending' AND rerun_of IS NOT NULL AND run_id IS NULL;
CREATE INDEX IF NOT EXISTS idx_trigger_queue_rerun_of ON trigger_queue(rerun_of);
CREATE INDEX IF NOT EXISTS idx_trigger_queue_run ON trigger_queue(run_id);
CREATE INDEX IF NOT EXISTS idx_trigger_queue_job_status ON trigger_queue(pipeline_id, job_name, status);

CREATE TABLE IF NOT EXISTS run_steps (
    seq        BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    run_id     TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    build_id   TEXT NOT NULL,
    step_index INTEGER NOT NULL,
    step_name  TEXT NOT NULL,
    hash       TEXT NOT NULL DEFAULT '',
    visit      INTEGER NOT NULL DEFAULT 1,
    outcome    TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (run_id, build_id, step_index, visit)
);

CREATE TABLE IF NOT EXISTS approvals (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    pipeline_id  BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name     TEXT NOT NULL,
    message      TEXT NOT NULL,
    status       TEXT NOT NULL,
    requested_at TIMESTAMPTZ NOT NULL,
    decided_at   TIMESTAMPTZ,
    decided_by   TEXT,
    reason       TEXT,
    run_id       TEXT REFERENCES runs(id) ON DELETE SET NULL,
    step_key     TEXT NOT NULL DEFAULT '',
    notified_at  TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_approvals_pipeline ON approvals(pipeline_id);
CREATE INDEX IF NOT EXISTS idx_approvals_run ON approvals(run_id);
-- See the sqlite schema: one live approval per step of a run.
CREATE UNIQUE INDEX IF NOT EXISTS idx_approvals_step
    ON approvals(run_id, step_key) WHERE run_id IS NOT NULL AND status IN ('pending', 'approved');

CREATE TABLE IF NOT EXISTS memories (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    scope       TEXT NOT NULL,
    text        TEXT NOT NULL,
    run_id      TEXT REFERENCES runs(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_memories_text ON memories(pipeline_id, scope, text);
CREATE INDEX IF NOT EXISTS idx_memories_scope ON memories(pipeline_id, scope, id);
CREATE INDEX IF NOT EXISTS idx_memories_run ON memories(run_id);

CREATE TABLE IF NOT EXISTS credentials (
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    sealed      BYTEA NOT NULL,
    PRIMARY KEY (pipeline_id, name)
);

CREATE TABLE IF NOT EXISTS questions (
    id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id          TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    job_name        TEXT NOT NULL,
    agent_name      TEXT NOT NULL,
    question        TEXT NOT NULL,
    options         TEXT NOT NULL,
    options_required BOOLEAN NOT NULL DEFAULT FALSE,
    default_answer  TEXT,
    memo_key        TEXT NOT NULL,
    status          TEXT NOT NULL,
    asked_at        TIMESTAMPTZ NOT NULL,
    answered_at     TIMESTAMPTZ,
    answered_by     TEXT,
    answer          TEXT,
    notified_at     TIMESTAMPTZ,
    step_key        TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_questions_memo ON questions(run_id, memo_key) WHERE step_key = '';
CREATE INDEX IF NOT EXISTS idx_questions_run ON questions(run_id, step_key);
CREATE UNIQUE INDEX IF NOT EXISTS idx_questions_step
    ON questions(run_id, step_key) WHERE step_key <> '' AND (status IN ('pending', 'answered') OR answer <> '');
CREATE INDEX IF NOT EXISTS idx_questions_pending ON questions(status, id);

CREATE TABLE IF NOT EXISTS job_concurrency (
    pipeline_id   BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name      TEXT NOT NULL,
    max_in_flight INTEGER NOT NULL,
    PRIMARY KEY (pipeline_id, job_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS job_serial_groups (
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name   TEXT NOT NULL,
    group_name TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, job_name, group_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS job_breaker (
    seq         BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name    TEXT NOT NULL,
    consecutive INTEGER NOT NULL,
    paused_at   TIMESTAMPTZ,
    PRIMARY KEY (pipeline_id, job_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS job_pauses (
    pipeline_id BIGINT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name    TEXT NOT NULL,
    paused_at   TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (pipeline_id, job_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS run_events (
    seq        BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id     TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    type       TEXT NOT NULL,
    step_index INTEGER NOT NULL,
    step_name  TEXT NOT NULL,
    step_kind  TEXT NOT NULL,
    step_id        BIGINT NOT NULL DEFAULT 0,
    -- No foreign key: a container's events follow its children's. See the
    -- sqlite schema.
    parent_step_id BIGINT NOT NULL DEFAULT 0,
    status     TEXT NOT NULL,
    hash       TEXT NOT NULL,
    text       TEXT NOT NULL,
    name       TEXT NOT NULL,
    detail     TEXT NOT NULL,
    duration_ms BIGINT NOT NULL,
    worker     TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_run_events_run ON run_events(run_id, seq);
CREATE INDEX IF NOT EXISTS idx_run_events_hash ON run_events(hash);

CREATE TABLE IF NOT EXISTS run_step_outputs (
    run_id  TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    step_id BIGINT NOT NULL,
    n       INTEGER NOT NULL,
    seq     INTEGER NOT NULL,
    chunk   BYTEA NOT NULL,
    PRIMARY KEY (run_id, step_id, n, seq)
);

CREATE TABLE IF NOT EXISTS agent_usage (
    seq               BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    run_id            TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    pipeline_id       BIGINT NOT NULL,
    step_index        INTEGER NOT NULL,
    step_name         TEXT NOT NULL,
    job_name          TEXT NOT NULL,
    kind              TEXT NOT NULL,
    node_hash         TEXT,
    step_id           BIGINT NOT NULL DEFAULT 0,
    model_requested   TEXT NOT NULL,
    model_served      TEXT NOT NULL,
    prompt_tokens     BIGINT NOT NULL,
    completion_tokens BIGINT NOT NULL,
    total_tokens      BIGINT NOT NULL,
    cached_tokens     BIGINT NOT NULL,
    reasoning_tokens  BIGINT NOT NULL,
    cost_usd          DOUBLE PRECISION,
    finish_reason     TEXT NOT NULL,
    duration_ms       BIGINT NOT NULL,
    raw_meta          TEXT NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL,
    -- Not the primary key, whose columns are NOT NULL: a hook's or fix's NULL
    -- node_hash makes each execution its own row (NULLS DISTINCT), and MATCH
    -- SIMPLE exempts it from the reference below, so it hangs off its run.
    UNIQUE (pipeline_id, run_id, node_hash),
    FOREIGN KEY (pipeline_id, node_hash) REFERENCES nodes(pipeline_id, hash) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_agent_usage_run ON agent_usage(run_id, step_index);
CREATE INDEX IF NOT EXISTS idx_agent_usage_node ON agent_usage(pipeline_id, node_hash);

CREATE TABLE IF NOT EXISTS run_inputs (
    run_id        TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    input_name    TEXT NOT NULL,
    resource_name TEXT NOT NULL,
    version_json  TEXT NOT NULL,
    PRIMARY KEY (run_id, input_name)
);
CREATE INDEX IF NOT EXISTS idx_run_inputs_version ON run_inputs(resource_name, version_json);

CREATE TABLE IF NOT EXISTS run_trees (
    run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    tree   TEXT NOT NULL,
    filed  BOOLEAN NOT NULL DEFAULT FALSE,
    holds  TEXT NOT NULL,
    PRIMARY KEY (run_id, tree)
);

-- node_hash is NULL for a hook, and MATCH SIMPLE exempts a row whose key has
-- a NULL from the composite reference, as sqlite does.
CREATE TABLE IF NOT EXISTS run_placements (
    run_id        TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    pipeline_id   BIGINT NOT NULL,
    step_index    INTEGER NOT NULL,
    step_name     TEXT NOT NULL,
    job_name      TEXT NOT NULL,
    slot          TEXT NOT NULL,
    node_hash     TEXT,
    tag           TEXT NOT NULL,
    address       TEXT NOT NULL,
    instance_id   TEXT,
    goos          TEXT NOT NULL,
    goarch        TEXT NOT NULL,
    workdir       TEXT NOT NULL,
    uid           INTEGER,
    gid           INTEGER,
    image         TEXT NOT NULL,
    image_digest  TEXT NOT NULL DEFAULT '',
    bytes_sent    BIGINT NOT NULL,
    bytes_received BIGINT NOT NULL,
    volume_bytes  BIGINT,
    created_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (pipeline_id, run_id, slot),
    FOREIGN KEY (pipeline_id, node_hash) REFERENCES nodes(pipeline_id, hash) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_run_placements_run ON run_placements(run_id, step_index);
CREATE INDEX IF NOT EXISTS idx_run_placements_node ON run_placements(pipeline_id, node_hash);

-- See the sqlite schema: self-registered agents and their tokens, by digest.
CREATE TABLE IF NOT EXISTS oauth_clients (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL,
    redirect_uris TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_tokens (
    token_hash  TEXT PRIMARY KEY,
    kind        TEXT NOT NULL,
    grant_kind  TEXT NOT NULL DEFAULT 'export' CHECK (grant_kind IN ('export', 'read')),
    client_id   TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
    actor       TEXT NOT NULL,
    pipeline_id BIGINT REFERENCES pipelines(id) ON DELETE CASCADE,
    export      TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL,
    expires_at  TIMESTAMPTZ NOT NULL,
    revoked_at  TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_oauth_tokens_grant ON oauth_tokens(client_id, actor, pipeline_id, export);
CREATE INDEX IF NOT EXISTS idx_oauth_tokens_pipeline ON oauth_tokens(pipeline_id);

-- See the sqlite schema: replaced at each sign-in, read by permission rules.
CREATE TABLE IF NOT EXISTS users (
    actor         TEXT PRIMARY KEY,
    account_id    TEXT NOT NULL,
    email         TEXT NOT NULL,
    organizations TEXT NOT NULL,
    groups_json   TEXT NOT NULL,
    refreshed_at  TIMESTAMPTZ NOT NULL
);

-- See the sqlite schema: daemon-level, and only a digest of each token.
CREATE TABLE IF NOT EXISTS sessions (
    token_hash TEXT PRIMARY KEY,
    actor      TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ
);

-- See the sqlite schema for why pipeline_id is SET NULL and the name is kept.
CREATE TABLE IF NOT EXISTS activity (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    pipeline_id BIGINT REFERENCES pipelines(id) ON DELETE SET NULL,
    pipeline    TEXT NOT NULL,
    actor       TEXT NOT NULL,
    action      TEXT NOT NULL,
    target      TEXT NOT NULL,
    detail      TEXT NOT NULL,
    at          TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_activity_pipeline ON activity(pipeline_id);

CREATE TABLE IF NOT EXISTS node_transcripts (
    pipeline_id BIGINT NOT NULL,
    hash       TEXT NOT NULL,
    transcript TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, hash),
    FOREIGN KEY (pipeline_id, hash) REFERENCES nodes(pipeline_id, hash) ON DELETE CASCADE
);
` + ensureParents + `
CREATE TRIGGER ensure_job BEFORE INSERT ON job_pauses FOR EACH ROW EXECUTE FUNCTION ensure_job();
`

// ensureParents files a job or a resource in its parent table the first time a row names it, so no insert site has to. SET search_path FROM CURRENT pins each function to the schema it was created in: a session with another path (psql, a test's raw connection) writing a schema-qualified row would otherwise have the trigger look for jobs in its own. Migration 33 runs this text too, so it is frozen: a change is a new migration.
const ensureParents = `
CREATE FUNCTION ensure_job() RETURNS trigger LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    INSERT INTO jobs (pipeline_id, name) VALUES (NEW.pipeline_id, NEW.job_name) ON CONFLICT DO NOTHING;
    RETURN NEW;
END $$;
CREATE FUNCTION ensure_resource() RETURNS trigger LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    INSERT INTO resources (pipeline_id, name) VALUES (NEW.pipeline_id, NEW.resource_name) ON CONFLICT DO NOTHING;
    RETURN NEW;
END $$;
CREATE TRIGGER ensure_job BEFORE INSERT ON nodes FOR EACH ROW EXECUTE FUNCTION ensure_job();
CREATE TRIGGER ensure_job BEFORE INSERT ON job_runs FOR EACH ROW EXECUTE FUNCTION ensure_job();
CREATE TRIGGER ensure_job BEFORE INSERT ON trigger_queue FOR EACH ROW EXECUTE FUNCTION ensure_job();
CREATE TRIGGER ensure_job BEFORE INSERT ON job_versions FOR EACH ROW EXECUTE FUNCTION ensure_job();
CREATE TRIGGER ensure_job BEFORE INSERT ON job_version_cursor FOR EACH ROW EXECUTE FUNCTION ensure_job();
CREATE TRIGGER ensure_job BEFORE INSERT ON runs FOR EACH ROW EXECUTE FUNCTION ensure_job();
CREATE TRIGGER ensure_job BEFORE INSERT ON job_concurrency FOR EACH ROW EXECUTE FUNCTION ensure_job();
CREATE TRIGGER ensure_job BEFORE INSERT ON job_serial_groups FOR EACH ROW EXECUTE FUNCTION ensure_job();
CREATE TRIGGER ensure_job BEFORE INSERT ON job_breaker FOR EACH ROW EXECUTE FUNCTION ensure_job();
CREATE TRIGGER ensure_resource BEFORE INSERT ON resource_configs FOR EACH ROW EXECUTE FUNCTION ensure_resource();
CREATE TRIGGER ensure_resource BEFORE INSERT ON resource_checks FOR EACH ROW EXECUTE FUNCTION ensure_resource();
CREATE TRIGGER ensure_resource BEFORE INSERT ON resource_check_errors FOR EACH ROW EXECUTE FUNCTION ensure_resource();
CREATE TRIGGER ensure_resource BEFORE INSERT ON resource_versions FOR EACH ROW EXECUTE FUNCTION ensure_resource();
CREATE TRIGGER ensure_resource BEFORE INSERT ON job_version_cursor FOR EACH ROW EXECUTE FUNCTION ensure_resource();
`
