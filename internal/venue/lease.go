package venue

// A step never acquires a machine on its own account: a SCOPE does (a job, one poll, one webhook delivery), and every scope in a process shares one Registry that counts them, because two owners of one machine is how a job's end used to stop an instance another job was mid-step on.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jtarchie/steps/internal/events"
)

// Acquirer brings a worker's machine into existence and says how to give it back; a nil release means there is nothing of steps' to give back.
type Acquirer func(ctx context.Context, worker Worker) (Worker, func(context.Context) error, error)

// parkWait is twice a park's own bound, cleanupTimeout, so a park that used all of it still lands before its next user gives up waiting.
var parkWait = 2 * cleanupTimeout //nolint:gochecknoglobals // a test seam for a wait measured in minutes, as acquireTimeout is

// closeWait is cleanupTimeout because every scope was cancelled before Close, and what a cancelled scope has left is its acquirer's own clean-up, bounded by that.
var closeWait = cleanupTimeout //nolint:gochecknoglobals // as parkWait

// Registry is every machine this process acquired, by the machine each worker mapping names, and how many scopes are using each.
type Registry struct {
	acquire Acquirer
	owner   string
	mu      sync.Mutex
	current map[string]*entry
	// pools are the exclusive mappings' machines, by registryKey (#205).
	pools map[string]*pool
	// live is every entry a scope still counts toward or that is still being given back, retired or not: what Close waits for.
	live map[*entry]struct{}
	// drained is closed once a closed registry has nothing live.
	drained chan struct{}
	closed  bool
	// expiring counts idle timers that may still fire, so Close can wait for a give-back already in flight.
	expiring sync.WaitGroup
	// keepCtx outlives every scope and ends at Close: what a floor's launches and probes run under, since no job asked for them.
	keepCtx  context.Context //nolint:containedctx // the registry's own lifetime, which no caller's context spans
	keepStop context.CancelFunc
	// keeping counts the floor's launches and its probing loop, so Close waits for them.
	keeping sync.WaitGroup
	// probing is whether the floor's loop has started.
	probing bool
	// gone asks a machine's cloud whether it was taken while nobody was using it; err is no answer at all, which nobody may remember as one.
	gone func(context.Context, Worker) (string, bool, error)
	// health is each worker tag's record of answering, and ping and times what stalls and returns it: see health.go.
	health map[string]*health
	ping   func(context.Context, Worker) error
	times  healthTimes
	// ssh is the connection each docker+ssh:// worker's sessions share under ShareSSH.
	ssh sshShare
}

type entry struct {
	lease

	source Worker
	key    string
	refs   int
	// window is the longest ?idle= any spelling of the machine asked for, since honoring a shorter one silently ignores what an operator wrote down.
	window time.Duration
	// windowBy is the spelling that asked for window, so the note keeping the machine names the ?idle= it honors rather than whichever spelling came first.
	windowBy string
	// retired is a machine somebody watched die: nothing new may take it, and its last user gives it back without an idle window.
	retired bool
	idle    *time.Timer
	// gen tells a timer that fired late that the window it was armed for was superseded.
	gen int
	// gone is made when the entry is taken out of service and closed once its machine is given back.
	gone chan struct{}
	// pool is the exclusive mapping this machine is one of, nil for a shared one.
	pool *pool
	// jobs counts the holds of the one job holding this pool machine, holder; a check riding along counts in refs only.
	jobs   int
	holder *Leases
	// used is when a job last let go of this pool machine, in its pool's order.
	used int
}

// parked is an instance that outlives its users: every mapping of it, and every life of it after an eviction, is this one entry.
func (e *entry) parked() bool { return e.source.Rung == RungStopped }

// NewRegistry acquires through the clouds, stamping what it starts as owner's when owner is not empty.
func NewRegistry(owner string) *Registry {
	registry := NewRegistryWith(func(ctx context.Context, worker Worker) (Worker, func(context.Context) error, error) {
		return acquire(withOwner(ctx, owner), worker)
	})
	registry.owner = owner
	registry.gone = reclaimedNow

	return registry
}

// NewRegistryAsking is NewRegistryWith whose cloud's word on a machine kept warm is gone's, for machines no cloud knows: set before anything can read it.
func NewRegistryAsking(acquirer Acquirer, gone func(context.Context, Worker) (reason string, reclaimed bool, err error)) *Registry {
	registry := NewRegistryWith(acquirer)
	registry.gone = gone

	return registry
}

// Owner is the id this registry stamps on the machines it starts.
func (r *Registry) Owner() string { return r.owner }

// Sweep gives back every running machine stamped with this registry's owner at the locations the workers name, and is for a daemon's start, before any scope could be using one; a location that cannot be listed is reported and the rest are still swept.
func (r *Registry) Sweep(ctx context.Context, workers map[string]Worker) error {
	if r.owner == "" {
		return nil
	}

	byLocation := map[string][]Worker{}

	for _, tag := range slices.Sorted(maps.Keys(workers)) {
		worker := workers[tag]
		if !worker.needsAcquisition() {
			continue
		}

		// ponytail: an ambient location and the same one spelled out are two keys, so one location may be listed twice; harmless, since the second finds nothing left running.
		location := string(worker.Scheme) + "/" + worker.Region + "/" + worker.Project + "/" + worker.Zone
		byLocation[location] = append(byLocation[location], worker)
	}

	var failures []error

	for _, location := range slices.Sorted(maps.Keys(byLocation)) {
		here := byLocation[location]
		if len(here) == 0 {
			continue
		}

		failures = append(failures, sweepLocation(ctx, r.owner, here[0], here))
	}

	return errors.Join(failures...)
}

func sweepLocation(ctx context.Context, owner string, first Worker, here []Worker) error {
	switch first.Scheme {
	case SchemeAWS:
		return sweepEC2(ctx, owner, first, here)
	case SchemeGCP:
		return sweepGCE(ctx, owner, first, here)
	case SchemeDO:
		return sweepDO(ctx, owner, first, here)
	case SchemeFly:
		return sweepFly(ctx, owner, first, here)
	case SchemeLocal, SchemeSSH, SchemeDockerSSH:
		return nil
	}

	return nil
}

// NewRegistryWith exists for a borrowable venue that is not a cloud — the only way to prove sharing without an account.
func NewRegistryWith(acquirer Acquirer) *Registry {
	keepCtx, keepStop := context.WithCancel(context.Background())

	return &Registry{
		acquire: acquirer, current: map[string]*entry{}, pools: map[string]*pool{}, live: map[*entry]struct{}{},
		keepCtx: keepCtx, keepStop: keepStop,
		gone:   func(context.Context, Worker) (string, bool, error) { return "", false, nil },
		health: map[string]*health{}, ping: ping, times: defaultHealthTimes(),
	}
}

// Leases opens one job's scope over the registry: on an exclusive mapping it holds a machine of its own.
func (r *Registry) Leases(workers map[string]Worker) *Leases {
	return &Leases{registry: r, held: map[string]*entry{}, source: maps.Clone(workers), reuses: map[*entry]*reuse{}, resolved: map[string]resolution{}, claiming: map[string]chan struct{}{}, waitedOut: map[string]time.Time{}}
}

// CheckLeases opens a poll's scope, which rides along on any live machine of an exclusive pool, busy or not, as Concourse exempts check, get and put from limit-active-tasks.
func (r *Registry) CheckLeases(workers map[string]Worker) *Leases {
	leases := r.Leases(workers)
	leases.rides = true

	return leases
}

// hold counts one more user of the machine a worker names, or answers what to wait on while that machine's last park is still landing. warm is a machine only an idle timer was holding: nobody has used it since its last user left, so nothing says it is still alive.
func (r *Registry) hold(worker Worker) (*entry, <-chan struct{}, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := worker.registryKey()

	held, ok := r.current[key]
	if ok && held.gone != nil {
		return nil, held.gone, false
	}

	warm := held != nil && held.refs == 0

	if !ok {
		held = &entry{source: worker, key: key, windowBy: worker.URL}
		r.current[key] = held
		r.live[held] = struct{}{}
	}

	r.count(held, worker, nil)

	return held, nil, warm
}

// stopIdle leaves a timer that already fired to find the entry held again and stand down on its own.
func (r *Registry) stopIdle(held *entry) {
	if held.idle != nil && held.idle.Stop() {
		r.expiring.Done()
	}

	held.idle = nil
}

// drop holds the idle window on the registry's own timer so no job, poll or request waits it out; asking the lease whether it holds a machine never waits on a cloud call, because an acquirer holds a count and so cannot be mid-acquisition at zero.
func (r *Registry) drop(ctx context.Context, held *entry, scope *Leases) error {
	immediate := scope.own

	r.mu.Lock()

	held.refs--
	if held.pool != nil && !scope.rides {
		r.letGo(held, immediate)
	}

	// Gone already: Close gave it back as the process stopped.
	if held.refs > 0 || held.gone != nil {
		r.mu.Unlock()

		return nil
	}

	then := r.settle(held, immediate)
	r.mu.Unlock()

	return then(ctx)
}

// settle decides what a machine nobody is using becomes — kept under its pool's floor, kept for its ?idle= window, or given back — and answers what to do about it once r.mu, which the caller holds, is let go.
//
//nolint:contextcheck,nolintlint // the ?idle= window outlives every caller's context, and the release bounds its own calls; nolintlint because the analyzer reports this at the callers
func (r *Registry) settle(held *entry, immediate bool) func(context.Context) error {
	if !immediate && r.keeps(held) {
		floor, floorBy := held.pool.floor, held.pool.floorBy.URL

		return func(ctx context.Context) error {
			events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: nothing is using it; keeping it warm as one of the %d its pool keeps launched (?min=)", floorBy, floor))

			return nil
		}
	}

	if immediate || r.closed || held.retired || held.window <= 0 || !held.holding() {
		r.takeOut(held)

		return func(ctx context.Context) error { return r.giveBack(ctx, held) }
	}

	held.gen++
	gen := held.gen

	r.expiring.Add(1)
	held.idle = time.AfterFunc(held.window, func() { r.expire(held, gen) })
	// Read under the lock: a joiner with a longer ?idle= rewrites both from its own goroutine.
	window, windowBy := held.window, held.windowBy

	return func(ctx context.Context) error {
		events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: nothing is using it; keeping it for %s (?idle=)", windowBy, window))

		return nil
	}
}

// keeps is a machine its pool's floor holds on to; the caller holds r.mu.
func (r *Registry) keeps(held *entry) bool {
	return !r.closed && !held.retired && held.holding() && held.floorHolds()
}

func (r *Registry) expire(held *entry, gen int) {
	defer r.expiring.Done()

	r.mu.Lock()

	if held.refs > 0 || held.gen != gen || held.gone != nil {
		r.mu.Unlock()

		return
	}

	held.idle = nil

	// The floor may have risen, or a sibling been given back, while the window ran.
	if held.floorHolds() {
		r.mu.Unlock()

		return
	}

	r.takeOut(held)
	r.mu.Unlock()

	// Nothing that could cancel this is still around, and the release bounds its own calls.
	err := r.giveBack(context.Background(), held)
	if err != nil {
		slog.Warn("worker.release_failed", "worker", held.source.URL, "after", "its idle window", "error", err)
	}
}

// takeOut stops handing an entry out; the caller holds r.mu. A parked machine stays findable until its park lands: forgotten first, a scope resolving in between found the instance still running, took it with no release, and had it parked underneath it.
func (r *Registry) takeOut(held *entry) {
	held.gone = make(chan struct{})

	if !held.parked() {
		r.forget(held)
	}
}

// giveBack is takeOut's other half.
func (r *Registry) giveBack(ctx context.Context, held *entry) error {
	err := held.give(ctx)

	r.mu.Lock()
	defer r.mu.Unlock()

	var left *leftoverError
	// A registry with no owner is a one-shot command's, over before a second try; a closing daemon's next start sweeps.
	if errors.As(err, &left) && r.owner != "" && !r.closed {
		r.keeping.Go(func() { r.clearLeftover(held.source.URL, left) })
	}

	r.forget(held)
	delete(r.live, held)
	close(held.gone)

	if r.drained != nil && len(r.live) == 0 {
		close(r.drained)
		r.drained = nil
	}

	return err
}

// leftoverError is a give-back that failed with something still billing which no later user can want, so removing it again is safe at any time; a machine is not one, since a sibling may have taken it up since.
type leftoverError struct {
	error

	what   string
	every  time.Duration
	remove func(context.Context) error
}

func (e *leftoverError) Unwrap() error { return e.error }

// clearLeftover tries until it is gone or the registry closes: a daemon that launches nothing more has no other sweep before its next start.
func (r *Registry) clearLeftover(url string, left *leftoverError) {
	tick := time.NewTicker(left.every)
	defer tick.Stop()

	for {
		select {
		case <-r.keepCtx.Done():
			return
		case <-tick.C:
		}

		if giveBack(r.keepCtx, left.remove) == nil {
			slog.Info("worker.swept", "leftover", left.what, "worker", url, "action", "removed", "why", "its give-back failed earlier")

			return
		}
	}
}

// forget stops handing this entry out, so the next user acquires fresh.
func (r *Registry) forget(held *entry) {
	if held.pool != nil {
		r.leavePool(held)

		return
	}

	if r.current[held.key] == held {
		delete(r.current, held.key)
	}
}

func (r *Registry) retire(held *entry) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.reserveFor(held)
	held.retired = true
	r.forget(held)
}

func (r *Registry) isRetired(held *entry) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return held.retired
}

// Close leaves reporting to its caller, because an instance left running bills until somebody finds it.
func (r *Registry) Close(ctx context.Context) error {
	// First: a floor's launch in flight is aborted rather than waited out, and its acquirer gives back whatever it had started.
	r.keepStop()

	r.mu.Lock()

	r.closed = true
	drained := make(chan struct{})
	r.drained = drained

	idle := []*entry{}

	for _, held := range r.inService() {
		if held.refs == 0 && held.gone == nil {
			r.stopIdle(held)
			r.takeOut(held)
			idle = append(idle, held)
		}
	}

	if len(r.live) == 0 {
		close(drained)
		r.drained = nil
	}

	r.mu.Unlock()

	err := r.giveAll(ctx, idle)

	// Scopes still using a machine — a webhook's check is one nothing else waits for — would otherwise leave it to bill after the process is gone.
	bound := time.NewTimer(closeWait)
	defer bound.Stop()

	select {
	case <-drained:
	case <-ctx.Done():
		err = errors.Join(err, r.giveBackHeld(ctx))
	case <-bound.C:
		err = errors.Join(err, r.giveBackHeld(ctx))
	}

	r.expiring.Wait()
	r.keeping.Wait()
	r.ssh.close()

	return err
}

// giveBackHeld gives back whatever is still in use when Close stops waiting, since the process is exiting and its users with it; one already being given back is waited for, through its lease.
func (r *Registry) giveBackHeld(ctx context.Context) error {
	r.mu.Lock()

	held, giving := []*entry{}, []*entry{}

	for one := range r.live {
		if one.gone != nil {
			giving = append(giving, one)

			continue
		}

		r.takeOut(one)
		held = append(held, one)
	}

	r.mu.Unlock()

	for _, one := range held {
		events.Note(ctx, events.NoteWarn, fmt.Sprintf("worker %s is still in use as this process stops; giving it back anyway", one.source.URL))
	}

	err := r.giveAll(ctx, held)

	for _, one := range giving {
		err = errors.Join(err, one.give(ctx))
	}

	return err
}

// giveAll releases concurrently, because slow Stops in turn could outlive the budget the later ones needed.
func (r *Registry) giveAll(ctx context.Context, entries []*entry) error {
	failures := make([]error, len(entries))

	var wg sync.WaitGroup

	for i, one := range entries {
		wg.Go(func() { failures[i] = r.giveBack(ctx, one) })
	}

	wg.Wait()

	return errors.Join(failures...)
}

// Leases is one scope's claim on the registry: the machines it is using, by tag.
type Leases struct {
	registry *Registry
	// own is a registry nothing else shares, so nothing this scope holds may outlive it.
	own bool
	mu  sync.Mutex
	// held are machines this scope counts toward, by tag.
	held map[string]*entry
	// retired are machines this scope stopped using but still counts toward, so its end still gives them back — see Abandon.
	retired []*entry
	source  map[string]Worker
	// reuses are this scope's warm takes, kept past an Abandon so a sibling that resolved the machine first still reads the answer its cloud gave: see KeptWarm.
	reuses map[*entry]*reuse
	// resolved is each tag's latest machine, as Resolve answered it.
	resolved map[string]resolution
	// rides is a check's scope: see CheckLeases.
	rides bool
	// claiming is closed when this scope's claim on a pool, by registryKey, settles, so its parallel steps join the one machine rather than queueing for a second.
	claiming map[string]chan struct{}
	// floorNoted are the tags this one-shot scope has already said ignore their ?min=.
	floorNoted map[string]bool
	// waitedOut is when each tag's worker stalled, for a stall this scope has waited out: see awaitInService.
	waitedOut map[string]time.Time
}

// lease is a mutex rather than a sync.Once because a release has to WAIT for an acquisition in flight: a Once orders completion only against callers of Do, so a release reading its fields would race, and a live instance's release closure could be dropped while it bills.
type lease struct {
	mu       slotLock
	acquired bool
	// err sticks for the scopes that saw it, since the second answer is the first one again; an entry with no machine is forgotten when its last user leaves, so the next one tries again.
	worker  Worker
	err     error
	release func(ctx context.Context) error
	// life counts this lease's acquisitions: a parked machine started again after its eviction is the same instance in a new life.
	life int
	// stuck is acquired with err, readable while an acquisition holds mu: see failed.
	stuck atomic.Bool
}

func (l *lease) resolve(ctx context.Context, worker Worker, acquirer Acquirer) (Worker, error) {
	// A scope sharing the entry waits out another's acquisition, up to acquireTimeout, and an abort has to reach it before that.
	err := l.mu.lockContext(ctx)
	if err != nil {
		return Worker{}, fmt.Errorf("worker %s: waiting for another user's acquisition of the machine: %w", worker.URL, err)
	}
	defer l.mu.Unlock()

	if l.acquired {
		return l.worker, l.err
	}

	acquireCtx := ctx
	if l.release != nil {
		acquireCtx = withOwned(ctx)
	}

	machine, release, err := acquirer(acquireCtx, worker)
	// A parked machine re-acquired after an eviction still owes the park its first start promised, however this acquisition found it.
	if release != nil {
		l.release = release
	}

	// The resolver leaving is no answer about the machine: kept, it failed every scope sharing the entry until the last of them let go.
	if err != nil && ctx.Err() != nil {
		return Worker{}, err
	}

	if err == nil {
		l.life++
		machine.life = l.life
	}

	l.acquired, l.worker, l.err = true, machine, err
	l.stuck.Store(err != nil)

	return machine, err
}

// slotLock is a mutex a waiter can leave with its context: a one-slot channel, made on first use so a zero lease is ready.
type slotLock struct {
	once sync.Once
	slot chan struct{}
}

func (s *slotLock) ready() chan struct{} {
	s.once.Do(func() { s.slot = make(chan struct{}, 1) })

	return s.slot
}

func (s *slotLock) Lock() { s.ready() <- struct{}{} }

func (s *slotLock) Unlock() { <-s.ready() }

func (s *slotLock) lockContext(ctx context.Context) error {
	select {
	case s.ready() <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err() //nolint:wrapcheck // the caller names what it was waiting for
	}
}

// give waits for any acquisition in flight, so a machine that arrives late is still released rather than stranded.
func (l *lease) give(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.release == nil {
		return nil
	}

	release := l.release
	l.release = nil

	return release(ctx)
}

// holding is a machine worth keeping warm: acquired, not abandoned since, and steps' to give back.
func (l *lease) holding() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.acquired && l.err == nil && l.release != nil
}

// NewLeases is a scope with a registry of its own, for a one-shot command: with no later user in the process to keep a machine warm for, everything goes back when the scope ends.
func NewLeases(workers map[string]Worker) *Leases {
	leases := NewRegistry("").Leases(workers)
	leases.own = true

	return leases
}

// Resolve acquires only when no scope in the process is using the machine yet; a worker that needs no acquisition costs nothing.
func (l *Leases) Resolve(ctx context.Context, tag string) (Worker, error) {
	worker, ok := l.source[tag]
	if !ok {
		return Worker{}, fmt.Errorf("%w: no worker is mapped to tag %q", ErrWorker, tag)
	}

	err := l.awaitInService(ctx, tag, worker)
	if err != nil {
		return Worker{}, err
	}

	if !worker.needsAcquisition() {
		return worker, nil
	}

	if l.own && worker.Min > 0 {
		l.noteNoFloor(ctx, tag, worker)
	}

	held, err := l.hold(ctx, tag, worker)
	if err != nil {
		return Worker{}, err
	}

	machine, err := held.resolve(ctx, worker, l.registry.acquire)
	if err != nil {
		return Worker{}, err
	}

	return l.noteResolved(tag, held, worker, machine), nil
}

// noteResolved is the machine as worker's spelling dials it, in the life its lease acquired it, remembered as the tag's latest and, the first time, as its warm take's.
func (l *Leases) noteResolved(tag string, held *entry, worker, machine Worker) Worker {
	dialed := dialOf(worker, machine)
	dialed.life = machine.life

	l.mu.Lock()
	defer l.mu.Unlock()

	l.resolved[tag] = resolution{held, dialed}

	if reuse := l.reuses[held]; reuse != nil && reuse.dialed.life == 0 {
		reuse.dialed = dialed
	}

	return dialed
}

// Claim takes this scope's place on a tag's machine without acquiring it, so a job waiting its turn on a capped pool waits before a step's timeout: starts rather than inside it.
func (l *Leases) Claim(ctx context.Context, tag string) error {
	worker, ok := l.source[tag]
	if !ok {
		return nil
	}

	// Here too, so a step waits for a stalled worker before its timeout: starts, as for a turn on a capped pool.
	err := l.awaitInService(ctx, tag, worker)
	if err != nil || !worker.needsAcquisition() {
		return err
	}

	_, err = l.hold(ctx, tag, worker)

	return err
}

// hold counts this scope toward the tag's machine, waiting out a park still landing or, on a capped pool, its turn.
func (l *Leases) hold(ctx context.Context, tag string, worker Worker) (*entry, error) {
	for {
		held, next, joined := l.claim(tag, worker)
		if joined != "" {
			events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: sharing %s's machine", worker.URL, joined))
		}

		if held != nil {
			return held, nil
		}

		if next.queued != nil {
			return l.queue(ctx, tag, worker, next.queued)
		}

		err := next.await(ctx, worker)
		if err != nil {
			return nil, err
		}
	}
}

// claim is this scope's entry for a tag, counted toward the registry's if it has none yet — or what to wait on first, outside every lock. joined names the spelling the entry belongs to when this claim counted toward one written differently, since the operator otherwise has no sign two mappings now share one box; that spelling's acquisition may still be in flight, or have failed, so the note does not say the machine exists.
func (l *Leases) claim(tag string, worker Worker) (*entry, pending, string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	held := l.held[tag]

	// Another scope watched this machine die. This one still owes it a release, and needs a fresh one.
	if held != nil && l.registry.isRetired(held) {
		l.retired = append(l.retired, held)
		delete(l.held, tag)

		held = nil
	}

	if held != nil {
		return held, pending{}, ""
	}

	if worker.Exclusive {
		held, next := l.claimPool(tag, worker)

		return held, next, ""
	}

	held, landing, warm := l.registry.hold(worker)
	if held == nil {
		return nil, pending{landing: landing}, ""
	}

	l.held[tag] = held

	if warm {
		l.reusedWarm(held)
	}

	// source is written once, under r.mu, before the hold that just returned it.
	if held.source.URL != worker.URL {
		return held, pending{}, held.source.URL
	}

	return held, pending{}, ""
}

func awaitLanded(ctx context.Context, landing <-chan struct{}, worker Worker) error {
	bound := time.NewTimer(parkWait)
	defer bound.Stop()

	select {
	case <-landing:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("worker %s: waiting for its last park to land: %w", worker.URL, ctx.Err())
	case <-bound.C:
		return fmt.Errorf("worker %s: its last park had not landed after %s", worker.URL, parkWait)
	}
}

// dialOf is the machine an entry holds as this spelling reaches it: every mapping of one parked instance or one launched template shares its entry, and each connects its own way — its root, its host key, its ssh options — rather than the way of whichever spelling acquired it.
func dialOf(spelling, machine Worker) Worker {
	switch spelling.Rung {
	case RungStopped:
		if machine.Instance != spelling.Instance {
			return machine
		}

		return spelling.asStatic(spelling.Instance)
	case RungLaunch:
		if machine.Instance == "" {
			return machine
		}

		return spelling.asStatic(machine.Instance)
	case RungStatic:
		return machine
	default:
		return machine
	}
}

// Abandon is identity-checked so a stale notice cannot orphan the fresh machine a sibling re-acquired under the same tag, retires the machine so no other scope is handed it, and does not release it: a parallel sibling may still be inside the grace the notice promised, and a spot stop or hibernate leaves a live instance only the last user's release will ever end.
func (l *Leases) Abandon(tag string, dialed Worker) {
	l.mu.Lock()
	held, ok := l.held[tag]
	l.mu.Unlock()

	if !ok || !held.abandonIf(dialed, l.source[tag]) {
		return
	}

	// Once: a parked machine's replacement is this same entry, and a second dead dial on it is no longer a warm machine's first.
	l.mu.Lock()

	if reuse := l.reuses[held]; reuse != nil && held.parked() {
		reuse.spent = true
	}

	l.mu.Unlock()

	if held.parked() {
		return
	}

	l.registry.retire(held)

	l.mu.Lock()

	if l.held[tag] == held {
		delete(l.held, tag)
		l.retired = append(l.retired, held)
	}

	l.mu.Unlock()
}

// abandonIf never matches an acquisition in flight: a machine still being acquired is not the machine anybody watched die. A parked one is left for its next user to restart rather than retired, because its replacement is the same instance: as two entries, whichever ended first parked it under the other.
func (l *lease) abandonIf(dialed, spelling Worker) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.acquired || l.err != nil || !dialOf(spelling, l.worker).SameMachine(dialed) {
		return false
	}

	// A sibling still holding the machine's last life must not reset the one a re-placement just started.
	if dialed.life != 0 && dialed.life != l.worker.life {
		return false
	}

	if spelling.Rung == RungStopped {
		l.acquired, l.worker = false, Worker{}
	}

	return true
}

// Answered forgets a warm reuse once a session on it has finished a handshake: the machine is proven alive, so a later step's refusal is that step's failure, not a machine that died while kept.
func (l *Leases) Answered(tag string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if reuse := l.reuses[l.resolved[tag].held]; reuse != nil {
		reuse.spent = true
	}
}

// reuse is one warm take's question to its cloud.
type reuse struct {
	// dialed is the machine as Resolve answered it, under Leases.mu.
	dialed Worker
	asked  slotLock
	done   bool
	reason string
	gone   bool
	// spent is a machine no longer presumed dead: one a step reached, or a parked one started again as the same instance after its eviction, which would otherwise be re-placed as often as it is asked about. Under Leases.mu.
	spent bool
}

// reusedWarm records a take from an idle window; the caller holds l.mu.
func (l *Leases) reusedWarm(held *entry) {
	l.reuses[held] = &reuse{}
}

type resolution struct {
	held   *entry
	dialed Worker
}

// KeptWarm asks after dialed, the machine a tag resolved to, when this scope took it from an idle window and nothing has proved it alive since; nil otherwise. A machine the tag no longer resolves to is matched among this scope's warm takes, so a step a sibling's eviction overtook between its resolve and its dial does not dial the dead machine blind.
func (l *Leases) KeptWarm(tag string, dialed Worker) func(context.Context) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if latest := l.resolved[tag]; latest.held != nil && latest.dialed.SameMachine(dialed) {
		return l.keptCheck(latest.held, l.reuses[latest.held], dialed.life)
	}

	for held, reuse := range l.reuses {
		if reuse.dialed.SameMachine(dialed) {
			return l.keptCheck(held, reuse, dialed.life)
		}
	}

	return nil
}

// keptCheck is the ask for one unproven warm take as life, the acquisition the step resolved, nil for anything else; the caller holds l.mu.
func (l *Leases) keptCheck(held *entry, reuse *reuse, life int) func(context.Context) (string, bool) {
	if reuse == nil || reuse.spent {
		return nil
	}

	return func(ctx context.Context) (string, bool) { return l.askKept(ctx, held, life, reuse) }
}

// askKept is one ask of the cloud per reuse, the floor's own (#317), which every other step of the scope waits on rather than asking again. Only an answer is remembered: an ask that failed, or that its caller abandoned, leaves the next step to ask again. A step resolved in another life of the machine, or one asking after it was proved alive, is never told it is gone.
func (l *Leases) askKept(ctx context.Context, held *entry, life int, reuse *reuse) (string, bool) {
	err := reuse.asked.lockContext(ctx)
	if err != nil {
		return "", false
	}
	defer reuse.asked.Unlock()

	if !l.unproven(reuse, life) {
		return "", false
	}

	if reuse.done {
		return reuse.reason, reuse.gone
	}

	l.mu.Lock()
	machine := reuse.dialed
	l.mu.Unlock()

	reason, gone, err := l.registry.gone(ctx, machine)
	if err != nil || ctx.Err() != nil {
		return "", false
	}

	reuse.done, reuse.reason, reuse.gone = true, reason, gone

	if !gone || !l.unproven(reuse, life) {
		return "", false
	}

	events.Note(ctx, events.NoteWarn, fmt.Sprintf("worker %s: kept warm, reclaimed while idle (%s); re-placing its steps on a fresh machine without dialing it", held.source.URL, reason))
	slog.WarnContext(ctx, "worker.warm_reclaimed", "worker", held.source.URL, "instance", machine.Instance, "reason", reason, "after", "its idle window")

	return reason, gone
}

// unproven is a reuse still presumed dead for a step resolved in life.
func (l *Leases) unproven(reuse *reuse, life int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return !reuse.spent && life == reuse.dialed.life
}

// Reached is a session on a tag's worker reaching it, which starts its count toward a stall again.
func (l *Leases) Reached(tag string) {
	l.registry.answered(tag, l.source[tag])
}

// Unanswered counts err, a failure to reach a tag's worker, toward stalling it.
func (l *Leases) Unanswered(tag string, err error) {
	l.registry.unanswered(tag, l.source[tag], !l.own, err)
}

// ReleaseAll is exhaustive and joins its errors, because one failure must not strand the others while they bill.
func (l *Leases) ReleaseAll(ctx context.Context) error {
	l.mu.Lock()

	held := make([]*entry, 0, len(l.held)+len(l.retired))
	for _, one := range l.held {
		held = append(held, one)
	}

	held = append(held, l.retired...)

	l.held = map[string]*entry{}
	l.retired = nil
	l.reuses = map[*entry]*reuse{}
	l.resolved = map[string]resolution{}
	l.mu.Unlock()

	failures := make([]error, len(held))

	var wg sync.WaitGroup

	for i, one := range held {
		wg.Go(func() { failures[i] = l.registry.drop(ctx, one, l) })
	}

	wg.Wait()

	// After the drops, so a place kept for a machine retired under this scope never outlives it.
	l.registry.unreserve(l)

	return errors.Join(failures...)
}
