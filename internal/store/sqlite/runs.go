package sqlite

// runs: one row per invocation. It is what --resume continues and what the
// history views list — distinct from job_runs, which is a cache index and has
// no row at all for a successful run containing a put or an agent.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// revisionBySHA resolves the configuration a run says it executed, as a
// subselect rather than an id the caller looked up first.
//
// The SHA is the caller's answer because it travels with the CONFIGURATION —
// it is a field on the *config.Config the run was handed — while the row id
// is this database's business. That is the whole correction: the revision
// used to be read off the store handle at write time, minutes after the run
// took its config, so a reload in between made a run name a configuration it
// never executed.
//
// An unmatched sha resolves to NULL, which is what an empty one means too: a
// run started by a caller that loaded no pipeline file.
const revisionBySHA = `(SELECT id FROM pipeline_revisions WHERE pipeline_id = ? AND sha = ?)`

// runColumns is the one column list every RunRow query selects (runColumnsR
// is the same list for a query that aliases runs as r). scanRunRow decodes
// exactly this order.
const (
	runColumns  = `id, job_name, workspace, status, started_at, COALESCE(finished_at, ''), COALESCE(parent_run_id, ''), ` + configSHA + `, COALESCE(rerun_of, ''), created_by`
	runColumnsR = `r.id, r.job_name, r.workspace, r.status, r.started_at, COALESCE(r.finished_at, ''), COALESCE(r.parent_run_id, ''), ` + configSHAR + `, COALESCE(r.rerun_of, ''), r.created_by`
	// A subselect rather than a join, so adding the column changed no query's
	// shape: several of the reads above already join, group and alias, and a
	// second join would have had to be threaded correctly through each one
	// for a value every RunRow is contracted to carry.
	configSHA  = `COALESCE((SELECT sha FROM pipeline_revisions WHERE id = revision_id), '')`
	configSHAR = `COALESCE((SELECT sha FROM pipeline_revisions WHERE id = r.revision_id), '')`
)

// rowScanner is what both *sql.Row and *sql.Rows satisfy, so scanRunRow serves
// the single-row reads and the list queries alike.
type rowScanner interface{ Scan(dest ...any) error }

func scanRunRow(sc rowScanner) (store.RunRow, error) {
	var (
		row                   store.RunRow
		startedAt, finishedAt string
	)

	err := sc.Scan(&row.ID, &row.JobName, &row.Workspace, &row.Status, &startedAt, &finishedAt, &row.ParentRunID, &row.ConfigSHA, &row.RerunOf, &row.CreatedBy)

	row.StartedAt = parseTimestamp(startedAt)
	row.FinishedAt = parseTimestamp(finishedAt)

	return row, err //nolint:wrapcheck // every caller names the run it was reading
}

// StartRun records a NEW run and the workspace its steps will share.
//
// An insert, never an upsert: minting an id and continuing a run are
// different acts, and the single statement that served both could not tell
// them apart. Continuing one is ResumeRun.
//
// DO NOTHING plus a row count rather than letting the constraint violation
// out, so the answer does not depend on how a driver spells its unique-index
// error.
func (s *Store) StartRun(ctx context.Context, run store.NewRun) error {
	id, jobName, workspaceDir, configSHA := run.ID, run.JobName, run.Workspace, run.ConfigSHA

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not record run %q: %w", id, err)
	}

	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx, `
		INSERT INTO runs (id, pipeline_id, job_name, workspace, status, started_at, revision_id, created_by)
		VALUES (?, ?, ?, ?, 'running', ?, `+revisionBySHA+`,
		        COALESCE((SELECT requested_by FROM trigger_queue WHERE id = ? AND pipeline_id = ?), ?))
		ON CONFLICT (id) DO NOTHING
	`, id, s.pipelineID, jobName, workspaceDir, nowNano(), s.pipelineID, configSHA, run.QueueID, s.pipelineID, run.CreatedBy)
	if err != nil {
		return fmt.Errorf("could not record run %q: %w", id, err)
	}

	// Deliberately NOT scoped to this pipeline: runs.id is global across every
	// pipeline in the state file, so a scoped check would report success and
	// then write this run's events onto another pipeline's row.
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("could not record run %q: %w", id, err)
	}

	if inserted == 0 {
		return fmt.Errorf("%w: %q", store.ErrRunExists, id)
	}

	// In the same transaction: a run its row does not name is one a restart cannot resume, and would start over.
	if run.QueueID != 0 {
		_, err = tx.ExecContext(ctx, `UPDATE trigger_queue SET run_id = ? WHERE id = ? AND pipeline_id = ?`, id, run.QueueID, s.pipelineID)
		if err != nil {
			return fmt.Errorf("could not record run %q on its queue row: %w", id, err)
		}
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("could not record run %q: %w", id, err)
	}

	return nil
}

// ResumeRun puts an existing run back in flight and points it at the build
// this attempt is using.
//
// The legitimate half of what the old upsert did. It updates and never
// inserts, so a resume of a run that is not there is an error instead of a
// silently invented row — and it is scoped to this pipeline, because a run id
// names a row in ONE pipeline and reaching another one would put a foreign
// run back in flight under this pipeline name.
//
// job_name is deliberately not written: the job a run belongs to was decided
// when it was minted, and a resume that could rewrite it would make the run
// history disagree with the events already recorded against it.
//
// The REVISION is written, and for the mirror of that reason: a resume
// continues a failed run under the configuration it is being resumed with,
// which is usually the one that fixed it. Leaving the original would make the
// run claim it executed a pipeline that nothing in it ever ran.
//
// COALESCEd rather than assigned, because a subselect that matches nothing is
// not an answer: an empty sha (a caller that loaded no file) or a row this
// pipeline no longer has would ERASE a configuration the run had correctly
// recorded, turning "it ran that" into "it ran none" — the one thing this
// column exists to deny. An update that cannot name a new configuration keeps
// the old one.
func (s *Store) ResumeRun(ctx context.Context, id, workspaceDir, configSHA string) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE runs SET status = 'running', workspace = ?, finished_at = NULL,
		                revision_id = COALESCE(`+revisionBySHA+`, revision_id)
		WHERE id = ? AND pipeline_id = ?
	`, workspaceDir, s.pipelineID, configSHA, id, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not resume run %q: %w", id, err)
	}

	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("could not resume run %q: %w", id, err)
	}

	if updated == 0 {
		return fmt.Errorf("%w: %q", store.ErrNoSuchRun, id)
	}

	return nil
}

// FinishRun records how a run ended, and when. The timestamp is what makes a
// run's duration answerable at all: started_at alone leaves every finished
// run looking like it is still going.
//
// workspace is deliberately NOT cleared here, though it looks like dead weight
// once a run ends — an absolute path to a temporary directory, about ninety bytes
// a run, kept forever. It was tried and reverted: the column is read AFTER a run
// finishes by both of the features built on that, and neither can be told apart
// from here. --resume continues a FAILED run from the tree deliberately left on
// disk, and --replay forks a SUCCEEDED one that was kept with --keep-workspace.
// Clearing it on failure breaks resume; clearing it on success breaks replay.
func (s *Store) FinishRun(ctx context.Context, id string, status store.RunStatus) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET status = ?, finished_at = ? WHERE id = ? AND pipeline_id = ?`,
		string(status), nowNano(), id, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not finish run %q: %w", id, err)
	}

	return nil
}

// RecordRunStep marks one step of one build of a run as done, so a resume
// skips it.
func (s *Store) RecordRunStep(ctx context.Context, runID string, step store.RunStep) error {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO run_steps (run_id, build_id, step_index, visit, step_name, hash, outcome)
		SELECT ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM runs WHERE id = ? AND pipeline_id = ?)
		ON CONFLICT (run_id, build_id, step_index, visit) DO UPDATE SET hash = excluded.hash, outcome = excluded.outcome
	`, runID, step.BuildID, step.Index, step.Visit, step.Name, step.Hash, step.Outcome, runID, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not record step %d of build %q: %w", step.Index, step.BuildID, err)
	}

	return s.requireRun(ctx, result, runID)
}

// requireRun turns a write that landed no row into ErrNoSuchRun when the run is not this pipeline's. The run_* tables carry no pipeline_id, so the insert's own EXISTS guard is their only scope; a conflict no-op also lands no row, which is why the miss is confirmed rather than assumed.
func (s *Store) requireRun(ctx context.Context, result sql.Result, runID string) error {
	landed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("could not tell whether a write to run %q landed: %w", runID, err)
	}

	if landed > 0 {
		return nil
	}

	var owned bool

	err = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE id = ? AND pipeline_id = ?)`, runID, s.pipelineID).Scan(&owned)
	if err != nil {
		return fmt.Errorf("could not check run %q: %w", runID, err)
	}

	if !owned {
		return fmt.Errorf("%w: %q", store.ErrNoSuchRun, runID)
	}

	return nil
}

// RecordRunParent notes that a run was forked from another by a replay.
//
// Kept as its own statement rather than a StartRun parameter: every existing
// caller of StartRun records an ordinary run, and threading an almost-always
// empty argument through them would put replay's vocabulary in the path of
// code that has nothing to do with it.
func (s *Store) RecordRunParent(ctx context.Context, runID, parentID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET parent_run_id = ? WHERE id = ? AND pipeline_id = ?`, parentID, runID, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not record the parent of run %q: %w", runID, err)
	}

	return nil
}

// RecordRunRerun is RecordRunParent's twin, and a statement of its own for the same reason.
func (s *Store) RecordRunRerun(ctx context.Context, runID, originalID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET rerun_of = ? WHERE id = ? AND pipeline_id = ?`, originalID, runID, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not record what run %q reran: %w", runID, err)
	}

	return nil
}

// CompletedRunSteps returns the steps a run already finished, in the order
// they finished — by rowid, the order they were recorded in.
func (s *Store) CompletedRunSteps(ctx context.Context, runID string) ([]store.RunStep, error) {
	// Joined to runs for the pipeline, which run_steps has no column of its
	// own for. StartRun refuses an id another pipeline holds, so this is
	// defense in depth — but the rule is categorical, and an unscoped read
	// here would hand one run another's completed steps and --resume would
	// skip work it never did.
	return collect(ctx, s.reads, "the steps of run "+runID,
		`SELECT s.build_id, s.step_index, s.visit, s.step_name, s.hash, s.outcome FROM run_steps s
		 JOIN runs r ON r.id = s.run_id
		 WHERE s.run_id = ? AND r.pipeline_id = ?
		 ORDER BY s.rowid`,
		[]any{runID, s.pipelineID}, func(rows *sql.Rows) (store.RunStep, error) {
			var one store.RunStep

			return one, rows.Scan(&one.BuildID, &one.Index, &one.Visit, &one.Name, &one.Hash, &one.Outcome)
		})
}

// ResumableRuns is read before the restart closes them, so the sweep knows whose tree to keep.
func (s *Store) ResumableRuns(ctx context.Context) ([]store.RunRow, error) {
	return collect(ctx, s.reads, "runs", `
		SELECT `+runColumns+`
		FROM runs
		WHERE pipeline_id = ? AND (status = 'running' OR id IN (
		    SELECT run_id FROM trigger_queue
		    WHERE pipeline_id = ? AND status IN ('pending', 'running') AND run_id IS NOT NULL
		))
		ORDER BY started_at, rowid
	`, []any{s.pipelineID, s.pipelineID}, scanRunRowFrom)
}

// ListRuns returns run invocations, newest first. An empty jobName covers
// every job.
func (s *Store) ListRuns(ctx context.Context, jobName string, limit int) ([]store.RunRow, error) {
	filter, args := byJob(jobName, []any{s.pipelineID})

	return collect(ctx, s.reads, "runs", `
		SELECT `+runColumns+`
		FROM runs
		WHERE pipeline_id = ?`+filter+`
		ORDER BY started_at DESC, rowid DESC
		LIMIT ?
	`, append(args, rowLimit(limit)), scanRunRowFrom)
}

// FindRuns is ListRuns narrowed by store.RunQuery. instr over lower() rather than LIKE, so a typed % or _ is a character and not a wildcard, with nothing to escape.
func (s *Store) FindRuns(ctx context.Context, query store.RunQuery) ([]store.RunRow, error) {
	filter, args := byJob(query.Job, []any{s.pipelineID})

	if query.Status != "" {
		filter += ` AND status = ?`
		args = append(args, string(query.Status))
	}

	if query.Text != "" {
		filter += `
		  AND (instr(lower(id), lower(?)) > 0 OR instr(lower(job_name), lower(?)) > 0
		    OR instr(lower(status), lower(?)) > 0 OR instr(lower(created_by), lower(?)) > 0
		    OR status IN (SELECT value FROM json_each(?))
		    OR EXISTS (SELECT 1 FROM run_inputs i WHERE i.run_id = runs.id AND instr(lower(i.version_json), lower(?)) > 0))`
		args = append(args, query.Text, query.Text, query.Text, query.Text, jsonList(query.Statuses), query.Text)
	}

	if query.Before != "" {
		// A cursor that names no run of this pipeline compares against NULL and keeps nothing.
		filter += `
		  AND (started_at, rowid) < (SELECT started_at, rowid FROM runs WHERE pipeline_id = ? AND id = ?)`
		args = append(args, s.pipelineID, query.Before)
	}

	return collect(ctx, s.reads, "runs", `
		SELECT `+runColumns+`
		FROM runs
		WHERE pipeline_id = ?`+filter+`
		ORDER BY started_at DESC, rowid DESC
		LIMIT ?
	`, append(args, rowLimit(query.Limit)), scanRunRowFrom)
}

// LatestRunByJob returns the most recent run for every job that has one,
// keyed by job name — one query for a jobs board rather than one per job.
//
// A rerun counts only when it reruns the job's latest other run, which is
// Concourse's rule (updateLatestCompletedBuildForJob): a green retry of an old
// build must not turn a job that is red today green.
// A running rerun counts whatever it reruns, as Concourse's next_build does:
// the job is busy, and the board colors a busy job by its last finished run.
func (s *Store) LatestRunByJob(ctx context.Context) (map[string]store.RunRow, error) {
	// Ties broken by rowid, as ListRuns breaks them, so the jobs board and a job's history agree on which run is latest.
	rows, err := collect(ctx, s.reads, "latest runs", `
		SELECT `+runColumns+` FROM (
		    SELECT *, ROW_NUMBER() OVER (PARTITION BY job_name ORDER BY started_at DESC, rowid DESC) AS recency
		    FROM runs
		    WHERE pipeline_id = ?
		      AND (rerun_of IS NULL OR status = 'running' OR rerun_of IN (
		          SELECT id FROM (
		              SELECT id, ROW_NUMBER() OVER (PARTITION BY job_name ORDER BY started_at DESC, rowid DESC) AS recency
		              FROM runs WHERE pipeline_id = ? AND rerun_of IS NULL
		          ) WHERE recency = 1
		      ))
		) WHERE recency = 1
	`, []any{s.pipelineID, s.pipelineID}, scanRunRowFrom)
	if err != nil {
		return nil, err
	}

	latest := make(map[string]store.RunRow, len(rows))
	for _, row := range rows {
		latest[row.JobName] = row
	}

	return latest, nil
}

// LatestFinishedRunByJob returns every job's newest run that is no longer
// running, keyed by job name — one query for a board rather than one per busy
// job. Reruns count, as they do in ListRuns.
func (s *Store) LatestFinishedRunByJob(ctx context.Context) (map[string]store.RunRow, error) {
	rows, err := collect(ctx, s.reads, "latest finished runs", `
		SELECT `+runColumns+` FROM (
		    SELECT *, ROW_NUMBER() OVER (PARTITION BY job_name ORDER BY started_at DESC, rowid DESC) AS recency
		    FROM runs
		    WHERE pipeline_id = ? AND status <> 'running'
		) WHERE recency = 1
	`, []any{s.pipelineID}, scanRunRowFrom)
	if err != nil {
		return nil, err
	}

	latest := make(map[string]store.RunRow, len(rows))
	for _, row := range rows {
		latest[row.JobName] = row
	}

	return latest, nil
}

// RunsUsingNode lists the runs whose events reference a node hash — the
// "which runs reused this cached step" answer a node page is built on.
func (s *Store) RunsUsingNode(ctx context.Context, hash string, limit int) ([]store.RunRow, error) {
	return collect(ctx, s.reads, "runs using node", `
		SELECT `+runColumnsR+`
		FROM runs r
		WHERE r.pipeline_id = ?
		  AND r.id IN (SELECT DISTINCT run_id FROM run_events WHERE hash = ?)
		ORDER BY r.started_at DESC, r.rowid DESC
		LIMIT ?
	`, []any{s.pipelineID, hash, rowLimit(limit)}, scanRunRowFrom)
}

// FindRunRow reads one run by id, with ok reporting whether this pipeline has
// it — the single lookup every caller shares, from a run page to --resume.
//
// Scoped like everything else, and here that is load-bearing rather than
// uniform: run ids are globally unique (pipeline.NewRunID is random), so in a
// shared state file `steps run a.yml --resume <id>` would otherwise happily
// continue a run of b.yml — reusing another pipeline's workspace and step
// indexes against this pipeline's plan. Not found is the right answer.
func (s *Store) FindRunRow(ctx context.Context, id string) (store.RunRow, bool, error) {
	return s.oneRun(ctx, `SELECT `+runColumns+` FROM runs WHERE id = ? AND pipeline_id = ?`,
		fmt.Sprintf("could not read run %q", id), id, s.pipelineID)
}

// FirstRunSince returns the oldest run of a job started at or after `since`,
// with ok reporting whether one exists yet.
//
// It backs the trigger-and-follow handoff: a queued job has no run id until
// the worker claims it and RunJob mints one, so the browser asks this until
// the run it caused appears. Oldest-first rather than newest, so a burst of
// triggers hands each caller the run its own click produced.
func (s *Store) FirstRunSince(ctx context.Context, jobName string, since time.Time) (store.RunRow, bool, error) {
	return s.oneRun(ctx, `
		SELECT `+runColumns+`
		FROM runs
		WHERE pipeline_id = ? AND job_name = ? AND started_at >= ?
		ORDER BY started_at, rowid
		LIMIT 1
	`, fmt.Sprintf("could not look for a run of %q", jobName),
		s.pipelineID, jobName, since.UTC().Format(sortableNano))
}

// oneRun reads a single RunRow, reporting ok=false rather than an error when
// there is none — both callers want "not yet" to be an ordinary answer.
func (s *Store) oneRun(ctx context.Context, query, what string, args ...any) (store.RunRow, bool, error) {
	row, err := scanRunRow(s.reads.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return store.RunRow{}, false, nil
	}

	if err != nil {
		return store.RunRow{}, false, fmt.Errorf("%s: %w", what, err)
	}

	return row, true, nil
}

func scanRunRowFrom(rows *sql.Rows) (store.RunRow, error) { return scanRunRow(rows) }
