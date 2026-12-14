package venue

// A warm floor (#317): an exclusive pool keeps ?min= machines launched under steps web, busy or idle, so a job seldom waits for a boot. A policy on the pool, never part of its identity, and kept in this process's memory only, as the pool's count is.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jtarchie/steps/internal/events"
)

//nolint:gochecknoglobals // test seams for waits measured in minutes, as acquireTimeout is
var (
	// floorEvery is how often a floor's idle machines are asked after and a failed launch tried again.
	floorEvery = time.Minute
	// floorRetry holds the floor's next launch back after one failed.
	floorRetry = time.Minute
)

// ErrFloor is a floor that cannot be kept on the worker it names.
var ErrFloor = errors.New("invalid worker floor")

// Warm launches every exclusive mapping's ?min= and keeps it launched until Close. It belongs after Sweep: the sweep gives back what carries this daemon's mark, which a machine launched first would.
func (r *Registry) Warm(workers map[string]Worker) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, tag := range slices.Sorted(maps.Keys(workers)) {
		worker := workers[tag]
		if !worker.Exclusive || worker.Min == 0 || worker.Rung != RungLaunch {
			continue
		}

		// The largest any spelling asked for, as ?idle= is: honoring a smaller one silently ignores what an operator wrote down.
		p := r.poolFor(worker)
		if worker.Min > p.floor {
			p.floor, p.floorBy = worker.Min, worker
		}
	}

	r.keepFloors()
}

// SetFloor replaces the floor of the pool worker names until the process ends, launching up to it or giving back the idle machines above it; a machine above it with an ?idle= window keeps that window.
func (r *Registry) SetFloor(ctx context.Context, worker Worker, floor int) error {
	if !worker.Exclusive || worker.Rung != RungLaunch {
		return fmt.Errorf("%w %q: a floor keeps an exclusive pool's launched machines warm, and this worker is not one — map it as a launch rung with ?exclusive", ErrFloor, worker.URL)
	}

	if floor < 0 {
		return fmt.Errorf("%w %q: a floor is a whole number of machines from 0: %d", ErrFloor, worker.URL, floor)
	}

	if worker.Max > 0 && floor > worker.Max {
		return fmt.Errorf("%w %q: a floor of %d is more machines than max=%d lets the pool hold", ErrFloor, worker.URL, floor, worker.Max)
	}

	r.mu.Lock()

	if r.closed {
		r.mu.Unlock()

		return fmt.Errorf("%w %q: the daemon is stopping", ErrFloor, worker.URL)
	}

	p := r.poolFor(worker)
	p.floor, p.floorBy, p.retryAt = floor, worker, time.Time{}
	r.keepFloors()

	var failures []error

	for held := p.surplus(); held != nil; held = p.surplus() {
		then := r.settle(held, false)
		r.mu.Unlock()

		failures = append(failures, then(ctx))

		r.mu.Lock()
	}

	r.mu.Unlock()

	return errors.Join(failures...)
}

// surplus is an idle machine above the floor that nothing is yet giving back; the caller holds r.mu.
func (p *pool) surplus() *entry {
	if len(p.members) <= p.floor {
		return nil
	}

	for _, held := range p.members {
		if held.refs == 0 && held.gone == nil && held.idle == nil {
			return held
		}
	}

	return nil
}

// floorHolds is a machine its pool's floor keeps: given back, the pool would hold fewer than the floor; the caller holds r.mu.
func (e *entry) floorHolds() bool {
	p := e.pool

	return p != nil && p.floor > 0 && len(p.members) <= p.floor && slices.Contains(p.members, e)
}

// keepFloors launches every pool up to its floor and starts the loop that keeps them there; the caller holds r.mu.
func (r *Registry) keepFloors() {
	floored := false

	for _, p := range r.pools {
		r.refill(p)

		floored = floored || p.floor > 0
	}

	if floored && !r.probing && !r.closed {
		r.probing = true

		r.keeping.Add(1)

		go r.keep()
	}
}

// refill launches the machines a pool is short of its floor, within its cap; the caller holds r.mu. Each launch counts a hold of its own while it runs, so a job taking the machine meanwhile waits on the same acquisition rather than starting a second, and the drop that ends the launch is what settles the machine.
func (r *Registry) refill(p *pool) {
	if r.closed || p.floor == 0 || time.Now().Before(p.retryAt) {
		return
	}

	for len(p.members) < p.floor && p.room() {
		held := r.member(p, p.floorBy)
		r.count(held, p.floorBy, nil)

		r.keeping.Add(1)

		go r.fill(held)
	}
}

// fill acquires one floor machine. Its notes go nowhere — no run asked for it — so what it did is logged.
//
//nolint:contextcheck,nolintlint // no caller's context may end a floor launch: it runs under the registry's own, which Close ends; nolintlint because the analyzer reports this at every caller up the chain, not here
func (r *Registry) fill(held *entry) {
	defer r.keeping.Done()

	slog.Info("worker.warming", "worker", held.source.URL)

	machine, err := held.resolve(r.keepCtx, held.source, r.acquire)

	switch {
	case err == nil:
		slog.Info("worker.warm", "worker", held.source.URL, "instance", machine.Instance)
	case r.keepCtx.Err() == nil:
		r.mu.Lock()
		held.pool.retryAt = time.Now().Add(floorRetry)
		r.mu.Unlock()

		slog.Warn("worker.warm_failed", "worker", held.source.URL, "error", err, "retry_in", floorRetry)
	}

	r.mu.Lock()

	held.refs--
	if held.refs > 0 || held.gone != nil {
		r.mu.Unlock()

		return
	}

	then := r.settle(held, false)
	r.mu.Unlock()

	// Not ended by Close, which is when a launch it aborted is given back; the release bounds its own calls.
	err = then(context.WithoutCancel(r.keepCtx))
	if err != nil {
		slog.Warn("worker.release_failed", "worker", held.source.URL, "after", "a floor launch", "error", err)
	}
}

// keep asks after every floor's idle machines and tries a failed launch again, until Close: a spot machine reclaimed while nobody used it sends no notice anybody hears, and would otherwise be found dead only by the next job.
//
//nolint:contextcheck,nolintlint // as fill: the floor's loop runs under the registry's own context
func (r *Registry) keep() {
	defer r.keeping.Done()

	ticker := time.NewTicker(floorEvery)
	defer ticker.Stop()

	for {
		select {
		case <-r.keepCtx.Done():
			return
		case <-ticker.C:
		}

		r.probe()

		r.mu.Lock()
		r.keepFloors()
		r.mu.Unlock()
	}
}

// probe gives back each floor machine its cloud says was taken while idle, which refills the floor. Outside r.mu, since each ask is a cloud call; one a job took meanwhile is left to the job, whose first connection finds out.
func (r *Registry) probe() {
	for _, held := range r.idleFloor() {
		machine, ok := held.machine()
		if !ok {
			continue
		}

		reason, gone, err := r.gone(r.keepCtx, machine)
		if err == nil && gone {
			r.reclaimed(held, machine, reason)
		}
	}
}

// idleFloor is every machine of a floored pool that nothing is using.
func (r *Registry) idleFloor() []*entry {
	r.mu.Lock()
	defer r.mu.Unlock()

	var idle []*entry

	for _, p := range r.pools {
		if p.floor == 0 {
			continue
		}

		for _, held := range p.members {
			if held.refs == 0 && held.gone == nil {
				idle = append(idle, held)
			}
		}
	}

	return idle
}

// reclaimed gives back a floor machine its cloud took, unless a job took it first.
func (r *Registry) reclaimed(held *entry, machine Worker, reason string) {
	r.mu.Lock()

	if held.refs > 0 || held.gone != nil {
		r.mu.Unlock()

		return
	}

	held.retired = true
	r.takeOut(held)
	r.mu.Unlock()

	slog.Warn("worker.warm_reclaimed", "worker", held.source.URL, "instance", machine.Instance, "reason", reason)

	err := r.giveBack(context.WithoutCancel(r.keepCtx), held)
	if err != nil {
		slog.Warn("worker.release_failed", "worker", held.source.URL, "after", "it was reclaimed while kept warm", "error", err)
	}
}

// machine is what the lease acquired, false while nothing has been.
func (l *lease) machine() (Worker, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.worker, l.acquired && l.err == nil
}

// noteNoFloor says once per tag that a one-shot command keeps no floor: it has no later job to keep a machine for, and refusing would make the one --worker spelling unusable in both steps run and steps web.
func (l *Leases) noteNoFloor(ctx context.Context, tag string, worker Worker) {
	l.mu.Lock()

	noted := l.floorNoted[tag]
	if l.floorNoted == nil {
		l.floorNoted = map[string]bool{}
	}

	l.floorNoted[tag] = true
	l.mu.Unlock()

	if !noted {
		events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: min=%d keeps machines warm only under steps web; this run launches what it uses and gives it back as it ends", worker.URL, worker.Min))
	}
}
