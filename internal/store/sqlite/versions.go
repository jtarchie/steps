package sqlite

// Resource versions, in the three different questions the pipeline asks about
// them: what a check last saw, what a job went green on (passed:), and what a
// job has already fanned out over (get: version: every).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// RecordCheckedVersion upserts the latest observed version JSON for
// resourceName, independent of whether any job triggered by the change
// succeeds — version-checking and build outcomes are tracked separately,
// mirroring how job_runs only ever records succeeded chains.
func (s *Store) RecordCheckedVersion(ctx context.Context, resourceName string, versionJSON store.VersionKey) error {
	return recordCheckedVersion(ctx, s.db, s.pipelineID, resourceName, versionJSON)
}

func recordCheckedVersion(ctx context.Context, db executor, pipelineID int64, resourceName string, versionJSON store.VersionKey) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO resources (pipeline_id, name, checked_version_json, checked_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(pipeline_id, name) DO UPDATE SET
			checked_version_json = excluded.checked_version_json,
			checked_at           = excluded.checked_at
	`, pipelineID, resourceName, versionJSON, nowNano())
	if err != nil {
		return fmt.Errorf("could not record checked version for %q: %w", resourceName, err)
	}

	return nil
}

// CompareAndSetCheckedVersion is one statement either way, so nothing lands between the comparison and the write: an UPDATE guarded by the expected value, or an upsert that does nothing if a version appeared.
func (s *Store) CompareAndSetCheckedVersion(ctx context.Context, swap store.CheckedSwap) (bool, error) {
	resourceName, expected, expectedFound, next := swap.Resource, swap.Expected, swap.ExpectedFound, swap.Next

	query := `UPDATE resources SET checked_version_json = ?, checked_at = ?
		WHERE pipeline_id = ? AND name = ? AND checked_version_json = ?`
	args := []any{next, nowNano(), s.pipelineID, resourceName, expected}

	if !expectedFound {
		query = `INSERT INTO resources (pipeline_id, name, checked_version_json, checked_at)
			VALUES (?, ?, ?, ?) ON CONFLICT (pipeline_id, name) DO UPDATE SET
				checked_version_json = excluded.checked_version_json, checked_at = excluded.checked_at
			WHERE resources.checked_version_json IS NULL`
		args = []any{s.pipelineID, resourceName, next, nowNano()}
	}

	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("could not advance checked version for %q: %w", resourceName, err)
	}

	changed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("could not advance checked version for %q: %w", resourceName, err)
	}

	return changed > 0, nil
}

// LastChecked returns one resource's last-checked row, with found=false when
// nothing has checked it yet — the single-resource counterpart to
// CheckedResources, for a caller that wants one row rather than every
// resource's just to look one up.
//
// The version JSON on it is the check cursor: what the next check is handed to
// say "anything after this", and still the resource's current version when a
// check reports nothing new.
func (s *Store) LastChecked(ctx context.Context, resourceName string) (store.CheckedResource, bool, error) {
	var (
		row       store.CheckedResource
		checkedAt string
	)

	err := s.reads.QueryRowContext(ctx,
		`SELECT name, checked_version_json, checked_at FROM resources WHERE pipeline_id = ? AND name = ? AND checked_version_json IS NOT NULL`,
		s.pipelineID, resourceName,
	).Scan(&row.Name, &row.Version, &checkedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.CheckedResource{}, false, nil
	}

	if err != nil {
		return store.CheckedResource{}, false, fmt.Errorf("could not read the checked version: %w", err)
	}

	row.CheckedAt = parseTimestamp(checkedAt)

	return row, true, nil
}

// CheckedResources lists every resource version the watcher has recorded.
func (s *Store) CheckedResources(ctx context.Context) ([]store.CheckedResource, error) {
	return collect(ctx, s.reads, "resource checks",
		`SELECT name, checked_version_json, checked_at FROM resources
		 WHERE pipeline_id = ? AND checked_version_json IS NOT NULL ORDER BY name`,
		[]any{s.pipelineID}, func(rows *sql.Rows) (store.CheckedResource, error) {
			var (
				row       store.CheckedResource
				checkedAt string
			)

			err := rows.Scan(&row.Name, &row.Version, &checkedAt)
			row.CheckedAt = parseTimestamp(checkedAt)

			return row, err //nolint:wrapcheck // collect wraps with the thing being read
		})
}

// RecordCheckError files why a check failed, or clears the filing when the
// message is empty.
//
// The clear runs once per resource per poll for the whole life of a healthy
// pipeline and matches nothing almost every time, which is cheap: a DELETE
// opens a write transaction either way — an EXISTS guard in front of it would
// not change that — and one that dirties no page commits without appending a
// WAL frame the live stream has to read.
func (s *Store) RecordCheckError(ctx context.Context, resourceName, message string) error {
	if message == "" {
		_, err := s.db.ExecContext(ctx,
			`UPDATE resources SET check_error = NULL, check_failed_at = NULL WHERE pipeline_id = ? AND name = ? AND check_error IS NOT NULL`,
			s.pipelineID, resourceName,
		)
		if err != nil {
			return fmt.Errorf("could not clear the check error for %q: %w", resourceName, err)
		}

		return nil
	}

	_, err := s.db.ExecContext(ctx,
		`INSERT INTO resources (pipeline_id, name, check_error, check_failed_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT (pipeline_id, name) DO UPDATE SET check_error = excluded.check_error, check_failed_at = excluded.check_failed_at`,
		s.pipelineID, resourceName, store.BoundedError(message), nowNano(),
	)
	if err != nil {
		return fmt.Errorf("could not record the check error for %q: %w", resourceName, err)
	}

	return nil
}

// CheckErrors is every resource this pipeline cannot currently check.
func (s *Store) CheckErrors(ctx context.Context) ([]store.CheckError, error) {
	return collect(ctx, s.reads, "resource check errors",
		`SELECT name, check_error, check_failed_at FROM resources
		 WHERE pipeline_id = ? AND check_error IS NOT NULL ORDER BY name`,
		[]any{s.pipelineID}, func(rows *sql.Rows) (store.CheckError, error) { return scanCheckError(rows) })
}

func scanCheckError(row rowScanner) (store.CheckError, error) {
	var (
		checkErr store.CheckError
		failedAt string
	)

	err := row.Scan(&checkErr.Name, &checkErr.Message, &failedAt)
	checkErr.FailedAt = parseTimestamp(failedAt)

	return checkErr, err //nolint:wrapcheck // collect wraps with the thing being read
}

// RecordPassedVersion records that jobName completed successfully against this
// exact version of a resource. It is what a downstream job's passed: reads.
func (s *Store) RecordPassedVersion(ctx context.Context, pass store.Pass) error {
	return s.RecordPassedVersions(ctx, []store.Pass{pass})
}

// RecordPassedVersions records every pass in one transaction.
func (s *Store) RecordPassedVersions(ctx context.Context, passes []store.Pass) error {
	if len(passes) == 0 {
		return nil
	}

	jobName := passes[0].JobName

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not record a passed version for job %q: %w", jobName, err)
	}

	defer func() { _ = tx.Rollback() }()

	for _, pass := range passes {
		// The version has to exist in history before anything may reference
		// it. A `steps run` resolves its own versions and never goes near the
		// poller, so this is the path by which a manually-run job's versions
		// enter history at all.
		err = ensureVersion(ctx, tx, s.pipelineID, pass.Resource, pass.Version)
		if err != nil {
			return err
		}

		// On conflict the build_id is UPDATED rather than left alone:
		// re-running a job against versions it has already passed should
		// refresh which build vouches for them, or the row would keep pointing
		// at the oldest build that saw it and a newer coherent set would be
		// invisible.
		_, err = tx.ExecContext(ctx, `
			INSERT INTO job_versions (pipeline_id, job_name, resource_name, version_json, recorded_at, build_id)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (pipeline_id, job_name, resource_name, version_json)
			DO UPDATE SET build_id = excluded.build_id, recorded_at = excluded.recorded_at
		`, s.pipelineID, pass.JobName, pass.Resource, pass.Version, nowNano(), pass.BuildID)
		if err != nil {
			return fmt.Errorf("could not record a passed version for job %q: %w", pass.JobName, err)
		}
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("could not record a passed version for job %q: %w", jobName, err)
	}

	return nil
}

// PassedVersions lists the resource versions a job has recorded as green —
// what a downstream passed: constraint is satisfied by.
func (s *Store) PassedVersions(ctx context.Context, jobName string, limit int) ([]store.PassedVersion, error) {
	return collect(ctx, s.reads, "job versions", `
		SELECT jv.resource_name, jv.version_json, jv.recorded_at, rv.metadata
		FROM job_versions jv
		JOIN resource_versions rv ON rv.pipeline_id = jv.pipeline_id
		    AND rv.resource_name = jv.resource_name AND rv.version_json = jv.version_json
		WHERE jv.pipeline_id = ? AND jv.job_name = ?
		ORDER BY jv.recorded_at DESC, jv.rowid DESC LIMIT ?
	`, []any{s.pipelineID, jobName, rowLimit(limit)}, func(rows *sql.Rows) (store.PassedVersion, error) {
		var (
			row        store.PassedVersion
			recordedAt string
		)

		err := rows.Scan(&row.Resource, &row.Version, &recordedAt, &row.Metadata)
		row.RecordedAt = parseTimestamp(recordedAt)

		return row, err //nolint:wrapcheck // collect wraps with the thing being read
	})
}

// HasPassedVersionSet reports whether jobName has one build in which EVERY
// (resource, version) pair in want was green at the same time.
//
// This is the correlated question, and the difference from asking per-resource
// is the whole point. Two versions that each passed upstream in different
// builds have never been proven to work TOGETHER, and a downstream fan-in that
// accepts them is running a combination nothing validated. Concourse resolves
// passed: across a whole plan at once for this reason; see docs/conformance.md.
// The per-resource form is deliberately not kept alongside — an available
// answer to the wrong question is how the bug comes back.
//
// Rows written before build_id existed carry ” and are excluded, so they can
// never satisfy a correlated match. Conservative on purpose: passed: is a gate.
//
// An empty want is vacuously true — there is no constraint to satisfy.
func (s *Store) HasPassedVersionSet(ctx context.Context, jobName string, want map[string]store.VersionKey) (bool, error) {
	if len(want) == 0 {
		return true, nil
	}

	// One OR-group per wanted pair, then a GROUP BY that demands a single
	// build_id matched all of them. COUNT(DISTINCT resource_name) rather than
	// COUNT(*) so a resource appearing twice under one build cannot stand in
	// for a resource that is missing.
	clauses := make([]string, 0, len(want))
	args := []any{s.pipelineID, jobName}

	for resourceName, versionJSON := range want {
		clauses = append(clauses, "(resource_name = ? AND version_json = ?)")
		args = append(args, resourceName, versionJSON)
	}

	args = append(args, len(want))

	query := `
		SELECT 1 FROM job_versions
		WHERE pipeline_id = ? AND job_name = ? AND build_id <> ''
		  AND (` + strings.Join(clauses, " OR ") + `)
		GROUP BY build_id
		HAVING COUNT(DISTINCT resource_name) = ?
		LIMIT 1`

	var found int

	err := s.reads.QueryRowContext(ctx, query, args...).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("could not check passed versions for job %q: %w", jobName, err)
	}

	return true, nil
}

// ConsumedMark is how far a job has fanned out over a resource: the highest
// check_order it has taken. Zero means it has taken nothing, and since
// check_order starts at 1 that reads as "everything is still to do".
func (s *Store) ConsumedMark(ctx context.Context, jobName, resourceName string) (int64, error) {
	var mark sql.NullInt64

	err := s.reads.QueryRowContext(ctx,
		`SELECT check_order FROM job_version_cursor
		 WHERE pipeline_id = ? AND job_name = ? AND resource_name = ?`,
		s.pipelineID, jobName, resourceName).Scan(&mark)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}

	if err != nil {
		return 0, fmt.Errorf("could not read the cursor for job %q: %w", jobName, err)
	}

	return mark.Int64, nil
}

// RecordConsumedMark advances a job's cursor to include order.
//
// Only ever forward. A run that takes an older version than one already taken
// -- a backfill reaching a job that has moved past it -- must not rewind the
// mark and offer everything in between a second time.
//
// No pruning and no cap, which is the point of a mark: there are no members
// to forget, so it cannot develop the holes a capped set does. See the table
// comment in schema.go.
func (s *Store) RecordConsumedMark(ctx context.Context, jobName, resourceName string, order int64) error {
	if order <= 0 {
		return nil
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO job_version_cursor (pipeline_id, job_name, resource_name, check_order)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (pipeline_id, job_name, resource_name)
		DO UPDATE SET check_order = MAX(check_order, excluded.check_order)
	`, s.pipelineID, jobName, resourceName, order)
	if err != nil {
		return fmt.Errorf("could not record the cursor for job %q: %w", jobName, err)
	}

	return nil
}

// RecordRunInput remembers that a run was created with this version, bound
// under this get — every get of the run, which is what a resume rebuilds it
// against. See the run_inputs DDL for why the cursor cannot answer it. A run
// is created once, so a second record of the same get is the same row.
func (s *Store) RecordRunInput(ctx context.Context, runID string, inputs ...store.RunInput) error {
	if len(inputs) == 0 {
		return nil
	}

	rows, err := json.Marshal(inputs)
	if err != nil {
		return fmt.Errorf("could not record the inputs of run %q: %w", runID, err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not record the inputs of run %q: %w", runID, err)
	}

	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx, `
		INSERT INTO run_inputs (run_id, input_name, resource_name, version_json)
		SELECT ?, value ->> 'input', value ->> 'resource', value ->> 'version' FROM json_each(?)
		WHERE EXISTS (SELECT 1 FROM runs WHERE id = ? AND pipeline_id = ?)
		ON CONFLICT (run_id, input_name) DO NOTHING
	`, runID, string(rows), runID, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not record the inputs of run %q: %w", runID, err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO job_built_versions (pipeline_id, job_name, resource_name, version_json)
		SELECT DISTINCT r.pipeline_id, r.job_name, i.resource_name, i.version_json FROM run_inputs i JOIN runs r ON r.id = i.run_id
		JOIN resource_versions v ON v.pipeline_id = r.pipeline_id AND v.resource_name = i.resource_name AND v.version_json = i.version_json
		WHERE i.run_id = ? AND r.pipeline_id = ?
		ON CONFLICT (pipeline_id, job_name, resource_name, version_json) DO NOTHING
	`, runID, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not record what run %q built: %w", runID, err)
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("could not record the inputs of run %q: %w", runID, err)
	}

	return s.requireRun(ctx, result, runID)
}

// JobBuiltVersion reports whether a run of the job took this version of the resource, whether or not the run is still kept; run_inputs answers for a version no history holds.
func (s *Store) JobBuiltVersion(ctx context.Context, jobName, resourceName string, version store.VersionKey) (bool, error) {
	var built bool

	err := s.reads.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM run_inputs i JOIN runs r ON r.id = i.run_id
			WHERE i.resource_name = ? AND i.version_json = ? AND r.pipeline_id = ? AND r.job_name = ?
		) OR EXISTS (
			SELECT 1 FROM job_built_versions
			WHERE resource_name = ? AND version_json = ? AND pipeline_id = ? AND job_name = ?
		)
	`, resourceName, version, s.pipelineID, jobName, resourceName, version, s.pipelineID, jobName).Scan(&built)
	if err != nil {
		return false, fmt.Errorf("could not read whether job %q built a version of %q: %w", jobName, resourceName, err)
	}

	return built, nil
}

// RunInputs reports the versions a run was created with.
//
// Joined to runs for the pipeline, which run_inputs has no column of its own
// for — the same shape as CompletedRunSteps, and for the same reason.
func (s *Store) RunInputs(ctx context.Context, runID string) ([]store.RunInput, error) {
	return collect(ctx, s.reads, "the inputs of run "+runID, `
		SELECT i.input_name, i.resource_name, i.version_json FROM run_inputs i
		JOIN runs r ON r.id = i.run_id
		WHERE i.run_id = ? AND r.pipeline_id = ?
	`, []any{runID, s.pipelineID}, func(rows *sql.Rows) (store.RunInput, error) {
		var one store.RunInput

		return one, rows.Scan(&one.Input, &one.Resource, &one.Version)
	})
}

// VersionRuns reports every run that took one of these versions of this
// resource as an input, newest first. DISTINCT because two gets of one
// resource in a run may bind the same version, and that is one run of it, not
// two.
func (s *Store) VersionRuns(ctx context.Context, resourceName string, versions []store.VersionKey) ([]store.VersionRun, error) {
	if len(versions) == 0 {
		return nil, nil
	}

	return collect(ctx, s.reads, "the runs of resource "+resourceName, `
		SELECT i.version_json, `+runColumnsR+`
		FROM (SELECT DISTINCT run_id, version_json FROM run_inputs
		      WHERE resource_name = ? AND version_json IN (SELECT value FROM json_each(?))) i
		JOIN runs r ON r.id = i.run_id
		WHERE r.pipeline_id = ?
		ORDER BY r.started_at DESC, r.rowid DESC
	`, []any{resourceName, jsonList(versions), s.pipelineID}, scanVersionRun)
}

func scanVersionRun(rows *sql.Rows) (store.VersionRun, error) {
	var one store.VersionRun

	run, err := scanRunRow(withLeadingDest{rows: rows, extra: []any{&one.Version}})
	one.Run = run

	return one, err
}

// ResourceConfiguredAt is zero for a resource nothing filed, and for a row filed before the column was kept.
func (s *Store) ResourceConfiguredAt(ctx context.Context, resourceName string) (time.Time, error) {
	var filedAt sql.NullString

	err := s.reads.QueryRowContext(ctx,
		`SELECT filed_at FROM resources WHERE pipeline_id = ? AND name = ?`,
		s.pipelineID, resourceName).Scan(&filedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}

	if err != nil {
		return time.Time{}, fmt.Errorf("could not read when %q was configured: %w", resourceName, err)
	}

	return parseTimestamp(filedAt.String), nil
}

// RecordResourceConfigs is one transaction, so a configuration is never filed without its old history gone, nor the reverse. Deleting resource_versions cascades to job_versions and webhook_deliveries.
func (s *Store) RecordResourceConfigs(ctx context.Context, configs map[string]string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("could not file resource configurations: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	var reset []string

	for _, name := range slices.Sorted(maps.Keys(configs)) {
		changed, err := fileResourceConfig(ctx, tx, s.pipelineID, name, configs[name])
		if err != nil {
			return nil, err
		}

		if changed {
			reset = append(reset, name)
		}
	}

	err = tx.Commit()
	if err != nil {
		return nil, fmt.Errorf("could not file resource configurations: %w", err)
	}

	return reset, nil
}

func fileResourceConfig(ctx context.Context, tx *sql.Tx, pipelineID int64, name, hash string) (bool, error) {
	var filed sql.NullString

	err := tx.QueryRowContext(ctx,
		`SELECT config_hash FROM resources WHERE pipeline_id = ? AND name = ?`,
		pipelineID, name).Scan(&filed)

	switch {
	// A row with no hash is a resource something was recorded under before any configuration was filed: a first filing, which adopts what it finds.
	case errors.Is(err, sql.ErrNoRows), err == nil && !filed.Valid:
	case err != nil:
		return false, fmt.Errorf("could not read the configuration of %q: %w", name, err)
	case filed.String == hash:
		return false, nil
	default:
		for _, statement := range []string{
			`DELETE FROM resource_versions WHERE pipeline_id = ? AND resource_name = ?`,
			`UPDATE resources SET checked_version_json = NULL, checked_at = NULL, check_error = NULL, check_failed_at = NULL WHERE pipeline_id = ? AND name = ?`,
			`DELETE FROM job_version_cursor WHERE pipeline_id = ? AND resource_name = ?`,
		} {
			_, err = tx.ExecContext(ctx, statement, pipelineID, name)
			if err != nil {
				return false, fmt.Errorf("could not reset the history of %q: %w", name, err)
			}
		}
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO resources (pipeline_id, name, config_hash, filed_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (pipeline_id, name) DO UPDATE SET config_hash = excluded.config_hash, filed_at = excluded.filed_at
	`, pipelineID, name, hash, nowNano())
	if err != nil {
		return false, fmt.Errorf("could not file the configuration of %q: %w", name, err)
	}

	return filed.Valid, nil
}
