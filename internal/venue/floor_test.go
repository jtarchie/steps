package venue

// Warm floors (#317), against the fake acquirer that numbers its machines.

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/events"
)

const floorPool = poolTemplate + "?exclusive&max=3"

func TestParseWorkerFloor(t *testing.T) {
	t.Parallel()

	if worker := mustParse(t, floorPool+"&min=2"); worker.Min != 2 {
		t.Errorf("min = %d, want 2", worker.Min)
	}

	if worker := mustParse(t, "gcp://launch/tmpl?zone=z&exclusive&min=0"); worker.Min != 0 || !worker.Exclusive {
		t.Errorf("%+v, want an exclusive pool with no floor", worker)
	}

	for raw, why := range map[string]string{
		poolTemplate + "?min=1":                       "add ?exclusive",
		"aws://stopped/i-0abc123def456789?min=1":      "already exists",
		"aws://i-0abc123def456789?min=1":              "already exists",
		"ssh://box?min=1":                             "does not describe a ssh worker",
		floorPool + "&min=4":                          "more machines than max=3",
		floorPool + "&min=-1":                         "from 0",
		floorPool + "&min=two":                        "from 0",
		"do://launch/?exclusive&max=1&min=2&size=s-1": "more machines than max=1",
	} {
		_, err := ParseWorker(raw)
		if !errors.Is(err, ErrWorker) || !strings.Contains(err.Error(), why) {
			t.Errorf("ParseWorker(%q) = %v, want it refused: %s", raw, err, why)
		}
	}

	// A policy on the pool, as ?idle= is: two tags a floor apart are one pool, not two.
	if mustParse(t, floorPool+"&min=1").registryKey() != mustParse(t, floorPool+"&min=2").registryKey() {
		t.Error("two floors split one pool in two")
	}
}

func floorRegistry(t *testing.T) (*Registry, *countingAcquirer) {
	t.Helper()

	fake := &countingAcquirer{}
	registry := NewRegistryWith(fake.acquire)

	t.Cleanup(func() {
		err := registry.Close(context.Background())
		if err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	return registry, fake
}

func membersOf(r *Registry) int {
	r.mu.Lock()
	defer r.mu.Unlock()

	members := 0
	for _, p := range r.pools {
		members += len(p.members)
	}

	return members
}

func acquiredBy(fake *countingAcquirer) int {
	acquired, _ := fake.counts()

	return acquired
}

func releasedBy(fake *countingAcquirer) int {
	_, released := fake.counts()

	total := 0
	for _, n := range released {
		total += n
	}

	return total
}

// The floor is launched before any job asks, a job is handed one of its machines warm, and the machine goes back to the floor rather than away when the job ends, though nothing asked for ?idle=.
func TestFloorLaunchesBeforeAnyJobAndKeepsWhatJobsUse(t *testing.T) {
	t.Parallel()

	registry, fake := floorRegistry(t)
	registry.Warm(boxWorker(t, floorPool+"&min=2"))

	eventually(t, "two machines launched for the floor", func() bool { return acquiredBy(fake) == 2 && membersOf(registry) == 2 })

	job := poolLeases(t, registry, floorPool+"&min=2")

	eventually(t, "both launches settled", func() bool {
		registry.mu.Lock()
		defer registry.mu.Unlock()

		for _, held := range registry.pools[job.source["box"].registryKey()].members {
			if held.refs != 0 {
				return false
			}
		}

		return true
	})

	mustResolve(t, job)

	if !job.ReusedWarm("box") || acquiredBy(fake) != 2 {
		t.Errorf("warm %v after %d acquisitions, want the job handed a floor machine and nothing launched for it", job.ReusedWarm("box"), acquiredBy(fake))
	}

	mustRelease(t, job)

	if released := releasedBy(fake); released != 0 || membersOf(registry) != 2 {
		t.Errorf("%d given back, %d kept: want the job's machine back on the floor", released, membersOf(registry))
	}

	err := registry.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}

	if released := releasedBy(fake); released != 2 {
		t.Errorf("%d given back on Close, want both floor machines", released)
	}
}

// A burst above the floor still goes back on its own ?idle= (here none), down to the floor and no further.
func TestFloorGivesBackABurstDownToTheFloor(t *testing.T) {
	t.Parallel()

	registry, fake := floorRegistry(t)
	registry.Warm(boxWorker(t, floorPool+"&min=1"))

	eventually(t, "the floor launched", func() bool { return acquiredBy(fake) == 1 })

	jobs := []*Leases{poolLeases(t, registry, floorPool), poolLeases(t, registry, floorPool), poolLeases(t, registry, floorPool)}
	for _, job := range jobs {
		mustResolve(t, job)
	}

	if acquiredBy(fake) != 3 {
		t.Fatalf("%d acquisitions for three jobs and a floor of one, want 3", acquiredBy(fake))
	}

	for _, job := range jobs {
		mustRelease(t, job)
	}

	if released, kept := releasedBy(fake), membersOf(registry); released != 2 || kept != 1 {
		t.Errorf("%d given back and %d kept, want the burst's two back and the floor's one kept", released, kept)
	}
}

// An ?idle= window that runs out while the pool is at its floor keeps the machine: the first of two windows to end takes the pool down to the floor, and the second finds nothing above it.
func TestAnIdleWindowEndingAtTheFloorKeepsTheMachine(t *testing.T) {
	t.Parallel()

	registry, fake := floorRegistry(t)
	registry.Warm(boxWorker(t, floorPool+"&min=1"))

	eventually(t, "the floor launched and settled", func() bool { return idleMembers(registry) == 1 })

	jobs := []*Leases{poolLeases(t, registry, floorPool+"&idle=30ms"), poolLeases(t, registry, floorPool+"&idle=30ms")}
	for _, job := range jobs {
		mustResolve(t, job)
	}

	for _, job := range jobs {
		mustRelease(t, job)
	}

	eventually(t, "one window ran out and gave its machine back", func() bool { return releasedBy(fake) >= 1 })
	time.Sleep(150 * time.Millisecond)

	if released, acquired := releasedBy(fake), acquiredBy(fake); released != 1 || acquired != 2 {
		t.Errorf("%d given back and %d acquired, want one back and the other kept at the floor, nothing relaunched", released, acquired)
	}
}

// A floor machine that leaves the pool — here a job saw it die — is replaced at once, not on the floor's next minute.
func TestFloorReplacesAMachineAsItLeaves(t *testing.T) {
	t.Parallel()

	registry, fake := floorRegistry(t)
	registry.Warm(boxWorker(t, floorPool+"&min=1"))

	eventually(t, "the floor launched and settled", func() bool { return idleMembers(registry) == 1 })

	job := poolLeases(t, registry, floorPool)
	job.Abandon("box", mustResolve(t, job))

	eventually(t, "the dead machine replaced", func() bool { return acquiredBy(fake) == 2 })

	mustRelease(t, job)
}

// The operator's floor replaces the URL's: lowered, the idle machines above it go back at once; raised, the pool launches up to it.
func TestSetFloorGivesBackAndLaunches(t *testing.T) {
	t.Parallel()

	registry, fake := floorRegistry(t)
	worker := mustParse(t, floorPool+"&min=2")
	registry.Warm(map[string]Worker{"box": worker})

	eventually(t, "the floor launched", func() bool { return acquiredBy(fake) == 2 && releasedBy(fake) == 0 })
	eventually(t, "both launches settled", func() bool { return idleMembers(registry) == 2 })

	err := registry.SetFloor(context.Background(), worker, 0)
	if err != nil {
		t.Fatalf("SetFloor 0: %v", err)
	}

	if released, kept := releasedBy(fake), membersOf(registry); released != 2 || kept != 0 {
		t.Errorf("%d given back and %d kept at a floor of 0, want both back", released, kept)
	}

	err = registry.SetFloor(context.Background(), worker, 3)
	if err != nil {
		t.Fatalf("SetFloor 3: %v", err)
	}

	eventually(t, "three launched for the raised floor", func() bool { return acquiredBy(fake) == 5 && membersOf(registry) == 3 })
}

func TestSetFloorRefusesWhatCannotBeKept(t *testing.T) {
	t.Parallel()

	registry, _ := floorRegistry(t)
	worker := mustParse(t, floorPool)

	for floor, why := range map[int]string{4: "max=3", -1: "from 0"} {
		err := registry.SetFloor(context.Background(), worker, floor)
		if !errors.Is(err, ErrFloor) || !strings.Contains(err.Error(), why) {
			t.Errorf("SetFloor %d = %v, want it refused: %s", floor, err, why)
		}
	}

	err := registry.SetFloor(context.Background(), mustParse(t, poolTemplate), 1)
	if !errors.Is(err, ErrFloor) {
		t.Errorf("a floor on a shared mapping = %v, want it refused", err)
	}
}

// A lowered floor leaves a machine above it with an ?idle= window to that window, as a job's last user would.
func TestSetFloorLowerKeepsIdleWindows(t *testing.T) {
	t.Parallel()

	registry, fake := floorRegistry(t)
	worker := mustParse(t, floorPool+"&min=1&idle=1h")
	registry.Warm(map[string]Worker{"box": worker})

	eventually(t, "the floor launched and settled", func() bool { return idleMembers(registry) == 1 })

	err := registry.SetFloor(context.Background(), worker, 0)
	if err != nil {
		t.Fatalf("SetFloor 0: %v", err)
	}

	if released := releasedBy(fake); released != 0 || membersOf(registry) != 1 {
		t.Errorf("%d given back, want the machine kept for its hour of ?idle=", released)
	}
}

func idleMembers(r *Registry) int {
	r.mu.Lock()
	defer r.mu.Unlock()

	idle := 0

	for _, p := range r.pools {
		for _, held := range p.members {
			if held.refs == 0 {
				idle++
			}
		}
	}

	return idle
}

// The largest floor any spelling of one pool asks for is kept, as the longest ?idle= is.
func TestWarmKeepsTheLargestFloorAcrossSpellings(t *testing.T) {
	t.Parallel()

	registry, fake := floorRegistry(t)
	registry.Warm(map[string]Worker{
		"a": mustParse(t, floorPool+"&min=1"),
		"b": mustParse(t, floorPool+"&min=2&idle=5m"),
	})

	eventually(t, "the larger floor launched", func() bool { return acquiredBy(fake) == 2 })
}

// A one-shot command keeps no floor, says so once, and gives its machine back as it ends.
func TestOneShotIgnoresTheFloorWithANote(t *testing.T) {
	t.Parallel()

	leases := NewLeases(boxWorker(t, "do://launch/?exclusive&min=2"))
	fake := &countingAcquirer{}
	leases.registry.acquire = fake.acquire

	var notes bytes.Buffer

	ctx := events.WithOutput(context.Background(), events.Output{Stdout: &notes})

	for range 2 {
		_, err := leases.Resolve(ctx, "box")
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
	}

	mustRelease(t, leases)

	if count := strings.Count(notes.String(), "only under steps web"); count != 1 {
		t.Errorf("notes = %q, want the ignored floor named once", notes.String())
	}

	if acquired, released := acquiredBy(fake), releasedBy(fake); acquired != 1 || released != 1 {
		t.Errorf("%d acquired and %d given back, want the run's one machine and no floor", acquired, released)
	}
}

// flakyAcquirer refuses its first launches, then numbers machines as countingAcquirer does.
type flakyAcquirer struct {
	countingAcquirer

	mu       sync.Mutex
	refusals int
}

func (f *flakyAcquirer) acquire(ctx context.Context, worker Worker) (Worker, func(context.Context) error, error) {
	f.mu.Lock()

	if f.refusals > 0 {
		f.refusals--
		f.mu.Unlock()

		return Worker{}, nil, errors.New("InsufficientInstanceCapacity")
	}

	f.mu.Unlock()

	return f.countingAcquirer.acquire(ctx, worker)
}

// A refused launch is tried again on the floor's loop, not at once: a cloud out of capacity is not asked in a tight loop. Not t.Parallel(): it shortens the floor's package-level waits.
func TestFloorRetriesARefusedLaunchAfterABackoff(t *testing.T) {
	floorEvery, floorRetry = 20*time.Millisecond, 200*time.Millisecond

	t.Cleanup(func() { floorEvery, floorRetry = time.Minute, time.Minute })

	fake := &flakyAcquirer{refusals: 1}
	registry := NewRegistryWith(fake.acquire)

	registry.Warm(boxWorker(t, floorPool+"&min=1"))

	eventually(t, "the refused launch tried again", func() bool { return acquiredBy(&fake.countingAcquirer) == 1 })

	err := registry.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.refusals != 0 {
		t.Errorf("%d refusals left", fake.refusals)
	}
}

// The backoff holds: with the retry an hour away, the loop running every few milliseconds launches nothing more. Not t.Parallel(), as above.
func TestFloorDoesNotRetryInsideTheBackoff(t *testing.T) {
	floorEvery, floorRetry = 5*time.Millisecond, time.Hour

	t.Cleanup(func() { floorEvery, floorRetry = time.Minute, time.Minute })

	attempts := 0

	var mu sync.Mutex

	registry := NewRegistryWith(func(context.Context, Worker) (Worker, func(context.Context) error, error) {
		mu.Lock()
		defer mu.Unlock()

		attempts++

		return Worker{}, nil, errors.New("InsufficientInstanceCapacity")
	})

	registry.Warm(boxWorker(t, floorPool+"&min=1"))
	time.Sleep(100 * time.Millisecond)

	err := registry.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if attempts != 1 {
		t.Errorf("%d launches inside an hour's backoff, want the one", attempts)
	}
}

// A floor machine its cloud took while nobody used it is given back and replaced, before any job finds it dead. Not t.Parallel(), as above.
func TestFloorRefillsAMachineReclaimedWhileIdle(t *testing.T) {
	floorEvery = 20 * time.Millisecond

	t.Cleanup(func() { floorEvery = time.Minute })

	fake := &countingAcquirer{}
	registry := NewRegistryWith(fake.acquire)

	var reclaimed sync.Map

	reclaimed.Store("i-1", true)

	registry.gone = func(_ context.Context, machine Worker) (string, bool) {
		_, gone := reclaimed.LoadAndDelete(machine.Instance)

		return "EC2 reports the instance terminated", gone
	}

	registry.Warm(boxWorker(t, floorPool+"&min=1"))

	eventually(t, "the reclaimed machine replaced", func() bool {
		_, released := fake.counts()

		return acquiredBy(fake) == 2 && released["i-1"] == 1
	})

	err := registry.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, released := fake.counts(); released["i-2"] != 1 {
		t.Errorf("given back %v, want the replacement given back on Close too", released)
	}
}

// A floor launch still in flight when the registry closes is aborted rather than waited out, and Close leaves nothing behind.
func TestCloseAbortsAFloorLaunchInFlight(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})

	registry := NewRegistryWith(func(ctx context.Context, _ Worker) (Worker, func(context.Context) error, error) {
		close(started)
		<-ctx.Done()

		return Worker{}, nil, ctx.Err()
	})

	registry.Warm(boxWorker(t, floorPool+"&min=1"))
	<-started

	closed := make(chan error, 1)

	go func() { closed <- registry.Close(context.Background()) }()

	err := within(t, "Close returned with a launch in flight", closed)
	if err != nil {
		t.Fatalf("Close: %v", err)
	}

	if members := membersOf(registry); members != 0 {
		t.Errorf("%d members after Close", members)
	}
}

// A job arriving while a floor machine boots waits on that boot alone: the registry, and every other mapping, keeps answering.
func TestAFloorLaunchInFlightStallsNobodyElse(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})
	booting := make(chan struct{}, 1)
	fake := &countingAcquirer{}

	registry := NewRegistryWith(func(ctx context.Context, worker Worker) (Worker, func(context.Context) error, error) {
		if worker.Exclusive {
			select {
			case booting <- struct{}{}:
			default:
			}

			select {
			case <-gate:
			case <-ctx.Done():
				return Worker{}, nil, ctx.Err()
			}
		}

		return fake.acquire(ctx, worker)
	})

	t.Cleanup(func() {
		err := registry.Close(context.Background())
		if err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	var boot sync.Once
	booted := func() { boot.Do(func() { close(gate) }) }
	// Runs before Close: a regression that stalls the registry fails here instead of hanging Close until the test binary's timeout.
	t.Cleanup(booted)

	registry.Warm(boxWorker(t, floorPool+"&min=1"))
	within(t, "the floor launch reached the cloud", booting)

	job := poolLeases(t, registry, floorPool)
	waiting := resolveAsync(context.Background(), job)

	blocked(t, "a job on a floor machine still booting", waiting)

	mapping := boxWorker(t, "aws://launch/lt-0aaa4567890abcde")
	answered := make(chan resolved, 1)

	var other *Leases

	// Leases itself takes the registry's lock, so even building the scope stays off the test goroutine.
	go func() {
		other = registry.Leases(mapping)
		worker, err := other.Resolve(context.Background(), "box")
		answered <- resolved{worker, err}
	}()

	if got := within(t, "another mapping resolved while the floor booted", answered); got.err != nil {
		t.Fatalf("the other mapping: %v", got.err)
	}

	booted()

	if got := within(t, "the job handed the booted floor machine", waiting); got.err != nil {
		t.Fatalf("the job: %v", got.err)
	}

	if acquired := acquiredBy(fake); acquired != 2 {
		t.Errorf("%d acquisitions, want the floor's and the other mapping's: the job joins the floor launch", acquired)
	}

	mustRelease(t, job)
	mustRelease(t, other)
}
