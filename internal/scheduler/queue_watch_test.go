package scheduler

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

type countsQueueReads struct {
	store.Store

	reads *atomic.Int64
}

func (c countsQueueReads) Paused(ctx context.Context) (bool, error) {
	c.reads.Add(1)

	return c.Store.Paused(ctx) //nolint:wrapcheck // a counting pass-through
}

// An idle daemon asked every pipeline's queue four times a second per worker (steps#342): 37% of a core at 200 pipelines. With a watch, an idle pipeline's workers ask nothing, and a row that arrives still runs.
func TestAnIdlePipelinesWorkersAskTheStoreNothingUntilTheWatchWakesThem(t *testing.T) {
	t.Parallel()

	runner, target, st := drainable(t, t.TempDir(), "jobs:\n  - name: build\n    plan:\n      - task: say\n        run: echo hi\n")
	runner.idle = 2 * time.Millisecond

	var reads, asked atomic.Int64

	target.Store = countsQueueReads{Store: st, reads: &reads}

	ctx, cancel := context.WithCancel(t.Context())

	watch := runner.WatchQueues(ctx, func(ctx context.Context) ([]string, error) {
		asked.Add(1)

		// The fixture's store calls the pipeline "test" and the runner knows it as "demo"; a daemon uses one name for both.
		names, err := st.Reader().PendingPipelines(ctx)
		if len(names) > 0 {
			names = []string{target.Slug}
		}

		return names, err //nolint:wrapcheck // the watch logs it
	})

	var loops sync.WaitGroup

	loops.Go(watch)
	loops.Go(func() { runner.DrainPipeline(ctx, target) })

	defer func() {
		cancel()
		loops.Wait()
	}()

	waitFor(t, "the row drainable queued to finish", func() bool { return succeeded(t, st) == 1 })

	// The run's row says succeeded a moment before its queue row stops being pending, so the watch may wake the workers once more after it; a few ticks let that tail finish before the count starts.
	drained := asked.Load()

	waitFor(t, "the watch to ask past the run's own tail", func() bool { return asked.Load() >= drained+5 })

	settled, since := reads.Load(), asked.Load()

	waitFor(t, "the watch to ask fifty more times", func() bool { return asked.Load() >= since+50 })

	// A worker already past its last probe may add one each; polling would add fifty apiece.
	if extra := reads.Load() - settled; extra > int64(runner.concurrent) {
		t.Fatalf("an idle pipeline's workers read its queue %d more times across 50 watch ticks, want at most %d", extra, runner.concurrent)
	}

	err := st.EnqueueJob(t.Context(), "build", "test", "")
	if err != nil {
		t.Fatalf("EnqueueJob: %v", err)
	}

	waitFor(t, "a row queued under parked workers to run", func() bool { return succeeded(t, st) == 2 })
}

func succeeded(t *testing.T, st store.Store) int {
	t.Helper()

	rows, err := st.ListTriggerQueue(t.Context(), 10)
	if err != nil {
		t.Fatalf("ListTriggerQueue: %v", err)
	}

	count := 0

	for _, row := range rows {
		if row.Status == "succeeded" {
			count++
		}
	}

	return count
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()

	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if done() {
			return
		}
	}

	t.Fatalf("timed out waiting for %s", what)
}
