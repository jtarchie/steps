package cli

// steps#345: a one-off copied from a pipeline the daemon holds, its source: fields replaced, running a chain of named jobs through passed: in the copy and nowhere else.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/scheduler"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/web"
)

// oneOffCopy is what accepting a copy decides beyond its configuration: the chain to drive, and the versions the copy's history must hold before its first run.
type oneOffCopy struct {
	chain *oneOffChain
	// seeds is each version a get was pinned to in place of a passed: on a job the copy dropped, filed in the copy's history so the get finds it without a check that may only report the newest.
	seeds map[string]map[string]any
}

// acceptCopy is acceptOneOff for a copy: the configuration is the held pipeline's, edited, and validated as any set is.
//
//nolint:contextcheck // as OneOff: the validation reads the daemon's context on purpose
func (d *daemon) acceptCopy(ctx context.Context, name string, req web.OneOffRequest) (*config.Config, *oneOffCopy, error) {
	held, err := d.copyable(req)
	if err != nil {
		return nil, nil, err
	}

	origin := held.target.Config()

	jobs := req.Jobs
	if len(jobs) == 0 && req.Job != "" {
		jobs = []string{req.Job}
	}

	named, err := namedJobs(origin, jobs, req)
	if err != nil {
		return nil, nil, err
	}

	versions, seeds, err := passedElsewhere(ctx, held.target.Store, origin, named, req)
	if err != nil {
		return nil, nil, err
	}

	source, err := editOneOffSource(origin.Revision.Source, oneOffEdit{jobs: jobs, sources: req.Sources, versions: versions})
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", web.ErrRefused, err)
	}

	cfg, err := d.accept(name, source, origin.Revision.Includes)
	if err != nil {
		return nil, nil, err
	}

	return cfg, &oneOffCopy{chain: newOneOffChain(cfg, req.Pin, req.Force, actor.From(ctx)), seeds: seeds}, nil
}

// copyable is the served pipeline a copy is asked of, refusing a one-off and a pin with a force.
func (d *daemon) copyable(req web.OneOffRequest) (*servedPipeline, error) {
	if len(req.Pin) > 0 && req.Force {
		return nil, fmt.Errorf("%w: a pinned run cannot also skip the cache", web.ErrRefused)
	}

	if isOneOff(req.Pipeline) {
		return nil, fmt.Errorf("%w: %s is a one-off already; copy the pipeline it came from", web.ErrRefused, req.Pipeline)
	}

	d.mu.Lock()
	held, ok := d.served[req.Pipeline]
	d.mu.Unlock()

	if !ok {
		return nil, fmt.Errorf("%w: %s", web.ErrNoSuchPipeline, req.Pipeline)
	}

	return held, nil
}

// namedJobs is each job asked for, refusing one the pipeline lacks, one named twice, an --input no named job gets, and a --source field with no name.
func namedJobs(origin *config.Config, jobs []string, req web.OneOffRequest) ([]*config.Job, error) {
	if len(jobs) == 0 {
		return nil, fmt.Errorf("%w: name a job to run", web.ErrRefused)
	}

	named := make([]*config.Job, 0, len(jobs))

	for i, name := range jobs {
		if slices.Contains(jobs[:i], name) {
			return nil, fmt.Errorf("%w: job %q is named twice", web.ErrRefused, name)
		}

		job, err := origin.FindJob(name)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", web.ErrRefused, err)
		}

		named = append(named, job)
	}

	for _, get := range req.Inputs {
		if !slices.ContainsFunc(named, func(job *config.Job) bool { _, ok := job.Gets()[get]; return ok }) {
			return nil, fmt.Errorf("%w: --input %q: no job named has a get named %q", web.ErrRefused, get, get)
		}
	}

	for resource, fields := range req.Sources {
		for field := range fields {
			if field == "" {
				return nil, fmt.Errorf("%w: --source %s: name a field, as %s.FIELD=VALUE", web.ErrRefused, resource, resource)
			}
		}
	}

	return named, nil
}

// passedElsewhere is, per named job, the version each get gated on a job not named takes instead: the one that job passed in the real pipeline, as fly execute --inputs-from takes a job's inputs.
func passedElsewhere(
	ctx context.Context, st store.Versions, origin *config.Config, named []*config.Job, req web.OneOffRequest,
) (map[string]map[string]map[string]any, map[string]map[string]any, error) {
	jobs := make([]string, 0, len(named))
	for _, job := range named {
		jobs = append(jobs, job.Name)
	}

	versions := map[string]map[string]map[string]any{}
	seeds := map[string]map[string]any{}

	for _, job := range named {
		dropped, err := droppedGates(job, jobs, req.Sources)
		if err != nil {
			return nil, nil, err
		}

		if len(dropped) == 0 {
			continue
		}

		set, found, err := st.PassedSet(ctx, dropped)
		if err != nil {
			return nil, nil, fmt.Errorf("could not read what %s passed in %s: %w", job.Name, origin.Name, err)
		}

		if !found {
			return nil, nil, fmt.Errorf("%w: job %q takes %s from what %s passed in %s, and nothing has passed there yet",
				web.ErrRefused, job.Name, strings.Join(slices.Sorted(maps.Keys(dropped)), ", "), describeUpstreams(dropped), origin.Name)
		}

		versions[job.Name] = map[string]map[string]any{}

		for resource, encoded := range set {
			version, err := store.DecodeVersion(encoded)
			if err != nil {
				return nil, nil, fmt.Errorf("could not read the passed version of %s: %w", resource, err)
			}

			versions[job.Name][resource] = version
			seeds[resource] = version
		}
	}

	return versions, seeds, nil
}

// droppedGates is each resource of job gated on a job not named, by those jobs. A gate on a resource --source replaces is refused, since no version of the copy's source can have passed a job that never runs.
func droppedGates(job *config.Job, named []string, sources map[string]map[string]string) (map[string][]string, error) {
	dropped := map[string][]string{}

	for resource, upstreams := range job.PassedConstraints() {
		for _, upstream := range upstreams {
			if slices.Contains(named, upstream) {
				continue
			}

			if _, overridden := sources[resource]; overridden {
				return nil, fmt.Errorf("%w: job %q gets %s passed: %s, which is not named, and --source replaces %s, so no version of it can have passed there; name %s too",
					web.ErrRefused, job.Name, resource, upstream, resource, upstream)
			}

			dropped[resource] = append(dropped[resource], upstream)
		}
	}

	return dropped, nil
}

func describeUpstreams(dropped map[string][]string) string {
	var upstreams []string

	for _, jobs := range dropped {
		for _, job := range jobs {
			if !slices.Contains(upstreams, job) {
				upstreams = append(upstreams, job)
			}
		}
	}

	slices.Sort(upstreams)

	return strings.Join(upstreams, ", ")
}

// seedCopy files the pinned versions in the copy's own history, which is all it touches: the real pipeline's rows are scoped to the real pipeline.
func seedCopy(ctx context.Context, st store.Versions, seeds map[string]map[string]any) error {
	for _, resource := range slices.Sorted(maps.Keys(seeds)) {
		_, err := st.RecordVersions(ctx, resource, []map[string]any{seeds[resource]}, 0)
		if err != nil {
			return fmt.Errorf("could not file the version of %s the copy takes: %w", resource, err)
		}
	}

	return nil
}

// oneOffChain drives a copy's named jobs: one with no named upstream is queued with the copy, the rest each once every named job its passed: reaches has a green newest run, and never once one of them settled without one.
// ponytail: held in memory only, so a restart resumes what was queued and queues no more; persist the chain on the pipeline row if a chain must survive one.
type oneOffChain struct {
	mu     sync.Mutex
	jobs   []web.OneOffJob
	pin    map[string]string
	force  bool
	by     actor.Actor
	queued map[string]bool
	// dead is each job given up on, by the upstream that settled without passing.
	dead map[string]string
}

// newOneOffChain orders the copy's jobs, all of them named, so each comes after the jobs it waits on.
func newOneOffChain(cfg *config.Config, pin map[string]string, force bool, by actor.Actor) *oneOffChain {
	pending := make([]web.OneOffJob, 0, len(cfg.Jobs))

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
		pending = append(pending, web.OneOffJob{Name: job.Name, After: after})
	}

	ordered := make([]web.OneOffJob, 0, len(pending))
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

	return &oneOffChain{jobs: ordered, pin: pin, force: force, by: by, queued: map[string]bool{}, dead: map[string]string{}}
}

func (c *oneOffChain) enqueue(ctx context.Context, runner *scheduler.LocalRunner, target *scheduler.Pipeline, job string) (int64, error) {
	ctx = actor.With(ctx, c.by)

	if len(c.pin) > 0 {
		return runner.EnqueuePinned(ctx, target, job, "one-off, pinned", c.pin) //nolint:wrapcheck // the caller names the job
	}

	return runner.Enqueue(ctx, target, job, "one-off", c.force) //nolint:wrapcheck // as above
}

// The terminal follows these rows by id, which is why they are queued before the copy is answered rather than on the loop's first tick.
func (c *oneOffChain) start(ctx context.Context, runner *scheduler.LocalRunner, target *scheduler.Pipeline) ([]web.OneOffJob, error) {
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

// advance queues each job whose named upstreams have all gone green, and gives up on each one whose upstream settled otherwise; it reports whether every job is queued or given up on.
func (c *oneOffChain) advance(ctx context.Context, runner *scheduler.LocalRunner, target *scheduler.Pipeline) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, job := range c.jobs {
		// One that waits on none is start's, which may not have run yet.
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

// done is advance's answer without advancing, for a trim judging every one-off at once.
func (c *oneOffChain) done() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.finished()
}

func (c *oneOffChain) finished() bool {
	for _, job := range c.jobs {
		if !c.queued[job.Name] && c.dead[job.Name] == "" {
			return false
		}
	}

	return true
}

// ready is whether every upstream of job has gone green, marking job dead once one settled otherwise.
func (c *oneOffChain) ready(ctx context.Context, st store.Store, job web.OneOffJob) bool {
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
func (c *oneOffChain) upstream(ctx context.Context, st store.Store, job string) (green, settled bool) {
	if c.dead[job] != "" {
		return false, true
	}

	if !c.queued[job] {
		return false, false
	}

	rows, err := st.ListTriggerQueue(ctx, 1000)
	if err != nil {
		return false, false
	}

	for _, row := range rows {
		if row.JobName == job && (row.Status == store.QueuePending || row.Status == store.QueueRunning) {
			return false, false
		}
	}

	runs, err := st.ListRuns(ctx, job, 1)
	if err != nil {
		return false, false
	}

	return len(runs) > 0 && runs[0].Status == store.RunSucceeded, true
}

// status is the chain as the daemon decided it, which a terminal following the copy reads rather than judging the runs itself: only the daemon knows a job it gave up on.
func (c *oneOffChain) status() []web.OneOffJob {
	c.mu.Lock()
	defer c.mu.Unlock()

	jobs := slices.Clone(c.jobs)

	for i, job := range jobs {
		switch {
		case c.queued[job.Name]:
			jobs[i].Status = web.ChainQueued
		case c.dead[job.Name] != "":
			jobs[i].Status = web.ChainNotRun
			jobs[i].Blocked = c.dead[job.Name]
		default:
			jobs[i].Status = web.ChainWaiting
		}
	}

	return jobs
}
