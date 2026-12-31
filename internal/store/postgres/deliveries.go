package postgres

// webhook_deliveries: each delivery a webhook resource receives, as the
// version it is and the payload a get writes out.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jtarchie/steps/internal/store"
)

// RecordDelivery files the version, its payload and — unless held — the
// resource's current version and the jobs it triggers, in one transaction.
func (s *Store) RecordDelivery(ctx context.Context, resourceName string, delivery store.Delivery, dispatch store.Dispatch, limit int) (bool, error) {
	encoded, err := store.EncodeVersion(delivery.Version)
	if err != nil {
		return false, fmt.Errorf("could not record a delivery to %q: %w", resourceName, err)
	}

	headers, err := json.Marshal(delivery.Headers)
	if err != nil {
		return false, fmt.Errorf("could not record a delivery to %q: %w", resourceName, err)
	}

	body := delivery.Body
	if body == nil {
		body = []byte{}
	}

	recorded := false

	err = s.write(ctx, func(tx *sql.Tx) error {
		err := s.fileDelivery(ctx, tx, resourceName, encoded, delivery.Once)
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO webhook_deliveries (pipeline_id, resource_name, version_json, body, headers_json)
			VALUES ($1, $2, $3, $4, $5)
		`, s.pipelineID, resourceName, encoded, body, string(headers))
		if err != nil {
			return err //nolint:wrapcheck // wrapped below with the resource
		}

		err = s.dispatchDelivery(ctx, tx, resourceName, encoded, dispatch)
		if err != nil {
			return err
		}

		recorded = true

		return pruneAfterDelivery(ctx, tx, s.pipelineID, resourceName, encoded, limit, s.heldPins())
	})
	if errors.Is(err, errReplayed) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("could not record a delivery to %q: %w", resourceName, err)
	}

	return recorded, nil
}

// fileDelivery files the delivery's version and remembers it, or is errReplayed.
func (s *Store) fileDelivery(ctx context.Context, tx *sql.Tx, resourceName string, encoded store.VersionKey, once string) error {
	added, err := insertNewVersions(ctx, tx, s.pipelineID, resourceName, []store.VersionKey{encoded})
	if err != nil {
		return err
	}

	if added == 0 {
		return errReplayed
	}

	return s.rememberDelivery(ctx, tx, resourceName, store.DeliveryKeys(encoded, once))
}

// errReplayed rolls back whatever a delivery already accepted had just filed.
var errReplayed = errors.New("delivery already accepted")

// rememberDelivery is errReplayed when any of keys was seen within store.DeliveryMemory, and remembers them otherwise.
func (s *Store) rememberDelivery(ctx context.Context, tx *sql.Tx, resourceName string, keys []string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM webhook_seen WHERE pipeline_id = $1 AND resource_name = $2 AND seen_at < $3`,
		s.pipelineID, resourceName, now().Add(-store.DeliveryMemory))
	if err != nil {
		return err //nolint:wrapcheck // the caller names the resource
	}

	result, err := tx.ExecContext(ctx, `
		INSERT INTO webhook_seen (pipeline_id, resource_name, delivery_key, seen_at)
		SELECT $1, $2, key, $3 FROM unnest($4::text[]) AS key
		ON CONFLICT (pipeline_id, resource_name, delivery_key) DO NOTHING
	`, s.pipelineID, resourceName, now(), keys)
	if err != nil {
		return err //nolint:wrapcheck // the caller names the resource
	}

	added, err := result.RowsAffected()
	if err == nil && added != int64(len(keys)) {
		return errReplayed
	}

	return err //nolint:wrapcheck // the caller names the resource
}

func (s *Store) dispatchDelivery(ctx context.Context, tx *sql.Tx, resourceName string, encoded store.VersionKey, dispatch store.Dispatch) error {
	if dispatch.Held {
		return nil
	}

	err := recordCheckedVersion(ctx, tx, s.pipelineID, resourceName, encoded)
	if err != nil {
		return err
	}

	return enqueueJobs(ctx, tx, s.pipelineID, dispatch.Jobs, resourceName, dispatch.By)
}

// pruneAfterDelivery is RecordVersions' cap, with the delivery as the whole
// report, sparing a version a pin names.
func pruneAfterDelivery(
	ctx context.Context, tx *sql.Tx, pipelineID int64, resourceName string, encoded store.VersionKey, limit int, held []store.HeldPin,
) error {
	limit, bounded := store.VersionCap(limit)
	if !bounded {
		return nil
	}

	return pruneVersions(ctx, tx, pipelineID, resourceName, limit, []store.VersionKey{encoded}, held)
}

// Delivery reads back the payload recorded with a version.
func (s *Store) Delivery(ctx context.Context, resourceName string, versionJSON store.VersionKey) (store.Delivery, bool, error) {
	var (
		body    []byte
		headers string
	)

	err := s.db.QueryRowContext(ctx, `
		SELECT body, headers_json FROM webhook_deliveries
		WHERE pipeline_id = $1 AND resource_name = $2 AND version_json = $3
	`, s.pipelineID, resourceName, versionJSON).Scan(&body, &headers)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Delivery{}, false, nil
	}

	if err != nil {
		return store.Delivery{}, false, fmt.Errorf("could not read the delivery to %q: %w", resourceName, err)
	}

	version, err := store.DecodeVersion(versionJSON)
	if err != nil {
		return store.Delivery{}, false, fmt.Errorf("could not read the delivery to %q: %w", resourceName, err)
	}

	delivery := store.Delivery{Version: version, Body: body}

	err = json.Unmarshal([]byte(headers), &delivery.Headers)
	if err != nil {
		return store.Delivery{}, false, fmt.Errorf("could not read the delivery to %q: %w", resourceName, err)
	}

	return delivery, true, nil
}
