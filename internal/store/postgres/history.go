package postgres

// resource_versions: every version steps has seen of a resource, in the order
// it saw them. The semantics — what check_order means, why a run-filed row is
// re-ordered when a check first reports it, why the prune never reaches the
// reported window — are the sqlite driver's (internal/store/sqlite/history.go).

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jtarchie/steps/internal/store"
)

// RecordVersions files what a check reported, assigning each new version the
// next check_order, and prunes beyond the cap. It returns how many versions
// were new to check-history.
func (s *Store) RecordVersions(ctx context.Context, resourceName string, versions []map[string]any, limit int) (int, error) {
	if len(versions) == 0 {
		return 0, nil
	}

	limit, bounded := store.VersionCap(limit)

	encoded, err := store.EncodeVersions(versions)
	if err != nil {
		return 0, fmt.Errorf("could not record versions for %q: %w", resourceName, err)
	}

	var added int

	err = s.write(ctx, func(tx *sql.Tx) error {
		added, err = insertNewVersions(ctx, tx, s.pipelineID, resourceName, encoded)
		if err != nil {
			return err
		}

		if !bounded {
			return nil
		}

		return pruneVersions(ctx, tx, s.pipelineID, resourceName, limit, encoded, s.heldPins())
	})
	if err != nil {
		return 0, fmt.Errorf("could not record versions for %q: %w", resourceName, err)
	}

	return added, nil
}

// BackfillVersions numbers the leading unfiled versions down from the resource's lowest order, as the sqlite driver's does. The MIN is a read before a write, so it holds the pipeline lock.
func (s *Store) BackfillVersions(ctx context.Context, resourceName string, versions []map[string]any) (int, error) {
	if len(versions) == 0 {
		return 0, nil
	}

	encoded, err := store.EncodeVersions(versions)
	if err != nil {
		return 0, fmt.Errorf("could not backfill versions for %q: %w", resourceName, err)
	}

	var added int64

	err = s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			WITH reported AS (
			    SELECT DISTINCT ON (version) version, position
			    FROM unnest($3::text[]) WITH ORDINALITY AS r(version, position)
			    ORDER BY version, position
			), cutoff AS (
			    SELECT COALESCE(MIN(reported.position), (SELECT MAX(position) + 1 FROM reported)) AS position FROM reported
			    WHERE EXISTS (
			        SELECT 1 FROM resource_versions rv
			        WHERE rv.pipeline_id = $1 AND rv.resource_name = $2 AND rv.version_json = reported.version
			    )
			)
			INSERT INTO resource_versions (pipeline_id, resource_name, version_json, check_order, from_check)
			SELECT $1::bigint, $2::text, version,
			       (SELECT COALESCE(MIN(check_order), 1) FROM resource_versions
			        WHERE pipeline_id = $1 AND resource_name = $2)
			       - ((SELECT position FROM cutoff) - position),
			       TRUE
			FROM reported
			WHERE position < (SELECT position FROM cutoff)
		`, s.pipelineID, resourceName, textArray(encoded))
		if err != nil {
			return err //nolint:wrapcheck // wrapped below with the resource
		}

		added, err = result.RowsAffected()

		return err //nolint:wrapcheck // wrapped below with the resource
	})
	if err != nil {
		return 0, fmt.Errorf("could not backfill versions for %q: %w", resourceName, describe(err))
	}

	return int(added), nil
}

// insertNewVersions files the versions check-history does not hold, each
// taking the next check_order in report order, and reports how many.
//
// One statement for the whole report rather than one per version: a check
// re-reports its whole window every poll, and over a network a round trip per
// version is a thousand of them a poll for nothing. ROW_NUMBER over the rows
// that WILL change numbers only those, as the sqlite driver's statement does,
// so the order neither advances nor gaps on a steady poll. DISTINCT ON keeps
// a version reported twice from being two rows of one upsert, which Postgres
// refuses.
//
// The MAX it numbers from is a read before a write, which is why every
// caller holds the pipeline lock (see write).
func insertNewVersions(ctx context.Context, tx *sql.Tx, pipelineID int64, resourceName string, encoded []store.VersionKey) (int, error) {
	result, err := tx.ExecContext(ctx, `
		WITH reported AS (
		    SELECT DISTINCT ON (version) version, position
		    FROM unnest($3::text[]) WITH ORDINALITY AS r(version, position)
		    ORDER BY version, position
		), fresh AS (
		    SELECT version, position FROM reported
		    WHERE NOT EXISTS (
		        SELECT 1 FROM resource_versions rv
		        WHERE rv.pipeline_id = $1 AND rv.resource_name = $2
		          AND rv.version_json = reported.version AND rv.from_check
		    )
		)
		INSERT INTO resource_versions (pipeline_id, resource_name, version_json, check_order, from_check)
		SELECT $1::bigint, $2::text, version,
		       (SELECT COALESCE(MAX(check_order), 0) FROM resource_versions
		        WHERE pipeline_id = $1 AND resource_name = $2)
		       + ROW_NUMBER() OVER (ORDER BY position),
		       TRUE
		FROM fresh
		ON CONFLICT (pipeline_id, resource_name, version_json)
		DO UPDATE SET from_check = TRUE, check_order = excluded.check_order
		WHERE resource_versions.from_check = FALSE
	`, pipelineID, resourceName, textArray(encoded))
	if err != nil {
		return 0, fmt.Errorf("could not record versions for %q: %w", resourceName, err)
	}

	changed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("could not record versions for %q: %w", resourceName, err)
	}

	return int(changed), nil
}

// pruneVersions drops the oldest versions beyond the cap, never one a pin names (pinnedVersions) or a kept run's inputs name (a rerun builds exactly those, and run_history: bounds them), never one at or
// above the lowest order the check just reported — the floor is a subquery,
// so it is one statement under the lock rather than two. Every caller has
// just filed the report, so the COALESCE's arm is never reached.
func pruneVersions(
	ctx context.Context, tx *sql.Tx, pipelineID int64, resourceName string, limit int, reported []store.VersionKey, held []store.HeldPin,
) error {
	pinned, err := pinnedVersions(ctx, tx, pipelineID, resourceName, held)
	if err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
		DELETE FROM resource_versions
		WHERE pipeline_id = $1 AND resource_name = $2
		  AND check_order < COALESCE((
		      SELECT MIN(check_order) FROM resource_versions
		      WHERE pipeline_id = $1 AND resource_name = $2 AND version_json = ANY($3::text[])
		  ), 4611686018427387903)
		  AND check_order NOT IN (
		      SELECT check_order FROM resource_versions
		      WHERE pipeline_id = $1 AND resource_name = $2
		      ORDER BY check_order DESC
		      LIMIT $4
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM run_inputs i JOIN runs r ON r.id = i.run_id
		      WHERE r.pipeline_id = $1 AND i.resource_name = $2 AND i.version_json = resource_versions.version_json
		  )
		  AND NOT version_json = ANY($5::text[])
	`, pipelineID, resourceName, textArray(reported), limit, textArray(pinned))
	if err != nil {
		return fmt.Errorf("could not prune versions for %q: %w", resourceName, err)
	}

	return nil
}

// pinnedVersions is what a prune of resourceName must spare for a pin: a queued trigger's, claimed rows too since a claimed run records its inputs only once it resolves them, and one the handle holds (HoldPins). Matched in Go so it agrees with the get's own matching, which no SQL json operator does for numbers.
func pinnedVersions(ctx context.Context, tx *sql.Tx, pipelineID int64, resourceName string, held []store.HeldPin) ([]store.VersionKey, error) {
	pins, err := collect(ctx, tx, "queued pins",
		`SELECT pin FROM trigger_queue WHERE pipeline_id = $1 AND pin IS NOT NULL AND status IN ('pending', 'running')`,
		[]any{pipelineID}, scanString[string])
	if err != nil || len(pins) == 0 && len(held) == 0 {
		return nil, err
	}

	versions, err := collect(ctx, tx, "versions of "+resourceName,
		`SELECT version_json FROM resource_versions WHERE pipeline_id = $1 AND resource_name = $2 ORDER BY check_order`,
		[]any{pipelineID, resourceName}, scanString[store.VersionKey])
	if err != nil {
		return nil, err
	}

	pinned, err := store.PinnedVersions(versions, pins)
	if err != nil {
		return nil, fmt.Errorf("could not prune versions for %q: %w", resourceName, err)
	}

	kept, err := store.HeldVersions(versions, held, resourceName)
	if err != nil {
		return nil, fmt.Errorf("could not prune versions for %q: %w", resourceName, err)
	}

	return append(pinned, kept...), nil
}

// HoldPins is store.Versions'; atomic because a daemon's set replaces them under a poll that is pruning.
func (s *Store) HoldPins(pins []store.HeldPin) { s.held.Store(&pins) }

func (s *Store) heldPins() []store.HeldPin {
	if held := s.held.Load(); held != nil {
		return *held
	}

	return nil
}

// ResourceVersionsJSON returns the versions a CHECK has reported for a
// resource, oldest first.
func (s *Store) ResourceVersionsJSON(ctx context.Context, resourceName string) ([]store.VersionKey, error) {
	return collect(ctx, s.db, "resource versions",
		`SELECT version_json FROM resource_versions
		 WHERE pipeline_id = $1 AND resource_name = $2 AND from_check
		 ORDER BY check_order`,
		[]any{s.pipelineID, resourceName}, scanString[store.VersionKey])
}

// VersionOrders maps every recorded version of a resource to its
// check_order, including the rows a check did not file.
func (s *Store) VersionOrders(ctx context.Context, resourceName string) (map[store.VersionKey]int64, error) {
	type ordered struct {
		encoded store.VersionKey
		order   int64
	}

	rows, err := collect(ctx, s.db, "the version order of "+resourceName,
		`SELECT version_json, check_order FROM resource_versions WHERE pipeline_id = $1 AND resource_name = $2`,
		[]any{s.pipelineID, resourceName}, func(rows *sql.Rows) (ordered, error) {
			var row ordered

			return row, rows.Scan(&row.encoded, &row.order)
		})
	if err != nil {
		return nil, err
	}

	orders := make(map[store.VersionKey]int64, len(rows))
	for _, row := range rows {
		orders[row.encoded] = row.order
	}

	return orders, nil
}

// RecordVersionOrder files a version if it is not already known and returns
// the order it sits at, pruning as the sqlite driver's does.
func (s *Store) RecordVersionOrder(ctx context.Context, resourceName string, versionJSON store.VersionKey, limit int) (int64, error) {
	limit, bounded := store.VersionCap(limit)

	var order int64

	err := s.write(ctx, func(tx *sql.Tx) error {
		err := ensureVersion(ctx, tx, s.pipelineID, resourceName, versionJSON)
		if err != nil {
			return err
		}

		err = tx.QueryRowContext(ctx,
			`SELECT check_order FROM resource_versions
			 WHERE pipeline_id = $1 AND resource_name = $2 AND version_json = $3`,
			s.pipelineID, resourceName, versionJSON).Scan(&order)
		if err != nil || !bounded {
			return err //nolint:wrapcheck // wrapped below
		}

		pinned, err := pinnedVersions(ctx, tx, s.pipelineID, resourceName, s.heldPins())
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `
			DELETE FROM resource_versions rv
			WHERE rv.pipeline_id = $1 AND rv.resource_name = $2 AND NOT rv.from_check AND rv.version_json <> $3
			  AND rv.check_order NOT IN (
			      SELECT check_order FROM resource_versions
			      WHERE pipeline_id = $1 AND resource_name = $2
			      ORDER BY check_order DESC
			      LIMIT $4
			  )
			  AND NOT EXISTS (
			      SELECT 1 FROM job_versions jv
			      WHERE jv.pipeline_id = rv.pipeline_id AND jv.resource_name = rv.resource_name AND jv.version_json = rv.version_json
			  )
			  AND NOT EXISTS (
			      SELECT 1 FROM run_inputs i JOIN runs r ON r.id = i.run_id
			      WHERE r.pipeline_id = rv.pipeline_id AND i.resource_name = rv.resource_name AND i.version_json = rv.version_json
			  )
			  AND NOT rv.version_json = ANY($5::text[])
		`, s.pipelineID, resourceName, versionJSON, limit, textArray(pinned))

		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return 0, fmt.Errorf("could not record version for %q: %w", resourceName, err)
	}

	return order, nil
}

// RecordVersionMetadata keeps what a resource said about a version, filing
// the version first.
func (s *Store) RecordVersionMetadata(ctx context.Context, resourceName string, versionJSON store.VersionKey, metadata string) error {
	if metadata == "" {
		return nil
	}

	err := s.write(ctx, func(tx *sql.Tx) error {
		err := ensureVersion(ctx, tx, s.pipelineID, resourceName, versionJSON)
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx,
			`UPDATE resource_versions SET metadata = $4
			 WHERE pipeline_id = $1 AND resource_name = $2 AND version_json = $3`,
			s.pipelineID, resourceName, versionJSON, clean(metadata))

		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return fmt.Errorf("could not record metadata for %q: %w", resourceName, err)
	}

	return nil
}

// VersionMetadata reads the metadata kept for the named versions.
func (s *Store) VersionMetadata(ctx context.Context, resourceName string, versions []store.VersionKey) (map[store.VersionKey]string, error) {
	if len(versions) == 0 {
		return map[store.VersionKey]string{}, nil
	}

	type kept struct {
		version  store.VersionKey
		metadata string
	}

	rows, err := collect(ctx, s.db, "the metadata of "+resourceName,
		`SELECT version_json, metadata FROM resource_versions
		 WHERE pipeline_id = $1 AND resource_name = $2 AND metadata <> ''
		   AND version_json = ANY($3::text[])`,
		[]any{s.pipelineID, resourceName, textArray(versions)}, func(rows *sql.Rows) (kept, error) {
			var row kept

			return row, rows.Scan(&row.version, &row.metadata)
		})
	if err != nil {
		return nil, err
	}

	metadata := make(map[store.VersionKey]string, len(rows))
	for _, row := range rows {
		metadata[row.version] = row.metadata
	}

	return metadata, nil
}

// ensureVersion records a version as seen, so a row referencing it has a
// parent. from_check stays false: USED is not the same as REPORTED.
//
// The MAX it numbers from is a read before a write; callers hold the
// pipeline lock.
func ensureVersion(ctx context.Context, tx *sql.Tx, pipelineID int64, resourceName string, versionJSON store.VersionKey) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO resource_versions (pipeline_id, resource_name, version_json, check_order, from_check)
		SELECT $1::bigint, $2::text, $3::text, COALESCE(MAX(check_order), 0) + 1, FALSE
		FROM resource_versions WHERE pipeline_id = $1 AND resource_name = $2
		ON CONFLICT (pipeline_id, resource_name, version_json) DO NOTHING
	`, pipelineID, resourceName, versionJSON)
	if err != nil {
		return fmt.Errorf("could not record version for %q: %w", resourceName, err)
	}

	return nil
}

// GreenVersions returns the versions of a resource that EVERY named upstream
// job has gone green against, oldest first.
func (s *Store) GreenVersions(ctx context.Context, resourceName string, upstreamJobs []string) ([]map[string]any, error) {
	encoded, err := collect(ctx, s.db, "green versions of "+resourceName, `
		SELECT rv.version_json FROM resource_versions rv
		WHERE rv.pipeline_id = $1 AND rv.resource_name = $2
		  AND NOT EXISTS (
		      SELECT 1 FROM unnest($3::text[]) AS upstream(job)
		      WHERE NOT EXISTS (
		          SELECT 1 FROM job_versions jv
		          WHERE jv.pipeline_id = rv.pipeline_id AND jv.job_name = upstream.job
		            AND jv.resource_name = rv.resource_name AND jv.version_json = rv.version_json
		      )
		  )
		ORDER BY rv.check_order
	`, []any{s.pipelineID, resourceName, textArray(upstreamJobs)}, scanString[store.VersionKey])
	if err != nil {
		return nil, err
	}

	versions := make([]map[string]any, 0, len(encoded))

	for _, one := range encoded {
		version, err := store.DecodeVersion(one)
		if err != nil {
			return nil, fmt.Errorf("could not read green versions for %q: %w", resourceName, err)
		}

		versions = append(versions, version)
	}

	return versions, nil
}
