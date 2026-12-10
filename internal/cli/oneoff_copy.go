package cli

// steps#345: a one-off copied from a pipeline the daemon holds, its source: fields replaced, running a chain of named jobs through passed: in the copy and nowhere else.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/scheduler"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/web"
)

// oneOffCopy is what accepting a copy decides beyond its configuration: the chain to drive, and the versions the copy's history must hold before its first run.
type oneOffCopy struct {
	chain *scheduler.OneOffChain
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

	source, err := config.EditOneOffSource(origin.Revision.Source, config.OneOffEdit{Jobs: jobs, Sources: req.Sources, Versions: versions})
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", web.ErrRefused, err)
	}

	cfg, err := d.accept(name, source, origin.Revision.Includes)
	if err != nil {
		return nil, nil, err
	}

	return cfg, &oneOffCopy{chain: scheduler.NewOneOffChain(cfg, req.Pin, req.Force, actor.From(ctx)), seeds: seeds}, nil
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
