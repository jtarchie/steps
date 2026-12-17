package pipeline

// Replay: re-run one step of a recorded run against the state that run had
// reached, instead of paying for the whole plan to get back there.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/workspace"
)

// PrepareReplay forks a recorded run so this invocation re-executes it from
// one step onward, and reports the workspace to run in.
//
// Why this is not the merkle cache, and not resume either. The cache asks "has
// this content succeeded before", which is never true for an agent step. Resume
// asks "did THIS run already do this step", and only ever continues from where
// a run FAILED. Replay asks a third thing — "run this step again against the
// state the run had reached when it got here" — which is the question you have
// while tuning a prompt, and the one that costs a full plan to answer today.
//
// It does not consult the cache at all. State is restored from two places,
// neither of which is content-addressed: the source run's workspace (every
// artifact a get fetched and every file a task wrote is already on disk), and
// its step record. A step before the replay point does not re-execute
// because the run record says it ran, not because a hash matched — which is
// why this works even though agent steps are unskippable.
//
// The forked run records THIS configuration, not the source run's: a replay
// executes the plan in front of it, which is usually the edited one — that is
// why anyone is replaying.
//
// It FORKS rather than re-entering the source run. History stays immutable, so
// the run being compared against is still there — and two prompt variants
// become two runs, side by side, which is the entire point of being able to do
// this cheaply.
func PrepareReplay(
	ctx context.Context, st resumeFacets, provider workspace.Provider,
	sourceRunID, fromStep string, cfg *config.Config, job *config.Job,
) (context.Context, string, error) {
	source, err := findRun(ctx, st, sourceRunID)
	if err != nil {
		return ctx, "", err
	}

	if source.Workspace == "" {
		return ctx, "", fmt.Errorf("run %q recorded no workspace, so there is nothing to replay from", sourceRunID)
	}

	tree, there, err := keptTree(ctx, st, source)
	if err != nil {
		return ctx, "", err
	}

	if !there {
		// The most likely reason by far, and the one worth naming: a replay is
		// only as good as the tree it forks, and nothing keeps that tree
		// unless the run was told to.
		return ctx, "", fmt.Errorf(
			"run %q left no workspace at %s — a replay forks the files that run produced, so it needs one kept (--keep-workspace)",
			sourceRunID, source.Workspace)
	}

	from, err := replayIndex(job, fromStep)
	if err != nil {
		return ctx, "", err
	}

	replayID := NewRunID()

	done, err := replayDoneSteps(ctx, st, sourceRunID, replayID, fromStep, job, from)
	if err != nil {
		return ctx, "", err
	}

	inputs, err := replayInputs(ctx, st, sourceRunID, fromStep, job, from)
	if err != nil {
		return ctx, "", err
	}

	dir, err := forkWorkspace(ctx, provider, source.Workspace, replayID)
	if err != nil {
		return ctx, "", err
	}

	err = recordReplay(ctx, st, store.NewRun{ID: replayID, JobName: job.Name, Workspace: dir, ConfigSHA: cfg.Revision.SHA, CreatedBy: actor.From(ctx).String()}, sourceRunID, inputs, tree.Holds)
	if err != nil {
		return ctx, "", err
	}

	notef(ctx, "replay: %s from %q (forked from %s, %d step(s) restored)", replayID, fromStep, sourceRunID, len(done))
	slog.InfoContext(ctx, "run.replay", "run", replayID, "parent", sourceRunID, "job", job.Name, "from", fromStep, "restored_steps", len(done))

	return withResume(ctx, &resumeState{id: replayID, done: done, resuming: true, forkedFrom: sourceRunID}), dir, nil
}

// recordReplay files the replay's run, the run it forked, and the versions it binds.
func recordReplay(ctx context.Context, st resumeFacets, run store.NewRun, sourceRunID string, inputs []store.RunInput, holds string) error {
	err := st.StartRun(ctx, run)
	if err != nil {
		return err //nolint:wrapcheck // StartRun already names the run
	}

	err = st.RecordRunParent(ctx, run.ID, sourceRunID)
	if err != nil {
		return err //nolint:wrapcheck // RecordRunParent already names the run
	}

	// Filed under the replay before it runs, so resumeInputSets binds them, nothing is taken from the cursor, and a resume of the replay finds them too.
	err = st.RecordRunInput(ctx, run.ID, inputs...)
	if err != nil {
		return err //nolint:wrapcheck // RecordRunInput already names the run
	}

	// The fork is a tree of its own, so it starts from the record of what the source's held elsewhere.
	return st.SaveRunTree(ctx, run.ID, store.RunTree{Name: filepath.Base(run.Workspace), Holds: holds}) //nolint:wrapcheck // SaveRunTree names the run and the tree
}

// replayIndex resolves --from to a plan position.
//
// By NAME, not by index, and against the CURRENT plan: the pipeline file has
// almost certainly changed since the source run — that is why someone is
// replaying — so a recorded index would point at whatever now sits there.
func replayIndex(job *config.Job, fromStep string) (int, error) {
	var names []string

	for i := range job.Plan {
		name := executedStepName(job.Plan[i])
		if name == fromStep {
			return i, nil
		}

		if name != "" {
			names = append(names, name)
		}
	}

	for i := range job.Plan {
		nested := false

		eachStepIn(job.Plan[i], func(step config.Step) { nested = nested || executedStepName(step) == fromStep })

		if nested {
			return 0, fmt.Errorf("cannot replay from %q: it runs inside step %d of job %q, and a replay starts at a step of the plan itself (it has: %s)",
				fromStep, i, job.Name, strings.Join(names, ", "))
		}
	}

	return 0, fmt.Errorf("job %q has no step named %q to replay from (it has: %s)",
		job.Name, fromStep, strings.Join(names, ", "))
}

// replayInputs is what the source run's build was created with, when --from starts inside that build: the replay binds those versions, as a resume does, rather than whatever the check reports now. Nothing when --from comes before the build, which then resolves as it always did.
func replayInputs(ctx context.Context, st store.Versions, sourceRunID, fromStep string, job *config.Job, from int) ([]store.RunInput, error) {
	first, remainder := buildStart(job)
	if first < 0 || from < len(job.Plan)-len(remainder) {
		return nil, nil
	}

	inputs, err := st.RunInputs(ctx, sourceRunID)
	if err != nil {
		return nil, fmt.Errorf("could not read what run %q was created with: %w", sourceRunID, err)
	}

	inputs = withoutBoundInputs(inputs, job)
	if len(inputs) == 0 {
		return nil, fmt.Errorf(
			"cannot replay from %q: it runs inside the build %s started, and run %q recorded no versions for that build to be rebuilt with — replay from a step before it, or start a new run",
			fromStep, stepLabel(first, job.Plan[first]), sourceRunID)
	}

	history, err := loadResourceHistory(ctx, st, job)
	if err != nil {
		return nil, fmt.Errorf("could not read the history run %q is replayed against: %w", sourceRunID, err)
	}

	_, err = recordedInputSet(ctx, sourceRunID, inputs, history)
	if err != nil {
		return nil, err
	}

	return inputs, nil
}

// replayDoneSteps marks every pass the source run made before it first
// reached the replay point as already finished, so the plan walker skips
// straight to it — the run's own steps, and inside its build, the build's.
//
// Each one is checked against what the source run actually recorded. A step the
// source never completed cannot be restored — its outputs are not in the forked
// workspace — so replaying past it would run the target step against state
// that never existed. Refusing names the step rather than producing a
// confidently wrong run.
//
// The passes are walked as the source walked them, routing on the outcome each recorded, so a to: route replays the way it went and a step it jumped past is not demanded. Only passes before --from is first reached are kept: a loop that comes back round after it runs its earlier steps again.
func replayDoneSteps(
	ctx context.Context, st store.Runs, sourceRunID, replayID, fromStep string, job *config.Job, from int,
) (map[doneKey]doneStep, error) {
	steps, err := st.CompletedRunSteps(ctx, sourceRunID)
	if err != nil {
		return nil, err //nolint:wrapcheck // CompletedRunSteps already names the run
	}

	recorded := foldRunSteps(steps)
	done := map[doneKey]doneStep{}
	replays := planSegments(replayID, job)
	start := 0

	for n, segment := range planSegments(sourceRunID, job) {
		if n > 0 {
			start = len(job.Plan) - len(segment.plan)
		}

		stop := min(from-start, len(segment.plan))
		if stop < 0 {
			break
		}

		at, arrived := restorePasses(recorded, done, segment, replays[n].build, stop)
		if arrived {
			continue
		}

		if at < len(segment.plan) {
			return nil, fmt.Errorf(
				"run %q never completed step %d (%q), so it never reached %q, and a replay from there would run against state that run never reached",
				sourceRunID, start+at, executedStepName(segment.plan[at]), fromStep)
		}

		return nil, fmt.Errorf(
			"run %q never reached %q: the route it recorded went past it, so a replay from there would run against state that run never reached",
			sourceRunID, fromStep)
	}

	if reader, sender := skippedSender(replayID, done, job); reader != "" {
		return nil, fmt.Errorf(
			"cannot replay from %q: %q reads context from %q, which the replay would skip and whose decision only run %q held — replay from %q or earlier",
			fromStep, reader, sender, sourceRunID, sender)
	}

	return done, nil
}

// restorePasses files under build each pass segment's walk recorded before it reached stop, reporting where the walk stopped and whether that was stop: short of it is a pass nothing recorded, the end of the plan a route that went past it.
func restorePasses(recorded, done map[doneKey]doneStep, segment planSegment, build string, stop int) (int, bool) {
	passes := map[int]int{}
	i := 0

	for i != stop && i < len(segment.plan) {
		// A get records nothing, and neither does a step capturing a ((.:name)): the replay runs that one again, as a resume does.
		step := segment.plan[i]
		if step.Get != "" || capturesVar(step) {
			i++

			continue
		}

		passes[i]++

		finished, ok := recorded[doneKey{segment.build, i, passes[i]}]
		if !ok {
			return i, false
		}

		// No hash, deliberately: chained from the source run's nodes, the steps after the replay point would hash as they did there and replay nothing.
		done[doneKey{build, i, passes[i]}] = doneStep{name: executedStepName(step), outcome: finished.outcome}

		i = replayedNext(segment.plan, i, step, finished.outcome)
	}

	return i, i == stop
}

// forkWorkspace copies the source run's tree so the replay cannot disturb it.
//
// A copy rather than reuse, because the source run is the thing being compared
// against: a replay that edited it in place would destroy the baseline in the
// act of measuring against it.
func forkWorkspace(ctx context.Context, provider workspace.Provider, source, replayID string) (string, error) {
	dir := filepath.Join(filepath.Dir(source), "replay-"+replayID)

	// A failed source with nothing left in its tree has none to copy: the fork starts empty, from what the source's record holds.
	_, err := os.Stat(source)
	if errors.Is(err, fs.ErrNotExist) {
		err = os.MkdirAll(dir, 0o750)
	} else {
		err = workspace.CopyTree(ctx, source, dir)
	}

	if err != nil {
		return "", fmt.Errorf("could not fork the workspace of the replayed run: %w", err)
	}

	provider.Reuse(dir)

	return dir, nil
}
