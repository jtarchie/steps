package sqlite

// resource_versions: every version steps has seen of a resource, in the order
// it saw them.

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jtarchie/steps/internal/store"
)

// RecordVersions files what a check reported, assigning each genuinely new
// version the next check_order, and prunes beyond the cap. It returns how
// many versions were new to check-history, which is what decides whether
// anything is worth triggering for.
//
// A version a check already filed is left ALONE — its check_order is the
// order it was discovered in, and revising it would reorder history under a
// job midway through walking it. A check re-reporting its whole window every
// poll therefore writes nothing, which is the common case.
//
// A version only a RUN had filed (from_check = 0) is the one exception: the
// check is discovering it now, so it takes a fresh order at the top. Keeping
// its stale order would be worse than it sounds — "latest" resolves by
// highest order, so a run-filed newest version would sort below everything a
// later check reported, and the prune would treat the newest version as the
// OLDEST and delete it first.
//
// Ordering within one call follows the slice, which is the order the check
// returned: oldest first, by the convention a check owes.
func (s *Store) RecordVersions(ctx context.Context, resourceName string, versions []map[string]any, limit int) (int, error) {
	if len(versions) == 0 {
		return 0, nil
	}

	limit, bounded := store.VersionCap(limit)

	encoded, err := store.EncodeVersions(versions)
	if err != nil {
		return 0, fmt.Errorf("could not record versions for %q: %w", resourceName, err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("could not record versions for %q: %w", resourceName, err)
	}

	defer func() { _ = tx.Rollback() }()

	added, err := insertNewVersions(ctx, tx, s.pipelineID, resourceName, encoded)
	if err != nil {
		return 0, err
	}

	if bounded {
		err = pruneVersions(ctx, tx, s.pipelineID, resourceName, limit, encoded, s.heldPins())
		if err != nil {
			return 0, err
		}
	}

	err = tx.Commit()
	if err != nil {
		return 0, fmt.Errorf("could not record versions for %q: %w", resourceName, err)
	}

	return added, nil
}

// BackfillVersions numbers the leading unfiled versions down from the resource's lowest order, by how far each sits before the first filed one (or the report's end, when none is filed).
func (s *Store) BackfillVersions(ctx context.Context, resourceName string, versions []map[string]any) (int, error) {
	if len(versions) == 0 {
		return 0, nil
	}

	encoded, err := store.EncodeVersions(versions)
	if err != nil {
		return 0, fmt.Errorf("could not backfill versions for %q: %w", resourceName, err)
	}

	result, err := s.db.ExecContext(ctx, `
		WITH reported(version, position) AS (
		    SELECT value, MIN(key) FROM json_each(?) GROUP BY value
		), cutoff(position) AS (
		    SELECT COALESCE(MIN(reported.position), (SELECT MAX(position) + 1 FROM reported)) FROM reported
		    WHERE EXISTS (
		        SELECT 1 FROM resource_versions rv
		        WHERE rv.pipeline_id = ? AND rv.resource_name = ? AND rv.version_json = reported.version
		    )
		)
		INSERT INTO resource_versions (pipeline_id, resource_name, version_json, check_order, from_check)
		SELECT ?, ?, version,
		       (SELECT COALESCE(MIN(check_order), 1) FROM resource_versions
		        WHERE pipeline_id = ? AND resource_name = ?)
		       - ((SELECT position FROM cutoff) - position),
		       1
		FROM reported
		WHERE position < (SELECT position FROM cutoff)
	`, jsonList(encoded), s.pipelineID, resourceName, s.pipelineID, resourceName, s.pipelineID, resourceName)
	if err != nil {
		return 0, fmt.Errorf("could not backfill versions for %q: %w", resourceName, err)
	}

	added, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("could not backfill versions for %q: %w", resourceName, err)
	}

	return int(added), nil
}

// insertNewVersions files the versions check-history does not hold, each
// taking the next check_order in report order, and reports how many.
//
// One statement for the whole report. It was a prepared upsert run once per
// version, numbering only the rows it changed — and a check re-reports its
// whole window every poll, so a steady-state poll over a 1000-version window
// ran a thousand statements under the write lock to change nothing
// (measured 5.9ms a poll; see BenchmarkRecordVersionsSteadyState). Here
// `fresh` is the rows that WILL change — reported, and not already filed by
// a check — numbered from the resource's highest order in report position,
// so the order neither advances nor gaps on a steady poll; a version
// reported twice is one row by MIN(key). The upsert's WHERE is what makes
// a run-filed row (from_check = 0) take the fresh order and a check-filed
// one stay put (see RecordVersions), and changes() counts both the inserts
// and those updates.
//
// The MAX is read in the caller's transaction, which the DSN opens
// IMMEDIATE, so it already holds the write lock; and because the SELECT reads
// the table it inserts into, sqlite runs it to completion before the first
// row lands, so every number comes from the same MAX.
func insertNewVersions(
	ctx context.Context, tx *sql.Tx, pipelineID int64, resourceName string, encoded []store.VersionKey,
) (int, error) {
	result, err := tx.ExecContext(ctx, `
		WITH reported(version, position) AS (
		    SELECT value, MIN(key) FROM json_each(?) GROUP BY value
		), fresh AS (
		    SELECT version, position FROM reported
		    WHERE NOT EXISTS (
		        SELECT 1 FROM resource_versions rv
		        WHERE rv.pipeline_id = ? AND rv.resource_name = ?
		          AND rv.version_json = reported.version AND rv.from_check = 1
		    )
		)
		INSERT INTO resource_versions (pipeline_id, resource_name, version_json, check_order, from_check)
		SELECT ?, ?, version,
		       (SELECT COALESCE(MAX(check_order), 0) FROM resource_versions
		        WHERE pipeline_id = ? AND resource_name = ?)
		       + ROW_NUMBER() OVER (ORDER BY position),
		       1
		FROM fresh
		WHERE true
		ON CONFLICT (pipeline_id, resource_name, version_json)
		DO UPDATE SET from_check = 1, check_order = excluded.check_order
		WHERE resource_versions.from_check = 0
	`, jsonList(encoded), pipelineID, resourceName, pipelineID, resourceName, pipelineID, resourceName)
	if err != nil {
		return 0, fmt.Errorf("could not record versions for %q: %w", resourceName, err)
	}

	changed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("could not record versions for %q: %w", resourceName, err)
	}

	return int(changed), nil
}

// pruneVersions drops the oldest versions beyond the cap, never one a pin names (pinnedVersions) or a kept run's inputs name (a rerun builds exactly those, and run_history: bounds them), and never one at or
// above the lowest order the check just reported. A version still in the
// report is still real, whatever the cap says — deleting it means the next
// poll "discovers" it again at a fresh top order, and with a cap smaller than
// the window the table oscillates forever between halves, "latest" flipping
// to an old version on alternate polls and every prune cascading away
// consumed marks so jobs re-fan-out each cycle. The cap therefore bounds
// what has scrolled AWAY, and a window larger than the cap is kept whole. The
// cascade takes a pruned version's green record with it.
//
// The floor is a subquery rather than a value read first: one statement under
// the lock instead of two. Every caller has just filed the report, so the
// COALESCE's arm — no floor at all — is never reached.
func pruneVersions(
	ctx context.Context, tx *sql.Tx, pipelineID int64, resourceName string, limit int, reported []store.VersionKey, held []store.HeldPin,
) error {
	pinned, err := pinnedVersions(ctx, tx, pipelineID, resourceName, held)
	if err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
		DELETE FROM resource_versions
		WHERE pipeline_id = ? AND resource_name = ?
		  AND check_order < COALESCE((
		      SELECT MIN(check_order) FROM resource_versions
		      WHERE pipeline_id = ? AND resource_name = ?
		        AND version_json IN (SELECT value FROM json_each(?))
		  ), 4611686018427387903)
		  AND check_order NOT IN (
		      SELECT check_order FROM resource_versions
		      WHERE pipeline_id = ? AND resource_name = ?
		      ORDER BY check_order DESC
		      LIMIT ?
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM run_inputs i JOIN runs r ON r.id = i.run_id
		      WHERE r.pipeline_id = resource_versions.pipeline_id AND i.resource_name = resource_versions.resource_name
		        AND i.version_json = resource_versions.version_json
		  )
		  AND version_json NOT IN (SELECT value FROM json_each(?))
	`, pipelineID, resourceName, pipelineID, resourceName, jsonList(reported), pipelineID, resourceName, limit, jsonList(pinned))
	if err != nil {
		return fmt.Errorf("could not prune versions for %q: %w", resourceName, err)
	}

	return nil
}

// ResourceVersionsJSON returns the versions a CHECK has reported for a
// resource, oldest first — the same order and the same contract a check's own
// output has, so a caller can treat it as the check's answer without knowing
// where it came from.
//
// Rows that exist only because something referenced them are excluded, and an
// empty result means "nothing has checked this resource, go and check".
// Returning them would be worse than useless: a `steps run` records the one
// version it took, and treating that lone row as the resource's history would
// hide every other version from the next run.
//
// Stored JSON rather than map[string]any, because half the callers only
// DISPLAY a version and decoding every row only to re-encode it a moment later
// buys nothing. A caller that inspects fields runs DecodeVersion, which is
// where the UseNumber that keeps an id out of exponent notation lives.
func (s *Store) ResourceVersionsJSON(ctx context.Context, resourceName string) ([]store.VersionKey, error) {
	return collect(ctx, s.reads, "resource versions",
		`SELECT version_json FROM resource_versions
		 WHERE pipeline_id = ? AND resource_name = ? AND from_check = 1
		 ORDER BY check_order`,
		[]any{s.pipelineID, resourceName}, func(rows *sql.Rows) (store.VersionKey, error) {
			var encoded store.VersionKey

			err := rows.Scan(&encoded)

			return encoded, err //nolint:wrapcheck // collect wraps with the thing being read
		})
}

// VersionOrders maps every recorded version of a resource to its
// check_order, INCLUDING the rows a check did not file.
//
// Deliberately wider than ResourceVersionsJSON, which answers "what exists" and
// therefore reports only what a check saw. This answers "where does this
// version sit", and a job that resolved its own versions needs an order for
// them or its cursor could never advance past them — a `steps run` against an
// unpolled resource would repeat its whole fan-out every time.
func (s *Store) VersionOrders(ctx context.Context, resourceName string) (map[store.VersionKey]int64, error) {
	type ordered struct {
		encoded store.VersionKey
		order   int64
	}

	rows, err := collect(ctx, s.reads, "the version order of "+resourceName,
		`SELECT version_json, check_order FROM resource_versions WHERE pipeline_id = ? AND resource_name = ?`,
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
// the order it sits at, so a caller that resolved its own versions can
// advance a cursor over them. A limit prunes as store.Versions says.
func (s *Store) RecordVersionOrder(ctx context.Context, resourceName string, versionJSON store.VersionKey, limit int) (int64, error) {
	limit, bounded := store.VersionCap(limit)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("could not record version for %q: %w", resourceName, err)
	}

	defer func() { _ = tx.Rollback() }()

	err = ensureVersion(ctx, tx, s.pipelineID, resourceName, versionJSON)
	if err != nil {
		return 0, err
	}

	var order int64

	err = tx.QueryRowContext(ctx,
		`SELECT check_order FROM resource_versions
		 WHERE pipeline_id = ? AND resource_name = ? AND version_json = ?`,
		s.pipelineID, resourceName, versionJSON).Scan(&order)
	if err != nil {
		return 0, fmt.Errorf("could not read version order for %q: %w", resourceName, err)
	}

	if bounded {
		err = pruneRunFiledVersions(ctx, tx, s.pipelineID, resourceName, limit, versionJSON, s.heldPins())
		if err != nil {
			return 0, err
		}
	}

	err = tx.Commit()
	if err != nil {
		return 0, fmt.Errorf("could not record version for %q: %w", resourceName, err)
	}

	return order, nil
}

// pruneRunFiledVersions is RecordVersionOrder's cap. A version a passed: record names would take that record with it by cascade, and one a run's inputs name is what --resume and a rerun build again, so both stay until their own retention lets them go; so does one a queued pin names (pinnedVersions).
func pruneRunFiledVersions(
	ctx context.Context, tx *sql.Tx, pipelineID int64, resourceName string, limit int, kept store.VersionKey, held []store.HeldPin,
) error {
	pinned, err := pinnedVersions(ctx, tx, pipelineID, resourceName, held)
	if err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
		DELETE FROM resource_versions
		WHERE pipeline_id = ? AND resource_name = ? AND from_check = 0 AND version_json != ?
		  AND check_order NOT IN (
		      SELECT check_order FROM resource_versions
		      WHERE pipeline_id = ? AND resource_name = ?
		      ORDER BY check_order DESC
		      LIMIT ?
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM job_versions jv
		      WHERE jv.pipeline_id = resource_versions.pipeline_id AND jv.resource_name = resource_versions.resource_name
		        AND jv.version_json = resource_versions.version_json
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM run_inputs i JOIN runs r ON r.id = i.run_id
		      WHERE r.pipeline_id = resource_versions.pipeline_id AND i.resource_name = resource_versions.resource_name
		        AND i.version_json = resource_versions.version_json
		  )
		  AND version_json NOT IN (SELECT value FROM json_each(?))
	`, pipelineID, resourceName, kept, pipelineID, resourceName, limit, jsonList(pinned))
	if err != nil {
		return fmt.Errorf("could not prune versions for %q: %w", resourceName, err)
	}

	return nil
}

// pinnedVersions is what a prune of resourceName must spare for a pin: a queued trigger's, claimed rows too since a claimed run records its inputs only once it resolves them, and one the handle holds (HoldPins). Matched in Go so it agrees with the get's own matching, which no SQL json operator does for numbers.
func pinnedVersions(ctx context.Context, tx *sql.Tx, pipelineID int64, resourceName string, held []store.HeldPin) ([]store.VersionKey, error) {
	pins, err := collect(ctx, tx, "queued pins",
		`SELECT pin FROM trigger_queue WHERE pipeline_id = ? AND pin IS NOT NULL AND status IN ('pending', 'running')`,
		[]any{pipelineID}, scanString)
	if err != nil || len(pins) == 0 && len(held) == 0 {
		return nil, err
	}

	versions, err := collect(ctx, tx, "versions of "+resourceName,
		`SELECT version_json FROM resource_versions WHERE pipeline_id = ? AND resource_name = ? ORDER BY check_order`,
		[]any{pipelineID, resourceName}, func(rows *sql.Rows) (store.VersionKey, error) {
			var encoded store.VersionKey

			return encoded, rows.Scan(&encoded)
		})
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

// RecordVersionMetadata keeps what a resource said about a version, filing
// the version first: a get of a resource nothing polls fetches versions no
// check filed.
func (s *Store) RecordVersionMetadata(ctx context.Context, resourceName string, versionJSON store.VersionKey, metadata string) error {
	if metadata == "" {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not record metadata for %q: %w", resourceName, err)
	}

	defer func() { _ = tx.Rollback() }()

	err = ensureVersion(ctx, tx, s.pipelineID, resourceName, versionJSON)
	if err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx,
		`UPDATE resource_versions SET metadata = ?
		 WHERE pipeline_id = ? AND resource_name = ? AND version_json = ?`,
		metadata, s.pipelineID, resourceName, versionJSON)
	if err != nil {
		return fmt.Errorf("could not record metadata for %q: %w", resourceName, err)
	}

	err = tx.Commit()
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

	rows, err := collect(ctx, s.reads, "the metadata of "+resourceName,
		`SELECT version_json, metadata FROM resource_versions
		 WHERE pipeline_id = ? AND resource_name = ? AND metadata != ''
		   AND version_json IN (SELECT value FROM json_each(?))`,
		[]any{s.pipelineID, resourceName, jsonList(versions)}, func(rows *sql.Rows) (kept, error) {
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

// ensureVersion records a version as seen, so a row that references it has a
// parent to point at.
//
// The foreign keys make this necessary rather than tidy: a job may go green
// on, or fan out over, a version no poll ever recorded — every `steps run`
// resolves its own versions by running the check, and nothing about that
// path goes near the poller. Recording that a job used a version implies the
// version existed, so the implication is made explicit here rather than
// left to fail as a constraint violation.
//
// The order is MAX+1 rather than an AUTOINCREMENT column because the sequence
// is PER RESOURCE: one global counter would still order correctly but leave
// gaps that make "the 50 oldest of this resource" a scan rather than a range.
// Safe against a concurrent writer because the DSN opens transactions
// IMMEDIATE, so the read already holds the write lock.
func ensureVersion(ctx context.Context, tx *sql.Tx, pipelineID int64, resourceName string, versionJSON store.VersionKey) error {
	// from_check stays 0: this records that a version was USED, which is not
	// the same as a check reporting what exists. See ResourceVersionsJSON.
	_, err := tx.ExecContext(ctx, `
		INSERT INTO resource_versions (pipeline_id, resource_name, version_json, check_order, from_check)
		SELECT ?, ?, ?, COALESCE(MAX(check_order), 0) + 1, 0
		FROM resource_versions WHERE pipeline_id = ? AND resource_name = ?
		ON CONFLICT (pipeline_id, resource_name, version_json) DO NOTHING
	`, pipelineID, resourceName, versionJSON, pipelineID, resourceName)
	if err != nil {
		return fmt.Errorf("could not record version for %q: %w", resourceName, err)
	}

	return nil
}

// GreenVersions returns the versions of a resource that EVERY named upstream
// job has gone green against, oldest first by discovery order.
//
// This is what a passed:-constrained get chooses among. The constraint is
// enforced at RESOLUTION rather than only at trigger time, because a gate
// checked at enqueue and forgotten by the build is checked against a world
// that can change in between: a poll validates v5, a newer v6 lands before a
// worker claims the job, and a build resolving plain "latest" ships the
// version nothing tested. It is also what makes `steps run` honor passed: at
// all — a manual run resolves through the same path a triggered one does.
//
// Considered regardless of from_check: a version's green record proves a
// build fetched it, which is better evidence of existence than a check
// listing. Concourse's model, and the reason a job whose head keeps failing
// upstream still deploys the newest version that DID pass.
func (s *Store) GreenVersions(ctx context.Context, resourceName string, upstreamJobs []string) ([]map[string]any, error) {
	// Every version for which no named upstream lacks a green record: relational division, answered off job_versions' primary key.
	encoded, err := collect(ctx, s.reads, "green versions of "+resourceName, `
		SELECT rv.version_json FROM resource_versions rv
		WHERE rv.pipeline_id = ? AND rv.resource_name = ?
		  AND NOT EXISTS (
		      SELECT 1 FROM json_each(?) upstream
		      WHERE NOT EXISTS (
		          SELECT 1 FROM job_versions jv
		          WHERE jv.pipeline_id = rv.pipeline_id AND jv.job_name = upstream.value
		            AND jv.resource_name = rv.resource_name AND jv.version_json = rv.version_json
		      )
		  )
		ORDER BY rv.check_order
	`, []any{s.pipelineID, resourceName, jsonList(upstreamJobs)}, scanString)
	if err != nil {
		return nil, err
	}

	versions := make([]map[string]any, 0, len(encoded))

	for _, one := range encoded {
		version, err := store.DecodeVersion(store.VersionKey(one))
		if err != nil {
			return nil, fmt.Errorf("could not read green versions for %q: %w", resourceName, err)
		}

		versions = append(versions, version)
	}

	return versions, nil
}
