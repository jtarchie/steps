package postgres

// approvals: the record of every human decision on an approval: step.

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// RequestApproval records a pending approval and returns its id.
func (s *Store) RequestApproval(ctx context.Context, jobName, message string) (int64, error) {
	var id int64

	err := s.db.QueryRowContext(ctx, `
		INSERT INTO approvals (pipeline_id, job_name, message, status, requested_at)
		VALUES ($1, $2, $3, 'pending', $4)
		RETURNING id
	`, s.pipelineID, jobName, clean(message), now()).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("could not request approval for job %q: %w", jobName, err)
	}

	return id, nil
}

// RequestApprovalFor finds the live approval this step of this run already made, or makes one; see the sqlite driver.
func (s *Store) RequestApprovalFor(ctx context.Context, runID, stepKey, jobName, message string) (int64, error) {
	if runID == "" {
		return s.RequestApproval(ctx, jobName, message)
	}

	var id int64

	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO approvals (pipeline_id, job_name, message, status, requested_at, run_id, step_key)
			VALUES ($1, $2, $3, 'pending', $4, $5, $6)
			ON CONFLICT (run_id, step_key) WHERE run_id IS NOT NULL AND status IN ('pending', 'approved') DO NOTHING
		`, s.pipelineID, jobName, clean(message), now(), runID, clean(stepKey))
		if err != nil {
			return err //nolint:wrapcheck // wrapped below
		}

		// Not filtered by status, for the sqlite driver's reason: DecideApproval takes no pipeline lock, so a decision can commit between the insert and this read.
		return tx.QueryRowContext(ctx, `
			SELECT id FROM approvals
			WHERE pipeline_id = $1 AND run_id = $2 AND step_key = $3
			ORDER BY id DESC LIMIT 1
		`, s.pipelineID, runID, clean(stepKey)).Scan(&id)
	})
	if err != nil {
		return 0, fmt.Errorf("could not request approval for job %q: %w", jobName, err)
	}

	return id, nil
}

// DecideApproval records a decision, refusing to overwrite one already made.
func (s *Store) DecideApproval(ctx context.Context, id int64, status store.ApprovalStatus, by, reason string) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE approvals SET status = $1, decided_at = $2, decided_by = $3, reason = $4
		WHERE id = $5 AND pipeline_id = $6 AND status = 'pending'
	`, string(status), now(), clean(by), clean(reason), id, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not decide approval %d: %w", id, err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("could not decide approval %d: %w", id, err)
	}

	if affected == 0 {
		return fmt.Errorf("approval %d: %w (already decided, expired, or never existed)", id, store.ErrApprovalNotPending)
	}

	return nil
}

const approvalColumns = `id, COALESCE(run_id, ''), job_name, message, status, requested_at, decided_at,
		       COALESCE(decided_by, ''), COALESCE(reason, ''), notified_at`

// scanApproval keeps whole seconds, the resolution the sqlite driver stores
// this table's timestamps at.
func scanApproval(row rowScanner) (store.Approval, error) {
	var (
		approval  store.Approval
		requested time.Time
		decided   sql.NullTime
		notified  sql.NullTime
	)

	err := row.Scan(&approval.ID, &approval.RunID, &approval.JobName, &approval.Message, &approval.Status,
		&requested, &decided, &approval.DecidedBy, &approval.Reason, &notified)

	approval.RequestedAt = requested.UTC().Truncate(time.Second)
	approval.DecidedAt = utc(decided).Truncate(time.Second)
	approval.NotifiedAt = utc(notified).Truncate(time.Second)

	return approval, err //nolint:wrapcheck // every caller names what it was reading
}

// MarkApprovalNotified stamps when the approval's on_pending was attempted.
func (s *Store) MarkApprovalNotified(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE approvals SET notified_at = $1 WHERE id = $2 AND pipeline_id = $3`, now(), id, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not mark approval %d notified: %w", id, err)
	}

	return nil
}

// ApprovalStatus reads one approval's current state.
func (s *Store) ApprovalStatus(ctx context.Context, id int64) (store.Approval, error) {
	approval, err := scanApproval(s.db.QueryRowContext(ctx,
		`SELECT `+approvalColumns+` FROM approvals WHERE id = $1 AND pipeline_id = $2`, id, s.pipelineID))
	if err != nil {
		return store.Approval{}, fmt.Errorf("could not read approval %d: %w", id, err)
	}

	return approval, nil
}

// Approvals lists what a pipeline has asked a person to decide: waiting ones
// oldest first and uncapped, the audit listing newest first.
func (s *Store) Approvals(ctx context.Context, pendingOnly bool, limit int) ([]store.Approval, error) {
	where, order, what := `AND status = 'pending'`, `id`, "pending approvals"
	if !pendingOnly {
		where, order, what = ``, `id DESC`, "approvals"
	}

	return collect(ctx, s.db, what, `
		SELECT `+approvalColumns+`
		FROM approvals WHERE pipeline_id = $1 `+where+`
		ORDER BY `+order+` LIMIT $2
	`, []any{s.pipelineID, rowLimit(limit)}, func(rows *sql.Rows) (store.Approval, error) {
		return scanApproval(rows)
	})
}

// FindApprovals is the trail narrowed and paged, newest first.
func (s *Store) FindApprovals(ctx context.Context, query store.ApprovalQuery) ([]store.Approval, error) {
	filter, args := byJob(query.Job, []any{s.pipelineID})

	if query.ID > 0 {
		filter += ` AND id = ` + next(args)
		args = append(args, query.ID)
	}

	if len(query.Statuses) > 0 {
		filter += ` AND status = ANY(` + next(args) + `)`
		args = append(args, textArray(query.Statuses))
	}

	if query.Text != "" {
		text := "lower(" + next(args) + ")"
		args = append(args, query.Text)
		filter += `
		  AND (strpos(lower(message), ` + text + `) > 0 OR strpos(lower(COALESCE(reason, '')), ` + text + `) > 0
		    OR strpos(lower(COALESCE(decided_by, '')), ` + text + `) > 0 OR strpos(lower(COALESCE(run_id, '')), ` + text + `) > 0
		    OR strpos(lower(job_name), ` + text + `) > 0 OR strpos(lower(status), ` + text + `) > 0)`
	}

	if query.Before > 0 {
		filter += ` AND id < ` + next(args)
		args = append(args, query.Before)
	}

	return collect(ctx, s.db, "approvals", `
		SELECT `+approvalColumns+`
		FROM approvals WHERE pipeline_id = $1`+filter+`
		ORDER BY id DESC LIMIT `+next(args), append(args, rowLimit(query.Limit)), func(rows *sql.Rows) (store.Approval, error) {
		return scanApproval(rows)
	})
}
