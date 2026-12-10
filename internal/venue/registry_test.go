package venue

// Scopes sharing one Registry, against the fake clouds.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/events"
)

func boxWorker(t *testing.T, raw string) map[string]Worker {
	t.Helper()

	worker, err := ParseWorker(raw)
	if err != nil {
		t.Fatalf("ParseWorker(%q): %v", raw, err)
	}

	return map[string]Worker{"box": worker}
}

func mustResolve(t *testing.T, leases *Leases) Worker {
	t.Helper()

	worker, err := leases.Resolve(context.Background(), "box")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	return worker
}

func mustRelease(t *testing.T, leases *Leases) {
	t.Helper()

	mustReleaseWith(context.Background(), t, leases)
}

func mustReleaseWith(ctx context.Context, t *testing.T, leases *Leases) {
	t.Helper()

	err := leases.ReleaseAll(ctx)
	if err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}
}

func (f *fakeEC2) counts() (started, stopped, terminated int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.started), len(f.stopped), len(f.terminated)
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// The collision this registry exists for: one job's end used to stop the instance another job was mid-step on.
func TestRegistryStopsAMachineOnlyAfterItsLastUser(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	workers := boxWorker(t, "aws://stopped/i-0abc123def456789")
	registry := NewRegistry("")
	first := registry.Leases(workers)
	second := registry.Leases(workers)

	mustResolve(t, first)
	mustResolve(t, second)
	mustRelease(t, second)

	if started, stopped, _ := fake.counts(); started != 1 || stopped != 0 {
		t.Fatalf("after one of two users left: %d starts, %d stops — want one start and the machine still up", started, stopped)
	}

	mustRelease(t, first)

	if _, stopped, _ := fake.counts(); stopped != 1 {
		t.Fatalf("after the last user left: %d stops, want 1", stopped)
	}
}

// The window is held on the registry's timer: a poll that waited it out would drop its next tick.
func TestRegistryKeepsAnIdleMachineForTheNextUser(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	workers := boxWorker(t, "aws://stopped/i-0abc123def456789?idle=300ms")
	registry := NewRegistry("")
	poll := registry.Leases(workers)

	mustResolve(t, poll)

	started := time.Now()

	mustRelease(t, poll)

	if elapsed := time.Since(started); elapsed > 150*time.Millisecond {
		t.Errorf("releasing took %s: the scope waited out ?idle= itself", elapsed)
	}

	next := registry.Leases(workers)
	mustResolve(t, next)
	mustRelease(t, next)

	if starts, stops, _ := fake.counts(); starts != 1 || stops != 0 {
		t.Fatalf("inside the window: %d starts, %d stops — want the next user to find the machine warm", starts, stops)
	}

	eventually(t, "the machine parked once its window ran out", func() bool {
		_, stopped, _ := fake.counts()

		return stopped == 1
	})
}

// Shutdown is when a machine kept warm for a user that will never come has to go back, rather than bill until somebody notices.
func TestRegistryCloseGivesBackWhatItKeptWarm(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	registry := NewRegistry("")
	leases := registry.Leases(boxWorker(t, "aws://stopped/i-0abc123def456789?idle=1h"))

	mustResolve(t, leases)
	mustRelease(t, leases)

	closed := make(chan error, 1)

	go func() { closed <- registry.Close(context.Background()) }()

	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close never returned: it waited out the idle window rather than giving the machine back")
	}

	if _, stopped, _ := fake.counts(); stopped != 1 {
		t.Fatalf("after Close: %d stops, want the warm machine parked", stopped)
	}
}

// Sticky past its own users — kept "warm" like a machine — one exhausted spot pool would refuse every later job for the life of the daemon.
func TestRegistryForgetsAFailedAcquisition(t *testing.T) {
	fake := &fakeEC2{fleetEmpty: true}
	seamEC2(t, fake)

	workers := boxWorker(t, "aws://launch/lt-0def4567890abcde?idle=1h")
	registry := NewRegistry("")

	t.Cleanup(func() { _ = registry.Close(context.Background()) })

	first := registry.Leases(workers)

	_, err := first.Resolve(context.Background(), "box")
	if err == nil {
		t.Fatal("an empty pool produced a machine")
	}

	mustRelease(t, first)

	fake.mu.Lock()
	fake.fleetEmpty = false
	fake.mu.Unlock()

	second := registry.Leases(workers)
	mustResolve(t, second)
	mustRelease(t, second)
}

// Whoever watches the machine die retires it for every scope, and it still goes back when the last scope that used it ends.
func TestRegistryRetiresAnEvictedMachineForEveryUser(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	workers := boxWorker(t, "aws://launch/lt-0def4567890abcde")
	registry := NewRegistry("")
	watcher := registry.Leases(workers)
	sibling := registry.Leases(workers)

	dead := mustResolve(t, watcher)
	mustResolve(t, sibling)

	watcher.Abandon("box", dead)
	mustResolve(t, sibling)

	fake.mu.Lock()
	fleets := len(fake.fleets)
	fake.mu.Unlock()

	if fleets != 2 {
		t.Fatalf("fleets = %d, want the sibling's next step on a fresh machine", fleets)
	}

	mustRelease(t, watcher)

	if _, _, terminated := fake.counts(); terminated != 0 {
		t.Fatalf("%d terminates while the sibling still counted toward the dead machine", terminated)
	}

	mustRelease(t, sibling)

	if _, _, terminated := fake.counts(); terminated != 2 {
		t.Fatalf("%d terminates, want the dead machine and its replacement both given back", terminated)
	}
}

// A parked instance found running may be anybody's work in progress, so steps stops only what it started.
func TestParkedRungLeavesAMachineItDidNotStartRunning(t *testing.T) {
	fake := &fakeEC2{alreadyRunning: true}
	seamEC2(t, fake)

	leases := NewLeases(boxWorker(t, "aws://stopped/i-0abc123def456789"))

	var notes bytes.Buffer

	resolved := mustResolveTag(events.WithOutput(context.Background(), events.Output{Stdout: &notes}), t, leases, "box")
	mustRelease(t, leases)

	assertAdoptedWarning(t, notes.String(), "i-0abc123def456789")

	if resolved.Instance != "i-0abc123def456789" {
		t.Errorf("resolved = %+v, want the running instance", resolved)
	}

	if started, stopped, _ := fake.counts(); started != 0 || stopped != 0 {
		t.Errorf("%d starts, %d stops on a machine steps did not start — want neither", started, stopped)
	}
}

func TestGCPParkedRungLeavesAMachineItDidNotStartRunning(t *testing.T) {
	fake := &fakeGCE{statuses: []string{"RUNNING"}}
	seamGCP(t, fake, nil)

	leases := NewLeases(boxWorker(t, "gcp://stopped/worker-1?project=test-project&zone=us-central1-a"))

	var notes bytes.Buffer

	resolved := mustResolveTag(events.WithOutput(context.Background(), events.Output{Stdout: &notes}), t, leases, "box")
	mustRelease(t, leases)

	assertAdoptedWarning(t, notes.String(), "worker-1")

	if resolved.Instance != "worker-1" || resolved.Rung != RungStatic {
		t.Errorf("resolved = %+v, want worker-1 as a static worker", resolved)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.starts) != 0 || len(fake.stops) != 0 {
		t.Errorf("starts = %v, stops = %v on a machine steps did not start — want neither", fake.starts, fake.stops)
	}
}

// A crashed steps leaves every machine it started running, and the restarted one adopts them all: nothing but this warning says one is billing.
func assertAdoptedWarning(t *testing.T, notes, instance string) {
	t.Helper()

	if !strings.Contains(notes, "warning: ") || !strings.Contains(notes, instance) || !strings.Contains(notes, "still billing") {
		t.Errorf("notes = %q, want a warning naming %s as adopted and billing", notes, instance)
	}
}

// parkedFake is the parked rung's contract with no cloud behind it: a machine found running is used and never parked, and one found parked is started and parked again by its release, which a test can hold in flight.
type parkedFake struct {
	mu      sync.Mutex
	running bool
	starts  int
	stops   int
	// parking hears each park as it is issued, and landing holds it there until the test lets it land.
	parking chan struct{}
	landing chan struct{}
}

func (p *parkedFake) acquire(ctx context.Context, worker Worker) (Worker, func(context.Context) error, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.running {
		noteAdopted(ctx, worker)

		return worker.asStatic(worker.Instance), nil, nil
	}

	p.running = true
	p.starts++

	return worker.asStatic(worker.Instance), p.park, nil
}

func (p *parkedFake) park(context.Context) error {
	if p.parking != nil {
		p.parking <- struct{}{}
	}

	if p.landing != nil {
		<-p.landing
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	p.running = false
	p.stops++

	return nil
}

// reclaim is the cloud stopping the machine on its own account, as a spot interruption does.
func (p *parkedFake) reclaim() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.running = false
}

func (p *parkedFake) state() (running bool, starts, stops int) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.running, p.starts, p.stops
}

// holdLanding makes the fake's parks wait for the returned func, which the test's end also calls so no park outlives it.
func holdLanding(t *testing.T, fake *parkedFake) func() {
	t.Helper()

	fake.parking, fake.landing = make(chan struct{}, 1), make(chan struct{})
	land := sync.OnceFunc(func() { close(fake.landing) })
	t.Cleanup(land)

	return land
}

func usersOf(r *Registry) int {
	r.mu.Lock()
	defer r.mu.Unlock()

	users := 0
	for _, held := range r.current {
		users += held.refs
	}

	return users
}

func within[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()

	select {
	case got := <-ch:
		return got
	case <-time.After(5 * time.Second):
		t.Fatalf("never happened: %s", what)

		var zero T

		return zero
	}
}

// A resolver that gives up mid-acquisition answers only for itself: its cancellation, kept as the entry's answer, failed every scope sharing the machine for as long as any of them held it.
func TestRegistryKeepsNoAcquisitionItsResolverAbandoned(t *testing.T) {
	inFlight := make(chan struct{})

	var calls atomic.Int32

	registry := NewRegistryWith(func(ctx context.Context, worker Worker) (Worker, func(context.Context) error, error) {
		if calls.Add(1) == 1 {
			close(inFlight)
			<-ctx.Done()

			return Worker{}, nil, fmt.Errorf("starting %s: %w", worker.Instance, ctx.Err())
		}

		return worker.asStatic(worker.Instance), nil, nil
	})

	workers := boxWorker(t, "aws://stopped/i-0abc123def456789")
	webhook := registry.Leases(workers)
	job := registry.Leases(workers)

	ctx, cancel := context.WithCancel(context.Background())
	abandoned := make(chan error, 1)

	go func() {
		_, err := webhook.Resolve(ctx, "box")
		abandoned <- err
	}()

	within(t, "the webhook's acquisition started", inFlight)

	resolved := make(chan error, 1)

	go func() {
		_, err := job.Resolve(context.Background(), "box")
		resolved <- err
	}()

	eventually(t, "the job waits on the same machine", func() bool { return usersOf(registry) == 2 })
	cancel()

	err := within(t, "the webhook gave up", abandoned)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the webhook's resolve: %v, want its own cancellation", err)
	}

	err = within(t, "the job resolved", resolved)
	if err != nil {
		t.Fatalf("the job's resolve: %v — it was handed the webhook's cancellation", err)
	}

	if n := calls.Load(); n != 2 {
		t.Errorf("%d acquisitions, want the job acquiring for itself once the webhook gave up", n)
	}

	mustRelease(t, webhook)
	mustRelease(t, job)
}

// A park that has not landed is still the registry's business: forgotten before its Stop, a scope resolving in between found the instance running, took it with no release of its own, and then had it parked underneath it.
func TestRegistryWaitsForAParkToLandBeforeTakingTheMachine(t *testing.T) {
	fake := &parkedFake{}
	land := holdLanding(t, fake)
	registry := NewRegistryWith(fake.acquire)
	workers := boxWorker(t, "aws://stopped/i-0abc123def456789")
	first := registry.Leases(workers)

	mustResolve(t, first)

	released := make(chan error, 1)

	go func() { released <- first.ReleaseAll(context.Background()) }()

	within(t, "the park was issued", fake.parking)

	second := registry.Leases(workers)
	resolved := make(chan error, 1)

	go func() {
		_, err := second.Resolve(context.Background(), "box")
		resolved <- err
	}()

	select {
	case err := <-resolved:
		t.Fatalf("resolved (%v) while the last park was still in flight", err)
	case <-time.After(100 * time.Millisecond):
	}

	land()

	err := within(t, "the park landed", released)
	if err != nil {
		t.Fatalf("first release: %v", err)
	}

	err = within(t, "the second user resolved", resolved)
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}

	if running, starts, _ := fake.state(); !running || starts != 2 {
		t.Fatalf("running=%v after %d starts — want the second user on a machine it started itself, after the park", running, starts)
	}

	mustRelease(t, second)

	if running, _, stops := fake.state(); running || stops != 2 {
		t.Errorf("running=%v after %d stops — want the second user's machine parked by its own release", running, stops)
	}
}

// A parked machine outlives its evictions under one entry: retired and replaced, the dead entry and its replacement named one instance, and whichever ended first parked it under the other.
func TestRegistryParksARestartedMachineOnlyAfterItsLastUser(t *testing.T) {
	fake := &parkedFake{}
	registry := NewRegistryWith(fake.acquire)
	workers := boxWorker(t, "aws://stopped/i-0abc123def456789")
	evicted := registry.Leases(workers)
	dead := mustResolve(t, evicted)

	fake.reclaim()
	evicted.Abandon("box", dead)
	mustResolve(t, evicted)

	joined := registry.Leases(workers)
	mustResolve(t, joined)
	mustRelease(t, evicted)

	if running, starts, stops := fake.state(); !running {
		t.Fatalf("after the evicted job ended: %d starts, %d stops and the machine parked — under a job still on it", starts, stops)
	}

	mustRelease(t, joined)

	if running, starts, stops := fake.state(); running || starts != 2 || stops != 1 {
		t.Errorf("running=%v, %d starts, %d stops — want the restarted machine parked once, by its last user", running, starts, stops)
	}
}

// Re-acquired while still running — the notice came, the stop has not — it is still the machine steps started, so it is still parked at the end.
func TestRegistryStillParksAMachineReacquiredRunning(t *testing.T) {
	fake := &parkedFake{}
	registry := NewRegistryWith(fake.acquire)
	job := registry.Leases(boxWorker(t, "aws://stopped/i-0abc123def456789"))
	dying := mustResolve(t, job)

	var notes bytes.Buffer

	job.Abandon("box", dying)
	mustResolveTag(events.WithOutput(context.Background(), events.Output{Stdout: &notes}), t, job, "box")
	mustRelease(t, job)

	// Not adopted: warning here would tell the operator to stop a machine steps is about to park itself.
	if strings.Contains(notes.String(), "warning:") || !strings.Contains(notes.String(), "steps' own earlier start") {
		t.Errorf("notes = %q, want the re-acquisition noted as steps' own, not warned about", notes.String())
	}

	if running, starts, stops := fake.state(); running || starts != 1 || stops != 1 {
		t.Errorf("running=%v, %d starts, %d stops — want the machine steps started parked at the end", running, starts, stops)
	}
}

// Every spelling of one parked instance is one machine with one count: as two entries they were two owners, and the first to finish parked it under the other.
func TestRegistryCountsEverySpellingOfAParkedMachine(t *testing.T) {
	fake := &parkedFake{}
	registry := NewRegistryWith(fake.acquire)
	plain := registry.Leases(boxWorker(t, "aws://stopped/i-0abc123def456789"))
	rooted := registry.Leases(boxWorker(t, "aws://stopped/i-0abc123def456789?idle=1h"))

	mustResolve(t, plain)
	mustResolve(t, rooted)

	mustRelease(t, plain)

	if running, _, _ := fake.state(); !running {
		t.Fatal("the first spelling's end parked the machine the second was still on")
	}

	mustRelease(t, rooted)

	// Kept for the longest window any spelling asked for, not the one the first user happened to write.
	if running, starts, stops := fake.state(); !running || starts != 1 || stops != 0 {
		t.Fatalf("running=%v, %d starts, %d stops — want one machine, kept warm for the ?idle= one spelling asked for", running, starts, stops)
	}

	err := registry.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, _, stops := fake.state(); stops != 1 {
		t.Errorf("%d stops after Close, want the warm machine parked", stops)
	}
}

// A machine still in use at shutdown — a webhook's check, cancelled along with everything else — goes back once its user lets go, and Close waits for that rather than leaving it to bill after the process has gone.
func TestRegistryCloseWaitsForAMachineStillInUse(t *testing.T) {
	fake := &parkedFake{}
	registry := NewRegistryWith(fake.acquire)
	webhook := registry.Leases(boxWorker(t, "aws://stopped/i-0abc123def456789?idle=1h"))

	mustResolve(t, webhook)

	closed := make(chan error, 1)

	go func() { closed <- registry.Close(context.Background()) }()

	select {
	case err := <-closed:
		t.Fatalf("Close returned (%v) while a scope still held a machine", err)
	case <-time.After(100 * time.Millisecond):
	}

	mustRelease(t, webhook)

	err := within(t, "Close returned", closed)
	if err != nil {
		t.Fatalf("Close: %v", err)
	}

	if running, _, stops := fake.state(); running || stops != 1 {
		t.Errorf("running=%v after %d stops — want the machine given back at its user's end, idle window or not", running, stops)
	}
}

// When Close stops waiting, what a wedged scope still holds goes back anyway: the process is exiting, and the scope with it.
func TestRegistryCloseGivesBackWhatIsStillHeldWhenItStopsWaiting(t *testing.T) {
	stillHeld := func(t *testing.T, closing func(*Registry) error) {
		t.Helper()

		fake := &parkedFake{}
		land := holdLanding(t, fake)
		registry := NewRegistryWith(fake.acquire)
		wedged := registry.Leases(boxWorker(t, "aws://stopped/i-0abc123def456789"))

		mustResolve(t, wedged)

		started := time.Now()
		closed := make(chan error, 1)

		go func() { closed <- closing(registry) }()

		within(t, "Close gave the machine back", fake.parking)

		// The wedged scope lets go while that give-back is still in flight.
		released := make(chan error, 1)

		go func() { released <- wedged.ReleaseAll(context.Background()) }()

		eventually(t, "the wedged scope let go", func() bool { return usersOf(registry) == 0 })
		land()

		err := within(t, "Close returned", closed)
		if err != nil {
			t.Fatalf("Close: %v", err)
		}

		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Errorf("Close took %s", elapsed)
		}

		err = within(t, "the late release returned", released)
		if err != nil {
			t.Fatalf("late release: %v", err)
		}

		if running, _, stops := fake.state(); running || stops != 1 {
			t.Errorf("running=%v after %d stops — want the machine given back once, as the process exits", running, stops)
		}
	}

	t.Run("at its own bound", func(t *testing.T) {
		previous := closeWait
		closeWait = 50 * time.Millisecond

		t.Cleanup(func() { closeWait = previous })

		stillHeld(t, func(r *Registry) error { return r.Close(context.Background()) })
	})

	t.Run("at its caller's deadline", func(t *testing.T) {
		previous := closeWait
		closeWait = 10 * time.Second

		t.Cleanup(func() { closeWait = previous })

		stillHeld(t, func(r *Registry) error {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()

			return r.Close(ctx)
		})
	})
}

// A park that never lands is not waited on forever, and a user that gives up waiting takes nothing: either way the next user fails rather than taking a machine about to be parked underneath it.
func TestRegistryGivesUpOnAParkThatNeverLands(t *testing.T) {
	previous := parkWait
	parkWait = 50 * time.Millisecond

	t.Cleanup(func() { parkWait = previous })

	fake := &parkedFake{}
	land := holdLanding(t, fake)
	registry := NewRegistryWith(fake.acquire)
	workers := boxWorker(t, "aws://stopped/i-0abc123def456789")
	first := registry.Leases(workers)

	mustResolve(t, first)

	released := make(chan error, 1)

	go func() { released <- first.ReleaseAll(context.Background()) }()

	within(t, "the park was issued", fake.parking)

	_, err := registry.Leases(workers).Resolve(context.Background(), "box")
	if err == nil {
		t.Error("resolved onto a machine whose park never landed")
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = registry.Leases(workers).Resolve(cancelled, "box")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("a resolver that left while waiting: %v, want its cancellation", err)
	}

	land()

	err = within(t, "the park landed", released)
	if err != nil {
		t.Fatalf("first release: %v", err)
	}

	if _, starts, _ := fake.state(); starts != 1 {
		t.Errorf("%d starts, want nothing acquired while the park was in flight", starts)
	}
}

// Close that stops waiting while a scope's own give-back is in flight waits on it through the lease: taken out again, the entry was given back twice and its gone channel closed twice.
func TestRegistryCloseWaitsOnAGiveBackAlreadyInFlight(t *testing.T) {
	previous := closeWait
	closeWait = 50 * time.Millisecond

	t.Cleanup(func() { closeWait = previous })

	fake := &parkedFake{}
	land := holdLanding(t, fake)
	registry := NewRegistryWith(fake.acquire)
	job := registry.Leases(boxWorker(t, "aws://stopped/i-0abc123def456789"))

	mustResolve(t, job)

	released := make(chan error, 1)

	go func() { released <- job.ReleaseAll(context.Background()) }()

	within(t, "the job's park was issued", fake.parking)

	closed := make(chan error, 1)

	go func() { closed <- registry.Close(context.Background()) }()

	select {
	case err := <-closed:
		t.Fatalf("Close returned (%v) while a park was still landing", err)
	case <-time.After(200 * time.Millisecond):
	}

	land()

	err := within(t, "Close returned", closed)
	if err != nil {
		t.Fatalf("Close: %v", err)
	}

	err = within(t, "the job's release returned", released)
	if err != nil {
		t.Fatalf("release: %v", err)
	}

	if running, _, stops := fake.state(); running || stops != 1 {
		t.Errorf("running=%v after %d stops — want the machine parked once, by the give-back already in flight", running, stops)
	}
}

// parkedIn waits for a goroutine asleep on a mutex inside frame, so two lockers queued on one mutex are woken in the order the test parked them.
func parkedIn(t *testing.T, frame string) {
	t.Helper()

	eventually(t, "a goroutine asleep on a mutex in "+frame, func() bool {
		buf := make([]byte, 1<<20)

		for _, stack := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(stack, "[sync.Mutex.Lock") && strings.Contains(stack, frame) {
				return true
			}
		}

		return false
	})
}

// A sibling re-resolving between an abandon's retire and its bookkeeping has already moved the dead machine aside; redone, the abandon counted the dead machine twice and lost the replacement, giving one back under another scope and leaking the other.
func TestRegistryAbandonRacingASiblingsResolveCountsEachMachineOnce(t *testing.T) {
	var (
		mu       sync.Mutex
		acquired int
		released = map[string]int{}
	)

	registry := NewRegistryWith(func(_ context.Context, worker Worker) (Worker, func(context.Context) error, error) {
		mu.Lock()
		defer mu.Unlock()

		acquired++
		machine := worker.asStatic(fmt.Sprintf("i-%d", acquired))

		return machine, func(context.Context) error {
			mu.Lock()
			defer mu.Unlock()

			released[machine.Instance]++

			return nil
		}, nil
	})

	workers := boxWorker(t, "aws://launch/lt-0def4567890abcde")
	job := registry.Leases(workers)
	other := registry.Leases(workers)

	dead := mustResolve(t, job)
	mustResolve(t, other)

	registry.mu.Lock()

	abandoned := make(chan struct{})

	go func() {
		defer close(abandoned)
		job.Abandon("box", dead)
	}()

	parkedIn(t, "venue.(*Registry).retire(")

	resolved := make(chan error, 1)

	go func() {
		_, err := job.Resolve(context.Background(), "box")
		resolved <- err
	}()

	parkedIn(t, "venue.(*Registry).isRetired(")
	registry.mu.Unlock()

	within(t, "the abandon returned", abandoned)

	err := within(t, "the sibling resolved", resolved)
	if err != nil {
		t.Fatalf("sibling's resolve: %v", err)
	}

	mu.Lock()
	n := acquired
	mu.Unlock()

	if n != 2 {
		t.Fatalf("%d acquisitions: the sibling resolved before the abandon retired the machine, which is not the order this test arranges", n)
	}

	mustRelease(t, job)

	mu.Lock()
	early, fresh := released[dead.Instance], released["i-2"]
	mu.Unlock()

	if early != 0 || fresh != 1 {
		t.Fatalf("after the job ended: the dead machine given back %d times while another scope still held it, the replacement %d times — want 0 and 1", early, fresh)
	}

	mustRelease(t, other)

	mu.Lock()
	defer mu.Unlock()

	if released[dead.Instance] != 1 {
		t.Errorf("the dead machine given back %d times after its last user, want 1", released[dead.Instance])
	}
}

// countingAcquirer numbers each machine it launches and counts every give-back, per machine.
type countingAcquirer struct {
	mu       sync.Mutex
	acquired int
	released map[string]int
}

func (c *countingAcquirer) acquire(_ context.Context, worker Worker) (Worker, func(context.Context) error, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.acquired++
	machine := worker.asStatic(fmt.Sprintf("i-%d", c.acquired))

	return machine, func(context.Context) error {
		c.mu.Lock()
		defer c.mu.Unlock()

		if c.released == nil {
			c.released = map[string]int{}
		}

		c.released[machine.Instance]++

		return nil
	}, nil
}

func mustResolveTag(ctx context.Context, t *testing.T, leases *Leases, tag string) Worker {
	t.Helper()

	worker, err := leases.Resolve(ctx, tag)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", tag, err)
	}

	return worker
}

func mustParse(t *testing.T, raw string) Worker {
	t.Helper()

	worker, err := ParseWorker(raw)
	if err != nil {
		t.Fatalf("ParseWorker(%q): %v", raw, err)
	}

	return worker
}

func (c *countingAcquirer) counts() (int, map[string]int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.acquired, maps.Clone(c.released)
}

// Two pipelines set with their own vars spelling one worker slightly differently is ordinary, and each extra spelling was an extra spot instance billing for the same work.
func TestRegistryLaunchesOneMachineForEverySpellingOfATemplate(t *testing.T) {
	fake := &countingAcquirer{}
	registry := NewRegistryWith(fake.acquire)
	first := registry.Leases(boxWorker(t, "aws://launch/lt-0def4567890abcde?version=1&idle=5m"))
	second := registry.Leases(boxWorker(t, "aws://launch/lt-0def4567890abcde?idle=10m&version=1"))
	third := registry.Leases(boxWorker(t, "aws://launch/lt-0def4567890abcde?version=1&idle=1m&capacity=od"))

	var notes bytes.Buffer

	ctx := events.WithOutput(context.Background(), events.Output{Stdout: &notes})

	onFirst := mustResolve(t, first)

	onSecond := mustResolveTag(ctx, t, second, "box")

	mustResolve(t, third)

	if acquired, _ := fake.counts(); acquired != 1 {
		t.Fatalf("%d acquisitions, want every spelling on one machine", acquired)
	}

	if onSecond.URL != onFirst.URL {
		t.Errorf("the second spelling dials %q, want the shared machine %q", onSecond.URL, onFirst.URL)
	}

	joined := "worker aws://launch/lt-0def4567890abcde?idle=10m&version=1: sharing aws://launch/lt-0def4567890abcde?version=1&idle=5m's machine"
	if !strings.Contains(notes.String(), joined) {
		t.Errorf("notes = %q, want the join named", notes.String())
	}

	mustRelease(t, first)
	mustRelease(t, third)
	notes.Reset()

	mustReleaseWith(ctx, t, second)

	if _, released := fake.counts(); len(released) != 0 {
		t.Fatalf("given back %v inside the idle window", released)
	}

	kept := "worker aws://launch/lt-0def4567890abcde?idle=10m&version=1: nothing is using it; keeping it for 10m0s"
	if !strings.Contains(notes.String(), kept) {
		t.Errorf("notes = %q, want the spelling whose ?idle= is honored named with its window", notes.String())
	}

	err := registry.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, released := fake.counts(); released["i-1"] != 1 || len(released) != 1 {
		t.Errorf("given back %v after Close, want the one machine once", released)
	}
}

func TestRegistryKeysALaunchedMachineOnWhatDecidesIt(t *testing.T) {
	const lt = "aws://launch/lt-0def4567890abcde"

	cases := []struct {
		name  string
		one   string
		other string
		want  int
	}{
		{"parameter order", lt + "?version=1&capacity=spot", lt + "?capacity=spot&version=1", 1},
		{"on-demand spelled out", lt + "?capacity=od", lt, 1},
		{"default version spelled out", lt + "?version=default", lt, 1},
		{"default version in EC2's spelling", lt + "?version=$Default", lt, 1},
		{"gcp idle", "gcp://launch/tpl-1?project=p&zone=us-central1-a&idle=5m", "gcp://launch/tpl-1?zone=us-central1-a&project=p", 1},
		{"another version", lt + "?version=1", lt + "?version=2", 2},
		{"latest is not a number", lt + "?version=$Latest", lt + "?version=1", 2},
		{"another capacity", lt + "?capacity=spot", lt + "?capacity=od", 2},
		{"another region", lt + "?region=us-east-1", lt + "?region=us-west-2", 2},
		{"another template", lt, "aws://launch/lt-0aaa4567890abcde", 2},
		{"gcp zone", "gcp://launch/tpl-1?project=p&zone=us-central1-a", "gcp://launch/tpl-1?project=p&zone=us-central1-b", 2},
		{"gcp project", "gcp://launch/tpl-1?project=p&zone=us-central1-a", "gcp://launch/tpl-1?project=q&zone=us-central1-a", 2},
		// The ponytail on registryKey: an ambient location is not resolved before keying.
		{"gcp ambient zone", "gcp://launch/tpl-1?project=p", "gcp://launch/tpl-1?project=p&zone=us-central1-a", 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &countingAcquirer{}
			registry := NewRegistryWith(fake.acquire)

			for _, raw := range []string{tc.one, tc.other} {
				leases := registry.Leases(boxWorker(t, raw))
				mustResolve(t, leases)
				t.Cleanup(func() { mustRelease(t, leases) })
			}

			if acquired, _ := fake.counts(); acquired != tc.want {
				t.Errorf("%q and %q: %d acquisitions, want %d", tc.one, tc.other, acquired, tc.want)
			}
		})
	}
}

// Two spellings never shared an entry before, so whoever watches the shared machine die has to retire it for the other spelling too — including when the machine was acquired under the other's spelling.
func TestRegistryRetiresASharedLaunchForEverySpelling(t *testing.T) {
	fake := &countingAcquirer{}
	registry := NewRegistryWith(fake.acquire)
	plain := registry.Leases(boxWorker(t, "aws://launch/lt-0def4567890abcde?version=1"))
	other := registry.Leases(boxWorker(t, "aws://launch/lt-0def4567890abcde?version=1&idle=0s"))

	mustResolve(t, plain)

	dead := mustResolve(t, other)

	// plain acquired it, other watched it die.
	other.Abandon("box", dead)

	if fresh := mustResolve(t, plain); fresh.Instance != "i-2" {
		t.Fatalf("plain resolved to %q, want a fresh machine", fresh.URL)
	}

	if onOther := mustResolve(t, other); onOther.Instance != "i-2" {
		t.Fatalf("other resolved to %q, want the replacement", onOther.URL)
	}

	mustRelease(t, plain)

	if _, released := fake.counts(); len(released) != 0 {
		t.Fatalf("given back %v while other still counted toward both machines", released)
	}

	mustRelease(t, other)

	if acquired, released := fake.counts(); acquired != 2 || released["i-1"] != 1 || released["i-2"] != 1 {
		t.Errorf("%d acquisitions, given back %v — want each of two machines given back once", acquired, released)
	}
}

// One scope mapping two tags to one template holds the entry twice, and has to let go of it exactly that often.
func TestRegistryCountsOneMachineUnderTwoTagsOfOneScope(t *testing.T) {
	a := mustParse(t, "aws://launch/lt-0def4567890abcde?version=1&region=us-east-1")
	b := mustParse(t, "aws://launch/lt-0def4567890abcde?region=us-east-1&version=1")
	ctx := context.Background()

	fake := &countingAcquirer{}
	registry := NewRegistryWith(fake.acquire)
	job := registry.Leases(map[string]Worker{"a": a, "b": b})
	other := registry.Leases(map[string]Worker{"a": a})

	onA := mustResolveTag(ctx, t, job, "a")
	onB := mustResolveTag(ctx, t, job, "b")

	if acquired, _ := fake.counts(); acquired != 1 || onA.Instance != onB.Instance {
		t.Fatalf("%d acquisitions, tags on %q and %q — want one machine", acquired, onA.URL, onB.URL)
	}

	mustResolveTag(ctx, t, other, "a")

	job.Abandon("a", onA)

	if onB = mustResolveTag(ctx, t, job, "b"); onB.Instance != "i-2" {
		t.Fatalf("tag b resolved to %q after tag a watched the machine die, want a fresh one", onB.URL)
	}

	mustRelease(t, job)

	if _, released := fake.counts(); released["i-1"] != 0 || released["i-2"] != 1 {
		t.Fatalf("given back %v while another scope still held the dead machine, want only the replacement", released)
	}

	mustRelease(t, other)

	if _, released := fake.counts(); released["i-1"] != 1 || released["i-2"] != 1 {
		t.Errorf("given back %v, want each machine once", released)
	}
}

// A releaser's idle note and a joiner's longer ?idle= are two goroutines under steps web, and the note used to read what the joiner writes after letting go of the registry's lock. The joiner sleeps rather than waiting on the release: a sync would order the two and hide the race from -race, and the wall-clock gap is only what makes the write land after the read.
func TestRegistryNamesTheIdleWindowWithoutRacingAJoiner(t *testing.T) {
	fake := &countingAcquirer{}
	registry := NewRegistryWith(fake.acquire)
	short := registry.Leases(boxWorker(t, "aws://launch/lt-0def4567890abcde?idle=5m"))
	long := registry.Leases(boxWorker(t, "aws://launch/lt-0def4567890abcde?idle=10m"))

	mustResolve(t, short)

	errs := make(chan error, 2)

	go func() { errs <- short.ReleaseAll(context.Background()) }()

	go func() {
		time.Sleep(100 * time.Millisecond)

		_, err := long.Resolve(context.Background(), "box")
		errs <- err
	}()

	for range 2 {
		err := <-errs
		if err != nil {
			t.Fatalf("release or join: %v", err)
		}
	}

	mustRelease(t, long)

	err := registry.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}

	if acquired, released := fake.counts(); acquired != 1 || released["i-1"] != 1 {
		t.Errorf("%d acquisitions, given back %v — want one machine, given back once", acquired, released)
	}
}

// With no ?idle= the machine goes back before the last user's release returns, so a failed give-back reaches that user instead of a log line.
func TestRegistryGivesBackAMachineWithNoWindowBeforeReleaseReturns(t *testing.T) {
	refused := errors.New("terminate refused")
	registry := NewRegistryWith(func(_ context.Context, worker Worker) (Worker, func(context.Context) error, error) {
		return worker.asStatic("i-1"), func(context.Context) error { return refused }, nil
	})
	leases := registry.Leases(boxWorker(t, "aws://launch/lt-0def4567890abcde"))

	mustResolve(t, leases)

	err := leases.ReleaseAll(context.Background())
	if !errors.Is(err, refused) {
		t.Errorf("ReleaseAll = %v, want the give-back's own failure", err)
	}

	_ = registry.Close(context.Background())
}

// A give-back the idle timer makes has no caller to return its failure to, and a machine that failed to go back bills until somebody finds it: the log line is how.
func TestRegistryLogsAGiveBackItsIdleWindowFailed(t *testing.T) {
	var logged bytes.Buffer

	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))

	t.Cleanup(func() { slog.SetDefault(previous) })

	given := make(chan struct{})
	registry := NewRegistryWith(func(_ context.Context, worker Worker) (Worker, func(context.Context) error, error) {
		return worker.asStatic("i-1"), func(context.Context) error {
			close(given)

			return errors.New("terminate refused")
		}, nil
	})
	leases := registry.Leases(boxWorker(t, "aws://launch/lt-0def4567890abcde?idle=10ms"))

	mustResolve(t, leases)
	mustRelease(t, leases)
	within(t, "the idle window's give-back", given)

	// Waits out the timer's goroutine, so the buffer is read after its last write.
	_ = registry.Close(context.Background())

	if !strings.Contains(logged.String(), "worker.release_failed") || !strings.Contains(logged.String(), "terminate refused") {
		t.Errorf("log = %q, want the failed give-back recorded", logged.String())
	}
}

// ReusedWarm is what makes a dead machine's first refusal an eviction, so it must be true only for a machine an idle window alone was holding, and only until that machine is abandoned or the scope ends.
func TestReusedWarmIsOnlyAMachineTakenFromItsIdleWindow(t *testing.T) {
	fake := &countingAcquirer{}
	registry := NewRegistryWith(fake.acquire)
	workers := boxWorker(t, "aws://launch/lt-0def4567890abcde?idle=1h")

	first := registry.Leases(workers)
	mustResolve(t, first)

	joiner := registry.Leases(workers)
	mustResolve(t, joiner)

	if first.ReusedWarm("box") || joiner.ReusedWarm("box") {
		t.Error("a machine acquired, or joined while in use, reads as a warm reuse")
	}

	mustRelease(t, first)
	mustRelease(t, joiner)

	reused := registry.Leases(workers)
	dead := mustResolve(t, reused)

	if !reused.ReusedWarm("box") {
		t.Fatal("a machine taken from its idle window does not read as a warm reuse")
	}

	reused.Abandon("box", dead)

	if reused.ReusedWarm("box") {
		t.Error("an abandoned warm machine still reads as a warm reuse, so its replacement's failure would be re-placed again")
	}

	mustResolve(t, reused)
	mustRelease(t, reused)

	again := registry.Leases(workers)
	mustResolve(t, again)
	mustRelease(t, again)

	if again.ReusedWarm("box") {
		t.Error("a scope that released everything still reads a warm reuse")
	}

	err := registry.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// The parked rung re-acquires under the SAME entry after an eviction, so only Abandon forgetting the warm reuse keeps the re-placement to once.
func TestReusedWarmIsForgottenWhenAParkedMachineIsAbandoned(t *testing.T) {
	fake := &parkedFake{}
	registry := NewRegistryWith(fake.acquire)
	workers := boxWorker(t, "aws://stopped/i-0abc123def456789?idle=1h")

	earlier := registry.Leases(workers)
	mustResolve(t, earlier)
	mustRelease(t, earlier)

	job := registry.Leases(workers)
	dead := mustResolve(t, job)

	if !job.ReusedWarm("box") {
		t.Fatal("a parked machine taken from its idle window does not read as a warm reuse")
	}

	job.Abandon("box", dead)
	mustResolve(t, job)

	if job.ReusedWarm("box") {
		t.Error("the parked machine's re-acquisition still reads as a warm reuse")
	}

	mustRelease(t, job)

	err := registry.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// A scope waiting on another's acquisition of the machine they share leaves when its own context ends, rather than holding an abort for up to acquireTimeout; the acquisition it left still lands, and is still given back.
func TestRegistryWaiterLeavesAnotherScopesAcquisitionWithItsContext(t *testing.T) {
	t.Parallel()

	inFlight, proceed, given := make(chan struct{}), make(chan struct{}), make(chan struct{})

	var calls atomic.Int32

	registry := NewRegistryWith(func(_ context.Context, worker Worker) (Worker, func(context.Context) error, error) {
		calls.Add(1)
		close(inFlight)
		<-proceed

		return worker.asStatic("i-1"), func(context.Context) error {
			close(given)

			return nil
		}, nil
	})

	workers := boxWorker(t, "aws://launch/lt-0def4567890abcde?idle=0")
	first := registry.Leases(workers)
	second := registry.Leases(workers)

	resolved := make(chan error, 1)

	go func() {
		_, err := first.Resolve(context.Background(), "box")
		resolved <- err
	}()

	within(t, "the first scope's acquisition started", inFlight)

	ctx, cancel := context.WithCancel(context.Background())
	left := make(chan error, 1)

	go func() {
		_, err := second.Resolve(ctx, "box")
		left <- err
	}()

	cancel()

	err := within(t, "the second scope left with its context", left)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the second scope's resolve: %v, want its own cancellation", err)
	}

	close(proceed)

	err = within(t, "the first scope resolved", resolved)
	if err != nil {
		t.Fatalf("the first scope's resolve: %v", err)
	}

	mustRelease(t, second)
	mustRelease(t, first)
	within(t, "the machine was given back", given)

	if n := calls.Load(); n != 1 {
		t.Errorf("%d acquisitions, want the one the first scope started", n)
	}
}

// A give-back is the one waiter that must not leave with its context: a Close whose context is already done still waits out an acquisition in flight, so the machine it lands is released rather than left billing.
func TestRegistryCloseWithADoneContextStillReleasesALateMachine(t *testing.T) {
	t.Parallel()

	inFlight, proceed, given := make(chan struct{}), make(chan struct{}), make(chan struct{})

	registry := NewRegistryWith(func(_ context.Context, worker Worker) (Worker, func(context.Context) error, error) {
		close(inFlight)
		<-proceed

		return worker.asStatic("i-1"), func(context.Context) error {
			close(given)

			return nil
		}, nil
	})

	leases := registry.Leases(boxWorker(t, "aws://launch/lt-0def4567890abcde?idle=0"))
	resolved := make(chan error, 1)

	go func() {
		_, err := leases.Resolve(context.Background(), "box")
		resolved <- err
	}()

	within(t, "the acquisition started", inFlight)

	done, cancel := context.WithCancel(context.Background())
	cancel()

	closed := make(chan error, 1)

	go func() { closed <- registry.Close(done) }()

	eventually(t, "Close's give-back waiting on the acquisition", func() bool {
		buf := make([]byte, 1<<20)

		for _, stack := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(stack, "[chan send") && strings.Contains(stack, "venue.(*lease).give(") {
				return true
			}
		}

		return false
	})
	close(proceed)
	within(t, "the late machine was given back", given)
	err := within(t, "the scope resolved", resolved)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	err = within(t, "Close returned", closed)
	if err != nil {
		t.Errorf("Close: %v", err)
	}
}
