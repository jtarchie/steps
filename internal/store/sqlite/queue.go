package sqlite

// trigger_queue and the admission rules around it: what `steps web` has
// queued, what it may claim, and the serial-group locks that hold it back.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jtarchie/steps/internal/store"
)

// EnqueueJob inserts a pending trigger_queue row for jobName, unless one
// already exists — idx_trigger_queue_pending_job makes that a no-op dedup
// rather than an error, so a resource going dirty twice before a worker
// claims the row doesn't queue jobName twice.
//
// The row carries a job NAME and a reason, and deliberately nothing about
// versions. It used to carry the versions the poll resolved, because a
// cursor-driven check could not be asked twice — which made a dropped
// enqueue data loss, and needed a merge, a restart fold and a
// hand-queued clear rule to be safe. A job now reads what it should build
// from resource_versions, so dropping a duplicate enqueue is once again
// what it looks like: the job is already queued.
func (s *Store) EnqueueJob(ctx context.Context, jobName, reason, by string) error {
	return enqueueJob(ctx, s.db, s.pipelineID, jobName, reason, by)
}

func enqueueJob(ctx context.Context, db executor, pipelineID int64, jobName, reason, by string) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO trigger_queue (pipeline_id, job_name, reason, requested_by, status, enqueued_at)
		VALUES (?, ?, ?, ?, 'pending', ?)
		ON CONFLICT (pipeline_id, job_name) WHERE status = 'pending' AND rerun_of IS NULL AND run_id IS NULL AND pin IS NULL DO NOTHING
	`, pipelineID, jobName, reason, by, nowNano())
	if err != nil {
		return fmt.Errorf("could not enqueue job %q: %w", jobName, err)
	}

	return nil
}

// EnqueueManualJob upserts rather than deduplicates: a pending row an automatic trigger left must still become manual, or the person's click is merged into a row the breaker then skips.
func (s *Store) EnqueueManualJob(ctx context.Context, jobName, reason, by string) (int64, error) {
	var id int64

	err := s.db.QueryRowContext(ctx, `
		INSERT INTO trigger_queue (pipeline_id, job_name, reason, requested_by, manual, status, enqueued_at)
		VALUES (?, ?, ?, ?, 1, 'pending', ?)
		ON CONFLICT (pipeline_id, job_name) WHERE status = 'pending' AND rerun_of IS NULL AND run_id IS NULL AND pin IS NULL
		DO UPDATE SET manual = 1, reason = excluded.reason, requested_by = excluded.requested_by
		RETURNING id
	`, s.pipelineID, jobName, reason, by, nowNano()).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("could not enqueue job %q: %w", jobName, err)
	}

	return id, nil
}

// EnqueueRerunJob keeps the row even when the job has an ordinary one pending: they build different versions.
func (s *Store) EnqueueRerunJob(ctx context.Context, jobName, reason, runID, by string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO trigger_queue (pipeline_id, job_name, reason, requested_by, manual, rerun_of, status, enqueued_at)
		VALUES (?, ?, ?, ?, 1, ?, 'pending', ?)
		ON CONFLICT (pipeline_id, rerun_of) WHERE status = 'pending' AND rerun_of IS NOT NULL AND run_id IS NULL DO NOTHING
	`, s.pipelineID, jobName, reason, by, runID, nowNano())
	if err != nil {
		return fmt.Errorf("could not queue a rerun of %q: %w", runID, err)
	}

	return nil
}

// EnqueueResumeJob is NOT EXISTS rather than ON CONFLICT: no pending index covers a row carrying a run, since a restart's resume needs one beside the job's ordinary row. A row claimed after the run last finished is a resume in flight that has not reached ResumeRun, so the run still reads failed; the row that started the run was claimed before it finished.
func (s *Store) EnqueueResumeJob(ctx context.Context, jobName, reason, runID, by string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO trigger_queue (pipeline_id, job_name, reason, requested_by, manual, run_id, status, enqueued_at)
		SELECT ?, ?, ?, ?, 1, ?, 'pending', ?
		WHERE NOT EXISTS (
		    SELECT 1 FROM trigger_queue AS q
		    WHERE q.pipeline_id = ? AND q.run_id = ?
		      AND (q.status = 'pending' OR (q.status = 'running' AND EXISTS (
		          SELECT 1 FROM runs AS r WHERE r.id = q.run_id AND r.pipeline_id = q.pipeline_id
		            AND (r.finished_at IS NULL OR q.started_at > r.finished_at)
		      )))
		)
	`, s.pipelineID, jobName, reason, by, runID, nowNano(), s.pipelineID, runID)
	if err != nil {
		return fmt.Errorf("could not queue a resume of %q: %w", runID, err)
	}

	return nil
}

// EnqueuePinnedJob keeps the row beside the job's ordinary one, as a retry's is kept. Its conflict is a no-op update rather than DO NOTHING, which returns no row and so no id for the asker to follow.
func (s *Store) EnqueuePinnedJob(ctx context.Context, jobName, reason, pin, by string) (int64, error) {
	var id int64

	err := s.db.QueryRowContext(ctx, `
		INSERT INTO trigger_queue (pipeline_id, job_name, reason, requested_by, manual, pin, status, enqueued_at)
		VALUES (?, ?, ?, ?, 1, ?, 'pending', ?)
		ON CONFLICT (pipeline_id, job_name, pin) WHERE status = 'pending' AND pin IS NOT NULL AND run_id IS NULL
		DO UPDATE SET manual = 1
		RETURNING id
	`, s.pipelineID, jobName, reason, by, pin, nowNano()).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("could not queue a pinned run of %q: %w", jobName, err)
	}

	return id, nil
}

// ClaimNextJob atomically transitions the oldest claimable pending row to
// running and returns it; found=false when nothing is claimable.
//
// Two rows are not claimable. One whose job already has max_in_flight builds
// running — see config.Job.EffectiveMaxInFlight, which has already folded
// serial:/serial_groups: down to 1 by the time the row is synced. And one
// whose job shares a serial_groups: entry with a DIFFERENT job that is
// currently running, which is what stops two jobs mutating the same deploy
// target at once.
//
// A job with no row defaults to 1, not to unlimited. A missing row means the
// job left the pipeline between enqueue and claim, and serializing something
// nobody can describe is the conservative reading.
//
// Both conditions are inside the single UPDATE...RETURNING rather than checked
// beforehand, so two workers can never claim conflicting rows — a
// read-then-claim would have a race exactly where the lock is supposed to be.
func (s *Store) ClaimNextJob(ctx context.Context) (store.ClaimedJob, bool, error) {
	var (
		claim   store.ClaimedJob
		rerun   sql.NullString
		resume  sql.NullString
		pin     sql.NullString
		pending bool
	)

	// Asked on the read pool first: a drain worker asks this four times a
	// second per pipeline, and an empty queue's answer must not queue for the
	// file's one writer behind every build's real writes. A row enqueued after
	// this read is claimed on the worker's next pass.
	err := s.reads.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM trigger_queue AS tq WHERE tq.pipeline_id = ? AND tq.status = 'pending'`+unpausedJob+`)`,
		s.pipelineID).Scan(&pending)
	if err != nil {
		return store.ClaimedJob{}, false, fmt.Errorf("could not claim next job: %w", err)
	}

	if !pending {
		return store.ClaimedJob{}, false, nil
	}

	err = s.db.QueryRowContext(ctx, `
		UPDATE trigger_queue
		SET status = 'running', started_at = ?
		WHERE id = (
			SELECT id FROM trigger_queue AS tq
			WHERE tq.pipeline_id = ? AND tq.status = 'pending'
			  AND (
			      SELECT COUNT(*) FROM trigger_queue AS r
			      WHERE r.pipeline_id = tq.pipeline_id AND r.job_name = tq.job_name AND r.status = 'running'
			  ) < COALESCE(
			      (SELECT c.max_in_flight FROM jobs AS c
			       WHERE c.pipeline_id = tq.pipeline_id AND c.name = tq.job_name),
			      1
			  )
			  AND NOT EXISTS (
			      SELECT 1
			      FROM job_serial_groups AS mine
			      JOIN job_serial_groups AS theirs
			        ON theirs.pipeline_id = mine.pipeline_id AND theirs.group_name = mine.group_name
			      JOIN trigger_queue AS busy
			        ON busy.pipeline_id = theirs.pipeline_id
			       AND busy.job_name = theirs.job_name AND busy.status = 'running'
			      WHERE mine.pipeline_id = tq.pipeline_id AND mine.job_name = tq.job_name
			  )`+unpausedJob+`
			ORDER BY tq.id LIMIT 1
		)
		RETURNING id, job_name, manual, rerun_of, run_id, pin
	`, nowNano(), s.pipelineID).Scan(&claim.ID, &claim.JobName, &claim.Manual, &rerun, &resume, &pin)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ClaimedJob{}, false, nil
	}

	if err != nil {
		return store.ClaimedJob{}, false, fmt.Errorf("could not claim next job: %w", err)
	}

	claim.RerunOf = rerun.String
	claim.Resume = resume.String
	claim.Pin = pin.String

	return claim, true, nil
}

// CompleteJob marks a claimed row done or failed. Callers must not call this
// for a run that stopped because ctx was canceled (SIGINT/SIGTERM) — that
// row should stay running so ResetStaleRunning re-queues it on the next
// daemon startup, since a graceful shutdown isn't a real failure and nothing
// else will re-trigger the job.
func (s *Store) CompleteJob(ctx context.Context, id int64, status store.QueueStatus, runErr error) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE trigger_queue
		SET status = ?, finished_at = ?, error = ?
		WHERE id = ? AND pipeline_id = ?
	`, status, nowNano(), store.ErrText(runErr), id, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not complete job (id %d): %w", id, err)
	}

	// The build that kept a retired job from going has just ended.
	return s.sweepRetired(ctx)
}

// QueuedWithoutInputs counts a row not yet claimed, or claimed with no run started: run_id is NULL until StartRun, and NOT EXISTS over a NULL run_id is true.
func (s *Store) QueuedWithoutInputs(ctx context.Context, jobName string) (bool, error) {
	var claimed bool

	err := s.reads.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM trigger_queue q
			WHERE q.pipeline_id = ? AND q.job_name = ? AND q.status IN ('pending', 'running')
			  AND NOT EXISTS (SELECT 1 FROM run_inputs i WHERE i.run_id = q.run_id)
		)
	`, s.pipelineID, jobName).Scan(&claimed)
	if err != nil {
		return false, fmt.Errorf("could not read the claims of job %q: %w", jobName, err)
	}

	return claimed, nil
}

// QueueActive implements store.Queue.
func (s *Store) QueueActive(ctx context.Context, jobName string) (bool, error) {
	var active bool

	err := s.reads.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM trigger_queue
			WHERE pipeline_id = ? AND (? = '' OR job_name = ?) AND status IN ('pending', 'running')
		)
	`, s.pipelineID, jobName, jobName).Scan(&active)
	if err != nil {
		return false, fmt.Errorf("could not read the queue: %w", err)
	}

	return active, nil
}

// AbortQueuedRow keeps the row, as AbortQueuedJob does.
func (s *Store) AbortQueuedRow(ctx context.Context, jobName string, id int64) (store.ClaimedJob, bool, error) {
	var (
		row    store.ClaimedJob
		rerun  sql.NullString
		resume sql.NullString
		pin    sql.NullString
	)

	err := s.db.QueryRowContext(ctx, `
		UPDATE trigger_queue SET status = 'aborted', finished_at = ?
		WHERE pipeline_id = ? AND job_name = ? AND id = ? AND status = 'pending'
		RETURNING id, job_name, manual, rerun_of, run_id, pin
	`, nowNano(), s.pipelineID, jobName, id).Scan(&row.ID, &row.JobName, &row.Manual, &rerun, &resume, &pin)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ClaimedJob{}, false, nil
	}

	if err != nil {
		return store.ClaimedJob{}, false, fmt.Errorf("could not abort queued row %d of %q: %w", id, jobName, err)
	}

	row.RerunOf = rerun.String
	row.Resume = resume.String
	row.Pin = pin.String

	return row, true, nil
}

// AbortQueuedJob keeps the row rather than deleting it, so the queue still says somebody stopped it.
func (s *Store) AbortQueuedJob(ctx context.Context, jobName string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
		UPDATE trigger_queue SET status = 'aborted', finished_at = ?
		WHERE pipeline_id = ? AND job_name = ? AND status = 'pending'
	`, nowNano(), s.pipelineID, jobName)
	if err != nil {
		return false, fmt.Errorf("could not abort the queued run of %q: %w", jobName, err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("could not abort the queued run of %q: %w", jobName, err)
	}

	return affected > 0, nil
}

// ResetStaleRunning flips this pipeline's running rows back to pending, and
// closes its running runs as aborted — called once at daemon startup so a
// killed (or gracefully but incompletely shut down) process doesn't strand
// claimed work, or a run page, forever.
//
// It assumes ONE steps process owns a pipeline's queue at a time, and that
// assumption is now the whole guard. A file lock used to enforce it, so that a
// second daemon would give way rather than treat a live build's row as an
// abandoned leftover — flip it, let the job be claimed twice, and silently
// defeat serial:/max_in_flight. The lock is gone deliberately, and so is the
// second daemon it arbitrated: `steps web` is the only long-running mode, so a
// running row found at startup belongs to a process that is gone. Two of them
// against one state file is a deployment mistake rather than a case to
// support — see CLAUDE.md's one-process-per-state-database rule, which is what
// replaced the lock.
//
// The rows are scoped to this pipeline because a state file may hold several,
// and one pipeline's watcher starting up must not reach into another's
// in-flight builds.
//
// A running row may coexist with a pending row for the same job (a version
// change enqueued while that job was mid-run). Flipping the running row to
// pending would then create two pending rows for one job, violating
// idx_trigger_queue_pending_job. So any running row whose job already has a
// pending successor is deleted instead of flipped — that later pending row
// already covers re-running the job, and the interrupted build's own outputs
// were never captured, so there is nothing to preserve. Called once at
// startup before any worker/poller goroutine exists. One transaction, so a
// failure part way leaves the queue and the runs as they were rather than
// re-queued jobs whose runs still read as running.
func (s *Store) ResetStaleRunning(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not reset stale running jobs: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	// A row whose run already ended outlived it only because the process died between the two writes: the run's word is final, and re-queuing it would build again what finished, or what somebody aborted. Ended SINCE this claim: a resume's run reads aborted from the last restart until its claim gets as far as ResumeRun, and a process dying before that is an interruption, not an outcome.
	_, err = tx.ExecContext(ctx, `
		UPDATE trigger_queue
		SET status = (SELECT r.status FROM runs AS r WHERE r.id = trigger_queue.run_id AND r.pipeline_id = trigger_queue.pipeline_id),
		    finished_at = ?
		WHERE pipeline_id = ? AND status = 'running'
		  AND run_id IN (
		      SELECT id FROM runs
		      WHERE pipeline_id = ? AND status <> 'running' AND finished_at >= trigger_queue.started_at
		  )
	`, nowNano(), s.pipelineID, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not close finished running jobs: %w", err)
	}

	// Every running row left with a run is one this restart resumes, each its own build; the rules below are for rows that never got as far as a run.
	// A running row superseded by a pending one is simply dropped: both mean
	// "run this job", and the pending one is the later word. Nothing is lost
	// with it, because the row no longer carries the work — what the job
	// builds is read from resource_versions when it runs.
	_, err = tx.ExecContext(ctx, `
		DELETE FROM trigger_queue
		WHERE pipeline_id = ? AND status = 'running' AND run_id IS NULL
		  AND EXISTS (
		      SELECT 1 FROM trigger_queue AS p
		      WHERE p.pipeline_id = trigger_queue.pipeline_id
		        AND p.job_name = trigger_queue.job_name AND p.status = 'pending'
		        AND p.rerun_of IS trigger_queue.rerun_of AND p.pin IS trigger_queue.pin AND p.run_id IS NULL
		  )
	`, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not clear superseded running jobs: %w", err)
	}

	// Whatever is left goes back to pending so it is claimed again. Several
	// builds of one job may have been in flight (max_in_flight), and only one
	// pending row per job — and per retried run — is allowed, so they
	// collapse into one — which is right: the job needs to run, not to run N times.
	_, err = tx.ExecContext(ctx, `
		DELETE FROM trigger_queue
		WHERE pipeline_id = ? AND status = 'running' AND run_id IS NULL AND rowid NOT IN (
			SELECT MIN(rowid) FROM trigger_queue
			WHERE pipeline_id = ? AND status = 'running' AND run_id IS NULL GROUP BY job_name, rerun_of, pin
		)
	`, s.pipelineID, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not collapse stale running jobs: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE trigger_queue SET status = 'pending', started_at = NULL
		WHERE pipeline_id = ? AND status = 'running'
	`, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not reset stale running jobs: %w", err)
	}

	// The queue row is re-queued; the RUN that held it is over, since its
	// process is gone, and left running it draws a live build forever.
	// aborted is what the same process would have written had it been
	// stopped gently rather than killed.
	// A resumed run is put back in flight by ResumeRun once its claim starts it; closed until then, so a resume that never starts (the job left the pipeline, somebody aborted the queued row) leaves no spinner behind.
	_, err = tx.ExecContext(ctx, `
		UPDATE runs SET status = 'aborted', finished_at = ?
		WHERE pipeline_id = ? AND status = 'running'
	`, nowNano(), s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not close stale running runs: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("could not reset stale running jobs: %w", err)
	}

	return nil
}

// ListTriggerQueue returns the most recent trigger-queue entries, newest
// first — what `steps web` has queued, run, or failed to run.
func (s *Store) ListTriggerQueue(ctx context.Context, limit int) ([]store.QueueRow, error) {
	return collect(ctx, s.reads, "trigger_queue", queueRowSelect+`
		WHERE pipeline_id = ?
		ORDER BY id DESC
		LIMIT ?
	`, []any{s.pipelineID, rowLimit(limit)}, scanQueueRowFrom)
}

// FindQueueRow reads one row on the read pool: a follower asks it every poll.
func (s *Store) FindQueueRow(ctx context.Context, id int64) (store.QueueRow, bool, error) {
	rows, err := collect(ctx, s.reads, "trigger_queue", queueRowSelect+`
		WHERE pipeline_id = ? AND id = ?
	`, []any{s.pipelineID, id}, scanQueueRowFrom)
	if err != nil || len(rows) == 0 {
		return store.QueueRow{}, false, err
	}

	return rows[0], true, nil
}

const queueColumns = `id, job_name, reason, status, enqueued_at, started_at, finished_at, error, run_id`

const queueRowSelect = `
		SELECT ` + queueColumns + `
		FROM trigger_queue`

func scanQueueRowFrom(rows *sql.Rows) (store.QueueRow, error) { return scanQueueRow(rows) }

func scanQueueRow(rows rowScanner) (store.QueueRow, error) {
	var (
		row                              store.QueueRow
		started, finished, errCol, runID sql.NullString
		enqueuedAt                       string
	)

	err := rows.Scan(&row.ID, &row.JobName, &row.Reason, &row.Status,
		&enqueuedAt, &started, &finished, &errCol, &runID)

	row.EnqueuedAt = parseTimestamp(enqueuedAt)
	row.StartedAt = parseTimestamp(started.String)
	row.FinishedAt = parseTimestamp(finished.String)
	row.Error = errCol.String
	row.RunID = runID.String

	return row, err //nolint:wrapcheck // collect wraps with the thing being read
}

// SyncJobLimits replaces the recorded admission rules — serial-group
// membership and per-job concurrency — with what the pipeline currently
// declares.
//
// Both live in SQL rather than in the Config because ClaimNextJob admits in
// one atomic statement, so who may run has to be readable from the claim
// itself rather than consulted in Go afterwards.
//
// Replaced wholesale rather than merged: a group or a limit removed from the
// YAML must stop applying, and a stale row would hold two jobs apart, or
// throttle one, with nothing in the pipeline to explain why.
//
// One transaction over both tables, because they are one answer. They are
// always synced together, from one config, at the two moments a configuration
// is ADOPTED (startup and every reload) — and a swap that landed the serial
// groups and then failed would serve a `max_in_flight:` the queue goes on
// ignoring, which is exactly the half-applied state a declarative mirror must
// never be left in.
//
// The delete is scoped, since a shared state file holds other pipelines'
// mirrors of their own YAML.
func (s *Store) SyncJobLimits(ctx context.Context, groups map[string][]string, limits map[string]int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not sync job limits: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	// The limit is cleared, never the jobs row: deleting that cascades into everything recorded under the job.
	for _, statement := range []string{
		`DELETE FROM job_serial_groups WHERE pipeline_id = ?`,
		`UPDATE jobs SET max_in_flight = NULL WHERE pipeline_id = ? AND max_in_flight IS NOT NULL`,
	} {
		_, err = tx.ExecContext(ctx, statement, s.pipelineID)
		if err != nil {
			return fmt.Errorf("could not clear the job limits: %w", err)
		}
	}

	for jobName, names := range groups {
		for _, group := range names {
			_, err = tx.ExecContext(ctx,
				`INSERT INTO job_serial_groups (pipeline_id, job_name, group_name) VALUES (?, ?, ?)
				 ON CONFLICT (pipeline_id, job_name, group_name) DO NOTHING`, s.pipelineID, jobName, group)
			if err != nil {
				return fmt.Errorf("could not record serial group %q for job %q: %w", group, jobName, err)
			}
		}
	}

	for jobName, limit := range limits {
		_, err = tx.ExecContext(ctx,
			`INSERT INTO jobs (pipeline_id, name, max_in_flight) VALUES (?, ?, ?)
			 ON CONFLICT (pipeline_id, name) DO UPDATE SET max_in_flight = excluded.max_in_flight`,
			s.pipelineID, jobName, limit)
		if err != nil {
			return fmt.Errorf("could not record concurrency for job %q: %w", jobName, err)
		}
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("could not sync job limits: %w", err)
	}

	return nil
}

// SerialGroupHolder names a running job that shares a serial group with
// jobName, or "" when nothing is holding the lock. It exists so a waiting job
// can say WHO it is waiting for — "queued" and "blocked on a lock" are
// different states, and a reader who cannot tell them apart cannot tell a
// stuck pipeline from a busy one.
func (s *Store) SerialGroupHolder(ctx context.Context, jobName string) (string, error) {
	var holder string

	err := s.reads.QueryRowContext(ctx, `
		SELECT busy.job_name
		FROM job_serial_groups AS mine
		JOIN job_serial_groups AS theirs
		  ON theirs.pipeline_id = mine.pipeline_id AND theirs.group_name = mine.group_name
		JOIN trigger_queue AS busy
		  ON busy.pipeline_id = theirs.pipeline_id
		 AND busy.job_name = theirs.job_name AND busy.status = 'running'
		WHERE mine.pipeline_id = ? AND mine.job_name = ?
		LIMIT 1
	`, s.pipelineID, jobName).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("could not read the serial-group holder for job %q: %w", jobName, err)
	}

	return holder, nil
}
