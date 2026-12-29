package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
)

// fanOut runs count items concurrently, bounded by limit, and returns once every admitted item has finished. It owns what in_parallel:, across: and ensemble: share: admission in declaration order, one execution log per item merged back in declaration order, and the recover.
//
// Slots are acquired HERE, in the parent, rather than inside each goroutine. That makes items start in declaration order — under a limit especially, "which two go first" is otherwise whichever goroutines the scheduler happened to run, which is nothing a pipeline author can reason about.
//
// admit runs after the slot is acquired, so its answer reflects the items that have actually finished; false stops admitting, and the items already in flight run to completion. Asking inside the goroutine would instead race every item that had already been admitted.
//
// A panic in run is recovered and handed to onPanic as that item's error, called before the slot is released: a panicking item must not take the daemon down, and it must not leak its slot or strand the items still waiting on one.
func fanOut(
	ctx context.Context, count, limit int,
	admit func(index int) bool,
	run func(ctx context.Context, index int),
	onPanic func(index int, err error),
) {
	fanOutThrough(ctx, newGate(limit, axisSlots{width: count}), admit, run, onPanic)
}

// fanOutThrough is fanOut under a gate of the caller's own, whose items need not start in declaration order.
func fanOutThrough(
	ctx context.Context, slots *gate,
	admit func(index int) bool,
	run func(ctx context.Context, index int),
	onPanic func(index int, err error),
) {
	for _, itemLog := range fanOutLogged(ctx, slots, admit, run, onPanic) {
		if itemLog != nil {
			mergeExecLog(ctx, itemLog)
		}
	}
}

// fanOutLogged is fanOut leaving each item's execution log to the caller, for a race: that keeps only its winner's.
func fanOutLogged(
	ctx context.Context, slots *gate,
	admit func(index int) bool,
	run func(ctx context.Context, index int),
	onPanic func(index int, err error),
) []*execLog {
	var (
		wg   sync.WaitGroup
		logs = make([]*execLog, len(slots.started))
	)

	for {
		index, ok := slots.next()
		if !ok || !admit(index) {
			break
		}

		wg.Add(1)

		// Each item records into its own log, merged back below — items finish in whatever order they finish, and recording as they go would make assert.execution nondeterministic.
		runCtx, itemLog := forkExecLog(ctx)
		logs[index] = itemLog

		// A get branch records its success without a runNonGetStep of its own to shadow the block's scope; sharing it, the siblings would race on the block's own node.
		runCtx, _ = withOwnNode(runCtx)

		go func() {
			defer wg.Done()
			defer slots.done(index)
			defer recoverBranch(ctx, "fanout.panic", index, onPanic)

			run(runCtx, index)
		}()
	}

	wg.Wait()

	return logs
}

// recoverBranch is the deferred recover shared by every goroutine that runs a branch: the panic becomes that branch's error via onPanic. It must be deferred directly, since recover only works in the deferred function itself.
func recoverBranch(ctx context.Context, msg string, index int, onPanic func(index int, err error)) {
	if p := recover(); p != nil {
		slog.ErrorContext(ctx, msg, "index", index, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
		onPanic(index, fmt.Errorf("panic: %v", p))
	}
}
