package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/alecthomas/kong"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/pipeline"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/web"
	"github.com/jtarchie/steps/internal/workspace"
)

// RunCmd runs a single job's plan once, exactly as steps has always done.
type RunCmd struct {
	StateFlags    `embed:""`
	VarFlags      `embed:""`
	ExecFlags     `embed:""`
	DeliverFlags  `embed:""`
	HistoryFlags  `embed:""`
	ProgressFlags `embed:""`
	SecretFlags   `embed:""`
	InputFlags    `embed:""`
	Path          string            `arg:""                                                                                                                         help:"path to the pipeline YAML file" name:"pipeline"`
	Job           string            `help:"job name to run (defaults to the pipeline's only job)"`
	Pin           map[string]string `help:"pin a version field, e.g. number=87 (repeatable)"                                                                        name:"pin"`
	Force         bool              `help:"ignore the step cache and re-run every step, even if unchanged (version: every still takes only versions not yet built)"`
	Resume        string            `help:"continue a failed run from the step that failed"                                                                         name:"resume"`
	Replay        string            `help:"fork a recorded run and re-run it from --from onward"                                                                    name:"replay"`
	From          string            `help:"with --replay, the step name to re-run from"                                                                             name:"from"`
	Rerun         string            `help:"run a recorded run again against the versions it was created with"                                                       name:"rerun"`
	// No STEPS_TARGET: an operator who keeps one exported for the control verbs would have every local run silently leave the machine.
	Target string `help:"run the job on this steps web daemon instead of here, and follow it; optionally http://user:password@host" name:"target"`
}

// notWithTarget is every run flag a one-off cannot carry: the request holds the source, its includes and the job, and the daemon runs it with its own state, workers and settings.
var notWithTarget = []string{
	"db", "name", "resume", "replay", "from", "rerun",
	"answer", "deliver", "worker", "config", "no-preflight", "artifact-store",
	"keep-workspace", "workspace-root", "resource-cache-max", "version-history", "run-history", "max-run-history",
}

// refuseIgnoredFlags reads the command line, not the struct: an exported STEPS_KEEP_WORKSPACE is a standing preference for local runs, not something this one-off asked for and would silently drop.
func (r *RunCmd) refuseIgnoredFlags(kctx *kong.Context) error {
	for _, path := range kctx.Path {
		if path.Flag != nil && !path.Resolved && slices.Contains(notWithTarget, path.Flag.Name) {
			return fmt.Errorf("--%s does not apply with --target: a one-off is a new run on the daemon, under the daemon's own state, workers and settings", path.Flag.Name)
		}
	}

	// The daemon keeps a force per job in memory and a pin on its own queue row, so it cannot skip the cache for a pinned run (web's queuePinnedTrigger).
	if len(r.Pin) > 0 && r.Force {
		return errors.New("--pin and --force do not apply together with --target: the daemon cannot skip the cache for a pinned run")
	}

	return nil
}

// runOnDaemon hands the job to a daemon as a one-off and follows it there, so the run has the daemon's record, workers and page whether the daemon is on this machine or another.
func (r *RunCmd) runOnDaemon(streams Streams, kctx *kong.Context) error {
	out := streams.Out

	err := r.refuseIgnoredFlags(kctx)
	if err != nil {
		return err
	}

	client, err := newDaemonClient(r.Target)
	if err != nil {
		return err
	}

	cfg, err := r.Load(r.Path, resolvePipelineName(r.Path, r.Name), config.WithRulesLeftToTheDaemon())
	if err != nil {
		return err
	}

	job, err := selectJob(cfg, r.Job)
	if err != nil {
		return err
	}

	err = r.checkInputs(job)
	if err != nil {
		return err
	}

	from, err := filepath.Abs(r.Path)
	if err != nil {
		from = r.Path
	}

	ctx, cancel := streams.cancellable()
	defer cancel()

	created, err := client.oneOffWith(ctx, r.InputFlags, web.OneOffRequest{
		Source:   cfg.Revision.Source,
		Includes: convertIncludes[[]byte](cfg.Revision.Includes),
		From:     from,
		Job:      job.Name,
		Pin:      r.Pin,
		Force:    r.Force,
		Inputs:   slices.Sorted(maps.Keys(r.Input)),
	})
	if err != nil {
		return err
	}

	// The daemon's answer is not trusted to be a name before it goes into every URL the follow asks.
	minted, err := namedPipeline(created.Pipeline, "run --target")
	if err != nil {
		return err
	}

	sayf(out, "queued: %s on %s as %s\n", job.Name, client.target, minted)

	remote := remoteRuns{client: client, pipeline: minted}

	run, err := remote.oneOffStarted(ctx, created)
	if err != nil {
		return err
	}

	sayf(out, "running %s on %s: %s/p/%s/runs/%s\n", job.Name, client.target, client.target, created.Pipeline, run.ID)

	return watch(ctx, out, r.ProgressFlags, nil, remote, run, func(last store.RunRow) {
		sayf(out, "detached: %s goes on running on the daemon — steps runs follow --target %s -p %s %s\n", last.ID, client.target, created.Pipeline, last.ID)
	})
}

// applyContinuation handles the flags that point this invocation at a previous
// run, and reports which job to run.
//
// --resume resolves its job here; --replay only resolves its NAME here,
// because preparing it needs the job's plan to turn --from into a position —
// see applyReplay, which runs after selectJob.
func (r *RunCmd) applyContinuation(
	ctx context.Context, st store.Store, provider workspace.Provider, jobName string, opts *pipeline.Run,
) (context.Context, string, error) {
	if r.Resume != "" && r.Replay != "" {
		return ctx, "", errors.New("--resume and --replay cannot be combined: one continues a failed run in place, the other forks a recorded one from a step you name")
	}

	var err error

	if r.Rerun != "" {
		return r.applyRerun(ctx, st, opts)
	}

	if r.Resume != "" {
		ctx, jobName, err = applyResume(ctx, st, provider, r.Resume, jobName)
		if err != nil {
			return ctx, "", err
		}
	}

	if r.Replay != "" && jobName == "" {
		jobName, err = pipeline.ResumeJobName(ctx, st, r.Replay)
		if err != nil {
			return ctx, "", fmt.Errorf("could not replay: %w", err)
		}
	}

	return ctx, jobName, nil
}

// applyRerun points this invocation at a recorded run; the job is that run's.
func (r *RunCmd) applyRerun(ctx context.Context, st store.Store, opts *pipeline.Run) (context.Context, string, error) {
	if r.Resume != "" || r.Replay != "" {
		return ctx, "", errors.New("--rerun cannot be combined with --resume or --replay: it starts a new run from the top")
	}

	rerunOf, jobName, err := pipeline.PrepareRerun(ctx, st, r.Rerun)
	if err != nil {
		return ctx, "", fmt.Errorf("could not rerun: %w", err)
	}

	opts.RerunOf = rerunOf

	return ctx, jobName, nil
}

// applyReplay forks a recorded run once the job is known.
func (r *RunCmd) applyReplay(
	ctx context.Context, st store.Store, provider workspace.Provider, cfg *config.Config, job *config.Job,
) (context.Context, error) {
	if r.Replay == "" {
		return ctx, nil
	}

	if r.From == "" {
		return ctx, errors.New("--replay needs --from <step>: a replay re-runs from a step you name, and without one it would just re-run the whole plan")
	}

	ctx, _, err := pipeline.PrepareReplay(ctx, st, provider, r.Replay, r.From, cfg, job)
	if err != nil {
		return ctx, fmt.Errorf("could not replay: %w", err)
	}

	return ctx, nil
}

// Run loads the pipeline, selects a job, and runs it once via
// pipeline.RunJob.
func (r *RunCmd) Run(streams Streams, kctx *kong.Context) error {
	if r.Target != "" {
		return r.runOnDaemon(streams, kctx)
	}

	err := r.refuseWithoutTarget()
	if err != nil {
		return err
	}

	return r.runHere(streams)
}

func (r *RunCmd) runHere(streams Streams) error {
	cfg, err := r.Load(r.Path, resolvePipelineName(r.Path, r.Name))
	if err != nil {
		return err
	}

	resolver, err := r.resolveSecrets(cfg)
	if err != nil {
		return err
	}

	st, provider, cleanup, err := setup(streams.context(), cfg, r.Path, r.StateFlags, r.ExecFlags, true)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx, cancel := streams.cancellable()
	defer cancel()

	ctx = pipeline.WithSecrets(ctx, resolver)

	r.HistoryFlags.Apply(cfg)
	st.HoldPins(pipeline.HeldPins(cfg, r.Pin))

	ctx, opts, err := r.prepare(ctx, r.ExecFlags, cfg, st)
	if err != nil {
		return err
	}

	opts.Provider, opts.Pinned, opts.Force = provider, r.Pin, r.Force
	opts.AnswerDB = answerDB(r.Path, r.DB)

	jobName := r.Job

	ctx, jobName, err = r.applyContinuation(ctx, st, provider, jobName, &opts)
	if err != nil {
		return err
	}

	job, err := selectJob(cfg, jobName)
	if err != nil {
		return err
	}

	// A terminal's run is started by whoever ran the command, which nothing here can verify — the run page says so.
	ctx = actor.With(ctx, actor.OS(currentUser()))

	ctx, err = r.applyReplay(ctx, st, provider, cfg, job)
	if err != nil {
		return err
	}

	err = r.checkResume(ctx, st, provider, job)
	if err != nil {
		return err
	}

	slog.InfoContext(ctx, "pipeline.run", "pipeline", r.Path, "job", job.Name)

	// One invocation is one build, as `fly trigger-job` is; the rest wait for the next.
	opts.Backlog = func(ctx context.Context, sets int) {
		events.Note(ctx, events.NoteInfo, fmt.Sprintf("%d more version(s) of %s waiting; run it again to build the next", sets, job.Name))
	}

	ctx, undraw := r.draw(ctx, streams.Out, st)
	runErr := pipeline.RunJob(ctx, cfg, job, st, opts)

	undraw()

	slog.InfoContext(ctx, "pipeline.done", "pipeline", r.Path, "job", job.Name, "error", runErr)

	// A successful manual run clears the job-failure circuit breaker: running the
	// job by hand is the natural way to confirm a fix, and requiring a
	// separate resume afterwards would be a step nobody remembers.
	if runErr == nil {
		_ = st.ResetJobFailures(context.WithoutCancel(ctx), job.Name)
	}

	return wrapRunErr(runErr)
}

// checkResume refuses a resume here rather than inside RunJob: a refusal there
// would already have put the run back in flight and fired the job's
// on_failure over a command that was turned away.
func (r *RunCmd) checkResume(ctx context.Context, st store.Store, provider workspace.Provider, job *config.Job) error {
	if r.Resume == "" {
		return nil
	}

	fresh, err := pipeline.CheckResumable(ctx, st, r.Resume, job)
	if err != nil {
		return fmt.Errorf("could not resume: %w", err)
	}

	// The row names a green build's removed tree; reusing that path
	// recreated it outside any cleanup.
	if fresh {
		provider.Reuse("")
	}

	return nil
}

// TestCmd runs every job in the pipeline (force, so nothing is skipped and the
// recorded execution order is deterministic, and versions an every-get already took
// are re-opened so a rerun is too) and verifies its assert:
// directives — each job's own assert.execution is checked inside RunJob, and a
// top-level assert.execution of job names is checked here. It's the entry
// point for a self-verifying fixture — every runnable example in docs/*.md
// is one (see docs_test.go).
type TestCmd struct {
	StateFlags    `embed:""`
	VarFlags      `embed:""`
	ExecFlags     `embed:""`
	DeliverFlags  `embed:""`
	ProgressFlags `embed:""`
	SecretFlags   `embed:""`
	Pipeline      string `arg:""   help:"path to the pipeline YAML file"`
}

// Run loads the pipeline, runs every job (force), and reports pass/fail per
// job plus the pipeline-level assert.execution. It returns a non-nil error if
// any job failed or the pipeline assert mismatched, so the process exits
// non-zero.
func (t *TestCmd) Run(streams Streams) error {
	out := streams.Out

	cfg, err := t.Load(t.Pipeline, resolvePipelineName(t.Pipeline, t.Name))
	if err != nil {
		return err
	}

	resolver, err := t.resolveSecrets(cfg)
	if err != nil {
		return err
	}

	st, provider, cleanup, err := setup(streams.context(), cfg, t.Pipeline, t.StateFlags, t.ExecFlags, false)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx, cancel := streams.cancellable()
	defer cancel()

	ctx = pipeline.WithSecrets(ctx, resolver)

	ctx, opts, err := t.prepare(ctx, t.ExecFlags, cfg, st)
	if err != nil {
		return err
	}

	opts.Provider, opts.RunAll, opts.ReopenTaken = provider, true, true
	opts.AnswerDB = answerDB(t.Pipeline, t.DB)

	var (
		executed []string
		failures []string
	)

	slog.InfoContext(ctx, "pipeline.test", "pipeline", t.Pipeline, "jobs", len(cfg.Jobs))

	ctx, undraw := t.draw(ctx, streams.Out, st)
	defer undraw()

	for i := range cfg.Jobs {
		job := &cfg.Jobs[i]
		executed = append(executed, job.Name)

		jobErr := pipeline.BuildEveryVersion(ctx, cfg, job, st, opts)
		if jobErr != nil {
			_, _ = fmt.Fprintf(events.Stdout(ctx), "FAIL %s: %v\n", job.Name, jobErr)

			// The REASON, not just the name. This error is what a caller
			// sees — a script, a CI step, or the mutation suite asking
			// which assertion caught a mutant — and "1 job(s) failed:
			// [build]" sends every one of them back to scrape stdout.
			failures = append(failures, fmt.Sprintf("  %s: %v", job.Name, jobErr))

			continue
		}

		_, _ = fmt.Fprintf(events.Stdout(ctx), "PASS %s\n", job.Name)
	}

	slog.InfoContext(ctx, "pipeline.test.done", "pipeline", t.Pipeline, "jobs", len(executed), "failed", len(failures))

	err = checkExecution(cfg, executed)
	if err != nil {
		return err
	}

	if len(failures) > 0 {
		return fmt.Errorf("test: %d job(s) failed:\n%s", len(failures), strings.Join(failures, "\n"))
	}

	sayf(out, "%d/%d passed\n", len(executed), len(executed))

	return nil
}

// applyResume points this invocation at a previous run: which steps it need
// not repeat, and which workspace to continue in.
//
// The job name comes from the recorded run rather than the flag, so
// `--resume <id>` alone is enough — asking an operator to remember which job a
// run id belonged to would make the id useless on its own.
func applyResume(
	ctx context.Context, st store.Store, provider workspace.Provider, runID, jobName string,
) (context.Context, string, error) {
	ctx, dir, err := pipeline.PrepareResume(ctx, st, runID)
	if err != nil {
		return ctx, "", fmt.Errorf("could not resume: %w", err)
	}

	provider.Reuse(dir)

	if jobName == "" {
		jobName, err = pipeline.ResumeJobName(ctx, st, runID)
		if err != nil {
			return ctx, "", fmt.Errorf("could not resume: %w", err)
		}
	}

	return ctx, jobName, nil
}

func checkExecution(cfg *config.Config, executed []string) error {
	if cfg.Assert != nil && len(cfg.Assert.Execution) > 0 && !slices.Equal(cfg.Assert.Execution, executed) {
		return fmt.Errorf("pipeline assert.execution mismatch:\n  want: %v\n  got:  %v", cfg.Assert.Execution, executed)
	}

	return nil
}
