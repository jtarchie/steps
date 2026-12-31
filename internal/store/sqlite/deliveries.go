package sqlite

// webhook_deliveries: each delivery a webhook resource receives, as the version it is and the payload a get writes out.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// RecordDelivery files the version, its payload and — unless held — the resource's current version and the jobs it triggers, in one transaction, which is what lets the handler promise a sender that a 2xx lost nothing.
func (s *Store) RecordDelivery(ctx context.Context, resourceName string, delivery store.Delivery, dispatch store.Dispatch, limit int) (bool, error) {
	encoded, err := store.EncodeVersion(delivery.Version)
	if err != nil {
		return false, fmt.Errorf("could not record a delivery to %q: %w", resourceName, err)
	}

	headers, err := json.Marshal(delivery.Headers)
	if err != nil {
		return false, fmt.Errorf("could not record a delivery to %q: %w", resourceName, err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("could not record a delivery to %q: %w", resourceName, err)
	}

	defer func() { _ = tx.Rollback() }()

	fresh, err := s.fileDelivery(ctx, tx, resourceName, encoded, delivery, string(headers))
	if err != nil || !fresh {
		return false, err
	}

	err = s.dispatchDelivery(ctx, tx, resourceName, encoded, dispatch)
	if err != nil {
		return false, err
	}

	err = s.pruneAfterDelivery(ctx, tx, resourceName, encoded, limit)
	if err != nil {
		return false, err
	}

	err = tx.Commit()
	if err != nil {
		return false, fmt.Errorf("could not record a delivery to %q: %w", resourceName, err)
	}

	return true, nil
}

// fileDelivery files the version, its memory and its payload, or reports false for a delivery already accepted, whose version the caller's rollback takes back.
func (s *Store) fileDelivery(ctx context.Context, tx *sql.Tx, resourceName string, encoded store.VersionKey, delivery store.Delivery, headers string) (bool, error) {
	added, err := insertNewVersions(ctx, tx, s.pipelineID, resourceName, []store.VersionKey{encoded})
	if err != nil || added == 0 {
		return false, err
	}

	fresh, err := s.rememberDelivery(ctx, tx, resourceName, store.DeliveryKeys(encoded, delivery.Once))
	if err != nil || !fresh {
		return false, err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO webhook_deliveries (pipeline_id, resource_name, version_json, body, headers_json)
		VALUES (?, ?, ?, ?, ?)
	`, s.pipelineID, resourceName, encoded, delivery.Body, headers)
	if err != nil {
		return false, fmt.Errorf("could not record a delivery to %q: %w", resourceName, err)
	}

	return true, nil
}

// rememberDelivery reports whether none of keys was seen within store.DeliveryMemory, and remembers them. After insertNewVersions, which files the resource this row references.
func (s *Store) rememberDelivery(ctx context.Context, tx *sql.Tx, resourceName string, keys []string) (bool, error) {
	_, err := tx.ExecContext(ctx, `DELETE FROM webhook_seen WHERE pipeline_id = ? AND resource_name = ? AND seen_at < ?`,
		s.pipelineID, resourceName, time.Now().Add(-store.DeliveryMemory).UTC().Format(sortableNano))
	if err != nil {
		return false, fmt.Errorf("could not forget old deliveries to %q: %w", resourceName, err)
	}

	result, err := tx.ExecContext(ctx, `
		INSERT INTO webhook_seen (pipeline_id, resource_name, delivery_key, seen_at)
		SELECT ?, ?, value, ? FROM json_each(?) WHERE true
		ON CONFLICT (pipeline_id, resource_name, delivery_key) DO NOTHING
	`, s.pipelineID, resourceName, nowNano(), jsonList(keys))
	if err != nil {
		return false, fmt.Errorf("could not remember a delivery to %q: %w", resourceName, err)
	}

	added, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("could not remember a delivery to %q: %w", resourceName, err)
	}

	return added == int64(len(keys)), nil
}

func (s *Store) dispatchDelivery(ctx context.Context, tx *sql.Tx, resourceName string, encoded store.VersionKey, dispatch store.Dispatch) error {
	if dispatch.Held {
		return nil
	}

	err := recordCheckedVersion(ctx, tx, s.pipelineID, resourceName, encoded)
	if err != nil {
		return err
	}

	for _, job := range dispatch.Jobs {
		err = enqueueJob(ctx, tx, s.pipelineID, job, resourceName, dispatch.By)
		if err != nil {
			return err
		}
	}

	return nil
}

// pruneAfterDelivery is RecordVersions' cap, with the delivery as the whole report: everything older than the newest limit goes, payloads with it, but for a version a pin names.
func (s *Store) pruneAfterDelivery(ctx context.Context, tx *sql.Tx, resourceName string, encoded store.VersionKey, limit int) error {
	limit, bounded := store.VersionCap(limit)
	if !bounded {
		return nil
	}

	return pruneVersions(ctx, tx, s.pipelineID, resourceName, limit, []store.VersionKey{encoded}, s.heldPins())
}

// Delivery reads back the payload recorded with a version.
func (s *Store) Delivery(ctx context.Context, resourceName string, versionJSON store.VersionKey) (store.Delivery, bool, error) {
	var (
		body    []byte
		headers string
	)

	err := s.reads.QueryRowContext(ctx, `
		SELECT body, headers_json FROM webhook_deliveries
		WHERE pipeline_id = ? AND resource_name = ? AND version_json = ?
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
