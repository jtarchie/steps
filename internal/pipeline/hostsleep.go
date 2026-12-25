package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jtarchie/steps/internal/events"
)

const (
	hostSleepCheckEvery = 15 * time.Second
	// hostSleepLeast is the smallest jump worth a note: far past a late tick on a loaded machine, far under any sleep that explains a timeout.
	hostSleepLeast = time.Minute
)

// watchHostSleep notes on ctx's run when this machine was suspended under it; stop ends the watch and waits for it. Timers do not run while a machine sleeps and the wall clock does, so the tick after a sleep arrives one interval of running time, and the whole sleep of wall time, after the one before.
func watchHostSleep(ctx context.Context, ticks <-chan time.Time) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	ticker := time.NewTicker(hostSleepCheckEvery)
	done := make(chan struct{})

	if ticks == nil {
		ticks = ticker.C
	}

	go func() {
		defer close(done)

		noteHostSleep(ctx, ticks, hostSleepCheckEvery, time.Now())
	}()

	return func() {
		cancel()
		ticker.Stop()
		<-done
	}
}

// noteHostSleep reads ticks sent every interval until ctx ends or ticks closes. Wall time only (Round(0) drops the monotonic reading), which is the clock a sleep moves.
func noteHostSleep(ctx context.Context, ticks <-chan time.Time, every time.Duration, last time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case now, open := <-ticks:
			if !open {
				return
			}

			if gap := now.Round(0).Sub(last.Round(0)) - every; gap >= hostSleepLeast {
				gap = gap.Round(time.Second)

				slog.WarnContext(ctx, "host.suspended", "for", gap)
				events.Note(ctx, events.NoteWarn, fmt.Sprintf("this machine's clock jumped %s ahead mid-run, so it was most likely asleep; timeouts kept counting through it", gap))
			}

			last = now
		}
	}
}
