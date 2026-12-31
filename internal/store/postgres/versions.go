package postgres

// Resource versions, in the three questions the pipeline asks about them:
// what a check last saw, what a job went green on (passed:), and what a job
// has already fanned out over (get: version: every).

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// RecordCheckedVersion upserts the latest observed version for a resource.
func (s *Store) RecordCheckedVersion(ctx context.Context, resourceName string, versionJSON store.VersionKey) error {
	return recordCheckedVersion(ctx, s.db, s.pipelineID, resourceName, versionJSON)
}

func recordCheckedVersion(ctx context.Context, db executor, pipelineID int64, resourceName string, versionJSON store.VersionKey) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO resources (pipeline_id, name, checked_version_json, checked_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (pipeline_id, name) DO UPDATE SET
			checked_version_json = excluded.checked_version_json,
			checked_at           = excluded.checked_at
	`, pipelineID, resourceName, versionJSON, now())
	if err != nil {
		return fmt.Errorf("could not record checked version for %q: %w", resourceName, err)
	}

	return nil
}

// CompareAndSetCheckedVersion is one statement either way. Under READ
// COMMITTED the guarded UPDATE re-reads a row a concurrent writer changed
// before deciding, so the comparison is against what is committed, not what
// this statement's snapshot saw.
func (s *Store) CompareAndSetCheckedVersion(ctx context.Context, swap store.CheckedSwap) (bool, error) {
	resourceName, expected, expectedFound, next := swap.Resource, swap.Expected, swap.ExpectedFound, swap.Next

	query := `UPDATE resources SET checked_version_json = $1, checked_at = $2
		WHERE pipeline_id = $3 AND name = $4 AND checked_version_json = $5`
	args := []any{next, now(), s.pipelineID, resourceName, expected}

	if !expectedFound {
		query = `INSERT INTO resources (pipeline_id, name, checked_version_json, checked_at)
			VALUES ($1, $2, $3, $4) ON CONFLICT (pipeline_id, name) DO UPDATE SET
				checked_version_json = excluded.checked_version_json, checked_at = excluded.checked_at
			WHERE resources.checked_version_json IS NULL`
		args = []any{s.pipelineID, resourceName, next, now()}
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

// LastChecked returns one resource's last-checked row.
func (s *Store) LastChecked(ctx context.Context, resourceName string) (store.CheckedResource, bool, error) {
	var (
		row       store.CheckedResource
		checkedAt time.Time
	)

	err := s.db.QueryRowContext(ctx,
		`SELECT name, checked_version_json, checked_at FROM resources WHERE pipeline_id = $1 AND name = $2 AND checked_version_json IS NOT NULL`,
		s.pipelineID, resourceName,
	).Scan(&row.Name, &row.Version, &checkedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.CheckedResource{}, false, nil
	}

	if err != nil {
		return store.CheckedResource{}, false, fmt.Errorf("could not read the checked version: %w", err)
	}

	row.CheckedAt = checkedAt.UTC()

	return row, true, nil
}

// CheckedResources lists every resource version the watcher has recorded.
func (s *Store) CheckedResources(ctx context.Context) ([]store.CheckedResource, error) {
	return collect(ctx, s.db, "resource checks",
		`SELECT name, checked_version_json, checked_at FROM resources
		 WHERE pipeline_id = $1 AND checked_version_json IS NOT NULL ORDER BY name`,
		[]any{s.pipelineID}, func(rows *sql.Rows) (store.CheckedResource, error) {
			var (
				row       store.CheckedResource
				checkedAt time.Time
			)

			err := rows.Scan(&row.Name, &row.Version, &checkedAt)
			row.CheckedAt = checkedAt.UTC()

			return row, err //nolint:wrapcheck // collect wraps with the thing being read
		})
}

// RecordCheckError files why a check failed, or clears the filing when the
// message is empty.
func (s *Store) RecordCheckError(ctx context.Context, resourceName, message string) error {
	if message == "" {
		_, err := s.db.ExecContext(ctx,
			`UPDATE resources SET check_error = NULL, check_failed_at = NULL WHERE pipeline_id = $1 AND name = $2 AND check_error IS NOT NULL`,
			s.pipelineID, resourceName,
		)
		if err != nil {
			return fmt.Errorf("could not clear the check error for %q: %w", resourceName, err)
		}

		return nil
	}

	_, err := s.db.ExecContext(ctx,
		`INSERT INTO resources (pipeline_id, name, check_error, check_failed_at)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (pipeline_id, name) DO UPDATE SET check_error = excluded.check_error, check_failed_at = excluded.check_failed_at`,
		s.pipelineID, resourceName, boundedError(message), now(),
	)
	if err != nil {
		return fmt.Errorf("could not record the check error for %q: %w", resourceName, err)
	}

	return nil
}

// CheckErrors is every resource this pipeline cannot currently check.
func (s *Store) CheckErrors(ctx context.Context) ([]store.CheckError, error) {
	return collect(ctx, s.db, "resource check errors",
		`SELECT name, check_error, check_failed_at FROM resources
		 WHERE pipeline_id = $1 AND check_error IS NOT NULL ORDER BY name`,
		[]any{s.pipelineID}, func(rows *sql.Rows) (store.CheckError, error) { return scanCheckError(rows) })
}

func scanCheckError(row rowScanner) (store.CheckError, error) {
	var (
		checkErr store.CheckError
		failedAt time.Time
	)

	err := row.Scan(&checkErr.Name, &checkErr.Message, &failedAt)
	checkErr.FailedAt = failedAt.UTC()

	return checkErr, err //nolint:wrapcheck // collect wraps with the thing being read
}

// RecordPassedVersion records that jobName completed successfully against
// this exact version of a resource.
func (s *Store) RecordPassedVersion(ctx context.Context, pass store.Pass) error {
	return s.RecordPassedVersions(ctx, []store.Pass{pass})
}

// RecordPassedVersions records every pass in one transaction, under one
// pipeline lock.
func (s *Store) RecordPassedVersions(ctx context.Context, passes []store.Pass) error {
	if len(passes) == 0 {
		return nil
	}

	jobs := make([]string, len(passes))
	resources := make([]string, len(passes))
	versions := make([]string, len(passes))
	builds := make([]string, len(passes))

	for i, pass := range passes {
		jobs[i], resources[i], versions[i], builds[i] = pass.JobName, pass.Resource, string(pass.Version), pass.BuildID
	}

	err := s.write(ctx, func(tx *sql.Tx) error {
		// ensureVersion for the whole batch: each unknown version takes its resource's next order, in the order the build named them.
		_, err := tx.ExecContext(ctx, `
			WITH named AS (
			    SELECT resource, version, MIN(position) AS position
			    FROM unnest($2::text[], $3::text[]) WITH ORDINALITY AS p(resource, version, position)
			    GROUP BY resource, version
			), fresh AS (
			    SELECT resource, version, position FROM named
			    WHERE NOT EXISTS (
			        SELECT 1 FROM resource_versions rv
			        WHERE rv.pipeline_id = $1 AND rv.resource_name = named.resource AND rv.version_json = named.version
			    )
			)
			INSERT INTO resource_versions (pipeline_id, resource_name, version_json, check_order, from_check)
			SELECT $1::bigint, resource, version,
			       (SELECT COALESCE(MAX(check_order), 0) FROM resource_versions
			        WHERE pipeline_id = $1 AND resource_name = fresh.resource)
			       + ROW_NUMBER() OVER (PARTITION BY resource ORDER BY position),
			       FALSE
			FROM fresh
			ON CONFLICT (pipeline_id, resource_name, version_json) DO NOTHING
		`, s.pipelineID, resources, versions)
		if err != nil {
			return err //nolint:wrapcheck // wrapped below with the job
		}

		// DISTINCT ON keeps the last of a pass named twice, as one upsert after another did; Postgres refuses to update one row twice in a statement.
		_, err = tx.ExecContext(ctx, `
			INSERT INTO job_versions (pipeline_id, job_name, resource_name, version_json, recorded_at, build_id)
			SELECT DISTINCT ON (job, resource, version) $1::bigint, job, resource, version, $6::timestamptz, build
			FROM unnest($2::text[], $3::text[], $4::text[], $5::text[]) WITH ORDINALITY AS p(job, resource, version, build, position)
			ORDER BY job, resource, version, position DESC
			ON CONFLICT (pipeline_id, job_name, resource_name, version_json)
			DO UPDATE SET build_id = excluded.build_id, recorded_at = excluded.recorded_at
		`, s.pipelineID, jobs, resources, versions, builds, now())

		return err //nolint:wrapcheck // wrapped below with the job
	})
	if err != nil {
		return fmt.Errorf("could not record a passed version for job %q: %w", passes[0].JobName, err)
	}

	return nil
}

// PassedVersions lists the resource versions a job has recorded as green.
func (s *Store) PassedVersions(ctx context.Context, jobName string, limit int) ([]store.PassedVersion, error) {
	return collect(ctx, s.db, "job versions", `
		SELECT jv.resource_name, jv.version_json, jv.recorded_at, rv.metadata
		FROM job_versions jv
		JOIN resource_versions rv ON rv.pipeline_id = jv.pipeline_id
		    AND rv.resource_name = jv.resource_name AND rv.version_json = jv.version_json
		WHERE jv.pipeline_id = $1 AND jv.job_name = $2
		ORDER BY jv.recorded_at DESC, jv.seq DESC LIMIT $3
	`, []any{s.pipelineID, jobName, rowLimit(limit)}, func(rows *sql.Rows) (store.PassedVersion, error) {
		var (
			row        store.PassedVersion
			recordedAt time.Time
		)

		err := rows.Scan(&row.Resource, &row.Version, &recordedAt, &row.Metadata)
		row.RecordedAt = recordedAt.UTC()

		return row, err //nolint:wrapcheck // collect wraps with the thing being read
	})
}

// HasPassedVersionSet reports whether jobName has one build in which EVERY
// (resource, version) pair in want was green at the same time. Rows with no
// build id can never satisfy it; an empty want is vacuously true.
func (s *Store) HasPassedVersionSet(ctx context.Context, jobName string, want map[string]store.VersionKey) (bool, error) {
	if len(want) == 0 {
		return true, nil
	}

	resources := make([]string, 0, len(want))
	versions := make([]string, 0, len(want))

	for resourceName, versionJSON := range want {
		resources = append(resources, resourceName)
		versions = append(versions, string(versionJSON))
	}

	var found bool

	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM job_versions
		    WHERE pipeline_id = $1 AND job_name = $2 AND build_id <> ''
		      AND (resource_name, version_json) IN (SELECT * FROM unnest($3::text[], $4::text[]))
		    GROUP BY build_id
		    HAVING COUNT(DISTINCT resource_name) = $5
		)
	`, s.pipelineID, jobName, resources, versions, len(want)).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("could not check passed versions for job %q: %w", jobName, err)
	}

	return found, nil
}

// ConsumedMark is how far a job has fanned out over a resource; zero means
// nothing taken.
func (s *Store) ConsumedMark(ctx context.Context, jobName, resourceName string) (int64, error) {
	var mark int64

	err := s.db.QueryRowContext(ctx,
		`SELECT check_order FROM job_version_cursor
		 WHERE pipeline_id = $1 AND job_name = $2 AND resource_name = $3`,
		s.pipelineID, jobName, resourceName).Scan(&mark)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}

	if err != nil {
		return 0, fmt.Errorf("could not read the cursor for job %q: %w", jobName, err)
	}

	return mark, nil
}

// RecordConsumedMark advances a job's cursor to include order, only ever
// forward.
func (s *Store) RecordConsumedMark(ctx context.Context, jobName, resourceName string, order int64) error {
	if order <= 0 {
		return nil
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO job_version_cursor (pipeline_id, job_name, resource_name, check_order)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (pipeline_id, job_name, resource_name)
		DO UPDATE SET check_order = GREATEST(job_version_cursor.check_order, excluded.check_order)
	`, s.pipelineID, jobName, resourceName, order)
	if err != nil {
		return fmt.Errorf("could not record the cursor for job %q: %w", jobName, err)
	}

	return nil
}

// RecordRunInput remembers that a run was created with this version, bound
// under this get.
func (s *Store) RecordRunInput(ctx context.Context, runID string, inputs ...store.RunInput) error {
	if len(inputs) == 0 {
		return nil
	}

	rows, err := json.Marshal(inputs)
	if err != nil {
		return fmt.Errorf("could not record the inputs of run %q: %w", runID, err)
	}

	var result sql.Result = driver.RowsAffected(0)

	// Under the pipeline's lock: a prune between the join and the insert would leave the row referencing a version that is gone.
	err = s.write(ctx, func(tx *sql.Tx) error {
		var err error

		result, err = tx.ExecContext(ctx, `
			INSERT INTO run_inputs (run_id, input_name, resource_name, version_json)
			SELECT $1, e ->> 'input', e ->> 'resource', e ->> 'version' FROM jsonb_array_elements($2::jsonb) AS e
			WHERE EXISTS (SELECT 1 FROM runs WHERE id = $1 AND pipeline_id = $3)
			ON CONFLICT (run_id, input_name) DO NOTHING
		`, runID, string(rows), s.pipelineID)
		if err != nil {
			return err //nolint:wrapcheck // wrapped below with the run
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO job_built_versions (pipeline_id, job_name, resource_name, version_json)
			SELECT DISTINCT r.pipeline_id, r.job_name, i.resource_name, i.version_json FROM run_inputs i JOIN runs r ON r.id = i.run_id
			JOIN resource_versions v ON v.pipeline_id = r.pipeline_id AND v.resource_name = i.resource_name AND v.version_json = i.version_json
			WHERE i.run_id = $1 AND r.pipeline_id = $2
			ON CONFLICT (pipeline_id, job_name, resource_name, version_json) DO NOTHING
		`, runID, s.pipelineID)

		return err //nolint:wrapcheck // wrapped below with the run
	})
	if err != nil {
		return fmt.Errorf("could not record the inputs of run %q: %w", runID, err)
	}

	return s.requireRun(ctx, result, runID)
}

// JobBuiltVersion reports whether a run of the job took this version of the resource, whether or not the run is still kept; run_inputs answers for a version no history holds.
func (s *Store) JobBuiltVersion(ctx context.Context, jobName, resourceName string, version store.VersionKey) (bool, error) {
	var built bool

	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM run_inputs i JOIN runs r ON r.id = i.run_id
			WHERE i.resource_name = $1 AND i.version_json = $2 AND r.pipeline_id = $3 AND r.job_name = $4
		) OR EXISTS (
			SELECT 1 FROM job_built_versions
			WHERE resource_name = $1 AND version_json = $2 AND pipeline_id = $3 AND job_name = $4
		)
	`, resourceName, version, s.pipelineID, jobName).Scan(&built)
	if err != nil {
		return false, fmt.Errorf("could not read whether job %q built a version of %q: %w", jobName, resourceName, err)
	}

	return built, nil
}

// RunInputs reports the versions a run was created with.
func (s *Store) RunInputs(ctx context.Context, runID string) ([]store.RunInput, error) {
	return collect(ctx, s.db, "the inputs of run "+runID, `
		SELECT i.input_name, i.resource_name, i.version_json FROM run_inputs i
		JOIN runs r ON r.id = i.run_id
		WHERE i.run_id = $1 AND r.pipeline_id = $2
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

	return collect(ctx, s.db, "the runs of resource "+resourceName, `
		SELECT i.version_json, `+runColumnsR+`
		FROM (SELECT DISTINCT run_id, version_json FROM run_inputs
		      WHERE resource_name = $1 AND version_json = ANY($3::text[])) i
		JOIN runs r ON r.id = i.run_id
		WHERE r.pipeline_id = $2
		ORDER BY r.started_at DESC, r.seq DESC
	`, []any{resourceName, s.pipelineID, textArray(versions)}, func(rows *sql.Rows) (store.VersionRun, error) {
		var one store.VersionRun

		run, err := scanRunRow(withLeadingDest{rows: rows, extra: []any{&one.Version}})
		one.Run = run

		return one, err
	})
}

// ResourceConfiguredAt is zero for a resource nothing filed, and for a row filed before the column was kept.
func (s *Store) ResourceConfiguredAt(ctx context.Context, resourceName string) (time.Time, error) {
	var filedAt sql.NullTime

	err := s.db.QueryRowContext(ctx,
		`SELECT filed_at FROM resources WHERE pipeline_id = $1 AND name = $2`,
		s.pipelineID, resourceName).Scan(&filedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}

	if err != nil {
		return time.Time{}, fmt.Errorf("could not read when %q was configured: %w", resourceName, err)
	}

	return filedAt.Time.UTC(), nil
}

// RecordResourceConfigs reads each filed hash before it writes, so it takes the pipeline lock, as every read-then-write here does.
func (s *Store) RecordResourceConfigs(ctx context.Context, configs map[string]string) ([]string, error) {
	var reset []string

	err := s.write(ctx, func(tx *sql.Tx) error {
		reset = nil

		for _, name := range slices.Sorted(maps.Keys(configs)) {
			changed, err := fileResourceConfig(ctx, tx, s.pipelineID, name, configs[name])
			if err != nil {
				return err
			}

			if changed {
				reset = append(reset, name)
			}
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("could not file resource configurations: %w", err)
	}

	return reset, nil
}

func fileResourceConfig(ctx context.Context, tx *sql.Tx, pipelineID int64, name, hash string) (bool, error) {
	var filed sql.NullString

	err := tx.QueryRowContext(ctx,
		`SELECT config_hash FROM resources WHERE pipeline_id = $1 AND name = $2`,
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
			`DELETE FROM resource_versions WHERE pipeline_id = $1 AND resource_name = $2`,
			`UPDATE resources SET checked_version_json = NULL, checked_at = NULL, check_error = NULL, check_failed_at = NULL WHERE pipeline_id = $1 AND name = $2`,
			`DELETE FROM job_version_cursor WHERE pipeline_id = $1 AND resource_name = $2`,
		} {
			_, err = tx.ExecContext(ctx, statement, pipelineID, name)
			if err != nil {
				return false, fmt.Errorf("could not reset the history of %q: %w", name, err)
			}
		}
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO resources (pipeline_id, name, config_hash, filed_at) VALUES ($1, $2, $3, now())
		ON CONFLICT (pipeline_id, name) DO UPDATE SET config_hash = excluded.config_hash, filed_at = excluded.filed_at
	`, pipelineID, name, hash)
	if err != nil {
		return false, fmt.Errorf("could not file the configuration of %q: %w", name, err)
	}

	return filed.Valid, nil
}
