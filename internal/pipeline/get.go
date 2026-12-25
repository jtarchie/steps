package pipeline

// get: — resolving a resource's versions and materializing them, either as
// the run's triggered build or in place inside it.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/merkle"
	"github.com/jtarchie/steps/internal/workspace"
)

// triggerBuild resolves and (unless skippable) fetches the version this run's
// build was created with, then runs the remainder of the plan against it — see
// runTriggeredBuild. It always terminates the calling walk, since a get step
// delegates the rest of the plan to its triggered build.
//
// One run is one build (see backlog.go): RunJob has already narrowed the
// resolution to a single set and taken it, so there is at most one here.
func (w *planWalk) triggerBuild(ctx context.Context, step config.Step, remainder []config.Step) error {
	i := w.index

	// getCtx carries this get's own log identity, and deliberately does NOT
	// reach runTriggeredBuild below: the remainder of the plan is other
	// steps, each of which stamps its own, and handing them this one would
	// have every later line claim to be the get's.
	getCtx := withStepLogger(ctx, i, step)

	resource, resourceType, _, err := fetchGetVersions(getCtx, w.cfg, step, w.pinned, w.cache)
	if err != nil {
		return fmt.Errorf("step %d (get %q): %w", i, step.Get, err)
	}

	sets := w.resolution.sets

	slog.DebugContext(getCtx, "job.step", "resource", step.GetResourceName(), "sets", len(sets))

	if len(sets) == 0 {
		w.reportNoVersions(getCtx, step, resource.Name, len(remainder))

		return nil
	}

	set := sets[0]

	version := set[step.Get]
	if version == nil {
		return fmt.Errorf("step %d (get %q): the input set binds no version for it", i, step.Get)
	}

	content, err := merkle.GetNodeContent(w.cfg, step, *resourceType, resource.HashedEnv(), resource.Source, version)
	if err != nil {
		return fmt.Errorf("step %d (get %q): %w", i, step.Get, err)
	}

	hash, err := merkle.HashNode(merkle.NodeKindGet, content, w.parentHash)
	if err != nil {
		return fmt.Errorf("step %d (get %q): %w", i, step.Get, err)
	}

	if w.skippable[hash] {
		slog.InfoContext(getCtx, "job.skip", "resource", resource.Name, "reason", "cached", "hash", hash)

		skipMark := markStep(getCtx)
		publishStepSkipped(getCtx, w.jobName, i, step, skipMark, hash, skipReason(stepChainSkipped))

		// Nested and numbered as the triggered build would have published
		// them, so the most common fully-cached run — one whose plan opens
		// with a get — still names every step it replayed.
		w.reportChainSkipped(withChildrenOf(ctx, skipMark), hash, 0, remainder)

		// A skip means this exact chain already succeeded once — the version
		// was genuinely fetched, just not by this run. Mirrors
		// fetchGetStepInPlace's own skip branch: without this, a job whose
		// FIRST get is unpolled goes stale in the check cursor the moment its
		// chain starts being cached, because this is the only skip path for
		// that get and nothing else ever calls recordResolvedVersion again.
		recordResolvedVersion(ctx, w.st, w.cfg, resource.Name, version, len(w.pinned) > 0)

		return nil
	}

	node := merkle.Node{Hash: hash, ParentHash: w.parentHash, Kind: merkle.NodeKindGet, StepIndex: i, Resource: resource.Name, Content: content}

	getStarted := time.Now()

	mark := publishStepStarted(getCtx, w.jobName, i, step)

	// The get contains its build, so its step_finished waits for the build; its fetch ending is said apart, for a trace to time the get by.
	fetched := func(err error) { publishGetFetched(getCtx, w.jobName, i, step, mark, hash, getStarted, err) }
	err = w.runTriggeredBuild(withChildrenOf(ctx, mark), step, *resource, *resourceType, set, remainder, node, fetched)

	publishStepFinished(getCtx, w.jobName, i, step, mark, hash, getStarted, err)

	if err != nil {
		return fmt.Errorf("step %d (get %q) version %v: %w", i, step.Get, version, err)
	}

	return nil
}

// reportNoVersions explains a get that selected nothing.
//
// version:every is the ONLY path that can reach here empty: every other mode
// narrows to a pin, and SelectVersion errors on an empty check. So the plan
// runs zero builds and the job "succeeds", outwardly identical to one whose
// steps all ran. "Nothing new upstream" is idle and "the check is broken or
// its source is gone" is not, so say which — and warn only on the second, or
// the alarm becomes noise on every poll of a watched resource.
func (w *planWalk) reportNoVersions(ctx context.Context, step config.Step, resourceName string, remaining int) {
	// An input that could bind NOTHING — no unconsumed version, no held one —
	// is named, because "no versions" from a sibling's perspective reads as
	// idle when the real story is a resource that has never had a version at
	// all.
	if blocked := w.resolution.blockingReport(); blocked != "" {
		warnf(ctx, "get: %s cannot build; no versions exist for: %s", resourceName, blocked)
		slog.WarnContext(ctx, "job.get.blocked", "resource", resourceName, "blocking", blocked)

		return
	}

	// Summed over every every-get, not asked of step: step is the build's first get, which need not be the one fanning out.
	taken := 0
	for _, every := range w.resolution.everyInputs {
		taken += w.cache.Suppressed(config.Step{Get: every.input})
	}

	if taken > 0 {
		reason := fmt.Sprintf("no new versions; all %d already taken", taken)
		if forced(ctx) {
			reason += " — --force skips the step cache, not versions this job already took; to redo one, resume the run that took it or pin the version"
		}

		slog.InfoContext(ctx, "job.get.no_new_versions", "resource", resourceName, "already_taken", taken, "forced", forced(ctx))
		publishStepSkipped(ctx, w.jobName, w.index, step, markStep(ctx), "", reason)

		return
	}

	warnf(ctx, "get: %s returned no versions; the %d step(s) after it did not run", resourceName, remaining)
	slog.WarnContext(ctx, "job.get.no_versions", "resource", resourceName, "skipped_steps", remaining)
}

// runTriggeredBuild runs the build that a single resource version triggers:
// per Concourse's model, the version triggering a get is what starts a build,
// and every build gets its own isolated working directory. So this creates a
// fresh workspace for just this version, fetches the version into it, runs the
// remainder of the plan inside it, and tears the workspace down afterward —
// never sharing it with any other triggered build, including sibling versions
// fanned out by version:every.
func (w *planWalk) runTriggeredBuild(
	ctx context.Context, step config.Step, resource config.Resource, resourceType config.ResourceType,
	set merkle.InputSet, remainder []config.Step, node merkle.Node, fetched func(error),
) error {
	version := set[step.Get]

	return w.runBuild(ctx, resource.Name, set, remainder, node.Hash, w.offset+w.index+1, 0,
		func(ctx context.Context, build stepRunner, bw workspace.BuildWorkspace) error {
			recordExecution(ctx, resource.Name)

			// Registered here as well as in fetchGetStepInPlace, because a job whose
			// FIRST get is trigger-eligible only ever fetches through this path — and
			// a fetch nobody registers is a green version nobody records, which means
			// a passed: gate downstream of such a job could never open. Latent while
			// the gate was checked only at trigger time against hand-me-down state;
			// loud the moment resolution started reading job_versions for real.
			recordBuildVersion(ctx, resource.Name, version)

			var err error
			if runID, kept := keptFetch(ctx, currentBuild(ctx), -1); kept {
				// The get stays the container of its build, so it keeps its started/finished pair and says why it fetched nothing on its row.
				err = w.keepFetched(events.WithStepID(ctx, parentStepFrom(ctx)), runID, step, resource, version, bw)
			} else {
				err = w.fetchTriggered(ctx, build, bw, step, resource, resourceType, version, node)
			}

			fetched(err)

			return err
		})
}

// buildFromBlock is triggerBuild for a plan whose first gets sit in an in_parallel: block: the same build, opened with nothing fetched yet, walking from the block so its branches fetch the set's versions side by side. It ends the calling walk as triggerBuild does.
func (w *planWalk) buildFromBlock(ctx context.Context, steps []config.Step) error {
	gets := checkedGetsIn(steps[0], putRecordsFrom(ctx).bound())
	if len(gets) == 0 {
		return fmt.Errorf("step %d: the block holds no get to start a build with", w.index)
	}

	first := gets[0]

	sets := w.resolution.sets
	if len(sets) == 0 {
		w.reportNoVersions(withStepLogger(ctx, w.index, first), first, first.GetResourceName(), len(steps)-1)

		return nil
	}

	return w.runBuild(ctx, first.GetResourceName(), sets[0], steps, w.parentHash, w.offset+w.index, w.rows+w.index, nil)
}

// runBuild is the build one input set starts: a fresh workspace of its own, what fetch puts there first, then remainder walked inside it with every get bound to set. name labels the workspace.
func (w *planWalk) runBuild(
	ctx context.Context, name string, set merkle.InputSet, remainder []config.Step, parentHash string, offset, rows int,
	fetch func(ctx context.Context, build stepRunner, bw workspace.BuildWorkspace) error,
) error {
	// The versions THIS build fetches. passed: asks whether some one build
	// was green against a combination, so they are recorded under the build.
	// See recordPassedVersions.
	runCtx := ctx
	ctx, fetched := withBuildVersions(ctx)

	bw, err := w.provider.NewBuild(ctx, name)
	if err != nil {
		return fmt.Errorf("could not create workspace for %q: %w", name, err)
	}

	err = bw.RestoreHeld(ledgerFrom(ctx), pullHeld)
	if err != nil {
		return fmt.Errorf("could not create workspace for %q: %w", name, err)
	}

	// Torn down only when the build SUCCEEDS. A failed build's tree is what a
	// resume continues in — the same reason RunJob keeps the workspace on
	// failure — and destroying it here is what made an isolated run
	// unresumable in practice: the run row pointed at a deleted directory.
	buildOK := false

	defer func() {
		if buildOK {
			workspace.CloseBuild(bw, name)
		} else {
			noteFailedBuild(ctx, bw)
		}
	}()

	build := w.withBuild(bw)

	// Re-point the run at THIS build. A get fans the rest of the plan out per
	// version into a build of its own, and that is where the artifacts and
	// every subsequent step live — the job-level build recorded at RunJob
	// holds none of it. An UPDATE of the row RunJob already wrote, never a
	// mint: this is the same run with a better answer about where it lives.
	w.pointRunAt(ctx, bw.Root())

	if fetch != nil {
		err = fetch(ctx, build, bw)
		if err != nil {
			return err
		}
	}

	buildID := currentBuild(ctx)

	remainderWalk := *w
	remainderWalk.stepRunner = build
	remainderWalk.build = buildID
	remainderWalk.parentHash = parentHash
	remainderWalk.offset = offset
	remainderWalk.rows = rows
	remainderWalk.allowGetTrigger = false
	// Every get in the remainder binds this build's set — see
	// fetchGetStepInPlace, which reads it before anything else.
	remainderWalk.assigned = set

	err = runSteps(ctx, remainderWalk, remainder)
	buildOK = err == nil

	// Green is per BUILD, recorded when that build succeeds — Concourse
	// records a build's inputs against the build, and a later set failing
	// says nothing about an earlier one that passed. Waiting for the whole
	// job instead lost every set but the last, and stranded all of them when
	// any one set failed: taken at build start, never green, never retried.
	if buildOK {
		recordPassedVersions(ctx, w.st, w.jobName, buildID, fetched)
		noteGreenBuild(runCtx, buildID)
	}

	return err
}

// fetchBranch fetches a get that is a branch of the in_parallel: the walk is on, into the build the block runs in, chained under the block. The branch has no plan position of its own: it never skips a chain and leaves the walk where it was.
func (w *planWalk) fetchBranch(ctx context.Context, step config.Step, blockHash string) error {
	branch := *w
	branch.parentHash = blockHash
	branch.skippable = nil

	_, err := branch.fetchPublished(withStepLogger(ctx, branch.rows+branch.index, step), step)

	return err
}

// keepBlockGets stands in for the gets of an in_parallel: a resume skipped whole: the build still fetched their versions, so they are counted among its inputs and readable by a later put, as a kept get at the top of the plan is.
func (w *planWalk) keepBlockGets(ctx context.Context, step config.Step) error {
	resume := resumeFrom(ctx)
	if resume == nil || step.Get != "" {
		return nil
	}

	for _, get := range (config.Job{Plan: []config.Step{step}}).BuildGets() {
		resource, _, version, err := w.resolveInPlaceVersion(ctx, get)
		if errors.Is(err, errPutSkipped) || (err == nil && version == nil) {
			continue
		}

		if err != nil {
			return err
		}

		recordBuildVersion(ctx, resource.Name, version)

		// A build that finished left no tree to keep; nothing after the block runs to read one.
		if resume.refetch {
			continue
		}

		err = w.keepFetched(ctx, resume.id, get, *resource, version, w.bw)
		if err != nil {
			return err
		}
	}

	return nil
}

// pointRunAt re-points the run's row at a build's tree; "" leaves it alone.
func (w *planWalk) pointRunAt(ctx context.Context, root string) {
	resume := resumeFrom(ctx)
	if resume == nil || root == "" {
		return
	}

	// The same configuration the run is already recorded under: this is a
	// workspace correction, not a change of what is executing.
	err := w.st.ResumeRun(ctx, resume.id, root, w.cfg.Revision.SHA)
	if err != nil {
		// Logged, not returned: the row exists by the time a get runs, so
		// this cannot fail for a reason the get can act on, and a version
		// fetched is not made wrong by a stale workspace column.
		slog.WarnContext(ctx, "job.run_workspace_unrecorded", "run", resume.id, "error", err)
	}
}

// fetchTriggered fetches a triggered build's first get into its workspace,
// with the get's hooks.
func (w *planWalk) fetchTriggered(
	ctx context.Context, build stepRunner, bw workspace.BuildWorkspace, step config.Step,
	resource config.Resource, resourceType config.ResourceType, version map[string]any, node merkle.Node,
) error {
	// Named for the get itself, as the fetch below is, so its worker bytes land on the get's span rather than whatever step ctx named.
	_, err := runPlaced(events.WithStepID(ctx, parentStepFrom(ctx)), build, node, step.Get, noResult(func(placedCtx context.Context) error {
		// Notes and log lines about the fetch are the get's, and the context here is its CHILDREN'S (ctx holds the get as their parent), so name the get itself: recorded against no step, the version it fetched was drawn apart from its row.
		fetchCtx := withStepLogger(events.WithStepID(placedCtx, parentStepFrom(ctx)), w.index, step)

		// The identity rides only into the fetch, so the script's output is the get's and never reaches the remainder this get contains.
		return w.fetchWithHooks(fetchCtx, ctx, build, step, resource, resourceType, version, bw)
	}))

	return err
}

// fetchWithHooks is the one hook rule for both get paths: the get's hooks
// observe the fetch's outcome, whatever it was, in the workspace it fetched
// into — so a failed fetch fires on_failure/on_error and ensure, as Concourse
// does. fetchCtx names the get itself; hookCtx is where its hooks hang.
func (w *planWalk) fetchWithHooks(
	fetchCtx, hookCtx context.Context, runner stepRunner, step config.Step,
	resource config.Resource, resourceType config.ResourceType, version map[string]any, bw workspace.BuildWorkspace,
) error {
	err := fetchGetStepWithStep(withStepIdentity(fetchCtx, w.jobName, w.index, step), w.cfg, w.st, step, step.Get, resource, resourceType, version, bw)

	err = runHooks(hookCtx, runner.scope(stepLabel(w.index, step)), step.Hooks, err)
	if err != nil {
		return err
	}

	// Only now that the fetch (and its hooks) actually succeeded: recording
	// it earlier would show the check cursor a version nothing ever fetched.
	// Not a get after a put: a put is no check, and that table is the next
	// check's cursor.
	if _, follows := putBindingFor(hookCtx, step); !follows {
		recordResolvedVersion(hookCtx, w.st, w.cfg, resource.Name, version, len(w.pinned) > 0)
	}

	return nil
}

// keptFetch reports whether a resumed get must keep what an earlier attempt
// of its run fetched: a later step of its build completed, so the fetch
// succeeded and that step may have changed the artifact — fetching again
// would replace the work the resume is about to skip.
func keptFetch(ctx context.Context, build string, index int) (string, bool) {
	resume := resumeFrom(ctx)
	if resume == nil || resume.refetch || !resume.progressedPast(build, index) {
		return "", false
	}

	return resume.id, true
}

// keepInPlace is keptFetch and keepFetched for an in-place get, reporting
// whether it kept; a kept get chains the plan on under its own node.
func (w *planWalk) keepInPlace(
	ctx context.Context, step config.Step, resource config.Resource, version map[string]any, hash string,
) (stepResult, bool, error) {
	runID, kept := keptFetch(ctx, w.build, w.index)
	if !kept {
		return stepResult{}, false, nil
	}

	err := w.keepFetched(ctx, runID, step, resource, version, w.bw)
	if err != nil {
		return stepResult{}, true, err
	}

	return stepResult{hash: hash, nodeHash: hash}, true, nil
}

// keepFetched stands in for a fetch keptFetch ruled out: it records what the
// fetch would have, so a put's version() and the check cursor read the same,
// and refuses a tree that lost the artifact rather than fetching over the
// steps' work or continuing without it. No node is recorded (the earlier
// attempt did) and no hooks fire, as for any skip. ctx names the get's own
// step, which the skip line is said on.
func (w *planWalk) keepFetched(
	ctx context.Context, runID string, step config.Step, resource config.Resource, version map[string]any, bw workspace.BuildWorkspace,
) error {
	if !bw.HasArtifact(step.Get) {
		return fmt.Errorf(
			"cannot resume run %q: get %q was already fetched and changed by later steps, but artifacts/%s is not in the kept workspace %s — start a new run, with --pin <field>=<value> to rebuild a version the cursor already took",
			runID, step.Get, step.Get, bw.Root())
	}

	notef(ctx, "skip: %s (already fetched)", step.Get)
	slog.InfoContext(ctx, "job.skip", "get", step.Get, "reason", "resume")

	facts := keptFacts(ctx, w.st, resource.Name, version)
	sayFacts(ctx, facts, false)

	recordFetched(ctx, step.Get, resource.Source, version, facts)
	recordResolvedVersion(ctx, w.st, w.cfg, resource.Name, version, len(w.pinned) > 0)

	return nil
}

// currentBuild is the build id of the run on ctx's triggered build — see
// triggeredBuild.
func currentBuild(ctx context.Context) string {
	run := ""
	if resume := resumeFrom(ctx); resume != nil {
		run = resume.id
	}

	return triggeredBuild(run)
}

// fetchInPlace fetches one version of a get step's resource into the existing
// build workspace rather than creating a new triggered build — the path taken
// inside a triggered build's remainder, where consecutive gets share a
// workspace. It advances the walk, and returns done=true when the chain was
// skipped (nil error) or the fetch failed.
func (w *planWalk) fetchInPlace(ctx context.Context, step config.Step, steps []config.Step) (bool, error) {
	// Safe to stamp for the whole function, unlike triggerBuild's: this path
	// runs no remainder. It advances the walk and returns, and the loop
	// carries on with its own context.
	ctx = withStepLogger(ctx, w.index, step)

	res, err := w.fetchPublished(ctx, step)
	if err != nil {
		return true, err
	}

	if res.disposition == stepChainSkipped {
		w.reportChainSkipped(ctx, res.nodeHash, w.index+1, steps[w.index+1:])

		return true, nil
	}

	if res.disposition != stepGuardSkipped && res.hash != "" {
		w.parentHash = res.hash
	}

	w.index++

	return false, nil
}

// fetchPublished is fetchGetStepInPlace with the get's own row: started, then finished or skipped as it ended.
func (w *planWalk) fetchPublished(ctx context.Context, step config.Step) (stepResult, error) {
	started := time.Now()
	mark := publishStepStarted(ctx, w.jobName, w.rows+w.index, step)

	res, err := w.fetchGetStepInPlace(withChildrenOf(events.WithStepID(ctx, mark.id), mark), step)

	switch {
	case err != nil:
		publishStepFinished(ctx, w.jobName, w.rows+w.index, step, mark, res.published(), started, err)
	case res.disposition == stepGuardSkipped:
		binding, _ := putBindingFor(ctx, step)
		publishStepSkipped(ctx, w.jobName, w.rows+w.index, step, mark, "", fmt.Sprintf("put %s was skipped, so there is no version to fetch", binding.Put))
	case res.disposition == stepChainSkipped:
		publishStepSkipped(ctx, w.jobName, w.rows+w.index, step, mark, res.published(), skipReason(res.disposition))
	default:
		publishStepFinished(ctx, w.jobName, w.rows+w.index, step, mark, res.published(), started, nil)
	}

	return res, err
}

// resolveInPlaceVersion picks the single version an in-place get fetches: the
// build's input-set binding, else what the step resolves to on its own. A nil
// version (with no error) means the check came back empty and the get fetches
// nothing.
func (w *planWalk) resolveInPlaceVersion(
	ctx context.Context, step config.Step,
) (*config.Resource, *config.ResourceType, map[string]any, error) {
	if binding, follows := putBindingFor(ctx, step); follows {
		return w.resolvePutVersion(ctx, step, binding)
	}

	resource, resourceType, versions, err := fetchGetVersions(ctx, w.cfg, step, w.pinned, w.cache)
	if err != nil {
		return nil, nil, nil, err
	}

	versions, err = w.bindAssigned(step, versions)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("step %d: %w", w.index, err)
	}

	// Same silence, milder consequence than a fan-out's: the rest of the plan
	// still runs, just without the artifact this get was supposed to
	// materialize, so a later step fails on a missing input instead of on the
	// empty check that caused it. Name the cause here, where it is known.
	if len(versions) == 0 {
		warnf(ctx, "get: %s returned no versions; nothing was fetched", step.Get)
		slog.WarnContext(ctx, "job.get.no_versions", "resource", step.GetResourceName())

		return resource, resourceType, nil, nil
	}

	// Inside a triggered build a get resolves to a single version.
	return resource, resourceType, versions[0], nil
}

// errPutSkipped is a get after a put whose put its when: skipped: the get is
// skipped with it.
var errPutSkipped = errors.New("its put was skipped")

// resolvePutVersion is resolveInPlaceVersion for a get after a put: the
// version that put recorded, with no check. It is kept under the get as well
// as the put, so a replay forked from this run binds it too.
func (w *planWalk) resolvePutVersion(
	ctx context.Context, step config.Step, binding config.PutBinding,
) (*config.Resource, *config.ResourceType, map[string]any, error) {
	resource, resourceType, err := findPutTarget(w.cfg, binding.Resource)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("get %q: %w", step.Get, err)
	}

	version, skipped, err := putVersion(ctx, w.st, binding)
	if skipped {
		return nil, nil, nil, errPutSkipped
	}

	if err != nil {
		return nil, nil, nil, err
	}

	recordRunInput(ctx, w.st, step.Get, resource.Name, version)

	return resource, resourceType, version, nil
}

// fetchGetStepInPlace resolves one version and fetches it into the walk's
// current workspace, returning the new parentHash — or stepChainSkipped when
// the node's hash is already in the skippable index.
func (w *planWalk) fetchGetStepInPlace(ctx context.Context, step config.Step) (stepResult, error) {
	i := w.index

	resource, resourceType, version, err := w.resolveInPlaceVersion(ctx, step)
	if errors.Is(err, errPutSkipped) {
		return stepResult{hash: w.parentHash, disposition: stepGuardSkipped}, nil
	}

	if err != nil {
		return stepResult{}, err
	}

	if version == nil {
		return stepResult{hash: w.parentHash}, nil
	}

	if binding, follows := putBindingFor(ctx, step); follows {
		ctx = withPutSource(ctx, binding.Put)
	}

	recordBuildVersion(ctx, resource.Name, version)

	content, err := merkle.GetNodeContent(w.cfg, step, *resourceType, resource.HashedEnv(), resource.Source, version)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (get %q): %w", i, step.Get, err)
	}

	hash, err := merkle.HashNode(merkle.NodeKindGet, content, w.parentHash)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (get %q): %w", i, step.Get, err)
	}

	if w.skippable[hash] {
		slog.InfoContext(ctx, "job.skip", "resource", resource.Name, "reason", "cached", "hash", hash)

		// A skip means this exact chain already succeeded once — the version
		// was genuinely fetched, just not by this run.
		recordResolvedVersion(ctx, w.st, w.cfg, resource.Name, version, len(w.pinned) > 0)

		return stepResult{hash: w.parentHash, nodeHash: hash, disposition: stepChainSkipped}, nil
	}

	// Recorded on the same terms as the fan-out path (see runTriggeredBuild):
	// once the step is known to run, BEFORE the fetch and its hooks. A get
	// that fetched appears in assert.execution under its resource's name, and
	// with input sets a later get is a full participant in the fan-out rather
	// than a footnote of the first. Recording it afterwards put a get behind
	// its own hooks, inverting the [step, its hooks...] order every other
	// step kind keeps, and hid a get whose fetch failed.
	recordExecution(ctx, resource.Name)

	if res, kept, err := w.keepInPlace(ctx, step, *resource, version, hash); kept {
		return res, err
	}

	node := merkle.Node{Hash: hash, ParentHash: w.parentHash, Kind: merkle.NodeKindGet, StepIndex: i, Resource: resource.Name, Content: content}

	return runPlaced(ctx, w.stepRunner, node, step.Get, noResult(func(ctx context.Context) error {
		return w.fetchWithHooks(ctx, ctx, w.stepRunner, step, *resource, *resourceType, version, w.bw)
	}))
}

// bindAssigned returns the build's input-set binding for a get, as the single
// version to fetch. It is consulted BEFORE fetchGetStepInPlace's empty check,
// which is load-bearing: an every-get HELD at an already-consumed version has
// an empty consumed-filtered cache entry, and without the binding the build
// would silently lack its artifact.
//
// Keyed by the get's own name, so a get aliasing a resource another get fans
// over keeps the version IT resolved. An unbound get is an error rather than a
// fallback: the planner hashed the set's binding, so choosing a different
// version here would have the cache record that chain as done for work it
// never did.
func (w *planWalk) bindAssigned(step config.Step, versions []map[string]any) ([]map[string]any, error) {
	if w.assigned == nil {
		return versions, nil
	}

	assigned := w.assigned[step.Get]
	if assigned == nil {
		return nil, fmt.Errorf("get %q: the input set binds no version for it", step.Get)
	}

	return []map[string]any{assigned}, nil
}

// versionText is a version as a reader sees it everywhere else — the JSON a check emits — rather than Go's map[k:v].
func versionText(version map[string]any) string {
	if key, ok := encodeVersion(version); ok {
		return string(key)
	}

	return fmt.Sprint(version)
}
