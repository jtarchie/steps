package sqlite

// schemaVersion is stamped into PRAGMA user_version and checked on open.
//
// BUMP IT whenever the DDL below changes in a way an existing file cannot
// satisfy — a new column, a new NOT NULL, a changed key — and append the step
// that takes a file there to migrations (migrate.go). From 28, the version
// steps v0.1.0 shipped, it is a migration counter; below it, a detector whose
// answer was deleting the file.
//
// 52 added job_pauses: a person's pause of one job (store.Queue.PauseJob), apart from job_breaker because a green run clears that.
// 51 added cache_entry_trees.inline (steps#412): a small tree's own bytes, so a get that ran on no worker files nothing in this machine's store.
// 50 added run_trees (steps#412): what a build tree holds elsewhere, which was held.json inside the tree and kept a failed run's directory on disk to carry it.
//
// 49 added resource_configs.filed_at: when a resource's configuration was filed, which is where its history here begins. NULL is a row filed before then, and reads as no known beginning.
//
// 48 added pipelines.set_by, renamed_by and renamed_at (steps#326): who set the current configuration, and who last renamed it. NULL set_by is a pipeline set before then, shown as unknown.
//
// 47 added jobs and resources, the rows every job- and resource-named table now references, so a name a pipeline stops declaring takes what was recorded under it (Pruning.RetireAbsent). An older file has the names and nothing to cascade from.
//
// 45 added questions.step_key, an ask: step's question keyed by where in its run it was asked, and narrowed idx_questions_memo to the rows without one.
//
// 42 replaced oauth_tokens.pipeline (a name) with pipeline_id REFERENCES pipelines: a grant followed a reused name onto a pipeline nobody granted, and lost a renamed one.
//
// 41 added approvals.notified_at and questions.notified_at, when a park's on_pending was attempted, so a restart neither announces it twice nor loses an announcement a crash cut short.
//
// 38 added run_placements.image_digest, what a step's image: resolved to on the machine that ran it: a tag moves, and the row otherwise could not say which bytes ran.
//
// 37 added trigger_queue.pin, the version fields a person pinned a queued trigger to (steps runs trigger --pin); the ordinary pending index now leaves such a row out, so an older file would merge it into the job's ordinary row.
//
// 36 added run_step_outputs, the whole of a step output its run event elided, in chunks.
//
// 35 added pause_all, the daemon-wide pause (store.Control.PauseAll).
//
// 34 indexed run_inputs(resource_name, version_json), which VersionRuns filters on and only the (run_id, input_name) key covered, so each call scanned every input ever recorded.
//
// 33 rekeyed run_steps per visit and added outcome, so a resume replays the route each pass took (steps#231). Rows from before carry visit 1 and no outcome: a resume skips them without routing on them, as it always did.
//
// 32 added run_steps.hash, the node a finished step left, so a resume that skips it chains what follows from the same parent (steps#230).
//
// 31 added run_placements.volume_bytes, what a placed step's own volumes held on its worker.
//
// 30 added credentials, sealed secrets a pipeline keeps (mcp oauth logins).
//
// 29 dropped run_placements.fstype and fs_free: nothing has measured the
// workdir's filesystem since the shim went, so every row said "not reported".
//
// 21 added trigger_queue.run_id, the run a claimed row started, which is what a restart resumes; the pending indexes now leave such a row out, so an older file would refuse the second pending row a resume needs.
//
// 20 added agent_usage.step_id, which joins a hook's or fix's spend to the
// row the run page draws it on; neither has a node to join by.
//
// 19 made agent_usage.node_hash nullable and added agent_usage.kind, so a
// hook's agent and a fix: agent — which have no node — record what they
// spent. An older file refuses the NULL, and the spend went unrecorded.
//
// 18 added memories, what an agent step keeps about a scope between runs.
//
// 17 dropped run_inputs.build_id, runs.rerun_of_build and trigger_queue.rerun_build: a run is one build, so there is no build of a run to name.
//
// 16 added runs.rerun_of and rerun_of_build, which say which build a retry re-ran, and trigger_queue's rerun columns, which queue one.
//
// 15 added trigger_queue.manual, which is how a person's trigger gets past the breaker an automatic one is held by.
//
// 14 keyed run_inputs by the GET a version was bound under, and records every
// get's binding rather than only a version: every one, so a resume rebuilds
// each build against all of what it was created with. An older file's INSERT
// names a column it lacks, and the write is best-effort — so every build
// would resume unrecorded, which the resume now refuses.
//
// 13 put build_id into the keys of run_steps and run_inputs. Every build of a
// version: every fan-out walks its remainder from index 0, so (run, index)
// kept only the first build's steps and a resume skipped the rest's. An older
// file's INSERT names a column it lacks, and both writes are best-effort — so
// the resume record would vanish silently.
//
// 12 added resource_check_errors. An older file's INSERT names a table it
// lacks, and the poller records a check failure best-effort — so a pipeline
// that had stopped triggering would go on looking merely quiet, which is the
// exact silence the table was added to end.
//
// 11 added run_placements.bytes_received. An older file's INSERT names a
// column it lacks, and a placement is recorded best-effort — so every placed
// step would have gone unrecorded, silently.
//
// 10 made pipelines the thing a daemon HOLDS rather than a name it was handed:
// current_revision_id, paused_at and set_at on pipelines, and
// revision_includes beside pipeline_revisions. An older file lacks the
// columns every `steps pipeline set` names, and a daemon starting against it
// would serve nothing and say nothing.
//
// 9 dropped job_runs.status, .error and .created_at: the table now holds only
// green chains, a failure being a DELETE. A failed chain used to be a row
// too, and a job failing through fresh content each time pushed the green
// rows out of a table capped by count regardless of status — so the rerun
// redid work that had succeeded. An older file's INSERT names no missing
// column, but its stale failed rows would answer HasSucceededBatch as green
// once the status predicate is gone, so it is refused.
//
// 8 added run_inputs, without which --resume could not reach a version the
// cursor had already taken: the resumed run selected nothing, ran no steps,
// and reported SUCCESS. An older database opened without the table and every
// INSERT naming it failed — recorded best-effort, so silent, and the silence
// would restore exactly the false green the table exists to remove.
//
// 7 added pipeline_revisions and runs.revision_id. An older database opened
// without the table and every INSERT naming it failed — and StartRun's error
// aborts the run, so this one is loud rather than silent, which is the
// exception among these and not the rule.
//
// 6 added questions. Same shape of reason as 3: an older database opened
// without the table, every INSERT naming it failed, and the run-event sink
// only warns — so a step that asked a person something would have gone green
// having recorded that it asked nobody.
//
// 5 keyed run_placements on a slot rather than a node hash, and made the hash
// nullable, so a tagged HOOK — which has no node, and really does acquire a
// billed machine — records the machine that ran it.
//
// 4 put pipeline_id into the keys of run_placements and agent_usage. Without
// it, two pipelines sharing a state file collided on (run_id, node_hash) and
// one upserted over the other's row.
//
// 3 added run_placements. An older database opened without it and every
// INSERT naming it failed — and the run-event sink only warns, so the build
// went green having recorded nothing.
const schemaVersion = 52

const schema = `
-- Which pipelines this database holds. One state file may carry several (see
-- the --db flag), and this table is what keeps them strangers: every
-- pipeline-scoped table below carries a pipeline_id, and deleting a row here
-- takes that pipeline's entire history with it.
--
-- The name is the identity, chosen by whoever set the pipeline rather than
-- derived from a file name. Every scoped row reaches this table by id, which
-- is what lets steps pipeline rename be one UPDATE that keeps history --
-- unlike a filename-derived identity, where a rename was a different
-- pipeline because nothing in a content-addressed cache can tell the two
-- apart.
--
-- path is recorded for humans reading the database (steps runs, the web UI's
-- pipeline list) and is deliberately NOT unique: the same file checked out at
-- two paths under two names is a legitimate thing to do.
--
-- current_revision_id is what makes the daemon HOLD a pipeline: steps
-- pipeline set records a revision and points this at it, and steps web
-- serves exactly the rows that have one. NULL for a pipeline that only ever
-- ran by hand. RESTRICT, so the revision a daemon is serving cannot be reaped
-- out from under it by retention -- pruneRevisions exempts it, and the
-- constraint is what makes forgetting that an error rather than a daemon
-- that restarts into nothing. Delete clears it first, in the same
-- transaction, which is what lets the pipeline's own cascade proceed.
--
-- paused_at is the pipeline-level circuit breaker: set, nothing polls and
-- nothing is admitted. set_at says when the current revision was set, and
-- path, written by the same UPDATE, where from: for a reader who finds a
-- pipeline serving a configuration nobody remembers sending. set_by is
-- who sent it, as an actor's stored form: NULL for a set from before it was
-- recorded (unknown), '' for an open-access daemon's empty actor.
-- renamed_by and renamed_at are the last rename, written only once one
-- could no longer be undone. one_off is a
-- pipeline a daemon minted for steps run --target: served unpolled, and
-- kept only among its last finished one-offs.
CREATE TABLE IF NOT EXISTS pipelines (
    id   INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE,
    path TEXT NOT NULL,
    current_revision_id INTEGER REFERENCES pipeline_revisions(id) ON DELETE RESTRICT,
    paused_at TEXT,
    set_at    TEXT,
    one_off   INTEGER NOT NULL DEFAULT 0,
    set_by     TEXT,
    renamed_by TEXT,
    renamed_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_pipelines_revision ON pipelines(current_revision_id);

-- The jobs and resources a pipeline has recorded anything under, by name. They
-- exist to be DELETED: every table keyed by a job's or a resource's name
-- references its row here and cascades off it, so a name the pipeline stops
-- declaring takes its runs, cache, queue rows and versions with it in one
-- DELETE (Pruning.RetireAbsent) instead of a list of DELETEs that have to agree
-- with each other forever. A deliberate divergence: Concourse marks a removed
-- job or resource inactive and keeps every build and version until the
-- pipeline is destroyed (atc/db/team.go, inactivateTableForPipeline).
--
-- No writer inserts here. The ensure_parents_* triggers below file a name the
-- first time anything is recorded under it, so a row can never lack its
-- parent and no insert site has to remember one.
--
-- ON UPDATE CASCADE on every reference, so renaming a job is one UPDATE here.
--
-- retired is a job the pipeline no longer declares whose build was still
-- running when that was noticed: it goes once nothing of it runs. A resource
-- has no such state, since nothing holds one open.
--
-- Named by job and referencing nothing here, on purpose: questions,
-- agent_usage and run_placements (they die with their run), approvals (the
-- audit trail of a decision outlives the job that asked for it), and
-- run_inputs.resource_name and nodes.resource (history of a run and of a node,
-- which die with those).
CREATE TABLE IF NOT EXISTS jobs (
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    retired     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (pipeline_id, name)
);

CREATE TABLE IF NOT EXISTS resources (
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, name)
);

-- Who this database's daemon is, minted once by Identity: the value it stamps
-- on every cloud machine it starts, so a restarted daemon can tell its own
-- machines from another daemon's. One row, so one database is one daemon.
CREATE TABLE IF NOT EXISTS identity (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    owner     TEXT NOT NULL
);

-- PauseAll: a row while every pipeline here is paused, none otherwise. Not a
-- bulk write of pipelines.paused_at, which would forget which pipelines were
-- paused on their own before, so lifting it could not hand them back.
CREATE TABLE IF NOT EXISTS pause_all (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    paused_at TEXT NOT NULL
);

-- The interned merkle preimage: what each node's hash was computed FROM.
--
-- Its own table because the same content repeats across builds and used to be
-- stored once per node. A step's content is mostly the parts of a pipeline
-- that do not change between runs — an agent's prompt and tool definitions, a
-- task's script, a put's expr body — while the part that does change is the
-- version a get fetched, which is a few dozen bytes. Measured on the database
-- that prompted this: 12 nodes, 7 distinct contents, and content was the
-- largest column in the file.
--
-- Keyed by a hash OF THE CONTENT, not by the node hash. A node hash folds in
-- its parent (see merkle.HashNode), so two byte-identical steps at different
-- points in a chain hash differently as nodes and identically here — which is
-- exactly the sharing this table exists for.
--
-- Nothing cascades INTO it: a row is shared by an unknown number of nodes, so
-- one node's deletion says nothing about whether the content is still needed.
-- Retention sweeps the unreferenced rows explicitly (see Store.Prune), and the
-- RESTRICT on the referencing side is what makes a mistake there an error
-- rather than a dangling node.
--
-- The one pipeline-scoped table's exception, and safely so: the key IS the
-- content's hash, so two pipelines landing on the same row landed there by
-- agreeing byte for byte. Sharing it leaks nothing a pipeline did not already
-- write, and the RESTRICT below is what stops one pipeline's retention from
-- sweeping a row another still points at.
CREATE TABLE IF NOT EXISTS node_content (
    content_hash TEXT PRIMARY KEY,
    content      TEXT NOT NULL
);

-- Scoped by pipeline, and this is the table where that matters most. A node
-- hash folds in kind, content and parent (merkle.HashNode) but NOT the
-- pipeline, so two pipelines each running a job named build over a
-- byte-identical task produce the same hash — and in a shared database the
-- second one would read the first one's success and skip work it never did.
-- The hash is unique to a chain, not to a database.
CREATE TABLE IF NOT EXISTS nodes (
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    hash        TEXT NOT NULL,
    -- NULL for a chain's first step, which has no parent. It was '', which is
    -- the wrong shape for an absent reference — sqlite reads an empty string as
    -- a value that must exist and a NULL as nothing to check — and the reads
    -- already COALESCE it back to '' for their callers.
    --
    -- The one column here that deliberately declares NO foreign key, and the
    -- reason is structural rather than an oversight: a CONTAINER node
    -- (in_parallel, race, across, ensemble, do, try) is recorded once its
    -- branches finish, because its status is what they decided — while every
    -- node inside it already hashed under the container as its parent. The
    -- child therefore exists before the parent, legitimately and by design, so
    -- the reference could only ever be declared by recording placeholder rows
    -- for six kinds of block step. Nothing would be gained by it: no delete
    -- needs to cascade along this column (see pruneNodes, which nulls dangling
    -- links instead) and no query joins on it. It is the link a node-detail
    -- page renders, and nothing else.
    parent_hash TEXT,
    kind        TEXT NOT NULL,
    job_name    TEXT NOT NULL,
    resource    TEXT NOT NULL,
    step_index  INTEGER NOT NULL,
    content_hash TEXT NOT NULL REFERENCES node_content(content_hash) ON DELETE RESTRICT,
    result      TEXT,
    status      TEXT NOT NULL,
    error       TEXT,
    created_at  TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, hash),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
-- Retention scans nodes by job (ordering by rowid, not created_at — see
-- pruneNodes) and sweeps node_content by what nodes still point at; both are
-- full scans without these.
CREATE INDEX IF NOT EXISTS idx_nodes_job ON nodes(pipeline_id, job_name);
CREATE INDEX IF NOT EXISTS idx_nodes_content_hash ON nodes(content_hash);

-- root_hash names a node and deliberately does not reference one, for two
-- independent reasons.
--
-- It cannot: a chain's leaf may be a CONTAINER step, and a container records no
-- node of its own — do: and in_parallel: are documented that way, their
-- children recording themselves instead — so for a plan ending in a block there
-- is no row to point at. It surfaced as every such pipeline failing to record.
--
-- And it should not, even where the node does exist. This table is the
-- content-addressed SKIP index: a row means "this job has already run this
-- exact content". Cascading it away when a node row is reaped would make
-- retention silently re-run work that had succeeded, which is the opposite of
-- what a cache should do under pressure. The chain's identity is its hash, not
-- the survival of a row describing one of its steps.
--
-- Bounded by count instead (see pruneJobRuns), which is the bound that matches
-- what it holds: a chain last green before the retention window is one whose
-- content nobody is about to submit again.
--
-- No status column: a row IS the green. A failed rerun deletes the row rather
-- than flipping it (see store.Cache), so the count cap only ever bounds chains
-- worth keeping, and a job failing its way through fresh content cannot push
-- them out.
CREATE TABLE IF NOT EXISTS job_runs (
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name   TEXT NOT NULL,
    root_hash  TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, job_name, root_hash),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

-- The cache index (#259): for each step-cache entry (keyed by its action key) and resource-cache entry (keyed by type, source, params and version), which tree each name points at, and who holds it: an empty holder is this machine's store under --workspace-root, otherwise a docker. MACHINE-WIDE, not pipeline-scoped, and deliberately: Concourse's resource_caches carry no pipeline or team (atc/db resource_cache_factory.go keys one by resource config, version and params), because the key already hashes everything that determines the bytes; and the store's sweep spares only trees some entry names, so an index split by pipeline would let one pipeline's sweep delete another's trees. Bounded by count per kind, least recently used first, never by age. Also the --artifact-store mirror's index: a tree this machine's store lacks is asked of the mirror by the same digest.
CREATE TABLE IF NOT EXISTS cache_entries (
    kind    TEXT NOT NULL CHECK (kind IN ('step', 'resource')),
    key     TEXT NOT NULL,
    used_at TEXT NOT NULL,
    PRIMARY KEY (kind, key)
);

CREATE TABLE IF NOT EXISTS cache_entry_trees (
    kind      TEXT NOT NULL,
    key       TEXT NOT NULL,
    name      TEXT NOT NULL,
    tree_name TEXT NOT NULL DEFAULT '',
    digest    TEXT NOT NULL,
    holder    TEXT NOT NULL DEFAULT '',
    inline    BLOB,
    PRIMARY KEY (kind, key, name),
    FOREIGN KEY (kind, key) REFERENCES cache_entries(kind, key) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_cache_entries_used ON cache_entries(kind, used_at);

-- The configuration (type and source) each resource's version history belongs to, as a hash. Concourse keys versions to a resource_config_scope and points the resource at a new one when its type or source changes (steps#280); this is that pointer, and a hash that differs on the next load empties the resource's history rather than letting a version from the old source answer for the new one.
CREATE TABLE IF NOT EXISTS resource_configs (
    pipeline_id   INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    config_hash   TEXT NOT NULL,
    -- When this configuration was filed: where the resource's history here begins. NULL on a row filed before schema 49.
    filed_at      TEXT,
    PRIMARY KEY (pipeline_id, resource_name),
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS resource_checks (
    pipeline_id   INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    version_json  TEXT NOT NULL,
    checked_at    TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, resource_name),
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

-- Why a resource's last check failed. Apart from resource_checks rather than
-- columns on it: that row is the check CURSOR and exists only once a check has
-- succeeded, while the interesting failure is usually the one on a resource
-- that has never succeeded at all. A cleared error is a DELETE, so the table
-- holds only what is currently broken.
CREATE TABLE IF NOT EXISTS resource_check_errors (
    pipeline_id   INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    message       TEXT NOT NULL,
    failed_at     TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, resource_name),
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS trigger_queue (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name    TEXT NOT NULL,
    reason      TEXT NOT NULL,
    manual      INTEGER NOT NULL DEFAULT 0,
    -- A retry of a recorded run (fly rerun-build); NULL for every other row.
    -- CASCADE because a queued retry of a reaped run has no versions left to
    -- rebuild against.
    rerun_of    TEXT REFERENCES runs(id) ON DELETE CASCADE,
    -- The run this row started, written when the run is minted; a restart resumes it while it still reads running. SET NULL: a reaped run leaves nothing to resume, and the row still says the job was built.
    run_id      TEXT REFERENCES runs(id) ON DELETE SET NULL,
    -- Who or what asked (actor.Actor's stored form), copied onto the run this row starts; '' for nobody recorded.
    requested_by TEXT NOT NULL DEFAULT '',
    -- The version fields a person pinned this trigger to, a JSON object; NULL for every other row.
    pin         TEXT,
    status      TEXT NOT NULL,
    enqueued_at TEXT NOT NULL,
    started_at  TEXT,
    finished_at TEXT,
    error       TEXT,
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
-- At most one pending row per job at a time; a running row isn't covered,
-- so a version change mid-run still enqueues a fresh pending row for after.
CREATE UNIQUE INDEX IF NOT EXISTS idx_trigger_queue_pending_job
    ON trigger_queue(pipeline_id, job_name) WHERE status = 'pending' AND rerun_of IS NULL AND run_id IS NULL AND pin IS NULL;
-- A pinned trigger builds what it names, so it is its own pending row; the same pin asked twice is still one.
CREATE UNIQUE INDEX IF NOT EXISTS idx_trigger_queue_pending_pin
    ON trigger_queue(pipeline_id, job_name, pin) WHERE status = 'pending' AND pin IS NOT NULL AND run_id IS NULL;
-- A retry builds different versions from the job's ordinary trigger, so it is
-- its own pending row; the same retry asked twice is still one.
CREATE UNIQUE INDEX IF NOT EXISTS idx_trigger_queue_pending_rerun
    ON trigger_queue(pipeline_id, rerun_of) WHERE status = 'pending' AND rerun_of IS NOT NULL AND run_id IS NULL;
CREATE INDEX IF NOT EXISTS idx_trigger_queue_rerun_of ON trigger_queue(rerun_of);
CREATE INDEX IF NOT EXISTS idx_trigger_queue_run ON trigger_queue(run_id);
-- ClaimNextJob counts a job's running rows once per pending row, and a held-back job retries that claim every drain tick; unindexed, each count scanned every pipeline's history. The partial index above cannot serve it, nor the pipeline cascade.
CREATE INDEX IF NOT EXISTS idx_trigger_queue_job_status ON trigger_queue(pipeline_id, job_name, status);

-- Every version steps has ever seen of a resource. The thing whose absence
-- was, until now, the one STRUCTURAL divergence from Concourse: without it a
-- version that scrolled out of a check's window while nothing was watching
-- was simply gone, so a cursor could suppress a version but never resurrect
-- one, and a job that was down could not build what it missed.
--
-- check_order is the point of the table. Versions have no inherent order —
-- a check returns a list and an upstream may backfill — but order of
-- DISCOVERY is well defined, and that is what this records: assigned once,
-- when a version is first seen, and never revised. Concourse's
-- NextEveryVersion walks the same column for the same reason.
--
-- It is also what makes re-derivation safe again. A job used to be handed
-- the versions its poll resolved, because asking a cursor-driven check a
-- second time returns a different answer; with history it can simply look
-- them up, at plan time and run time alike.
--
-- from_check separates the two ways a row gets here, and the distinction is
-- load-bearing. A check filing what it saw (from_check = 1) is history: it is
-- complete for that resource, so a job can read it INSTEAD of checking. A row
-- implied by something else referencing it (from_check = 0) is not: every
-- steps run resolves its own versions and records what it took, which
-- creates a parent for the foreign key but says nothing about what else
-- exists. Treating those as history would let one remembered version hide
-- every version a check would have reported.
--
-- Scoped per pipeline rather than shared by resource name, matching Concourse,
-- where a pipeline is the isolation boundary. Two pipelines naming a resource
-- "repo" have said nothing about it being the same repo — their source: blocks
-- are independent — so merging their histories would let one pipeline's check
-- decide what the other builds.
CREATE TABLE IF NOT EXISTS resource_versions (
    pipeline_id   INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    resource_name TEXT NOT NULL,
    version_json  TEXT NOT NULL,
    check_order   INTEGER NOT NULL,
    from_check    INTEGER NOT NULL DEFAULT 0,
    metadata      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (pipeline_id, resource_name, version_json),
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_resource_versions_order
    ON resource_versions(pipeline_id, resource_name, check_order);

-- Which resource versions each job has SUCCESSFULLY run against. It is what
-- passed: reads.
--
-- build_id is what makes the question the RIGHT one. Without it this table
-- answers "has this version been green in that job", per resource and
-- independently — which admits a downstream job running against a COMBINATION
-- of versions that each passed upstream but never passed TOGETHER. Concourse
-- resolves passed: across the whole plan at once for exactly this reason.
--
-- With it, the question becomes "is there one build of that job where all of
-- these versions were green at once", which is what a fan-in actually needs.
--
-- The foreign key is what keeps this honest against retention: a version
-- pruned from history takes its green record with it. That is the correct
-- direction — a version no longer in history cannot be built, so a gate that
-- would clear for it must stay shut — but it does couple the two, and a
-- history cap set below what a slow downstream job needs will hold that job
-- back. See resourceVersionCap.
CREATE TABLE IF NOT EXISTS job_versions (
    pipeline_id   INTEGER NOT NULL,
    job_name      TEXT NOT NULL,
    resource_name TEXT NOT NULL,
    version_json  TEXT NOT NULL,
    recorded_at   TEXT NOT NULL,
    build_id      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (pipeline_id, job_name, resource_name, version_json),
    FOREIGN KEY (pipeline_id, resource_name, version_json)
        REFERENCES resource_versions(pipeline_id, resource_name, version_json) ON DELETE CASCADE,
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
-- The cascade's child key, which the primary key cannot serve because it leads with job_name: without it every version pruneVersions reaps scans the whole table.
CREATE INDEX IF NOT EXISTS idx_job_versions_version ON job_versions(pipeline_id, resource_name, version_json);

-- The payload of each webhook delivery, beside the version it IS. Keyed to
-- resource_versions and cascading off it, so version_history: pruning takes
-- the payload along — the only retention it has, and the only bound on what
-- it holds, which can be personal data a sender put in the body.
CREATE TABLE IF NOT EXISTS webhook_deliveries (
    pipeline_id   INTEGER NOT NULL,
    resource_name TEXT NOT NULL,
    version_json  TEXT NOT NULL,
    body          BLOB NOT NULL,
    headers_json  TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, resource_name, version_json),
    FOREIGN KEY (pipeline_id, resource_name, version_json)
        REFERENCES resource_versions(pipeline_id, resource_name, version_json) ON DELETE CASCADE
);

-- How far a job has FANNED OUT under get: version: every -- the highest
-- check_order it has taken, per resource.
--
-- Deliberately not job_versions above, which looks like it would fit: that
-- table answers "did this job go GREEN on this version" for passed:, while
-- this one answers "is this job DONE with this version". Same subject,
-- different question, and an available answer to the wrong one is how the
-- passed: bug came back once already.
--
-- This was a SET of consumed versions until resource_versions gave versions
-- a total order. The reason was sound while it held: a check returns a list
-- and an upstream may backfill, so "everything before X" was a claim the data
-- could not support and only membership could be recorded. check_order is
-- that claim's missing foundation -- order of DISCOVERY, which is well
-- defined even when order of existence is not.
--
-- A mark is not merely smaller than a set, it is safer. A set has to be
-- capped or it grows forever, and a capped set forgets its oldest members
-- while the versions they name are still offered -- so they read as unbuilt
-- and run again, which is the repetition this table exists to prevent. A
-- mark has no members to forget. It is also what Concourse records:
-- NextEveryVersion takes the next version above the highest check_order the
-- job has built.
--
-- No foreign key, because there is no version here to point at. Pruning
-- history cannot corrupt a mark: it is a threshold, and a threshold naming
-- an order that no longer exists still separates what is above it from what
-- is below.
CREATE TABLE IF NOT EXISTS job_version_cursor (
    pipeline_id   INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name      TEXT NOT NULL,
    resource_name TEXT NOT NULL,
    check_order   INTEGER NOT NULL,
    PRIMARY KEY (pipeline_id, job_name, resource_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE,
    FOREIGN KEY (pipeline_id, resource_name) REFERENCES resources(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
-- The resource cascade's child key, which the primary key cannot serve because it leads with job_name.
CREATE INDEX IF NOT EXISTS idx_job_version_cursor_resource ON job_version_cursor(pipeline_id, resource_name);

-- One row per CONFIGURATION this pipeline has been run with: the substituted
-- source and the hash of it.
--
-- A run recorded what it did and never what it was told to do, so a job that
-- started behaving differently had no answer to "did the pipeline change?" —
-- the file on disk is only ever its newest version, and the run that broke
-- may have executed a different one.
--
-- Keyed by (pipeline_id, sha), so two runs of one configuration share a row
-- however many times it is loaded, and re-saving a file without changing it
-- mints nothing. The sha is over the source AFTER ((var)) substitution: one
-- file under two --vars-files is two configurations (see config.Revision).
--
-- Pipeline-scoped rather than content-keyed like node_content, though the sha
-- alone would identify the bytes: this is a pipeline's history, and one
-- pipeline's retention must not reach into another's — two pipelines that
-- happen to share a YAML are still two histories.
CREATE TABLE IF NOT EXISTS pipeline_revisions (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    sha         TEXT NOT NULL,
    source      TEXT NOT NULL,
    loaded_at   TEXT NOT NULL,
    UNIQUE (pipeline_id, sha)
);

-- The files a revision folded in — every run_file:, system_file: and
-- message file — by the path the pipeline names them. A revision's sha covers
-- these (see config.Revision), so two revisions with one source and
-- different scripts are two rows above and two sets here.
--
-- Stored because a daemon has no sibling filesystem: steps pipeline set
-- uploads the includes as a bundle, and a restart has to rebuild the served
-- configuration from this table and nothing else. Cascades off the revision,
-- which is the only thing that names it.
CREATE TABLE IF NOT EXISTS revision_includes (
    revision_id INTEGER NOT NULL REFERENCES pipeline_revisions(id) ON DELETE CASCADE,
    path        TEXT NOT NULL,
    content     TEXT NOT NULL,
    PRIMARY KEY (revision_id, path)
) WITHOUT ROWID;

-- One row per run invocation, with the steps it got through. It is what
-- --resume reads: not "has this content succeeded before" (that is the merkle
-- cache) but "did THIS run already do this step".
-- id stays globally unique (pipeline.NewRunID is random), so run-scoped tables
-- below need no pipeline of their own — they reach it through this row, and
-- cascade with it. The column here is what scopes the LISTINGS, and what lets
-- --resume refuse a run id belonging to a different pipeline in the same file.
CREATE TABLE IF NOT EXISTS runs (
    id         TEXT PRIMARY KEY,
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name   TEXT NOT NULL,
    -- Kept for the life of the row, though it looks like dead weight once a run
    -- ends. Clearing it was tried and reverted: --resume continues a FAILED run
    -- from the tree deliberately left on disk, and --replay forks a SUCCEEDED one
    -- kept with --keep-workspace, so both statuses are read after the run is
    -- over. See FinishRun.
    workspace  TEXT NOT NULL,
    status     TEXT NOT NULL,
    started_at TEXT NOT NULL,
    finished_at TEXT,
    -- NULL for an ordinary run; the run a replay forked from otherwise. NULL
    -- rather than '' for the reason nodes.parent_hash is (see above), and
    -- SET NULL rather than CASCADE because a forked run is a run in its own
    -- right — retention reaping its parent must not reach forward and delete
    -- the child too.
    parent_run_id TEXT REFERENCES runs(id) ON DELETE SET NULL,
    -- NULL for any run but a rerun; otherwise the run whose recorded versions
    -- it re-ran (fly rerun-build's rerun_of). SET NULL for parent_run_id's
    -- reason: reaping the original must not reap a rerun.
    rerun_of       TEXT REFERENCES runs(id) ON DELETE SET NULL,
    -- WHICH configuration this run executed. NULL for a run started by a
    -- caller that loaded no pipeline file — a test building a Config in
    -- memory — because there is no revision to point at, not because the
    -- column is optional for anything that has one.
    --
    -- RESTRICT rather than CASCADE or SET NULL, and it is the rule that makes
    -- the reap order in Store.Prune a constraint the database keeps: a
    -- revision may only go once no run needs it. SET NULL would quietly turn
    -- a reaped revision into "this run ran no configuration", which is the
    -- one thing this column exists to deny.
    revision_id INTEGER REFERENCES pipeline_revisions(id) ON DELETE RESTRICT,
    -- Who or what started the run (actor.Actor's stored form). A queued run's
    -- is its queue row's requester, copied when the run is recorded rather
    -- than joined later: retention trims the queue on its own schedule, and a
    -- run must keep saying who started it after its row is gone.
    created_by  TEXT NOT NULL DEFAULT '',
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
-- Retention orders a job's runs by recency to find the ones past the cap.
CREATE INDEX IF NOT EXISTS idx_runs_job_started ON runs(pipeline_id, job_name, started_at);
-- Every job's runs newest first, the listing the overview and RecentRuns read; idx_runs_job_started cannot give that order across jobs.
CREATE INDEX IF NOT EXISTS idx_runs_started ON runs(pipeline_id, started_at);
CREATE INDEX IF NOT EXISTS idx_runs_parent ON runs(parent_run_id);
CREATE INDEX IF NOT EXISTS idx_runs_rerun_of ON runs(rerun_of);
-- The RESTRICT child key. Without an index here sqlite proves a revision
-- unreferenced by scanning every run, once per revision deleted, inside the
-- write transaction at the end of a build.
CREATE INDEX IF NOT EXISTS idx_runs_revision ON runs(revision_id);

CREATE TABLE IF NOT EXISTS run_steps (
    run_id     TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    -- "<run>#0" for a step inside the build a get triggers, the bare run id
    -- for one before it. The index alone collided: the walk after a get
    -- counts from 0 again.
    build_id   TEXT NOT NULL,
    step_index INTEGER NOT NULL,
    step_name  TEXT NOT NULL,
    -- Names a node and deliberately does not reference one, as job_runs.root_hash
    -- does not: a do: or in_parallel: block leaves a hash no node row describes,
    -- a row recorded before the column existed holds '', and cascading a resume
    -- record away when retention reaps its node would re-run a step that succeeded.
    hash       TEXT NOT NULL DEFAULT '',
    -- One row per pass of the walk through the step: a backward to: route visits it again, and a resume replays the passes in order (steps#231).
    visit      INTEGER NOT NULL DEFAULT 1,
    outcome    TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (run_id, build_id, step_index, visit)
);

CREATE TABLE IF NOT EXISTS run_step_outputs (
    run_id  TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    -- step_id is no key (every event of a step carries it), so the run is the only reference and the chunks die with it.
    step_id INTEGER NOT NULL,
    -- Which of the step's outputs: an attempt records one each.
    n       INTEGER NOT NULL,
    seq     INTEGER NOT NULL,
    chunk   BLOB NOT NULL,
    PRIMARY KEY (run_id, step_id, n, seq)
);

-- Human decisions on approval: steps. The row IS the audit trail; it must not
-- depend on external chat history.
CREATE TABLE IF NOT EXISTS approvals (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    pipeline_id  INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name     TEXT NOT NULL,
    message      TEXT NOT NULL,
    status       TEXT NOT NULL,
    requested_at TEXT NOT NULL,
    decided_at   TEXT,
    decided_by   TEXT,
    reason       TEXT,
    -- The run and step that asked, so a run resumed after a restart finds the
    -- approval it already made instead of making a second one nobody waits on.
    -- NULL for a request with no run to tie it to. SET NULL, not CASCADE: this
    -- row is the audit trail of a decision, and retention reaping the run must
    -- not take the record that somebody allowed a deploy.
    run_id       TEXT REFERENCES runs(id) ON DELETE SET NULL,
    step_key     TEXT NOT NULL DEFAULT '',
    notified_at  TEXT
);
CREATE INDEX IF NOT EXISTS idx_approvals_pipeline ON approvals(pipeline_id);
CREATE INDEX IF NOT EXISTS idx_approvals_run ON approvals(run_id);
-- One live approval per step of a run: pending, or granted. A refused or
-- expired one is history, and a retry of that step asks again.
CREATE UNIQUE INDEX IF NOT EXISTS idx_approvals_step
    ON approvals(run_id, step_key) WHERE run_id IS NOT NULL AND status IN ('pending', 'approved');

-- What an agent step remembers about one scope — a person, usually — from one
-- run to the next (store.Memories). It outlives run_history: on purpose, so its
-- bound is its own: defaults.memory_entries: per scope, oldest first. run_id is
-- which run remembered it, and goes NULL when retention reaps that run rather
-- than taking the fact along. AUTOINCREMENT because a model forgets by id, and
-- an id it read in an earlier preload must never come to name a newer entry.
CREATE TABLE IF NOT EXISTS memories (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    scope       TEXT NOT NULL,
    text        TEXT NOT NULL,
    run_id      TEXT REFERENCES runs(id) ON DELETE SET NULL,
    created_at  TEXT NOT NULL
);
-- Both the dedupe Remember relies on and the pipeline_id cascade's child key.
CREATE UNIQUE INDEX IF NOT EXISTS idx_memories_text ON memories(pipeline_id, scope, text);
-- A scope's entries in age order: the preload's listing and the cap's eviction.
CREATE INDEX IF NOT EXISTS idx_memories_scope ON memories(pipeline_id, scope, id);
CREATE INDEX IF NOT EXISTS idx_memories_run ON memories(run_id);

-- What a pipeline keeps secret, SEALED: encrypted above the store
-- (internal/sealbox, keyed from STEPS_ENCRYPTION_KEY) and bound to the
-- pipeline's id, so a copy of this file opens nothing and a row moved onto
-- another pipeline does not open either. name is the caller's (mcp:<server>).
CREATE TABLE IF NOT EXISTS credentials (
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    sealed      BLOB NOT NULL,
    PRIMARY KEY (pipeline_id, name)
);

-- Questions an agent step asked its end user, and what came back.
--
-- Its own table rather than a kind: column on approvals, because the two
-- record different things. An approval gates an ACT and answers yes or no; a
-- question gates a FACT and carries options, a default, an answerer identity,
-- free text and a memo key — five nullable columns on the one row in this
-- schema whose whole job is being a clean audit record.
--
-- RUN-scoped, not pipeline-scoped: it reaches its pipeline through runs, the
-- way run_steps and agent_usage do, so retention reaps a run's questions with
-- the run and no query has to remember a second predicate.
--
-- memo_key is what makes one question asked by twelve across: cells one
-- question (see store.Question.MemoKey). The unique index is the mechanism, not an
-- optimization: it is what makes the de-duplication hold between concurrent
-- askers, where a map in one process would not.
CREATE TABLE IF NOT EXISTS questions (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id          TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    job_name        TEXT NOT NULL,
    agent_name      TEXT NOT NULL,
    question        TEXT NOT NULL,
    -- A JSON array, '[]' when the model offered nothing. Never NULL: "offered
    -- no options" and "we did not record what was offered" are different facts.
    options         TEXT NOT NULL,
    options_required INTEGER NOT NULL DEFAULT 0,
    default_answer  TEXT,
    memo_key        TEXT NOT NULL,
    status          TEXT NOT NULL,
    asked_at        TEXT NOT NULL,
    answered_at     TEXT,
    answered_by     TEXT,
    answer          TEXT,
    notified_at     TEXT,
    step_key        TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_questions_memo ON questions(run_id, memo_key) WHERE step_key = '';
CREATE INDEX IF NOT EXISTS idx_questions_run ON questions(run_id, step_key);
-- An ask: step's question, keyed like an approval: one live row per step of a run, and one that ended unanswered is asked afresh.
CREATE UNIQUE INDEX IF NOT EXISTS idx_questions_step
    ON questions(run_id, step_key) WHERE step_key <> '' AND (status IN ('pending', 'answered') OR answer <> '');
-- The waiting-on-a-person listing, which both the CLI and the web UI poll.
CREATE INDEX IF NOT EXISTS idx_questions_pending ON questions(status, id);

-- How many builds of each job may run at once. Synced from config at startup,
-- for the reason job_serial_groups is: Store.ClaimNextJob decides admission in
-- one atomic UPDATE, so every input it needs has to be readable from SQL.
--
-- serial:/serial_groups: have already been folded in by the time a row is
-- written (see config.Job.EffectiveMaxInFlight), so this column is the final
-- answer rather than one of several things to combine here.
CREATE TABLE IF NOT EXISTS job_concurrency (
    pipeline_id   INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name      TEXT NOT NULL,
    max_in_flight INTEGER NOT NULL,
    PRIMARY KEY (pipeline_id, job_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

-- Which serial groups each job belongs to. Synced from config at startup; it
-- lives in the database so the claim can stay a single atomic statement
-- rather than a read-then-claim with a race in the middle.
CREATE TABLE IF NOT EXISTS job_serial_groups (
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name   TEXT NOT NULL,
    group_name TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, job_name, group_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

-- The watch circuit breaker: how many times in a row a job has failed, and
-- whether that has taken it out of the rotation.
CREATE TABLE IF NOT EXISTS job_breaker (
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name    TEXT NOT NULL,
    consecutive INTEGER NOT NULL,
    paused_at   TEXT,
    PRIMARY KEY (pipeline_id, job_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

-- A job a person paused (PauseJob): a row while it is, none otherwise. Its
-- own table rather than job_breaker.paused_at, which ResetJobFailures clears
-- on any green run — a build in flight when the job was paused would unpause it.
CREATE TABLE IF NOT EXISTS job_pauses (
    pipeline_id INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    job_name    TEXT NOT NULL,
    paused_at   TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, job_name),
    FOREIGN KEY (pipeline_id, job_name) REFERENCES jobs(pipeline_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);

-- Everything a run did, in the order it did it: the persisted side of the
-- run-event bus (internal/events). It is what makes a finished run read back
-- exactly as it read live — a post-hoc view rebuilt from a different source
-- than the live one drifts, and the drift surfaces mid-incident.
--
-- Deliberately append-only and run-scoped, unlike content-addressed nodes:
-- two runs sharing a cached node still have their own separate stories about
-- reaching it.
-- step_name/step_kind stay denormalized. They look like copies of what
-- (run_id, step_index) already determines, and step_name is not: a fan-out
-- cell reports its PARENT's plan index and distinguishes itself by name, so
-- several rows share an index and only the name tells them apart. job_name
-- used to ride along too, on the argument that it spared a join — but nothing
-- ever read it back, so it was 14 bytes an event buying nothing (runs.job_name
-- is there for anyone who needs it).
CREATE TABLE IF NOT EXISTS run_events (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id     TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    type       TEXT NOT NULL,
    step_index INTEGER NOT NULL,
    step_name  TEXT NOT NULL,
    step_kind  TEXT NOT NULL,
    -- The display tree: which step this is, and which container it ran inside
    -- (0 at the top of a plan). See events.Event for why it is minted per run
    -- rather than read off the merkle chain.
    --
    -- parent_step_id declares NO foreign key, and the reason is the one
    -- nodes.parent_hash already has: a container publishes step_finished
    -- AFTER the children that ran inside it, so the child's row legitimately
    -- precedes the parent's. It is also self-referential within one table,
    -- where a cascade would delete a whole subtree on a retention pass that
    -- only meant to trim one row. Both rows die together with their run.
    step_id        INTEGER NOT NULL DEFAULT 0,
    parent_step_id INTEGER NOT NULL DEFAULT 0,
    status     TEXT NOT NULL,
    hash       TEXT NOT NULL,
    text       TEXT NOT NULL,
    name       TEXT NOT NULL,
    detail     TEXT NOT NULL,
    duration_ms INTEGER NOT NULL,
    -- Where a placed step's commands ran, "tag (address)". Empty for a step
    -- that ran on this machine, which is the overwhelming majority — see
    -- events.Event.Worker for why absence rather than "local" is the signal,
    -- and why the address is stored without the mapping's query string.
    worker     TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_run_events_run ON run_events(run_id, seq);
-- Retention asks "which nodes does a surviving run still name" on every build,
-- and RunsUsingNode asks the same question from the node detail page. Both are
-- an anti-join on hash, which without this scans the whole table — the largest
-- run-scoped one — inside a write transaction holding the exclusive lock.
CREATE INDEX IF NOT EXISTS idx_run_events_hash ON run_events(hash);

-- What each agent step spent, and the provider metadata that explains it.
--
-- Keyed by (run_id, node_hash), NOT by (run_id, step_index): every agent step
-- inside a block reports the BLOCK's plan index, so six across: cells, an
-- ensemble's members and a do:'s children all share one index. Keying on it
-- kept the last one and silently overwrote the rest — which on a six-cell
-- review matrix meant reporting one reviewer and under-counting the run by the
-- whole fan-out.
--
-- A node hash distinguishes them because that is exactly what it is for: each
-- cell renders different content and hashes differently. Two byte-identical
-- agent invocations in one run do collapse onto one row, which is correct —
-- identical content under one parent IS one node.
--
-- step_index stays as a column for ordering, alongside rowid so steps sharing
-- an index still read back in the order they were recorded.
--
-- cost_usd is nullable because "nobody priced this" and "this was free" are
-- different answers. A CLI-backed agent meters itself and reports a figure on
-- exit; every HTTP path reports tokens and nothing else, and its rows stay
-- NULL. It is never computed from a price table, because a bundled table goes
-- stale every time any provider changes rates and a confidently wrong number
-- is worse than an absent one — see docs/agents.md. A NULL reports as
-- "unpriced", never $0.00.
--
-- raw_meta keeps the provider's whole usage block. The schema has no
-- versioning and no migration path, so a field not captured today cannot be
-- backfilled tomorrow.
--
-- pipeline_id LEADS the key, and declares no cascade of its own: deleting a
-- pipeline takes its nodes, and these rows go with them.
--
-- It is in the key because leaving it out was a reproduced corruption. A node
-- hash folds in kind, content and parent but NOT the pipeline (see nodes), and
-- a run id is minted per pipeline — so two pipelines in one state file, each
-- with a job named build over an identical agent step, agree on both halves of
-- (run_id, node_hash). The conflict then took the ACCUMULATING branch below,
-- which is right for a retried step and catastrophic across pipelines: one
-- pipeline was billed for tokens it never spent, and the other reported none.
CREATE TABLE IF NOT EXISTS agent_usage (
    run_id            TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    pipeline_id       INTEGER NOT NULL,
    step_index        INTEGER NOT NULL,
    step_name         TEXT NOT NULL,
    job_name          TEXT NOT NULL,
    -- 'step', 'hook' or 'fix'. A hook's agent and a task's fix: agent spend
    -- inside the job, against its budget, and are never hashed.
    kind              TEXT NOT NULL,
    -- NULL for a hook or a fix. SQLite exempts a row from the composite
    -- reference below when a child column is NULL, so such a row hangs off
    -- its run alone, and retention reaps it with the run.
    node_hash         TEXT,
    -- The run_events step the spend is drawn on, 0 when none. No foreign key: run_events.step_id is not a key (every event of a step carries it), and both rows die with their run.
    step_id           INTEGER NOT NULL DEFAULT 0,
    model_requested   TEXT NOT NULL,
    model_served      TEXT NOT NULL,
    prompt_tokens     INTEGER NOT NULL,
    completion_tokens INTEGER NOT NULL,
    total_tokens      INTEGER NOT NULL,
    cached_tokens     INTEGER NOT NULL,
    reasoning_tokens  INTEGER NOT NULL,
    cost_usd          REAL,
    finish_reason     TEXT NOT NULL,
    duration_ms       INTEGER NOT NULL,
    raw_meta          TEXT NOT NULL,
    created_at        TEXT NOT NULL,
    -- UNIQUE rather than the primary key, because NULLs are distinct here:
    -- every hook or fix execution is a row of its own, while a step's
    -- attempts against one node still accumulate onto one.
    UNIQUE (pipeline_id, run_id, node_hash),
    FOREIGN KEY (pipeline_id, node_hash) REFERENCES nodes(pipeline_id, hash) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_agent_usage_run ON agent_usage(run_id, step_index);
-- Two jobs, both on the node hash. Retention asks "does a surviving run still
-- point at this node" on every build, for the reason idx_run_events_hash exists;
-- and sqlite needs the same index again on every cascade off nodes, to find the
-- rows hanging under a hash it is deleting. Without it both are a full scan of
-- this table inside the write transaction holding the exclusive lock.
CREATE INDEX IF NOT EXISTS idx_agent_usage_node ON agent_usage(pipeline_id, node_hash);

-- The versions each run's builds were CREATED with -- Concourse's
-- build_resource_config_version_inputs, and named after it in spirit.
--
-- It exists for one caller: --resume. The version: every cursor is taken as a
-- build STARTS, whatever that build then does (runGetStep says why), so a
-- build that fails halfway leaves its version consumed and the ordinary rerun
-- finds nothing to do. Recovering means re-opening the version THIS run took
-- and no other, which is a question only a per-run record can answer: --force
-- re-opens every version any run ever took, which rebuilds history, and the
-- cursor itself keeps only a high-water mark, which has forgotten which rows
-- it passed.
--
-- Written best-effort as the build starts, like the cursor mark beside it: a
-- row that fails to record costs a resume, never a running build.
CREATE TABLE IF NOT EXISTS run_inputs (
    run_id        TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    -- The get the version was bound under, as Concourse keys
    -- build_resource_config_version_inputs by input name: two gets of one
    -- resource in a build each keep their own version.
    input_name    TEXT NOT NULL,
    resource_name TEXT NOT NULL,
    -- Canonical JSON, the same encoding the cursor keys on, so a version
    -- recorded here compares equal to one a later check returns.
    version_json  TEXT NOT NULL,
    PRIMARY KEY (run_id, input_name)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_run_inputs_version ON run_inputs(resource_name, version_json);

-- What a build tree of a run holds outside itself (store.RunTree): held.json
-- until 50, which kept a failed run's directory on disk only to carry it.
CREATE TABLE IF NOT EXISTS run_trees (
    run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    tree   TEXT NOT NULL,
    filed  INTEGER NOT NULL DEFAULT 0,
    holds  TEXT NOT NULL,
    PRIMARY KEY (run_id, tree)
) WITHOUT ROWID;

-- Where a placed step actually ran, and what it cost in bytes rather than in
-- money.
--
-- Facts, never a price. The rate a machine bills at is not something this
-- process can know honestly: list prices ignore Savings Plans and Reserved
-- Instances, a spot instance's paid price is reported by no API, and real
-- billing arrives up to a day later. What IS knowable at run time is which
-- machine, of what shape, running what, and how
-- many bytes it had to be sent — which is also what a person debugging a
-- placed step actually needs. Anyone who knows their own rate card can price
-- these rows; steps does not guess on their behalf.
--
-- The nullable columns are the ones a worker may genuinely not have: only an
-- aws:// worker has an instance, and only a shim that can answer reports a
-- uid — where empty means "did not say" and never "root".
--
-- pipeline_id LEADS the key, and that is the correction of a reproduced
-- corruption rather than tidiness. A node hash folds in kind, content and
-- parent but not the pipeline (see nodes), and a run id is eight characters of
-- rand.Text() minted per pipeline — so two pipelines in one state file, each
-- with a job named build over an identical task, agree on both halves of
-- (run_id, node_hash). Keyed on those alone the second one's upsert landed on
-- the first one's row and rewrote every column but the one saying whose it
-- was: one pipeline reported the other's machine, the other reported none.
CREATE TABLE IF NOT EXISTS run_placements (
    run_id        TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    pipeline_id   INTEGER NOT NULL,
    step_index    INTEGER NOT NULL,
    step_name     TEXT NOT NULL,
    job_name      TEXT NOT NULL,
    -- slot is what makes this placement unique within its run: a plan step's
    -- node hash, or a hook's scope label. Hooks are deliberately NOT
    -- merkle-hashed — "run this when the step fails" must never be skipped
    -- because it succeeded last time — so they have no node to be keyed on,
    -- and keying on one meant the record said nothing about the machine a
    -- tagged hook acquired and billed.
    slot          TEXT NOT NULL,
    -- The node this placement belongs to, when it has one. NULL for a hook.
    -- SQLite exempts a row from a composite foreign key when any child column
    -- is NULL, so a hook row satisfies the reference below by having none —
    -- and it still cascades off its RUN, which is the only reaping that can
    -- reach it.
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
    bytes_sent    INTEGER NOT NULL,
    bytes_received INTEGER NOT NULL,
    -- NULL where the worker keeps no volumes or could not weigh them: zero is a measurement.
    volume_bytes  INTEGER,
    created_at    TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, run_id, slot),
    FOREIGN KEY (pipeline_id, node_hash) REFERENCES nodes(pipeline_id, hash) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_run_placements_run ON run_placements(run_id, step_index);
-- The retention anti-join and the cascade child lookup, exactly as
-- idx_agent_usage_node above serves them for that table. The primary key cannot:
-- node_hash is its last column, not a prefix.
CREATE INDEX IF NOT EXISTS idx_run_placements_node ON run_placements(pipeline_id, node_hash);

-- A browser signed in to the daemon (store.Accounts). Daemon-level, so no
-- pipeline: a session is somebody's standing with the daemon. The token is
-- never stored, only its digest, so a copy of this file signs nobody in.
-- Revocation is a timestamp; CreateSession deletes revoked rows on the next sign-in.
CREATE TABLE IF NOT EXISTS sessions (
    token_hash TEXT PRIMARY KEY,
    actor      TEXT NOT NULL,
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    revoked_at TEXT
);

-- People a sign-in provider vouched for, as it last described them
-- (store.Accounts). Replaced at each sign-in, so a team someone left stops
-- matching at their next. Permission rules read this, never a token's
-- copy, which is what keeps a rule written as an exclusion honest.
CREATE TABLE IF NOT EXISTS users (
    actor         TEXT PRIMARY KEY,
    account_id    TEXT NOT NULL,
    email         TEXT NOT NULL,
    organizations TEXT NOT NULL,
    groups_json   TEXT NOT NULL,
    refreshed_at  TEXT NOT NULL
);

-- Agents that registered themselves to connect to exports (RFC 7591), and
-- the tokens issued to them under a person's grant. Daemon-level, like
-- sessions; a token is kept only as a digest. Registration answers anybody,
-- so the clients table is bounded by count at insert (store.Accounts).
CREATE TABLE IF NOT EXISTS oauth_clients (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL,
    redirect_uris TEXT NOT NULL,
    created_at    TEXT NOT NULL
);
-- client_id names a registered client, and deleting the client takes its
-- tokens: a client nobody can find again must not keep working. An export
-- grant names its pipeline by id, so destroying the pipeline takes the grant
-- and a rename keeps it; a read grant names none (NULL).
CREATE TABLE IF NOT EXISTS oauth_tokens (
    token_hash  TEXT PRIMARY KEY,
    kind        TEXT NOT NULL,
    grant_kind  TEXT NOT NULL DEFAULT 'export' CHECK (grant_kind IN ('export', 'read')),
    client_id   TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
    actor       TEXT NOT NULL,
    pipeline_id INTEGER REFERENCES pipelines(id) ON DELETE CASCADE,
    export      TEXT NOT NULL,
    created_at  TEXT NOT NULL,
    expires_at  TEXT NOT NULL,
    revoked_at  TEXT
);
CREATE INDEX IF NOT EXISTS idx_oauth_tokens_grant ON oauth_tokens(client_id, actor, pipeline_id, export);
CREATE INDEX IF NOT EXISTS idx_oauth_tokens_pipeline ON oauth_tokens(pipeline_id);

-- What people did: set, trigger, approve, abort, pause and the rest
-- (store.Activity). One log per database, trimmed by count across every
-- pipeline, because who did what is a question about the daemon.
--
-- pipeline_id is SET NULL, not CASCADE, and that is the point of the table:
-- destroying a pipeline must not erase the record that it was destroyed, or
-- that anything was ever done to it. The name rides beside the id for the
-- same reason — once the id is gone it is all that is left to read.
CREATE TABLE IF NOT EXISTS activity (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    pipeline_id INTEGER REFERENCES pipelines(id) ON DELETE SET NULL,
    pipeline    TEXT NOT NULL,
    actor       TEXT NOT NULL,
    action      TEXT NOT NULL,
    target      TEXT NOT NULL,
    detail      TEXT NOT NULL,
    at          TEXT NOT NULL
);
-- The SET NULL child key: without it every pipeline destroyed scans the log.
CREATE INDEX IF NOT EXISTS idx_activity_pipeline ON activity(pipeline_id);

-- Full agent conversation transcripts, one row per agent node, kept OUT of
-- nodes.result deliberately: result rides along on every node listing (the
-- CLI's node table, the web UI's node and run pages) and must stay bounded,
-- while a transcript is read on demand ("what did this step actually say and
-- do"). Same hash key as nodes; replaces on re-record like nodes does.
--
-- The largest single value the schema stores, and the one whose bound was
-- missing: internal/agent caps a single tool RESULT, but a conversation has
-- unboundedly many turns, so the row itself needs store.MaxTranscriptBytes.
CREATE TABLE IF NOT EXISTS node_transcripts (
    pipeline_id INTEGER NOT NULL,
    hash       TEXT NOT NULL,
    transcript TEXT NOT NULL,
    PRIMARY KEY (pipeline_id, hash),
    FOREIGN KEY (pipeline_id, hash) REFERENCES nodes(pipeline_id, hash) ON DELETE CASCADE
);
` + ensureParents + ensureJobPausesParent

// ensureJobPausesParent is ensureParents for job_pauses, apart because that text is frozen; migration 52 runs this one.
const ensureJobPausesParent = `
CREATE TRIGGER IF NOT EXISTS ensure_parents_job_pauses BEFORE INSERT ON job_pauses BEGIN
    INSERT INTO jobs (pipeline_id, name) SELECT NEW.pipeline_id, NEW.job_name
        WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE pipeline_id = NEW.pipeline_id AND name = NEW.job_name);
END;
`

// ensureParents files a job or a resource in its parent table the first time a row names it. WHERE NOT EXISTS rather than INSERT OR IGNORE: a trigger's conflict clause is replaced by the firing statement's, so under an INSERT OR REPLACE the parent would be replaced, and its cascade would delete everything recorded under it. Migration 47 runs this text too, so it is frozen: a change is a new migration that drops and recreates what it changes.
const ensureParents = `
CREATE TRIGGER IF NOT EXISTS ensure_parents_nodes BEFORE INSERT ON nodes BEGIN
    INSERT INTO jobs (pipeline_id, name) SELECT NEW.pipeline_id, NEW.job_name
        WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE pipeline_id = NEW.pipeline_id AND name = NEW.job_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_job_runs BEFORE INSERT ON job_runs BEGIN
    INSERT INTO jobs (pipeline_id, name) SELECT NEW.pipeline_id, NEW.job_name
        WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE pipeline_id = NEW.pipeline_id AND name = NEW.job_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_trigger_queue BEFORE INSERT ON trigger_queue BEGIN
    INSERT INTO jobs (pipeline_id, name) SELECT NEW.pipeline_id, NEW.job_name
        WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE pipeline_id = NEW.pipeline_id AND name = NEW.job_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_job_versions BEFORE INSERT ON job_versions BEGIN
    INSERT INTO jobs (pipeline_id, name) SELECT NEW.pipeline_id, NEW.job_name
        WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE pipeline_id = NEW.pipeline_id AND name = NEW.job_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_runs BEFORE INSERT ON runs BEGIN
    INSERT INTO jobs (pipeline_id, name) SELECT NEW.pipeline_id, NEW.job_name
        WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE pipeline_id = NEW.pipeline_id AND name = NEW.job_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_job_concurrency BEFORE INSERT ON job_concurrency BEGIN
    INSERT INTO jobs (pipeline_id, name) SELECT NEW.pipeline_id, NEW.job_name
        WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE pipeline_id = NEW.pipeline_id AND name = NEW.job_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_job_serial_groups BEFORE INSERT ON job_serial_groups BEGIN
    INSERT INTO jobs (pipeline_id, name) SELECT NEW.pipeline_id, NEW.job_name
        WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE pipeline_id = NEW.pipeline_id AND name = NEW.job_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_job_breaker BEFORE INSERT ON job_breaker BEGIN
    INSERT INTO jobs (pipeline_id, name) SELECT NEW.pipeline_id, NEW.job_name
        WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE pipeline_id = NEW.pipeline_id AND name = NEW.job_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_resource_configs BEFORE INSERT ON resource_configs BEGIN
    INSERT INTO resources (pipeline_id, name) SELECT NEW.pipeline_id, NEW.resource_name
        WHERE NOT EXISTS (SELECT 1 FROM resources WHERE pipeline_id = NEW.pipeline_id AND name = NEW.resource_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_resource_checks BEFORE INSERT ON resource_checks BEGIN
    INSERT INTO resources (pipeline_id, name) SELECT NEW.pipeline_id, NEW.resource_name
        WHERE NOT EXISTS (SELECT 1 FROM resources WHERE pipeline_id = NEW.pipeline_id AND name = NEW.resource_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_resource_check_errors BEFORE INSERT ON resource_check_errors BEGIN
    INSERT INTO resources (pipeline_id, name) SELECT NEW.pipeline_id, NEW.resource_name
        WHERE NOT EXISTS (SELECT 1 FROM resources WHERE pipeline_id = NEW.pipeline_id AND name = NEW.resource_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_resource_versions BEFORE INSERT ON resource_versions BEGIN
    INSERT INTO resources (pipeline_id, name) SELECT NEW.pipeline_id, NEW.resource_name
        WHERE NOT EXISTS (SELECT 1 FROM resources WHERE pipeline_id = NEW.pipeline_id AND name = NEW.resource_name);
END;
CREATE TRIGGER IF NOT EXISTS ensure_parents_job_version_cursor BEFORE INSERT ON job_version_cursor BEGIN
    INSERT INTO jobs (pipeline_id, name) SELECT NEW.pipeline_id, NEW.job_name
        WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE pipeline_id = NEW.pipeline_id AND name = NEW.job_name);
    INSERT INTO resources (pipeline_id, name) SELECT NEW.pipeline_id, NEW.resource_name
        WHERE NOT EXISTS (SELECT 1 FROM resources WHERE pipeline_id = NEW.pipeline_id AND name = NEW.resource_name);
END;
`

// Schema changes are append-only migrations stamped in PRAGMA user_version (see migrate.go and internal/store/CLAUDE.md).
