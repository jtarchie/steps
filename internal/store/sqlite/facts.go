package sqlite

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// named is the pipelines a Facts statement reads, by the names in its first argument.
const named = `IN (SELECT id FROM pipelines WHERE name IN (SELECT value FROM json_each(?1)))`

// nameOf leads every Facts row with the pipeline it belongs to; t is the statement's own table.
const nameOf = `(SELECT name FROM pipelines WHERE id = t.pipeline_id)`

// Facts reads each scoped answer for every named pipeline at once: ten statements, where a listing of N pipelines used to send nine each and one more per job. Each statement is its scoped twin with the pipeline filter widened and the windows partitioned by pipeline, and storetest holds the answers equal.
func (r *Reader) Facts(ctx context.Context, pipelines []string, queueLimit, historyLimit int) (map[string]store.PipelineFacts, error) {
	if len(pipelines) == 0 {
		return map[string]store.PipelineFacts{}, nil
	}

	names := []any{jsonList(pipelines)}
	facts := map[string]*store.PipelineFacts{}

	_, err := collect(ctx, r.db, "pipeline pauses", `
		SELECT name, paused_at IS NOT NULL OR EXISTS (SELECT 1 FROM pause_all), paused_at IS NOT NULL
		FROM pipelines WHERE name IN (SELECT value FROM json_each(?1))
	`, names, func(rows *sql.Rows) (struct{}, error) {
		var name string

		held := &store.PipelineFacts{Latest: map[string]store.RunRow{}, Finished: map[string]store.RunRow{}, History: map[string][]store.RunRow{}, PausedJobs: map[string]time.Time{}}

		err := rows.Scan(&name, &held.Paused, &held.OwnPaused)
		facts[name] = held

		return struct{}{}, err //nolint:wrapcheck // collect wraps with the thing being read
	})
	if err != nil {
		return nil, err
	}

	for _, read := range []func() error{
		func() error {
			return perPipeline(ctx, r.db, facts, "paused jobs", `
				SELECT `+nameOf+`, name, consecutive, held_at FROM jobs t
				WHERE pipeline_id `+named+` AND held_at IS NOT NULL ORDER BY held_at, t.name`,
				names, scanHeldJob, func(f *store.PipelineFacts, job store.HeldJob) { f.Held = append(f.Held, job) })
		},
		func() error {
			return perPipeline(ctx, r.db, facts, "paused jobs", `
				SELECT `+nameOf+`, name, paused_at FROM jobs t WHERE pipeline_id `+named+` AND paused_at IS NOT NULL`,
				names, scanPausedJob, func(f *store.PipelineFacts, job pausedJob) { f.PausedJobs[job.name] = job.at })
		},
		func() error {
			return perPipeline(ctx, r.db, facts, "resource check errors", `
				SELECT `+nameOf+`, name, check_error, check_failed_at FROM resources t
				WHERE pipeline_id `+named+` AND check_error IS NOT NULL ORDER BY t.name`,
				names, scanCheckError, func(f *store.PipelineFacts, failing store.CheckError) { f.CheckErrors = append(f.CheckErrors, failing) })
		},
		func() error {
			return perPipeline(ctx, r.db, facts, "pending approvals", `
				SELECT `+nameOf+`, `+pendingApprovalColumns+` FROM approvals t
				WHERE pipeline_id `+named+` AND status = 'pending' ORDER BY id`,
				names, scanApproval, func(f *store.PipelineFacts, approval store.Approval) { f.Approvals = append(f.Approvals, approval) })
		},
		func() error {
			return perPipeline(ctx, r.db, facts, "pending questions",
				strings.Replace(questionColumns, "SELECT", "SELECT (SELECT name FROM pipelines WHERE id = r.pipeline_id),", 1)+`
				WHERE q.status = 'pending' AND r.pipeline_id `+named+` ORDER BY q.id`,
				names, scanQuestion, func(f *store.PipelineFacts, question store.Question) { f.Questions = append(f.Questions, question) })
		},
		func() error {
			return perPipeline(ctx, r.db, facts, "latest runs", `
				SELECT `+nameOf+`, `+runColumns+` FROM (
				    SELECT *, ROW_NUMBER() OVER (PARTITION BY pipeline_id, job_name ORDER BY started_at DESC, rowid DESC) AS recency
				    FROM runs
				    WHERE pipeline_id `+named+`
				      AND (rerun_of IS NULL OR status = 'running' OR rerun_of IN (
				          SELECT id FROM (
				              SELECT id, ROW_NUMBER() OVER (PARTITION BY pipeline_id, job_name ORDER BY started_at DESC, rowid DESC) AS recency
				              FROM runs WHERE pipeline_id `+named+` AND rerun_of IS NULL
				          ) AS originals WHERE recency = 1
				      ))
				) AS t WHERE recency = 1`,
				names, scanRunRow, func(f *store.PipelineFacts, run store.RunRow) { f.Latest[run.JobName] = run })
		},
		func() error {
			return perPipeline(ctx, r.db, facts, "latest finished runs", `
				SELECT `+nameOf+`, `+runColumns+` FROM (
				    SELECT *, ROW_NUMBER() OVER (PARTITION BY pipeline_id, job_name ORDER BY started_at DESC, rowid DESC) AS recency
				    FROM runs
				    WHERE pipeline_id `+named+` AND status <> 'running'
				) AS t WHERE recency = 1`,
				names, scanRunRow, func(f *store.PipelineFacts, run store.RunRow) { f.Finished[run.JobName] = run })
		},
		func() error {
			return perPipeline(ctx, r.db, facts, "trigger_queue", `
				SELECT `+nameOf+`, `+queueColumns+` FROM (
				    SELECT *, ROW_NUMBER() OVER (PARTITION BY pipeline_id ORDER BY id DESC) AS recency
				    FROM trigger_queue WHERE pipeline_id `+named+`
				) AS t WHERE recency <= ?2 ORDER BY id DESC`,
				append(names, rowLimit(queueLimit)), scanQueueRow, func(f *store.PipelineFacts, row store.QueueRow) { f.Queue = append(f.Queue, row) })
		},
		func() error {
			return perPipeline(ctx, r.db, facts, "recent runs", `
				SELECT `+nameOf+`, `+runColumns+` FROM (
				    SELECT *, ROW_NUMBER() OVER (PARTITION BY pipeline_id, job_name ORDER BY started_at DESC, rowid DESC) AS recency
				    FROM runs WHERE pipeline_id `+named+`
				) AS t WHERE recency <= ?2 ORDER BY recency`,
				append(names, rowLimit(historyLimit)), scanRunRow, func(f *store.PipelineFacts, run store.RunRow) {
					f.History[run.JobName] = append(f.History[run.JobName], run)
				})
		},
	} {
		err = read()
		if err != nil {
			return nil, err
		}
	}

	out := make(map[string]store.PipelineFacts, len(facts))
	for name, held := range facts {
		out[name] = *held
	}

	return out, nil
}

// perPipeline runs one Facts statement, whose rows lead with their pipeline's name, and hands each row to its pipeline's facts.
func perPipeline[T any](
	ctx context.Context, db executor, facts map[string]*store.PipelineFacts, what, query string, args []any,
	scan func(rowScanner) (T, error), add func(*store.PipelineFacts, T),
) error {
	_, err := collect(ctx, db, what, query, args, func(rows *sql.Rows) (struct{}, error) {
		var name string

		item, err := scan(withLeadingDest{rows: rows, extra: []any{&name}})
		if err != nil {
			return struct{}{}, err
		}

		if held := facts[name]; held != nil {
			add(held, item)
		}

		return struct{}{}, nil
	})

	return err
}
