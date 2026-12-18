package cli

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/jtarchie/steps/internal/store"
)

// JobsCmd inspects and clears the watch circuit breaker, and pauses one job by hand.
//
// It exists because a held job is otherwise invisible: the trigger loop stops
// triggering it and says so once, in output that has long since scrolled past
// by the time anyone wonders why the nightly summary stopped arriving.
type JobsCmd struct {
	List    JobsListCmd    `cmd:"" default:"withargs"                                                               help:"list jobs the circuit breaker is holding, and jobs a person paused"`
	Release JobsReleaseCmd `cmd:"" help:"release a held job, so new versions trigger it again"`
	Pause   JobsPauseCmd   `cmd:"" help:"stop starting runs of one job; the pipeline's other jobs go on"`
	Unpause JobsUnpauseCmd `cmd:"" help:"let a paused job run again, starting with what queued while it was paused"`
}

// JobsPauseCmd is Concourse's pause-job. Through the daemon, unlike release: the pause is a person's act, so it is role-checked and lands in the activity log.
type JobsPauseCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
	Job              string `arg:""   help:"job to pause"`
}

// Run pauses the named job.
func (j *JobsPauseCmd) Run(streams Streams) error {
	return jobPauseVerb(streams.Out, j.Target, j.Pipeline, j.Job, "pause")
}

// JobsUnpauseCmd lifts it.
type JobsUnpauseCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
	Job              string `arg:""   help:"paused job to unpause"`
}

// Run unpauses the named job.
func (j *JobsUnpauseCmd) Run(streams Streams) error {
	return jobPauseVerb(streams.Out, j.Target, j.Pipeline, j.Job, "unpause")
}

func jobPauseVerb(out io.Writer, target, pipeline, job, verb string) error {
	name, err := namedPipeline(pipeline, "jobs "+verb)
	if err != nil {
		return err
	}

	client, err := newDaemonClient(target)
	if err != nil {
		return err
	}

	err = client.post(pipelinePath(name, "jobs", job, verb), http.StatusNoContent)
	if err != nil {
		return err
	}

	sayf(out, "%sd: %s\n", verb, job)

	return nil
}

// JobsListCmd is the listing, and the group's default: bare `steps jobs
// <pipeline>` still answers "what has the breaker stopped?".
type JobsListCmd struct {
	ReadFlags `embed:""`
}

// Run prints every held job.
func (j *JobsListCmd) Run(streams Streams) error {
	out := streams.Out

	if nothingRecorded(out, j.ReadFlags, "no jobs are held") {
		return nil
	}

	st, cleanup, err := openRecorded(j.ReadFlags)
	if err != nil {
		return err
	}
	defer cleanup()

	paused, err := st.HeldJobs(context.Background())
	if err != nil {
		return fmt.Errorf("could not list held jobs: %w", err)
	}

	byPerson, err := st.PausedJobs(context.Background())
	if err != nil {
		return fmt.Errorf("could not list paused jobs: %w", err)
	}

	writer := newTabWriter(out)

	if len(byPerson) > 0 {
		_, _ = fmt.Fprintln(writer, "PAUSED JOB\tPAUSED SINCE")

		for _, name := range slices.Sorted(maps.Keys(byPerson)) {
			_, _ = fmt.Fprintf(writer, "%s\t%s\n", name, stampSeconds(byPerson[name]))
		}

		err = flush(writer)
		if err != nil {
			return err
		}
	}

	if len(paused) == 0 {
		say(out, "no jobs are held")

		return nil
	}

	_, _ = fmt.Fprintln(writer, "JOB\tCONSECUTIVE FAILURES\tHELD SINCE")

	for _, job := range paused {
		_, _ = fmt.Fprintf(writer, "%s\t%d\t%s\n", job.Name, job.Consecutive, stampSeconds(job.HeldAt))
	}

	return flush(writer)
}

// JobsReleaseCmd clears the breaker for one job. Not "resume": that word is --resume <run>'s, continuing a failed run.
//
// A subcommand rather than `jobs --release <name>`: a flag that turns a
// listing into a write reads as configuration and behaves as a mutation, and
// the verb should say which one it is.
type JobsReleaseCmd struct {
	ReadFlags `embed:""`
	Job       string `arg:""   help:"held job to release"`
}

// Run releases the named job.
func (j *JobsReleaseCmd) Run(streams Streams) error {
	out := streams.Out

	st, cleanup, err := openRecorded(j.ReadFlags)
	if err != nil {
		return err
	}
	defer cleanup()

	return releaseJob(context.Background(), out, st, j.Job)
}

// releaseJob takes a job out of the breaker's hold, refusing a name that is
// not held.
//
// Checked against the BREAKER rather than against a configuration, and that is
// the change `-p` forced: the pipeline this is about may exist nowhere on this
// machine — it was uploaded to a daemon — so there is no file to check a name
// against. The paused list is the better check anyway: it catches the typo
// this exists to catch, and it also catches releasing something that was never
// held, which used to report success having done nothing.
func releaseJob(ctx context.Context, out io.Writer, st store.Queue, name string) error {
	paused, err := st.HeldJobs(ctx)
	if err != nil {
		return fmt.Errorf("could not read held jobs: %w", err)
	}

	found := false

	held := make([]string, 0, len(paused))

	for _, job := range paused {
		held = append(held, job.Name)

		if job.Name == name {
			found = true
		}
	}

	if !found {
		if len(held) == 0 {
			return fmt.Errorf("cannot release %q: no jobs are held", name)
		}

		return fmt.Errorf("cannot release %q: the held jobs are %s", name, strings.Join(held, ", "))
	}

	err = st.ResetJobFailures(ctx, name)
	if err != nil {
		return fmt.Errorf("could not release job %q: %w", name, err)
	}

	sayf(out, "released: %s\n", name)

	return nil
}
