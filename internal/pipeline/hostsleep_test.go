package pipeline

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/events"
)

// The same, across the seam: a job that RunJob runs is watched, and the note lands on that run before its last event.
func TestRunJobWatchesForItsHostSleeping(t *testing.T) {
	t.Parallel()

	cfg, job, st, provider := eventFixture(t)
	defer func() { _ = st.Close() }()
	defer func() { _ = provider.Close() }()

	ticks := make(chan time.Time)

	var (
		once      sync.Once
		collected []events.Event
		mu        sync.Mutex
	)

	bus := events.New(func(e events.Event) {
		mu.Lock()
		collected = append(collected, e)
		mu.Unlock()

		// The first step starting is a moment the watch is known to be running; each send returns once the watch has taken the tick.
		if e.Type == events.TypeStepStarted {
			once.Do(func() { sendTicks(ticks, hostSleepCheckEvery, 2*hostSleepCheckEvery+33*time.Minute) })
		}
	})

	err := RunJob(events.WithBus(context.Background(), bus), cfg, job, st, Run{Provider: provider, hostSleepTicks: ticks})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	bus.Close()

	mu.Lock()
	defer mu.Unlock()

	noted := slices.IndexFunc(collected, func(e events.Event) bool {
		return e.Type == events.TypeStepNote && e.Status == events.NoteWarn && strings.Contains(e.Text, "33m0s")
	})
	if noted < 0 {
		t.Fatalf("the run carries no note of its host's 33-minute sleep; events: %d", len(collected))
	}

	if last := collected[len(collected)-1]; last.Type != events.TypeJobFinished || collected[noted].RunID != last.RunID {
		t.Errorf("the note is not on the run, before its last event: note %+v, last %+v", collected[noted], last)
	}
}

// sendTicks sends a tick each offset from now, giving up on one the watch never takes so a broken watch fails the test rather than hanging it.
func sendTicks(ticks chan<- time.Time, offsets ...time.Duration) {
	now := time.Now()

	for _, offset := range offsets {
		select {
		case ticks <- now.Add(offset):
		case <-time.After(10 * time.Second):
		}
	}
}

// A laptop that sleeps mid-run left nothing in the run's record, and a 33-minute sleep was read as a model that stopped answering (#429). The run says so when its clock jumps.
func TestARunNotesThatItsHostSlept(t *testing.T) {
	t.Parallel()

	notes := make(chan events.Event, 4)
	bus := events.New(nil)
	stop := bus.Observe(func(e events.Event) {
		if e.Type == events.TypeStepNote {
			notes <- e
		}
	})

	t.Cleanup(func() { stop(); bus.Close() })

	ctx := events.WithRunID(events.WithBus(t.Context(), bus), "RUN")

	started := time.Date(2026, 12, 19, 21, 18, 0, 0, time.UTC)
	ticks := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		noteHostSleep(ctx, ticks, 15*time.Second, started)
	}()

	// On time, then a little late, as a loaded machine's tick is: neither is a sleep.
	ticks <- started.Add(15 * time.Second)
	ticks <- started.Add(50 * time.Second)
	// The next tick lands 33 minutes later by the wall clock, though only one interval of running time passed.
	ticks <- started.Add(50*time.Second + 15*time.Second + 33*time.Minute)

	close(ticks)
	<-done

	select {
	case note := <-notes:
		if note.Status != events.NoteWarn || note.RunID != "RUN" || !strings.Contains(note.Text, "33m0s") {
			t.Errorf("note = %+v, want a warning on the run naming the 33m0s gap", note)
		}
	default:
		t.Fatal("a 33-minute jump of the clock left no note on the run")
	}

	if len(notes) != 0 {
		t.Errorf("%d more note(s): a tick that was merely late was called a sleep", len(notes))
	}
}
