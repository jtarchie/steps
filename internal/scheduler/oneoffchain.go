package scheduler

// steps#345: the chain a copied one-off drives through passed: in the copy, queued through this runner as its upstreams go green.

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/store"
)

// ChainJob is one job of a copy's chain: the queue row of one queued at once, and the jobs it waits on for the rest. web.OneOffJob is its wire form, field for field.
type ChainJob struct {
	Name   string
	Queued int64
	After  []string
	// Status is the chain's decision about the job: ChainWaiting, ChainQueued or ChainNotRun.
	Status string
	// Blocked names the upstream that settled without passing, for a job that will not run.
	Blocked string
}

// A copied one-off's job is waiting on its upstreams, queued, or given up on.
const (
	ChainWaiting = "waiting"
	ChainQueued  = "queued"
	ChainNotRun  = "not run"
)

// OneOffChain drives a copy's named jobs: one with no named upstream is queued with the copy, the rest each once every named job its passed: reaches has a green newest run, and never once one of them settled without one.
// ponytail: held in memory only, so a restart resumes what was queued and queues no more; persist the chain on the pipeline row if a chain must survive one.
type OneOffChain struct {
	mu     sync.Mutex
	jobs   []ChainJob
	pin    map[string]string
	force  bool
	by     actor.Actor
	queued map[string]bool
	// dead is each job given up on, by the upstream that settled without passing.
	dead map[string]string
}

// NewOneOffChain orders the copy's jobs, all of them named, so each comes after the jobs it waits on.
func NewOneOffChain(cfg *config.Config, pin map[string]string, force bool, by actor.Actor) *OneOffChain {
	pending := make([]ChainJob, 0, len(cfg.Jobs))

	for _, job := range cfg.Jobs {
		var after []string

		for _, upstreams := range job.PassedConstraints() {
			for _, upstream := range upstreams {
				if !slices.Contains(after, upstream) {
					after = append(after, upstream)
				}
			}
		}

		slices.Sort(after)
		pending = append(pending, ChainJob{Name: job.Name, After: after})
	}

	ordered := make([]ChainJob, 0, len(pending))
	placed := map[string]bool{}

	// passed: is acyclic (config refuses a cycle), so each pass places at least one job.
	for len(pending) > 0 {
		rest := pending[:0]

		for _, job := range pending {
			if !slices.ContainsFunc(job.After, func(upstream string) bool { return !placed[upstream] }) {
				ordered = append(ordered, job)
				placed[job.Name] = true

				continue
			}

			rest = append(rest, job)
		}

		if len(rest) == len(pending) {
			ordered = append(ordered, rest...)

			break
		}

		pending = rest
	}

	return &OneOffChain{jobs: ordered, pin: pin, force: force, by: by, queued: map[string]bool{}, dead: map[string]string{}}
}

func (c *OneOffChain) enqueue(ctx context.Context, runner *LocalRunner, target *Pipeline, job string) (int64, error) {
	ctx = actor.With(ctx, c.by)

	if len(c.pin) > 0 {
		return runner.EnqueuePinned(ctx, target, job, "one-off, pinned", c.pin)
	}

	return runner.Enqueue(ctx, target, job, "one-off", c.force)
}

// Start queues each job that waits on none. The terminal follows these rows by id, which is why they are queued before the copy is answered rather than on the loop's first tick.
func (c *OneOffChain) Start(ctx context.Context, runner *LocalRunner, target *Pipeline) ([]ChainJob, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	answer := slices.Clone(c.jobs)

	for i, job := range answer {
		if len(job.After) > 0 {
			continue
		}

		id, err := c.enqueue(ctx, runner, target, job.Name)
		if err != nil {
			return nil, fmt.Errorf("could not queue %s: %w", job.Name, err)
		}

		c.queued[job.Name] = true
		answer[i].Queued = id
	}

	return answer, nil
}

// Advance queues each job whose named upstreams have all gone green, and gives up on each one whose upstream settled otherwise; it reports whether every job is queued or given up on.
func (c *OneOffChain) Advance(ctx context.Context, runner *LocalRunner, target *Pipeline) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, job := range c.jobs {
		// One that waits on none is Start's, which may not have run yet.
		if len(job.After) == 0 || c.queued[job.Name] || c.dead[job.Name] != "" || !c.ready(ctx, target.Store, job) {
			continue
		}

		_, err := c.enqueue(ctx, runner, target, job.Name)
		if err != nil {
			// Tried again next tick: a queue the copy cannot write is the store's trouble, not a verdict on the job.
			continue
		}

		c.queued[job.Name] = true
	}

	return c.finished()
}

// Done is Advance's answer without advancing, for a trim judging every one-off at once.
func (c *OneOffChain) Done() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.finished()
}

func (c *OneOffChain) finished() bool {
	for _, job := range c.jobs {
		if !c.queued[job.Name] && c.dead[job.Name] == "" {
			return false
		}
	}

	return true
}

// ready is whether every upstream of job has gone green, marking job dead once one settled otherwise.
func (c *OneOffChain) ready(ctx context.Context, st store.Store, job ChainJob) bool {
	ready := true

	for _, upstream := range job.After {
		green, settled := c.upstream(ctx, st, upstream)

		switch {
		case settled && !green:
			c.dead[job.Name] = upstream

			return false
		case !green:
			ready = false
		}
	}

	return ready
}

// upstream is whether a named job has gone green in the copy, and whether it is done trying: queued, nothing of it waiting or running, and its newest run what it ended as.
func (c *OneOffChain) upstream(ctx context.Context, st store.Store, job string) (green, settled bool) {
	if c.dead[job] != "" {
		return false, true
	}

	if !c.queued[job] {
		return false, false
	}

	active, err := st.QueueActive(ctx, job)
	if err != nil || active {
		return false, false
	}

	runs, err := st.ListRuns(ctx, job, 1)
	if err != nil {
		return false, false
	}

	return len(runs) > 0 && runs[0].Status == store.RunSucceeded, true
}

// Status is the chain as the daemon decided it, which a terminal following the copy reads rather than judging the runs itself: only the daemon knows a job it gave up on.
func (c *OneOffChain) Status() []ChainJob {
	c.mu.Lock()
	defer c.mu.Unlock()

	jobs := slices.Clone(c.jobs)

	for i, job := range jobs {
		switch {
		case c.queued[job.Name]:
			jobs[i].Status = ChainQueued
		case c.dead[job.Name] != "":
			jobs[i].Status = ChainNotRun
			jobs[i].Blocked = c.dead[job.Name]
		default:
			jobs[i].Status = ChainWaiting
		}
	}

	return jobs
}
