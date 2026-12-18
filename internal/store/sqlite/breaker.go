package sqlite

// The watch circuit breaker: how many times in a row a job has failed, and
// whether that has taken it out of the rotation.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// RecordJobOutcome updates a job's consecutive-failure count and reports
// whether the job is now held.
//
// It counts triggered RUNS, not the retries inside one — conflating the two
// would trip the breaker on ordinary flakiness that a retry would have
// absorbed, which is the opposite of the intent. maxFailures of 0 means the
// job has no breaker: the count is still kept (so turning one on later starts
// from a real number rather than zero), but it never holds.
func (s *Store) RecordJobOutcome(ctx context.Context, jobName string, succeeded bool, maxFailures int) (held bool, consecutive int, err error) {
	if succeeded {
		return false, 0, s.ResetJobFailures(ctx, jobName)
	}

	// The count and the hold land in one statement, so a reader between
	// them cannot see a job at its limit and not yet held; it was two, and
	// the second was a separate write for every failure past the limit.
	err = s.db.QueryRowContext(ctx, `
		INSERT INTO job_breaker (pipeline_id, job_name, consecutive, paused_at)
		VALUES (?, ?, 1, CASE WHEN ? = 1 THEN ? END)
		ON CONFLICT (pipeline_id, job_name) DO UPDATE SET
			consecutive = job_breaker.consecutive + 1,
			paused_at = CASE WHEN ? > 0 AND job_breaker.consecutive + 1 >= ?
				THEN COALESCE(job_breaker.paused_at, ?) ELSE job_breaker.paused_at END
		RETURNING consecutive
	`, s.pipelineID, jobName, maxFailures, now(), maxFailures, maxFailures, now()).Scan(&consecutive)
	if err != nil {
		return false, 0, fmt.Errorf("could not record failure for job %q: %w", jobName, err)
	}

	return maxFailures > 0 && consecutive >= maxFailures, consecutive, nil
}

// ResetJobFailures clears a job's consecutive-failure count and releases it.
// Any success resets the breaker — including a manual `steps run`, which is
// the natural way to confirm a fix.
func (s *Store) ResetJobFailures(ctx context.Context, jobName string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO job_breaker (pipeline_id, job_name, consecutive, paused_at) VALUES (?, ?, 0, NULL)
		 ON CONFLICT (pipeline_id, job_name) DO UPDATE SET consecutive = 0, paused_at = NULL`,
		s.pipelineID, jobName)
	if err != nil {
		return fmt.Errorf("could not reset the failure count for job %q: %w", jobName, err)
	}

	return nil
}

// IsJobHeld reports whether the breaker has taken a job out of the rotation.
func (s *Store) IsJobHeld(ctx context.Context, jobName string) (bool, error) {
	var heldAt sql.NullString

	err := s.reads.QueryRowContext(ctx,
		`SELECT paused_at FROM job_breaker WHERE pipeline_id = ? AND job_name = ?`,
		s.pipelineID, jobName).Scan(&heldAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("could not read the breaker for job %q: %w", jobName, err)
	}

	return heldAt.Valid, nil
}

// HeldJobs lists every job currently out of the rotation, oldest hold
// first. It backs `steps jobs`, which is how an operator finds out a nightly
// job stopped without reading a weekend of logs.
func (s *Store) HeldJobs(ctx context.Context) ([]store.HeldJob, error) {
	return collect(ctx, s.reads, "paused jobs",
		`SELECT job_name, consecutive, paused_at FROM job_breaker
		 WHERE pipeline_id = ? AND paused_at IS NOT NULL ORDER BY paused_at, rowid`,
		[]any{s.pipelineID}, func(rows *sql.Rows) (store.HeldJob, error) { return scanHeldJob(rows) })
}

func scanHeldJob(row rowScanner) (store.HeldJob, error) {
	var (
		job    store.HeldJob
		heldAt string
	)

	err := row.Scan(&job.Name, &job.Consecutive, &heldAt)
	job.HeldAt = parseTimestamp(heldAt)

	return job, err //nolint:wrapcheck // collect wraps with the thing being read
}

// unpausedJob is the claim's half of PauseJob: a paused job's rows stay pending. A row carrying its run is exempt, since that is a build already started (a restart's re-queue of one in flight), which a pause lets finish.
const unpausedJob = `
			  AND (tq.run_id IS NOT NULL OR NOT EXISTS (
			      SELECT 1 FROM job_pauses AS jp
			      WHERE jp.pipeline_id = tq.pipeline_id AND jp.job_name = tq.job_name
			  ))`

// PauseJob keeps the first stamp, as Pause does.
func (s *Store) PauseJob(ctx context.Context, jobName string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO job_pauses (pipeline_id, job_name, paused_at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
		s.pipelineID, jobName, nowNano())
	if err != nil {
		return fmt.Errorf("could not pause job %q: %w", jobName, err)
	}

	return nil
}

// UnpauseJob deletes the row; its pending rows are claimable from the next drain tick.
func (s *Store) UnpauseJob(ctx context.Context, jobName string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM job_pauses WHERE pipeline_id = ? AND job_name = ?`, s.pipelineID, jobName)
	if err != nil {
		return fmt.Errorf("could not unpause job %q: %w", jobName, err)
	}

	return nil
}

// PausedJobs reads every job a person paused.
func (s *Store) PausedJobs(ctx context.Context) (map[string]time.Time, error) {
	rows, err := collect(ctx, s.reads, "paused jobs",
		`SELECT job_name, paused_at FROM job_pauses WHERE pipeline_id = ?`,
		[]any{s.pipelineID}, func(rows *sql.Rows) (pausedJob, error) { return scanPausedJob(rows) })
	if err != nil {
		return nil, err
	}

	paused := make(map[string]time.Time, len(rows))
	for _, job := range rows {
		paused[job.name] = job.at
	}

	return paused, nil
}

type pausedJob struct {
	name string
	at   time.Time
}

func scanPausedJob(row rowScanner) (pausedJob, error) {
	var (
		job pausedJob
		at  string
	)

	err := row.Scan(&job.name, &at)
	job.at = parseTimestamp(at)

	return job, err //nolint:wrapcheck // collect wraps with the thing being read
}
