package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// DeliveryMemory is how long an accepted delivery is remembered so its replay is a duplicate, whatever version_history: has pruned: far past any sender's own retries, and the reach of a captured delivery whose scheme signs no timestamp.
const DeliveryMemory = 90 * 24 * time.Hour

// Deliveries is what a webhook resource receives: each delivery is a version, and its payload is what a get of that version writes out.
type Deliveries interface {
	// RecordDelivery files a delivery as the newest version of resourceName, keeps its payload, and dispatches it, all in one transaction — a sender that was answered 2xx has had all of it happen. A version already recorded, or accepted within DeliveryMemory (a redelivery, a replay), changes nothing and reports false.
	RecordDelivery(ctx context.Context, resourceName string, delivery Delivery, dispatch Dispatch, limit int) (bool, error)
	// Delivery is the payload recorded with a version; found is false once version_history: has pruned it.
	Delivery(ctx context.Context, resourceName string, version VersionKey) (Delivery, bool, error)
}

// Delivery is one webhook delivery as recorded.
type Delivery struct {
	Version map[string]any
	Body    []byte
	Headers map[string]string
	// Once is what the sender signed when that includes a time, so the same text twice is a replay whatever unsigned id it came under; empty when the scheme signs none.
	Once string
}

// DeliveryKeys is what a delivery is remembered by: digests, since a version can project personal data that pruning it is meant to remove.
func DeliveryKeys(version VersionKey, once string) []string {
	keys := []string{deliveryKey("version", string(version))}
	if once != "" {
		keys = append(keys, deliveryKey("signed", once))
	}

	return keys
}

func deliveryKey(kind, text string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + text))

	return hex.EncodeToString(sum[:])
}

// Dispatch is what recording a delivery sets in motion: the jobs it queues, and the resource's current version moving to it. Held records the delivery and does neither — a paused pipeline — so the first poll after unpause finds a current version behind the newest delivery and dispatches it then.
type Dispatch struct {
	Jobs []string
	Held bool
	// By is who the queued rows say asked (actor.Actor's stored form).
	By string
}
