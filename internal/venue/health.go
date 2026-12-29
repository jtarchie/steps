package venue

// A worker that keeps failing to answer is stalled: nothing new is sent to it until it answers reliably again (#358).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/shell"
)

// ErrStalled is work refused because its worker is stalled. It is ErrUnreachable too, so it classes as worker_unreachable; a refusal is never counted as one more failure to reach it.
var ErrStalled = fmt.Errorf("stalled %w", ErrUnreachable)

const (
	// stallAfter is how many failures to reach a worker in a row stall it.
	stallAfter = 3
	// backAfter is how many pings in a row, each inside pingWithin, return it: an overloaded machine answers one, slowly.
	backAfter = 3
	// DefaultStalledWait is how long a step waits for its stalled worker under steps web, unless --worker-wait says otherwise.
	DefaultStalledWait = 30 * time.Minute
)

// health is one worker tag's record of answering; the registry's mu guards it.
type health struct {
	failures int
	// since is when the worker stalled, zero while it is in service.
	since time.Time
	// contact is the last time it answered.
	contact time.Time
	// back is closed when a stalled worker returns.
	back chan struct{}
}

// healthTimes are the stall thresholds, fields so a test can lower them; nothing else sets them.
type healthTimes struct {
	probeFirst, probeCap, pingWithin time.Duration
	// wait is how long a step waits for a stalled worker.
	wait time.Duration
}

func defaultHealthTimes() healthTimes {
	return healthTimes{probeFirst: 15 * time.Second, probeCap: 5 * time.Minute, pingWithin: 5 * time.Second, wait: DefaultStalledWait}
}

// tracked is a worker whose loss is not an eviction's to handle: a cloud machine that stops answering may have been reclaimed, and a fresh one is the answer to that, not a wait.
func tracked(worker Worker) bool {
	return worker.Scheme == SchemeSSH || worker.Scheme == SchemeDockerSSH
}

// SetStalledWait is --worker-wait.
func (r *Registry) SetStalledWait(wait time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.times.wait = wait
}

// Stalled is when the worker a tag maps to stalled, false while it is in service.
func (r *Registry) Stalled(tag string) (time.Time, bool) {
	since, _, _, stalled := r.stall(tag)

	return since, stalled
}

// WorkerHealth is one worker tag's state, for telemetry.
type WorkerHealth struct {
	Tag     string
	Stalled bool
	// Contact is the last time the worker answered, zero if it never has.
	Contact time.Time
}

// Health is every worker tag that has been dialed or failed to be, in no order.
func (r *Registry) Health() []WorkerHealth {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]WorkerHealth, 0, len(r.health))
	for tag, h := range r.health {
		out = append(out, WorkerHealth{Tag: tag, Stalled: !h.since.IsZero(), Contact: h.contact})
	}

	return out
}

func (r *Registry) healthOf(tag string) *health {
	h := r.health[tag]
	if h == nil {
		h = &health{}
		r.health[tag] = h
	}

	return h
}

// answered is a session on the worker finishing its handshake. A stalled worker stays stalled: only the probe returns it.
func (r *Registry) answered(tag string, worker Worker) {
	if !tracked(worker) {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	h := r.healthOf(tag)
	h.contact = time.Now()

	if h.since.IsZero() {
		h.failures = 0
	}
}

// unanswered counts one more failure to reach the worker, stalling it at stallAfter; probe is false for a registry nothing will Close, which would leak the probe.
func (r *Registry) unanswered(tag string, worker Worker, probe bool, err error) {
	if !tracked(worker) {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	h := r.healthOf(tag)
	if !h.since.IsZero() {
		return
	}

	h.failures++
	if h.failures < stallAfter {
		return
	}

	h.since, h.back = time.Now(), make(chan struct{})
	slog.Warn("worker.stalled", "tag", tag, "worker", worker.Address(), "failures", h.failures, "error", err,
		"consequence", "nothing is sent to it until it answers "+strconv.Itoa(backAfter)+" pings in a row")

	if probe && !r.closed {
		r.keeping.Add(1)

		go r.probeStalled(tag, worker, r.times)
	}
}

// probeStalled pings a stalled worker on a backoff until it answers backAfter pings in a row, each inside pingWithin, or the registry closes.
func (r *Registry) probeStalled(tag string, worker Worker, times healthTimes) {
	defer r.keeping.Done()

	pause, streak, said := times.probeFirst, 0, ""

	for {
		timer := time.NewTimer(pause)

		select {
		case <-r.keepCtx.Done():
			timer.Stop()

			return
		case <-timer.C:
		}

		ctx, cancel := context.WithTimeout(r.keepCtx, times.pingWithin)
		err := r.ping(ctx, worker)

		cancel()

		if err != nil {
			if msg := pingCause(err); msg != said {
				said = msg
				slog.Warn("worker.ping", "tag", tag, "worker", worker.Address(), "error", err)
			}

			// ponytail: a failure after a good ping doubles from probeFirst again rather than from where the backoff had reached.
			streak, pause = 0, min(pause*2, times.probeCap)

			continue
		}

		streak++
		pause = times.probeFirst

		if r.pinged(tag, worker, streak) {
			return
		}
	}
}

// pingCause is a failed ping's error with its socket addresses dropped: each ping dials from a new source port, and a key that held it would call every ping a new cause.
func pingCause(err error) string {
	msg := err.Error()

	var op *net.OpError
	if errors.As(err, &op) {
		bare := *op
		bare.Source, bare.Addr = nil, nil
		msg = strings.Replace(msg, op.Error(), bare.Error(), 1)
	}

	return msg
}

// pinged records a good ping, returning the worker to service on the backAfter'th in a row.
func (r *Registry) pinged(tag string, worker Worker, streak int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	h := r.healthOf(tag)
	h.contact = time.Now()

	if streak < backAfter {
		return false
	}

	slog.Info("worker.returned", "tag", tag, "worker", worker.Address(), "stalled_for", time.Since(h.since).Round(time.Second).String())

	close(h.back)
	h.since, h.back, h.failures = time.Time{}, nil, 0

	return true
}

type jobDeadlineKey struct{}

// WithJobDeadline bounds every wait for a stalled worker under ctx by a job's timeout:, which the plan walk otherwise reads only between steps.
func WithJobDeadline(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, jobDeadlineKey{}, at)
}

// awaitInService is the registry's, waited out once per stall in this scope: a job of many steps on one dead worker would otherwise wait at each (steps#446). A worker that returned and stalled again is a new stall, and waited for again.
func (l *Leases) awaitInService(ctx context.Context, tag string, worker Worker) error {
	// Before the registry's lock, which a worker that can never stall has no reason to take.
	if !tracked(worker) {
		return nil
	}

	since, stalled := l.registry.Stalled(tag)

	l.mu.Lock()
	gaveUp := stalled && since.Equal(l.waitedOut[tag])
	l.mu.Unlock()

	err := l.registry.awaitInService(ctx, tag, l.own || l.rides || gaveUp)

	switch {
	case !errors.Is(err, ErrStalled):
	case gaveUp:
		return fmt.Errorf("%w; this run already waited for it", err)
	case !l.own && !l.rides:
		l.mu.Lock()
		l.waitedOut[tag] = since
		l.mu.Unlock()
	}

	return err
}

// awaitInService holds work for a stalled worker until it returns, for up to the registry's wait; refuse answers at once instead, for a poll (whose check is simply not attempted) and a one-shot command (with nothing to probe the worker back).
func (r *Registry) awaitInService(ctx context.Context, tag string, refuse bool) error {
	since, back, wait, stalled := r.stall(tag)
	if !stalled {
		return nil
	}

	refused := fmt.Errorf("%w %q: it stopped answering at %s", ErrStalled, tag, since.Format(time.TimeOnly))
	if refuse {
		return refused
	}

	wait, gaveUp := waitBound(ctx, wait, refused)

	events.Note(ctx, events.NoteWarn, fmt.Sprintf("waiting for worker %s: it stopped answering at %s; waiting up to %s for it to answer again", tag, since.Format(time.TimeOnly), shown(wait)))

	timer := time.NewTimer(wait)
	defer timer.Stop()

	for {
		select {
		case <-back:
		case <-ctx.Done():
			return fmt.Errorf("waiting for worker %s: %w", tag, ctx.Err())
		case <-timer.C:
			return gaveUp
		}

		// It may have stalled again between returning and this read.
		_, back, _, stalled = r.stall(tag)
		if !stalled {
			return nil
		}
	}
}

// shown is a wait as a person reads it: a job deadline leaves one like 29m59.998s, which says nothing the seconds do not.
func shown(wait time.Duration) time.Duration {
	if wait < time.Second {
		return wait.Round(time.Millisecond)
	}

	return wait.Round(time.Second)
}

// waitBound is how long a step may wait, the job's timeout: being the nearer bound when it ends first, and the error to give up with.
func waitBound(ctx context.Context, wait time.Duration, refused error) (time.Duration, error) {
	if at, ok := ctx.Value(jobDeadlineKey{}).(time.Time); ok && time.Until(at) < wait {
		return max(time.Until(at), 0), fmt.Errorf("%w; the job's timeout: ran out while it waited", refused)
	}

	return wait, fmt.Errorf("%w; waited %s", refused, wait)
}

func (r *Registry) stall(tag string) (time.Time, <-chan struct{}, time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	h := r.health[tag]
	if h == nil || h.since.IsZero() {
		return time.Time{}, nil, 0, false
	}

	return h.since, h.back, r.times.wait, true
}

func reached(spec shell.RunnerSpec) {
	if spec.Reached != nil {
		spec.Reached()
	}
}

// ping is one cheap proof the worker answers: sshd's handshake, and on a docker+ssh worker its daemon's ping.
func ping(ctx context.Context, worker Worker) error {
	if worker.Scheme == SchemeDockerSSH {
		s, hangUp, err := dialOnly(ctx, worker)
		if err != nil {
			return err
		}

		defer hangUp()

		return s.docker.Ping(ctx) //nolint:wrapcheck // the probe only asks whether it answered
	}

	client, err := sshClientFor(ctx, worker)
	if err != nil {
		return err
	}

	return client.Close() //nolint:wrapcheck // as above
}
