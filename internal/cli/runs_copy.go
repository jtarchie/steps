package cli

// steps#345: `steps runs trigger --source`, the terminal's half of a one-off copied from a pipeline the daemon holds.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/runview"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/web"
	"go.yaml.in/yaml/v4"
)

func (r *RunsTriggerCmd) runCopy(streams Streams, name pipelineName) error {
	out := streams.Out

	if len(r.Pin) > 0 && r.Force {
		return errors.New("--pin and --force do not apply together with --source: the daemon cannot skip the cache for a pinned run")
	}

	sources, err := parseSources(r.Source)
	if err != nil {
		return err
	}

	err = r.checkFolders()
	if err != nil {
		return err
	}

	client, err := r.announce(out, name, sources)
	if err != nil {
		return err
	}

	ctx, cancel := streams.cancellable()
	defer cancel()

	created, err := client.oneOffWith(ctx, r.InputFlags, web.OneOffRequest{
		Pipeline: string(name),
		Jobs:     r.Jobs,
		Sources:  sources,
		Pin:      r.Pin,
		Force:    r.Force,
		Inputs:   slices.Sorted(maps.Keys(r.Input)),
	})
	if err != nil {
		return err
	}

	minted, err := namedPipeline(created.Pipeline, "runs trigger --source")
	if err != nil {
		return err
	}

	if len(created.Jobs) == 0 {
		return fmt.Errorf("%s answered as a daemon that cannot copy a pipeline; upgrade it", client.target)
	}

	sayf(out, "queued: %s of %s on %s as %s\n", strings.Join(r.Jobs, ", "), name, client.target, minted)

	if !r.Follow {
		sayf(out, "watch it with steps runs follow --target %s -p %s --job %s\n", client.target, minted, created.Jobs[0].Name)

		return nil
	}

	return followChain(ctx, out, r.ProgressFlags, remoteRuns{client: client, pipeline: minted}, created.Jobs)
}

// announce is the daemon's client, once the overrides are named against the pipeline it holds.
func (r *RunsTriggerCmd) announce(out io.Writer, name pipelineName, sources map[string]map[string]string) (*daemonClient, error) {
	client, err := newDaemonClient(r.Target)
	if err != nil {
		return nil, err
	}

	held, err := client.get(name)
	if err != nil {
		return nil, err
	}

	if !held.Present {
		return nil, fmt.Errorf("%s does not serve %s, so there is no pipeline to copy", client.target, name)
	}

	sayOverrides(out, held.Config.Source, sources)

	return client, nil
}

// sayOverrides names each field --source replaces, and says ADDED for one the resource's source: did not set, which is as likely a typo as a default. Never the values: a replaced uri: may carry a token.
func sayOverrides(out io.Writer, pipeline string, sources map[string]map[string]string) {
	var doc yaml.Node

	_ = yaml.Unmarshal([]byte(pipeline), &doc)

	set := map[string]*yaml.Node{}

	if len(doc.Content) > 0 {
		for _, resource := range entries(mapValue(doc.Content[0], "resources")) {
			set[scalar(mapValue(resource, "name"))] = mapValue(resource, "source")
		}
	}

	for _, resource := range slices.Sorted(maps.Keys(sources)) {
		for _, field := range slices.Sorted(maps.Keys(sources[resource])) {
			if mapValue(set[resource], field) != nil {
				sayf(out, "source: %s.%s replaced\n", resource, field)

				continue
			}

			sayf(out, "source: %s.%s ADDED: %s's source: does not set %s, so this run sets it rather than replacing it\n", resource, field, resource, field)
		}
	}
}

// parseSources splits each RESOURCE.FIELD at its first dot, so a field may hold one and a resource may not. Values stay out of every error: a replaced uri: may carry a token.
func parseSources(flags map[string]string) (map[string]map[string]string, error) {
	sources := map[string]map[string]string{}

	for _, key := range slices.Sorted(maps.Keys(flags)) {
		resource, field, ok := strings.Cut(key, ".")
		if !ok || resource == "" || field == "" {
			return nil, fmt.Errorf("--source %s: want RESOURCE.FIELD=VALUE, e.g. repo.branch=cool-branch", key)
		}

		if sources[resource] == nil {
			sources[resource] = map[string]string{}
		}

		sources[resource][field] = flags[key]
	}

	return sources, nil
}

// followChain follows each job in the order the daemon gave, and exits as the first that did not pass. Whether a job will run is asked of the daemon, never judged here: an upstream retried and failed after this terminal saw it pass is something only the daemon knows.
func followChain(ctx context.Context, out io.Writer, progress ProgressFlags, remote remoteRuns, jobs []web.OneOffJob) error {
	var failed error

	for _, job := range jobs {
		run, err := remote.chainStarted(ctx, job)

		var skipped notRunError
		if errors.As(err, &skipped) {
			sayf(out, "not run: %s, as %s\n", job.Name, skipped.why)

			failed = cmp.Or(failed, err)

			continue
		}

		if err == nil {
			sayf(out, "following %s · %s · %s on %s\n", run.ID, runview.Scrub(run.JobName), runview.Scrub(string(run.Status)), remote.client.target)

			err = watch(ctx, out, progress, nil, remote, run, func(last store.RunRow) {
				sayf(out, "detached: %s goes on running on the daemon — steps runs follow --target %s -p %s %s\n", last.ID, remote.client.target, remote.pipeline, last.ID)
			})
		}

		if ctx.Err() != nil {
			return err
		}

		failed = cmp.Or(failed, err)
	}

	return failed //nolint:wrapcheck // the first failed run's own outcome error, whose exit code is the point
}

// notRunError is a job of a copy's chain the daemon will never queue.
type notRunError struct {
	job string
	why string
}

func (e notRunError) Error() string { return fmt.Sprintf("%s did not run: %s", e.job, e.why) }

// chainStarted is the job's run once the daemon starts one, or notRunError once the daemon says it never will.
func (r remoteRuns) chainStarted(ctx context.Context, job web.OneOffJob) (store.RunRow, error) {
	if job.Queued != 0 {
		return r.queued(ctx, job.Queued)
	}

	for {
		run, found, err := r.newest(ctx, job.Name)
		if err != nil || found {
			return run, err
		}

		err = r.chainGaveUp(ctx, job.Name)
		if err != nil {
			return run, err
		}

		select {
		case <-ctx.Done():
			return run, fmt.Errorf("left before %s started on %s: %w", job.Name, r.client.target, ctx.Err())
		case <-time.After(followPoll):
		}
	}
}

// chainGaveUp is notRunError when the daemon gave up on job, or holds no chain at all any more (a restart), which queues nothing.
func (r remoteRuns) chainGaveUp(ctx context.Context, job string) error {
	var chain []web.OneOffJob

	found, err := r.getJSON(ctx, pipelinePath(r.pipeline, "chain"), &chain)
	if err != nil {
		return err
	}

	if !found {
		// A run that started just before the chain went is still the answer.
		if _, started, _ := r.newest(ctx, job); started {
			return nil
		}

		return notRunError{job: job, why: "the daemon no longer holds the chain, so it queues no more of it"}
	}

	for _, held := range chain {
		if held.Name == job && held.Status == web.ChainNotRun {
			return notRunError{job: job, why: held.Blocked + " did not pass"}
		}
	}

	return nil
}
