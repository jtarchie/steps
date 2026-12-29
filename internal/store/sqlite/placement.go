package sqlite

// run_placements: where a placed step ran, and what reaching that machine
// cost in bytes.

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jtarchie/steps/internal/store"
)

// placementColumns is what RecordPlacement writes and RunPlacements reads
// back, in the field order of Placement.
const placementColumns = `run_id, step_index, step_name, job_name, slot, node_hash,
	tag, address, instance_id,
	goos, goarch, workdir, uid, gid,
	image, image_digest, bytes_sent, bytes_received, volume_bytes`

// RecordPlacement stores where one placed step ran.
//
// REPLACES on conflict, unlike agent usage, which accumulates. Tokens are
// spend and every attempt was paid for; a placement is a description of the
// machine, and a step that ran twice against the same node ran on whichever
// machine answered last. Summing "which machine" has no meaning.
func (s *Store) RecordPlacement(ctx context.Context, placement store.Placement) error {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO run_placements (`+placementColumns+`, pipeline_id, created_at)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM runs WHERE id = ? AND pipeline_id = ?)
		ON CONFLICT(pipeline_id, run_id, slot) DO UPDATE SET
			step_index = excluded.step_index,
			node_hash  = excluded.node_hash,
			step_name  = excluded.step_name,
			job_name   = excluded.job_name,
			tag         = excluded.tag,
			address     = excluded.address,
			instance_id = excluded.instance_id,
			goos    = excluded.goos,
			goarch  = excluded.goarch,
			workdir = excluded.workdir,
			uid = excluded.uid,
			gid = excluded.gid,
			image      = excluded.image,
			image_digest = excluded.image_digest,
			bytes_sent = excluded.bytes_sent,
			bytes_received = excluded.bytes_received,
			volume_bytes = excluded.volume_bytes,
			created_at = excluded.created_at`,
		placement.RunID, placement.StepIndex, placement.StepName, placement.JobName,
		placement.Slot, nullable(placement.NodeHash),
		placement.Tag, placement.Address, placement.InstanceID,
		placement.GOOS, placement.GOARCH, placement.Workdir,
		placement.UID, placement.GID,
		placement.Image, placement.ImageDigest, placement.BytesSent, placement.BytesReceived, placement.VolumeBytes,
		s.pipelineID, nowNano(), placement.RunID, s.pipelineID)
	if err != nil {
		return fmt.Errorf("recording a placement: %w", err)
	}

	return s.requireRun(ctx, result, placement.RunID)
}

// RunPlacements returns where every placed step of one run ran, in plan order.
func (s *Store) RunPlacements(ctx context.Context, runID string) ([]store.Placement, error) {
	return collect(ctx, s.reads, "placements", `
		SELECT `+placementColumns+`
		FROM run_placements
		WHERE run_id = ? AND pipeline_id = ?
		ORDER BY step_index`, []any{runID, s.pipelineID}, func(rows *sql.Rows) (store.Placement, error) {
		var (
			placement store.Placement
			nodeHash  sql.NullString
		)

		err := rows.Scan(
			&placement.RunID, &placement.StepIndex, &placement.StepName, &placement.JobName,
			&placement.Slot, &nodeHash,
			&placement.Tag, &placement.Address, &placement.InstanceID,
			&placement.GOOS, &placement.GOARCH, &placement.Workdir,
			&placement.UID, &placement.GID,
			&placement.Image, &placement.ImageDigest, &placement.BytesSent, &placement.BytesReceived, &placement.VolumeBytes)
		placement.NodeHash = nodeHash.String

		return placement, err //nolint:wrapcheck // collect wraps with the thing being read
	})
}
