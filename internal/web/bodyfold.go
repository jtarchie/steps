package web

import (
	"context"
	"sync"
)

// defaultBodyFoldSlots is how many whole-run folds the step-body route runs at once, server-wide.
const defaultBodyFoldSlots = 2

// bodyFolds gates the step-body route's whole-run folds (#433). One body costs a fold of the whole run, and a reader can ask for many at once: e opens every row, and a reload re-opens every remembered fold, so a 215-step run would otherwise fold itself once per visible body, concurrently, each holding the transcript in memory. Concurrent requests for one run SHARE a fold, and folds of different runs are BOUNDED by slots.
//
// Hand-rolled rather than x/sync/singleflight, which is not a direct dependency, and because what is needed differs from it: the leader folds under its own request's context, so no goroutine outlives a request, and a leader whose reader went away hands the work to a waiter rather than its cancellation.
type bodyFolds struct {
	mu       sync.Mutex
	inflight map[string]*bodyFold
	slots    chan struct{}
}

type bodyFold struct {
	done chan struct{}
	view runView
	err  error
	// waiters is how many readers joined it, read under bodyFolds.mu; it is what lets a test release a fold only once its readers are all waiting.
	waiters int
	// abandoned is a fold its leader's own cancellation ended, which a waiter retries rather than inherits.
	abandoned bool
}

func newBodyFolds(slots int) *bodyFolds {
	return &bodyFolds{inflight: map[string]*bodyFold{}, slots: make(chan struct{}, slots)}
}

// view answers fold's result for key, sharing a fold already running for it. fold is the caller's own closure, so a leader folds under its own request.
func (b *bodyFolds) view(ctx context.Context, key string, fold func() (runView, error)) (runView, error) {
	for {
		b.mu.Lock()

		if running, ok := b.inflight[key]; ok {
			running.waiters++
			b.mu.Unlock()

			select {
			case <-running.done:
			case <-ctx.Done():
				return runView{}, ctx.Err() //nolint:wrapcheck // the caller's own cancellation, said as itself
			}

			if running.abandoned {
				continue
			}

			return running.view, running.err
		}

		mine := &bodyFold{done: make(chan struct{})}
		b.inflight[key] = mine
		b.mu.Unlock()

		return b.settle(ctx, key, mine, fold)
	}
}

// settle runs the leader's fold and retires it. Deferred, because the router recovers a panic and keeps serving: a fold left in inflight would hang every later request for its run until a restart. A panicked fold is abandoned, so a waiter tries for itself.
func (b *bodyFolds) settle(ctx context.Context, key string, mine *bodyFold, fold func() (runView, error)) (runView, error) {
	mine.abandoned = true

	defer func() {
		b.mu.Lock()
		delete(b.inflight, key)
		b.mu.Unlock()
		close(mine.done)
	}()

	mine.view, mine.err = b.lead(ctx, fold)
	mine.abandoned = mine.err != nil && ctx.Err() != nil

	return mine.view, mine.err
}

func (b *bodyFolds) lead(ctx context.Context, fold func() (runView, error)) (runView, error) {
	select {
	case b.slots <- struct{}{}:
	case <-ctx.Done():
		return runView{}, ctx.Err() //nolint:wrapcheck // the caller's own cancellation, said as itself
	}

	defer func() { <-b.slots }()

	return fold()
}
