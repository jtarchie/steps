package postgres

// trigger_queue and the admission rules around it.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jtarchie/steps/internal/store"
)

// EnqueueJob inserts a pending row for jobName unless one is already pending.
func (s *Store) EnqueueJob(ctx context.Context, jobName, reason, by string) error {
	return enqueueJob(ctx, s.db, s.pipelineID, jobName, reason, by)
}

func enqueueJob(ctx context.Context, db executor, pipelineID int64, jobName, reason, by string) error {
	return enqueueJobs(ctx, db, pipelineID, []string{jobName}, reason, by)
}

// enqueueJobs is enqueueJob for several jobs in one statement, queued in the
// order given.
func enqueueJobs(ctx context.Context, db executor, pipelineID int64, jobNames []string, reason, by string) error {
	if len(jobNames) == 0 {
		return nil
	}

	_, err := db.ExecContext(ctx, `
		INSERT INTO trigger_queue (pipeline_id, job_name, reason, requested_by, status, enqueued_at)
		SELECT $1, job_name, $3, $5, 'pending', $4
		FROM unnest($2::text[]) WITH ORDINALITY AS j(job_name, position)
		ORDER BY position
		ON CONFLICT (pipeline_id, job_name) WHERE status = 'pending' AND rerun_of IS NULL AND run_id IS NULL AND pin IS NULL DO NOTHING
	`, pipelineID, jobNames, clean(reason), now(), clean(by))
	if err != nil && len(jobNames) == 1 {
		return fmt.Errorf("could not enqueue job %q: %w", jobNames[0], err)
	}

	if err != nil {
		return fmt.Errorf("could not enqueue jobs %q: %w", jobNames, err)
	}

	return nil
}

// EnqueueManualJob upserts, so a pending automatic row becomes manual.
func (s *Store) EnqueueManualJob(ctx context.Context, jobName, reason, by string) (int64, error) {
	var id int64

	err := s.db.QueryRowContext(ctx, `
		INSERT INTO trigger_queue (pipeline_id, job_name, reason, requested_by, manual, status, enqueued_at)
		VALUES ($1, $2, $3, $5, TRUE, 'pending', $4)
		ON CONFLICT (pipeline_id, job_name) WHERE status = 'pending' AND rerun_of IS NULL AND run_id IS NULL AND pin IS NULL
		DO UPDATE SET manual = TRUE, reason = excluded.reason, requested_by = excluded.requested_by
		RETURNING id
	`, s.pipelineID, jobName, clean(reason), now(), clean(by)).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("could not enqueue job %q: %w", jobName, err)
	}

	return id, nil
}

// EnqueueResumeJob reads before it writes (no pending index covers a row carrying a run), so it takes the pipeline lock: two presses at once must not queue the run twice. A row claimed after the run last finished is a resume in flight that has not reached ResumeRun, so the run still reads failed.
func (s *Store) EnqueueResumeJob(ctx context.Context, jobName, reason, runID, by string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO trigger_queue (pipeline_id, job_name, reason, requested_by, manual, run_id, status, enqueued_at)
			SELECT $1, $2, $3, $6, TRUE, $4, 'pending', $5
			WHERE NOT EXISTS (
			    SELECT 1 FROM trigger_queue AS q
			    WHERE q.pipeline_id = $1 AND q.run_id = $4
			      AND (q.status = 'pending' OR (q.status = 'running' AND EXISTS (
			          SELECT 1 FROM runs AS r WHERE r.id = q.run_id AND r.pipeline_id = q.pipeline_id
			            AND (r.finished_at IS NULL OR q.started_at > r.finished_at)
			      )))
			)
		`, s.pipelineID, jobName, clean(reason), runID, now(), clean(by))

		return describe(err)
	})
	if err != nil {
		return fmt.Errorf("could not queue a resume of %q: %w", runID, err)
	}

	return nil
}

// EnqueuePinnedJob queues a person's trigger pinned to the versions pin names. Its conflict is a no-op update rather than DO NOTHING, which returns no row and so no id for the asker to follow.
func (s *Store) EnqueuePinnedJob(ctx context.Context, jobName, reason, pin, by string) (int64, error) {
	var id int64

	// Under the pipeline lock a prune holds from reading the queued pins to deleting, or a pin landing between the two names a version already gone.
	err := s.write(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			INSERT INTO trigger_queue (pipeline_id, job_name, reason, requested_by, manual, pin, status, enqueued_at)
			VALUES ($1, $2, $3, $6, TRUE, $4, 'pending', $5)
			ON CONFLICT (pipeline_id, job_name, pin) WHERE status = 'pending' AND pin IS NOT NULL AND run_id IS NULL
			DO UPDATE SET manual = TRUE
			RETURNING id
		`, s.pipelineID, jobName, clean(reason), clean(pin), now(), clean(by)).Scan(&id)
	})
	if err != nil {
		return 0, fmt.Errorf("could not queue a pinned run of %q: %w", jobName, err)
	}

	return id, nil
}

// EnqueueRerunJob queues a retry of a recorded run.
func (s *Store) EnqueueRerunJob(ctx context.Context, jobName, reason, runID, by string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO trigger_queue (pipeline_id, job_name, reason, requested_by, manual, rerun_of, status, enqueued_at)
		VALUES ($1, $2, $3, $6, TRUE, $4, 'pending', $5)
		ON CONFLICT (pipeline_id, rerun_of) WHERE status = 'pending' AND rerun_of IS NOT NULL AND run_id IS NULL DO NOTHING
	`, s.pipelineID, jobName, clean(reason), runID, now(), clean(by))
	if err != nil {
		return fmt.Errorf("could not queue a rerun of %q: %w", runID, err)
	}

	return nil
}

// ClaimNextJob transitions the oldest claimable pending row to running; see
// the sqlite driver's ClaimNextJob for what makes a row claimable.
//
// SKIP LOCKED alone does not keep the caps. It stops two claimers taking the
// SAME row, but the caps are about OTHER rows: two claimers each counting a
// job's running builds see neither's claim until it commits, and both admit.
// That is a read-then-write, so it runs under the pipeline lock (see write),
// which serializes claims within a pipeline; SKIP LOCKED then only lets a
// claim pass over a row some other statement holds rather than wait on it.
func (s *Store) ClaimNextJob(ctx context.Context) (store.ClaimedJob, bool, error) {
	var (
		claim   store.ClaimedJob
		rerun   sql.NullString
		resume  sql.NullString
		pin     sql.NullString
		found   bool
		pending bool
	)

	// Asked outside the lock first: every pipeline's drain worker asks this
	// four times a second, and an empty queue's answer must not take the
	// pipeline lock that RecordNode, Prune and RecordVersions wait on. A row
	// enqueued after this read is claimed on the worker's next pass.
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM trigger_queue AS tq WHERE tq.pipeline_id = $1 AND tq.status = 'pending'`+unpausedJob+`)`,
		s.pipelineID).Scan(&pending)
	if err != nil {
		return store.ClaimedJob{}, false, fmt.Errorf("could not claim next job: %w", describe(err))
	}

	if !pending {
		return store.ClaimedJob{}, false, nil
	}

	err = s.write(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			UPDATE trigger_queue
			SET status = 'running', started_at = $1
			WHERE id = (
				SELECT id FROM trigger_queue AS tq
				WHERE tq.pipeline_id = $2 AND tq.status = 'pending'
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
				FOR UPDATE SKIP LOCKED
			)
			RETURNING id, job_name, manual, rerun_of, run_id, pin
		`, now(), s.pipelineID).Scan(&claim.ID, &claim.JobName, &claim.Manual, &rerun, &resume, &pin)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		found = err == nil

		return err //nolint:wrapcheck // wrapped below, as every other failure to claim
	})
	if err != nil {
		return store.ClaimedJob{}, false, fmt.Errorf("could not claim next job: %w", err)
	}

	claim.RerunOf = rerun.String
	claim.Resume = resume.String
	claim.Pin = pin.String

	return claim, found, nil
}

// CompleteJob marks a claimed row done or failed.
func (s *Store) CompleteJob(ctx context.Context, id int64, status store.QueueStatus, runErr error) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE trigger_queue
		SET status = $1, finished_at = $2, error = $3
		WHERE id = $4 AND pipeline_id = $5
	`, status, now(), errText(runErr), id, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not complete job (id %d): %w", id, err)
	}

	// The build that kept a retired job from going has just ended.
	return s.sweepRetired(ctx)
}

// QueuedWithoutInputs counts a row not yet claimed, or claimed with no run started: run_id is NULL until StartRun, and NOT EXISTS over a NULL run_id is true.
func (s *Store) QueuedWithoutInputs(ctx context.Context, jobName string) (bool, error) {
	var claimed bool

	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM trigger_queue q
			WHERE q.pipeline_id = $1 AND q.job_name = $2 AND q.status IN ('pending', 'running')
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

	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM trigger_queue
			WHERE pipeline_id = $1 AND ($2 = '' OR job_name = $2) AND status IN ('pending', 'running')
		)
	`, s.pipelineID, jobName).Scan(&active)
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
		UPDATE trigger_queue SET status = 'aborted', finished_at = $1
		WHERE pipeline_id = $2 AND job_name = $3 AND id = $4 AND status = 'pending'
		RETURNING id, job_name, manual, rerun_of, run_id, pin
	`, now(), s.pipelineID, jobName, id).Scan(&row.ID, &row.JobName, &row.Manual, &rerun, &resume, &pin)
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

// AbortQueuedJob keeps the row, so the queue still says somebody stopped it.
func (s *Store) AbortQueuedJob(ctx context.Context, jobName string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
		UPDATE trigger_queue SET status = 'aborted', finished_at = $1
		WHERE pipeline_id = $2 AND job_name = $3 AND status = 'pending'
	`, now(), s.pipelineID, jobName)
	if err != nil {
		return false, fmt.Errorf("could not abort the queued run of %q: %w", jobName, err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("could not abort the queued run of %q: %w", jobName, err)
	}

	return affected > 0, nil
}

// ResetStaleRunning flips this pipeline's running rows back to pending, a row whose run is still running carrying it to resume, and
// closes its running runs as aborted, at daemon startup. Like the sqlite driver's, it assumes it is ALONE: one
// `steps web` per state database, and nothing here arbitrates a second.
func (s *Store) ResetStaleRunning(ctx context.Context) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE trigger_queue AS q
			SET status = r.status, finished_at = $1
			FROM runs AS r
			WHERE q.pipeline_id = $2 AND q.status = 'running'
			  AND r.id = q.run_id AND r.pipeline_id = q.pipeline_id AND r.status <> 'running'
			  AND r.finished_at >= q.started_at
		`, now(), s.pipelineID)
		if err != nil {
			return fmt.Errorf("could not close finished running jobs: %w", err)
		}

		_, err = tx.ExecContext(ctx, `
			DELETE FROM trigger_queue
			WHERE pipeline_id = $1 AND status = 'running' AND run_id IS NULL
			  AND EXISTS (
			      SELECT 1 FROM trigger_queue AS p
			      WHERE p.pipeline_id = trigger_queue.pipeline_id
			        AND p.job_name = trigger_queue.job_name AND p.status = 'pending'
			        AND p.rerun_of IS NOT DISTINCT FROM trigger_queue.rerun_of AND p.pin IS NOT DISTINCT FROM trigger_queue.pin AND p.run_id IS NULL
			  )
		`, s.pipelineID)
		if err != nil {
			return fmt.Errorf("could not clear superseded running jobs: %w", err)
		}

		_, err = tx.ExecContext(ctx, `
			DELETE FROM trigger_queue
			WHERE pipeline_id = $1 AND status = 'running' AND run_id IS NULL AND id NOT IN (
				SELECT MIN(id) FROM trigger_queue
				WHERE pipeline_id = $1 AND status = 'running' AND run_id IS NULL GROUP BY job_name, rerun_of, pin
			)
		`, s.pipelineID)
		if err != nil {
			return fmt.Errorf("could not collapse stale running jobs: %w", err)
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE trigger_queue SET status = 'pending', started_at = NULL
			WHERE pipeline_id = $1 AND status = 'running'
		`, s.pipelineID)
		if err != nil {
			return fmt.Errorf("could not reset stale running jobs: %w", err)
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE runs SET status = 'aborted', finished_at = $1
			WHERE pipeline_id = $2 AND status = 'running'
		`, now(), s.pipelineID)
		if err != nil {
			return fmt.Errorf("could not close stale running runs: %w", err)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("could not reset stale running jobs: %w", err)
	}

	return nil
}

// ListTriggerQueue returns the most recent trigger-queue entries, newest
// first.
func (s *Store) ListTriggerQueue(ctx context.Context, limit int) ([]store.QueueRow, error) {
	return collect(ctx, s.db, "trigger_queue", queueRowSelect+`
		WHERE pipeline_id = $1
		ORDER BY id DESC
		LIMIT $2
	`, []any{s.pipelineID, rowLimit(limit)}, scanQueueRowFrom)
}

// FindQueueRow is one row by id, false when this pipeline has none.
func (s *Store) FindQueueRow(ctx context.Context, id int64) (store.QueueRow, bool, error) {
	rows, err := collect(ctx, s.db, "trigger_queue", queueRowSelect+`
		WHERE pipeline_id = $1 AND id = $2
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
		row               store.QueueRow
		enqueued          sql.NullTime
		started, finished sql.NullTime
		errCol, runID     sql.NullString
	)

	err := rows.Scan(&row.ID, &row.JobName, &row.Reason, &row.Status,
		&enqueued, &started, &finished, &errCol, &runID)

	row.EnqueuedAt, row.StartedAt, row.FinishedAt = utc(enqueued), utc(started), utc(finished)
	row.Error = errCol.String
	row.RunID = runID.String

	return row, err //nolint:wrapcheck // collect wraps with the thing being read
}

// SyncJobLimits replaces the recorded admission rules with what the pipeline
// currently declares, in one transaction — and under the pipeline lock, so a
// claim never counts against half of a swap.
func (s *Store) SyncJobLimits(ctx context.Context, groups map[string][]string, limits map[string]int) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		// The limit is cleared, never the jobs row: deleting that cascades into everything recorded under the job.
		for _, statement := range []string{
			`DELETE FROM job_serial_groups WHERE pipeline_id = $1`,
			`UPDATE jobs SET max_in_flight = NULL WHERE pipeline_id = $1 AND max_in_flight IS NOT NULL`,
		} {
			_, err := tx.ExecContext(ctx, statement, s.pipelineID)
			if err != nil {
				return fmt.Errorf("could not clear the job limits: %w", err)
			}
		}

		for jobName, names := range groups {
			for _, group := range names {
				_, err := tx.ExecContext(ctx,
					`INSERT INTO job_serial_groups (pipeline_id, job_name, group_name) VALUES ($1, $2, $3)
					 ON CONFLICT (pipeline_id, job_name, group_name) DO NOTHING`, s.pipelineID, jobName, group)
				if err != nil {
					return fmt.Errorf("could not record serial group %q for job %q: %w", group, jobName, err)
				}
			}
		}

		for jobName, limit := range limits {
			_, err := tx.ExecContext(ctx,
				`INSERT INTO jobs (pipeline_id, name, max_in_flight) VALUES ($1, $2, $3)
				 ON CONFLICT (pipeline_id, name) DO UPDATE SET max_in_flight = excluded.max_in_flight`,
				s.pipelineID, jobName, limit)
			if err != nil {
				return fmt.Errorf("could not record concurrency for job %q: %w", jobName, err)
			}
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("could not sync job limits: %w", err)
	}

	return nil
}

// SerialGroupHolder names a running job that shares a serial group with
// jobName, or "" when nothing is holding the lock.
func (s *Store) SerialGroupHolder(ctx context.Context, jobName string) (string, error) {
	var holder string

	err := s.db.QueryRowContext(ctx, `
		SELECT busy.job_name
		FROM job_serial_groups AS mine
		JOIN job_serial_groups AS theirs
		  ON theirs.pipeline_id = mine.pipeline_id AND theirs.group_name = mine.group_name
		JOIN trigger_queue AS busy
		  ON busy.pipeline_id = theirs.pipeline_id
		 AND busy.job_name = theirs.job_name AND busy.status = 'running'
		WHERE mine.pipeline_id = $1 AND mine.job_name = $2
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
