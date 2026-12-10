package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/runview"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/web"
)

// RunsCmd is what past runs recorded, in five views.
//
// The store has always written all of this and offered no way to read it: the
// only route to "why did my last run fail" was opening .steps/state.db in
// sqlite and knowing the schema, which the vendored pure-Go driver means may
// not even be installed.
//
// Subcommands rather than a flag switch, and the difference is not
// cosmetic: each view differs in what it needs NAMED. `list` reads one
// pipeline or every pipeline in a --db file; the other four are questions
// about one pipeline and cannot be anything else — a trigger queue belongs to
// a pipeline, a step's job name means nothing without one, and --run already
// refuses an id belonging to a neighbour in the same file. As flags on one
// command that distinction was a runtime table of which combinations to
// refuse; as subcommands it is the grammar, and kong enforces it.
type RunsCmd struct {
	List    RunsListCmd    `cmd:"" default:"withargs"                                                                                                                    help:"runs, newest first"`
	Steps   RunsStepsCmd   `cmd:"" help:"individual steps, with what each one recorded"`
	Queue   RunsQueueCmd   `cmd:"" help:"what the trigger loop has queued"`
	Cost    RunsCostCmd    `cmd:"" help:"what a pipeline's agent steps spent"`
	Where   RunsWhereCmd   `cmd:"" help:"the machines a run's placed steps ran on"`
	Output  RunsOutputCmd  `cmd:"" help:"what a step printed, whole; with no step, the steps that printed"`
	Trigger RunsTriggerCmd `cmd:"" help:"queue a run of a job on a steps web daemon, optionally pinned to a version, or of several jobs in a one-off copy with --source"`
	Retry   RunsRetryCmd   `cmd:"" help:"queue a retry of a recorded run on a steps web daemon, against the versions it was built with"`
	Resume  RunsResumeCmd  `cmd:"" help:"continue a failed run on a steps web daemon from the step that failed, keeping what it finished"`
	Abort   RunsAbortCmd   `cmd:"" help:"stop a run on a steps web daemon, or drop a queued one"`
	Follow  RunsFollowCmd  `cmd:"" help:"watch a run to its end: live on a terminal, lines elsewhere"`
}

// RunsListCmd is the default view: runs, newest first — and the one
// view that answers for a whole state file when no pipeline is named.
type RunsListCmd struct {
	ReadFlags `embed:""`
	Job       string `help:"only show runs of this job"`
	Limit     int    `default:"20"                      help:"maximum number of rows to show"`
}

// Run prints one pipeline's job runs, or every pipeline's in a shared file.
func (r *RunsListCmd) Run(streams Streams) error {
	out := streams.Out

	// No pipeline named is the cross-pipeline question: one database holds however many a daemon was given, which is what the web root answers too.
	if r.Pipeline == "" {
		return r.runAcross(out)
	}

	return withRecorded(out, r.ReadFlags, func(ctx context.Context, st store.Store) error {
		return r.printJobRuns(ctx, out, st)
	})
}

// RunsStepsCmd is the per-step detail: what previous runs actually did.
//
// The run id is a positional for the reason RunsCostCmd's is: naming a run is
// asking for the deeper view — what that run completed, per build.
type RunsStepsCmd struct {
	ReadFlags `embed:""`
	RunID     string `arg:""                             help:"what this run completed — the steps a --resume skips"   optional:""`
	Job       string `help:"only show steps of this job"`
	Limit     int    `default:"20"                       help:"maximum number of rows to show in the listing"`
}

// Run prints recorded steps, newest first, or what one run completed.
func (r *RunsStepsCmd) Run(streams Streams) error {
	out := streams.Out

	// Refused rather than ignored: a run already names its job.
	if r.RunID != "" && r.Job != "" {
		return errors.New("--job does not apply to a named run; a run belongs to one job already")
	}

	return withRecorded(out, r.ReadFlags, func(ctx context.Context, st store.Store) error {
		if r.RunID != "" {
			return r.printRunSteps(ctx, out, st)
		}

		return r.printSteps(ctx, out, st)
	})
}

// RunsQueueCmd is what the trigger loop has queued and not yet run.
type RunsQueueCmd struct {
	ReadFlags `embed:""`
	Limit     int `default:"20" help:"maximum number of rows to show"`
}

// Run prints the trigger queue.
func (r *RunsQueueCmd) Run(streams Streams) error {
	out := streams.Out

	return withRecorded(out, r.ReadFlags, func(ctx context.Context, st store.Store) error {
		return r.printQueue(ctx, out, st)
	})
}

// RunsCostCmd is what agent steps spent: per run, or per step within one run.
//
// The run id is a positional rather than a --run flag, because naming a run
// IS choosing the deeper view. As a flag it had to imply --cost to mean
// anything, which is a flag that reads as configured while binding nothing.
type RunsCostCmd struct {
	ReadFlags `embed:""`
	RunID     string `arg:""       help:"break this one run down per step" optional:""`
	Limit     int    `default:"20" help:"maximum number of rows to show"`
}

// Run prints per-run totals, or one run's steps.
func (r *RunsCostCmd) Run(streams Streams) error {
	out := streams.Out

	return withRecorded(out, r.ReadFlags, func(ctx context.Context, st store.Store) error {
		if r.RunID != "" {
			return r.printRunCost(ctx, out, st)
		}

		return r.printCostTotals(ctx, out, st)
	})
}

// RunsWhereCmd is which machines a run's placed steps ran on.
type RunsWhereCmd struct {
	ReadFlags `embed:""`
	RunID     string `arg:""                                 help:"the run to report on (default: the newest)" optional:""`
	Job       string `help:"take the newest run of this job"`
}

// Run prints one run's placements.
func (r *RunsWhereCmd) Run(streams Streams) error {
	out := streams.Out

	return withRecorded(out, r.ReadFlags, func(ctx context.Context, st store.Store) error {
		return r.printPlacements(ctx, out, st)
	})
}

// RunsAbortCmd goes over HTTP rather than writing a row, because what it stops is a context inside the daemon's process that no database write can reach.
type RunsAbortCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
	RunID            string `arg:""                                                      help:"the run to stop" optional:""`
	Queued           string `help:"instead, drop this job's queued run before it starts" name:"queued"          placeholder:"JOB"`
}

// Run stops the named run, or drops the job's queued one.
func (a *RunsAbortCmd) Run(streams Streams) error {
	out := streams.Out

	name, err := namedPipeline(a.Pipeline, "runs abort")
	if err != nil {
		return err
	}

	if (a.RunID == "") == (a.Queued == "") {
		return errors.New("steps runs abort needs a run id or --queued <job>, and not both")
	}

	client, err := newDaemonClient(a.Target)
	if err != nil {
		return err
	}

	if a.Queued != "" {
		err = client.post(pipelinePath(name, "jobs", a.Queued, "queued", "abort"), http.StatusNoContent)
		if err != nil {
			return err
		}

		sayf(out, "aborted: the queued run of %s will not start\n", a.Queued)

		return nil
	}

	err = client.post(pipelinePath(name, "runs", a.RunID, "abort"), http.StatusAccepted)
	if err != nil {
		return err
	}

	sayf(out, "aborting: %s stops once its on_abort and ensure hooks have run\n", a.RunID)

	return nil
}

// RunsTriggerCmd asks the daemon to queue a run rather than running one here: the daemon holds the logins, the history and the queue this run belongs in (#235). `steps run` is the run on this machine.
type RunsTriggerCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
	Jobs             []string          `arg:""                                                    help:"the job to run; with --source, the jobs to run in a one-off copy, each once the named jobs its passed: reaches have passed there" name:"job"`
	Pin              map[string]string `help:"pin a version field, e.g. number=87 (repeatable)"   name:"pin"`
	Force            bool              `help:"ignore the step cache for this run; not with --pin"`
	// -w is fly trigger-job's --watch, for hands that know it.
	Follow bool `aliases:"watch" help:"follow the run this trigger queued, or the waiting one it merged into, and exit as it did" short:"w"`
	//nolint:lll // kong's help tag is one string
	Source        map[string]string `help:"run in a one-off copy of the pipeline with this resource's source: field replaced, e.g. repo.branch=cool-branch; a ((var)) in it is replaced too, not merged (repeatable)" mapsep:"none" name:"source" placeholder:"RESOURCE.FIELD=VALUE"`
	InputFlags    `embed:""`
	ProgressFlags `embed:""`
}

// Run queues the job on the daemon.
func (r *RunsTriggerCmd) Run(streams Streams) error {
	name, err := namedPipeline(r.Pipeline, "runs trigger")
	if err != nil {
		return err
	}

	if len(r.Source) > 0 {
		return r.runCopy(streams, name)
	}

	job, err := r.onlyJob()
	if err != nil {
		return err
	}

	return r.trigger(streams, name, job)
}

func (r *RunsTriggerCmd) trigger(streams Streams, name pipelineName, job string) error {
	out := streams.Out

	payload, err := json.Marshal(web.TriggerRequest{Pin: r.Pin, Force: r.Force})
	if err != nil {
		return fmt.Errorf("could not encode the trigger: %w", err)
	}

	client, err := newDaemonClient(r.Target)
	if err != nil {
		return err
	}

	status, body, err := client.do(http.MethodPost, pipelinePath(name, "jobs", job, "trigger"), payload)
	if err != nil {
		return err
	}

	if status != http.StatusAccepted {
		return daemonError(client.target, status, body)
	}

	if !r.Follow {
		sayf(out, "queued: %s on %s; watch it with steps runs follow --target %s -p %s --job %s\n", job, name, client.target, name, job)

		return nil
	}

	var queued web.TriggerResult

	// An older daemon answers no body, and following the newest run of the job instead could follow somebody else's.
	if json.Unmarshal(body, &queued) != nil || queued.Queued == 0 {
		return fmt.Errorf("queued %s on %s, but %s does not say which run it became, so --follow cannot follow it; upgrade the daemon, or steps runs follow --target %s -p %s --job %s", job, name, client.target, client.target, name, job)
	}

	sayf(out, "queued: %s on %s\n", job, name)

	remote := remoteRuns{client: client, pipeline: name}

	ctx, cancel := streams.cancellable()
	defer cancel()

	run, err := remote.queued(ctx, queued.Queued)
	if err != nil {
		return err
	}

	sayf(out, "following %s · %s · %s on %s\n", run.ID, runview.Scrub(run.JobName), runview.Scrub(string(run.Status)), client.target)

	return watch(ctx, out, r.ProgressFlags, nil, remote, run, func(last store.RunRow) {
		sayf(out, "detached: %s is still running — steps runs follow --target %s -p %s %s\n", last.ID, client.target, name, last.ID)
	})
}

// onlyJob is the one job a trigger without --source queues. A chain needs somewhere its versions cannot leak into the pipeline's passed: graph, which only a copy is.
func (r *RunsTriggerCmd) onlyJob() (string, error) {
	if len(r.Jobs) > 1 {
		return "", errors.New("several jobs run as one chain only in a one-off copy; add --source")
	}

	if r.asked() {
		return "", errors.New("--input, --include-ignored and --exclude apply with --source, which runs a one-off copy")
	}

	return r.Jobs[0], nil
}

// RunsRetryCmd is the web page's retry button from a terminal.
type RunsRetryCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
	RunID            string `arg:""   help:"the run to retry"`
}

// Run queues the retry on the daemon.
func (r *RunsRetryCmd) Run(streams Streams) error {
	out := streams.Out

	name, err := namedPipeline(r.Pipeline, "runs retry")
	if err != nil {
		return err
	}

	client, err := newDaemonClient(r.Target)
	if err != nil {
		return err
	}

	err = client.post(pipelinePath(name, "runs", r.RunID, "rerun"), http.StatusAccepted)
	if err != nil {
		return err
	}

	sayf(out, "queued: a retry of %s on %s\n", r.RunID, name)

	return nil
}

// RunsResumeCmd is the web page's Resume button from a terminal.
type RunsResumeCmd struct {
	TargetFlags      `embed:""`
	PipelineNameFlag `embed:""`
	RunID            string `arg:""   help:"the failed run to continue"`
}

// Run queues the resume on the daemon.
func (r *RunsResumeCmd) Run(streams Streams) error {
	name, err := namedPipeline(r.Pipeline, "runs resume")
	if err != nil {
		return err
	}

	client, err := newDaemonClient(r.Target)
	if err != nil {
		return err
	}

	err = client.post(pipelinePath(name, "runs", r.RunID, "resume"), http.StatusAccepted)
	if err != nil {
		return err
	}

	// Not "follow it now": until the claim puts the run back in flight it reads failed, and follow would replay the old attempt and exit failed.
	sayf(streams.Out, "queued: a resume of %s on %s, from the step that failed; it reads failed until the daemon starts it, then steps runs follow --target %s -p %s %s watches it\n", r.RunID, name, client.target, name, r.RunID)

	return nil
}

// nothingRecorded reports — and says — that a pipeline has no state file yet.
//
// Asked BEFORE opening, so asking about history never creates the database it
// is asking about: a read command that left a .steps/ behind would be a
// surprising thing for `steps runs` to do on a fresh checkout. It is a
// separate question from opening rather than a third return value, because a
// helper that answers "here is the store" and "there is no store" through one
// signature hands every caller a nil it must remember to check — which is
// exactly what a sixth `runs` subcommand written by copying the other five
// would forget.
func nothingRecorded(out io.Writer, flags ReadFlags, answer string) bool {
	if stateIsEmpty(flags.state()) {
		say(out, answer)

		return true
	}

	return false
}

// noRunsYet is the sentence every `steps runs` view says when the pipeline has
// no state file.
func noRunsYet(name string) string {
	if name == "" {
		return "no runs recorded yet"
	}

	return "no runs recorded yet for " + name
}

// openRecorded opens a pipeline's recorded state for reading. It returns a
// usable store or an error, never both nil — call nothingRecorded first.
//
// OpenExisting, not OpenStore: asking must not register the pipeline it is
// asking about — see sqlite.OpenExisting.
func openRecorded(flags ReadFlags) (store.Store, func(), error) {
	if flags.Pipeline == "" {
		return nil, nil, errors.New("which pipeline? pass -p <name> — `steps pipeline list` says what a daemon holds")
	}

	st, err := openExistingState(flags.state(), flags.Pipeline)
	if err != nil {
		return nil, nil, fmt.Errorf("could not open state store: %w", err)
	}

	return st, func() { _ = st.Close() }, nil
}

// withRecorded is the whole read-a-pipeline's-history preamble the `steps runs` views share — the empty-state sentence, the open, the deferred close — so a new view cannot forget a step of it.
func withRecorded(out io.Writer, flags ReadFlags, fn func(ctx context.Context, st store.Store) error) error {
	if nothingRecorded(out, flags, noRunsYet(flags.Pipeline)) {
		return nil
	}

	st, done, err := openRecorded(flags)
	if err != nil {
		return err
	}
	defer done()

	return fn(context.Background(), st)
}

// runAcross reports on every pipeline in one state file: what it holds, and
// the newest runs across all of it.
//
// This is the CLI's answer to the question --db created. `steps runs` is
// otherwise scoped by the pipeline it is handed, so a file with three
// pipelines in it took three invocations to read and gave no interleaving at
// all — the web root has answered this since it learned to serve several
// pipelines, and it reads through the same store.Reader.
//
// The view is chosen by whether a pipeline was NAMED, not by how many the
// file turns out to hold: a one-pipeline file still prints the pipeline
// column here, so a script that reads this output gets the same columns
// whatever the file grows into.
func (r *RunsListCmd) runAcross(out io.Writer) error {
	path := r.state()

	// The only flag left that a whole file cannot answer: RecentRuns spans
	// pipelines and does not filter by job, and two pipelines calling a job
	// `build` are not one job. Refused rather than silently ignored.
	if r.Job != "" {
		return fmt.Errorf("--job asks about one pipeline: run `steps runs list -p <name> --job %s --db %s`", r.Job, shellArg(path.String()))
	}

	// Stat first, for the same reason the scoped path does: asking about
	// history must not create the database it is asking about.
	if !path.postgres() {
		_, err := os.Stat(string(path))
		if err != nil {
			sayf(out, "no state database at %s\n", path)

			return nil
		}
	}

	reader, err := openStateReader(path)
	if errors.Is(err, store.ErrNoState) {
		// Created but not yet filled in — a writer is mid-first-open. Nothing
		// is recorded, which is an answer, not a file to delete.
		sayf(out, "no pipelines recorded in %s\n", path)

		return nil
	}

	if err != nil {
		return fmt.Errorf("could not open state store: %w", err)
	}
	defer func() { _ = reader.Close() }()

	ctx := context.Background()

	pipelines, err := reader.Pipelines(ctx)
	if err != nil {
		return fmt.Errorf("could not read pipelines: %w", err)
	}

	if len(pipelines) == 0 {
		sayf(out, "no pipelines recorded in %s\n", path)

		return nil
	}

	err = printPipelines(out, pipelines)
	if err != nil {
		return err
	}

	return r.printRunsAcross(ctx, out, reader, pipelines, path)
}

// printPipelines lists what the file holds. A name alone does not say which
// YAML is behind it — the name is the identity and the path is only what a
// human reads back — so both are printed.
func printPipelines(out io.Writer, pipelines []store.PipelineRow) error {
	writer := newTabWriter(out)
	_, _ = fmt.Fprintln(writer, "PIPELINE\tPATH")

	for _, pipeline := range pipelines {
		// Empty when no command that LOADED the YAML has opened this
		// pipeline yet, which a file written by an older build can hold. A
		// dash rather than a blank column, so the row reads as unanswered
		// rather than as a pipeline living at "".
		path := pipeline.Path
		if path == "" {
			path = "-"
		}

		_, _ = fmt.Fprintf(writer, "%s\t%s\n", pipeline.Name, path)
	}

	err := flush(writer)
	if err != nil {
		return err
	}

	say(out)

	return nil
}

// printRunsAcross prints the interleaved feed, newest first.
//
// Every pipeline in the FILE is named, which is where this parts company with
// the web root: that one names only the pipelines the process serves, because
// a row it cannot link anywhere is worse than a missing one. The CLI serves
// nothing and links nowhere, so a run recorded by a pipeline whose YAML has
// since moved is still an answer to what ran.
//
// Runs rather than job_runs, which is what the scoped default reads: job_runs
// is the merkle cache index, keyed and upserted by content hash, so its
// timestamp means "last time this content ran" rather than "a build
// happened". Across pipelines the useful row is a real run with an id, which
// is the handle for going and asking that pipeline about it.
func (r *RunsListCmd) printRunsAcross(ctx context.Context, out io.Writer, reader store.Reader, pipelines []store.PipelineRow, path State) error {
	names := make([]string, 0, len(pipelines))
	for _, pipeline := range pipelines {
		names = append(names, pipeline.Name)
	}

	rows, err := reader.RecentRuns(ctx, names, r.Limit)
	if err != nil {
		return fmt.Errorf("could not read runs: %w", err)
	}

	if len(rows) == 0 {
		say(out, "no runs recorded")

		return nil
	}

	writer := newTabWriter(out)
	_, _ = fmt.Fprintln(writer, "WHEN\tPIPELINE\tJOB\tSTATUS\tRUN\tCONFIG")

	for _, row := range rows {
		_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\n",
			formatWhen(row.StartedAt), row.Pipeline, row.JobName, row.Status, row.ID, shortConfig(row.ConfigSHA))
	}

	err = flush(writer)
	if err != nil {
		return err
	}

	// The flag rather than a Description, which a Reader has no handle to
	// give: as printable, so a url's password stays out of the hint.
	sayf(out, "\nbreak one down with: steps runs cost -p <pipeline> <run> --db %s\n", shellArg(path.String()))

	return nil
}

// printJobRuns lists what actually ran, newest first.
//
// The runs table, not job_runs, which is what this view read until it was
// caught: job_runs is the merkle CACHE index, and recordChainSucceeded skips
// a chain containing a put or an agent because such a chain is never
// skippable — so the default history view of an agent pipeline recorded every
// failure and no success, and read as all-red or empty after a run that
// worked. It is also upserted by content hash, so twenty forced re-runs were
// one row.
//
// This is the same source the web UI and the cross-pipeline view read, which
// is the other half of the fix: one command that meant two different tables
// depending on whether a pipeline was named is a command nobody can reason
// about. The error text moves one command along, to `steps runs steps`, which
// reports it per step — where the answer to "why did it fail" actually is.
func (r *RunsListCmd) printJobRuns(ctx context.Context, out io.Writer, st interface {
	store.Runs
	store.Meta
},
) error {
	rows, err := st.ListRuns(ctx, r.Job, r.Limit)
	if err != nil {
		return fmt.Errorf("could not read runs: %w", err)
	}

	if len(rows) == 0 {
		say(out, "no runs recorded")

		return nil
	}

	writer := newTabWriter(out)
	_, _ = fmt.Fprintln(writer, "WHEN\tJOB\tSTATUS\tRUN\tCONFIG")

	for _, row := range rows {
		_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\n",
			formatWhen(row.StartedAt), row.JobName, row.Status, row.ID, shortConfig(row.ConfigSHA))
	}

	err = flush(writer)
	if err != nil {
		return err
	}

	sayf(out, "\nwhy a step did what it did: steps runs steps -p %s%s\n", r.Pipeline, dbNote(r.DB, st))

	return nil
}

func (r *RunsStepsCmd) printSteps(ctx context.Context, out io.Writer, st store.Cache) error {
	rows, err := st.ListNodes(ctx, r.Job, r.Limit)
	if err != nil {
		return fmt.Errorf("could not read steps: %w", err)
	}

	if len(rows) == 0 {
		say(out, "no steps recorded")

		return nil
	}

	writer := newTabWriter(out)
	_, _ = fmt.Fprintln(writer, "WHEN\tJOB\tSTEP\tSTATUS\tERROR")

	for _, row := range rows {
		_, _ = fmt.Fprintf(writer, "%s\t%s\t%s %s\t%s\t%s\n",
			formatWhen(row.CreatedAt), row.JobName, row.Kind, row.Resource, row.Status, firstLine(row.Error))
	}

	return flush(writer)
}

// printRunSteps lists what one run completed, in completion order.
//
// No index column: the walk after a get counts from 0 again, so an index
// would read as a plan position it is not. Checked with FindRunRow first, which is
// scoped, so another pipeline's run — or a typo — is an error rather than an
// empty table that reads as "completed nothing".
func (r *RunsStepsCmd) printRunSteps(ctx context.Context, out io.Writer, st interface {
	store.Meta
	store.Runs
}) error {
	run, err := recordedRun(ctx, st, r.RunID)
	if err != nil {
		return err
	}

	steps, err := st.CompletedRunSteps(ctx, r.RunID)
	if err != nil {
		return fmt.Errorf("could not read steps: %w", err)
	}

	if len(steps) == 0 {
		sayf(out, "run %s completed no steps\n", run.ID)

		return nil
	}

	if r.Limit > 0 && len(steps) > r.Limit {
		steps = steps[:r.Limit]
	}

	sayf(out, "run %s  %s  %s: steps a --resume skips\n", run.ID, run.JobName, run.Status)

	writer := newTabWriter(out)
	// PASS and OUTCOME are what make a to: loop read as one: the same step twice is its second pass, and the outcome is the key the route took.
	_, _ = fmt.Fprintln(writer, "STEP\tPASS\tOUTCOME")

	for _, step := range steps {
		_, _ = fmt.Fprintf(writer, "%s\t%d\t%s\n", step.Name, step.Visit, step.Outcome)
	}

	return flush(writer)
}

func (r *RunsQueueCmd) printQueue(ctx context.Context, out io.Writer, st store.Queue) error {
	rows, err := st.ListTriggerQueue(ctx, r.Limit)
	if err != nil {
		return fmt.Errorf("could not read the trigger queue: %w", err)
	}

	if len(rows) == 0 {
		say(out, "trigger queue is empty")

		return nil
	}

	writer := newTabWriter(out)
	_, _ = fmt.Fprintln(writer, "ENQUEUED\tJOB\tSTATUS\tREASON\tERROR")

	for _, row := range rows {
		_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\n",
			formatWhen(row.EnqueuedAt), row.JobName, row.Status, row.Reason, firstLine(row.Error))
	}

	return flush(writer)
}

// printCostTotals lists what each recorded run's agent steps spent.
//
// The cache column is the one worth having: it is the only place prompt
// caching reports whether it did anything, and a run that suddenly drops from
// 60% to 0% is the visible half of a bill that doubled.
func (r *RunsCostCmd) printCostTotals(ctx context.Context, out io.Writer, st interface {
	store.Usage
	store.Meta
},
) error {
	totals, err := st.RunCostTotals(ctx, r.Limit)
	if err != nil {
		return fmt.Errorf("could not read usage: %w", err)
	}

	if len(totals) == 0 {
		say(out, "no agent usage recorded yet")

		return nil
	}

	sayf(out, "%-12s  %12s  %7s  %10s  %6s\n", "RUN", "TOKENS", "CACHED", "COST", "STEPS")

	for _, total := range totals {
		sayf(out, "%-12s  %12s  %6s%%  %10s  %6d\n",
			total.RunID, humanTokens(total.Tokens), cachePercent(total.Tokens, total.Cached),
			renderCost(total.CostUSD, total.Unpriced), total.Steps)
	}

	sayf(out, "\nbreak one down with: steps runs cost -p %s <run>%s\n", r.Pipeline, dbNote(r.DB, st))

	return nil
}

// dbNote carries --db into a printed follow-up command.
//
// Without it the hint names a DIFFERENT database than the one it was just
// printed from: the default path is derived from the pipeline, so a reader who
// copies the line after `steps runs cost app.yml --db shared.db` is sent to
// `.steps/app.yml.db` and told there is nothing there.
//
// A file is the store's Description, the path it resolved. A url is the flag
// as typed less its password: Description rebuilds a url from the resolved
// config, which drops sslmode and sslrootcert, and the pasted hint would then
// connect on libpq's prefer.
func dbNote(typed DB, st store.Meta) string {
	if typed == "" {
		return ""
	}

	if location := typed.location(); location.postgres() {
		return " --db " + shellArg(location.String())
	}

	return " --db " + shellArg(st.Description())
}

// printRunCost breaks one run down per agent step.
func (r *RunsCostCmd) printRunCost(ctx context.Context, out io.Writer, st store.Usage) error {
	usage, err := st.RunUsage(ctx, r.RunID)
	if err != nil {
		return fmt.Errorf("could not read usage: %w", err)
	}

	if len(usage) == 0 {
		sayf(out, "no agent usage recorded for run %s\n", r.RunID)

		return nil
	}

	sayf(out, "%-28s  %12s  %7s  %9s  %s\n", "STEP", "TOKENS", "CACHED", "DURATION", "FINISH")

	for _, step := range usage {
		sayf(out, "%-28s  %12s  %6s%%  %9s  %s\n",
			truncateName(usageLabel(step), 28), humanTokens(step.Total),
			cachePercent(step.Total, step.Cached),
			(time.Duration(step.DurationMS) * time.Millisecond).Round(time.Second),
			finishNote(step))
	}

	return nil
}

// placementReader is `steps runs where`: the placements themselves, plus the
// run history it resolves "the last run of this job" through when no run id
// was given.
type placementReader interface {
	store.Placements
	store.Runs
}

// printPlacements says which machines a run's placed steps ran on, and what
// those machines turned out to be.
//
// The answer to "it passes locally and fails on the fleet". Facts and never a
// price: what an instance-hour cost is not knowable from here — list prices
// ignore Savings Plans, a spot instance's paid price is reported by no API,
// and real billing lands a day later — and a confident wrong number in a cost
// column is worse than no column. Anyone holding their own rate card can
// price these rows.
//
// Rendered through web.PlacementView, the same type the run page draws: one
// spelling of what a machine was, so the browser and the terminal cannot
// disagree about it. They did — the terminal's copy never learned which
// filesystems are memory.
func (r *RunsWhereCmd) printPlacements(ctx context.Context, out io.Writer, st placementReader) error {
	run, ok, err := r.placementRun(ctx, out, st)
	if err != nil || !ok {
		return err
	}

	placements, err := st.RunPlacements(ctx, run.ID)
	if err != nil {
		return fmt.Errorf("could not read placements: %w", err)
	}

	if len(placements) == 0 {
		// Distinguished from "this run had no placed steps", which is the
		// ordinary case for a pipeline that names no worker. Past tense only
		// about a run that is over: a placement is recorded when the step
		// finishes, so a run still in flight has nothing recorded YET.
		if run.Status == store.RunRunning {
			sayf(out, "no placed steps recorded for run %s yet\n", run.ID)
		} else {
			sayf(out, "run %s ran every step on this machine\n", run.ID)
		}

		return nil
	}

	sayf(out, "%-24s  %-12s  %-13s  %9s  %9s  %9s  %-11s  %s\n",
		"STEP", "TAG", "PLATFORM", "SENT", "RECEIVED", "DISK", "IDENTITY", "MACHINE")

	for _, placed := range placements {
		view := web.PlacementView{Placement: placed}

		sayf(out, "%-24s  %-12s  %-13s  %9s  %9s  %9s  %-11s  %s\n",
			truncateName(placed.StepName, 24), cmp.Or(truncateName(placed.Tag, 12), "-"),
			view.Platform(), view.Sent(), view.Received(), view.Disk(), cmp.Or(view.Identity(), "-"), view.Machine())
	}

	return nil
}

// placementRun is the run --where reports on: the one named, or the newest.
//
// A named run is looked up rather than taken on trust. RunPlacements is
// pipeline-scoped, so a typo — or a run belonging to another pipeline sharing
// this state file — reads back as zero rows, and the caller would print that
// as a run that ran every step here: a positive claim about a run this
// pipeline has never seen.
func (r *RunsWhereCmd) placementRun(ctx context.Context, out io.Writer, st placementReader) (store.RunRow, bool, error) {
	if r.RunID != "" {
		run, ok, err := st.FindRunRow(ctx, r.RunID)
		if err != nil {
			return store.RunRow{}, false, fmt.Errorf("could not read run: %w", err)
		}

		if !ok {
			sayf(out, "no run %s in this pipeline\n", r.RunID)
		}

		return run, ok, nil
	}

	runs, err := st.ListRuns(ctx, r.Job, 1)
	if err != nil {
		return store.RunRow{}, false, fmt.Errorf("could not read runs: %w", err)
	}

	if len(runs) == 0 {
		say(out, "no runs recorded")

		return store.RunRow{}, false, nil
	}

	return runs[0], true, nil
}

// humanTokens groups a token count with thin separators, so 4102338 reads as
// a number rather than a smear of digits.
func humanTokens(n int) string {
	digits := strconv.Itoa(n)
	if len(digits) <= 3 {
		return digits
	}

	var out strings.Builder

	lead := len(digits) % 3
	if lead > 0 {
		out.WriteString(digits[:lead])
	}

	for i := lead; i < len(digits); i += 3 {
		if out.Len() > 0 {
			out.WriteString(",")
		}

		out.WriteString(digits[i : i+3])
	}

	return out.String()
}

// cachePercent renders the share of a step's tokens the provider served from
// cache, or "-" when it reported no usage at all (0 of 0 is not 0%).
func cachePercent(total, cached int) string {
	if total <= 0 {
		return "-"
	}

	return strconv.Itoa(cached * 100 / total)
}

// renderCost shows a dollar figure only when something actually reported one,
// and marks it partial when some steps did not.
//
// Never $0.00 for an unreported cost: only a CLI-backed agent reports dollars
// at all, so a zero here would say every hosted run was free rather than that
// nobody priced it. See the agent_usage schema comment.
//
// web.FormatUSD rather than a local %.2f, and for the same reason the absent
// case is not a zero: a CLI step routinely costs fractions of a cent, and two
// decimals round exactly those runs to the "$0.00" this function exists to
// never print.
func renderCost(cost *float64, unpriced int) string {
	if cost == nil {
		return "unpriced"
	}

	rendered := web.FormatUSD(*cost)
	if unpriced > 0 {
		rendered += fmt.Sprintf("+%d?", unpriced)
	}

	return rendered
}

// usageLabel names a row's step, saying when it was a hook's agent or a fix:
// agent rather than a plan step: either may share a name with one.
func usageLabel(step store.AgentUsage) string {
	if kind := step.UsageKind(); kind != store.UsageStep {
		return step.StepName + " (" + kind + ")"
	}

	return step.StepName
}

// finishNote says how a step's last response ended, calling out the one value
// that is a defect rather than an outcome.
//
// A response cut off by max_tokens reads exactly like a model that had little
// to say — and a truncated verdict or JSON body is the failure mode that
// wastes a whole downstream step. Naming it here is the cheapest place to
// notice.
func finishNote(step store.AgentUsage) string {
	switch {
	case step.FinishReason == "":
		return "-"
	case strings.EqualFold(step.FinishReason, "length"), strings.EqualFold(step.FinishReason, "max_tokens"):
		return step.FinishReason + "  <-- truncated"
	default:
		return step.FinishReason
	}
}
