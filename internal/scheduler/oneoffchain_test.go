package scheduler

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/sqlite"
)

// newestFinished pads the queue's listing with finished rows newer than any real one, as a busy pipeline's history would: a reader bounded by the listing's limit never sees the older live row.
type newestFinished struct{ store.Store }

func (s newestFinished) ListTriggerQueue(_ context.Context, limit int) ([]store.QueueRow, error) {
	rows := make([]store.QueueRow, limit)
	for i := range rows {
		rows[i] = store.QueueRow{ID: int64(1_000_000 - i), JobName: "noise", Status: store.QueueSucceeded}
	}

	return rows, nil
}

func TestAnUpstreamRunningUnderManyNewerRowsIsNotSettled(t *testing.T) {
	t.Parallel()

	onDisk, err := sqlite.OpenStore(filepath.Join(t.TempDir(), "steps.db"), "one-off.copy")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = onDisk.Close() })

	err = onDisk.EnqueueJob(t.Context(), "build", "one-off", "")
	if err != nil {
		t.Fatal(err)
	}

	_, ok, err := onDisk.ClaimNextJob(t.Context())
	if err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}

	chain := &OneOffChain{queued: map[string]bool{"build": true}, dead: map[string]string{}}

	green, settled := chain.upstream(t.Context(), newestFinished{Store: onDisk}, "build")
	if green || settled {
		t.Errorf("an upstream with its row running = green %v, settled %v; want neither", green, settled)
	}
}
