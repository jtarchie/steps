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

type countsEmptyClaims struct {
	store.Store

	empty *atomic.Int64
}

func (c countsEmptyClaims) ClaimNextJob(ctx context.Context) (store.ClaimedJob, bool, error) {
	claim, claimed, err := c.Store.ClaimNextJob(ctx)
	if err == nil && !claimed {
		c.empty.Add(1)
	}

	return claim, claimed, err //nolint:wrapcheck // a counting pass-through
}

// A trigger pressed in this process wakes its pipeline itself; waiting on the watch's tick put a quarter second between the press and the run.
func TestAnInProcessEnqueueIsClaimedWithoutTheWatchTicking(t *testing.T) {
	t.Parallel()

	runner, target, st := drainable(t, t.TempDir(), "jobs:\n  - name: build\n    plan:\n      - task: say\n        run: echo hi\n")
	runner.idle = time.Hour

	dropped, err := runner.AbortQueued(t.Context(), target, "build")
	if err != nil || !dropped {
		t.Fatalf("AbortQueued = %v, %v; want drainable's row dropped so the worker parks on an empty queue", dropped, err)
	}

	var empty, asked atomic.Int64

	target.Store = countsEmptyClaims{Store: st, empty: &empty}

	ctx, cancel := context.WithCancel(t.Context())

	watch := runner.WatchQueues(ctx, func(context.Context) ([]string, error) {
		asked.Add(1)

		return nil, nil
	})

	var loops sync.WaitGroup

	loops.Go(watch)
	loops.Go(func() { runner.DrainPipeline(ctx, target) })

	defer func() {
		cancel()
		loops.Wait()
	}()

	// Past an empty claim the worker touches the store no more: it is parked, or about to, on the wake alone.
	waitFor(t, "the worker to find the queue empty", func() bool { return empty.Load() >= 1 })

	_, err = runner.Enqueue(t.Context(), target, "build", "test", false)
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	waitFor(t, "the enqueued row to run", func() bool { return succeeded(t, st) == 1 })

	if n := asked.Load(); n != 0 {
		t.Fatalf("the watch asked %d times, want 0: the claim must not have waited on it", n)
	}
}
