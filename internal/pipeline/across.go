package pipeline

// The across: modifier — one step, once per combination of values.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/merkle"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/workspace"
)

// runAcrossStep runs one step once per combination of its across: values.
//
// Without it a matrix is written out by hand — one near-identical step per
// combination, all of which have to be kept in sync, so adding one Go version
// means editing every block.
//
// The cells are siblings rather than a sequence, and each is cached
// individually against its own node hash. That is the headline advantage over
// Concourse, which re-runs the entire matrix on any change: here, changing one
// value in one axis re-runs only the cells that value appears in.
func runAcrossStep(ctx context.Context, r stepRunner, i int, step config.Step, parentHash string) (stepResult, error) {
	label := fmt.Sprintf("job %q step %d", r.jobName, i)

	// A from_file: axis takes its values from a file an earlier step wrote, so
	// the matrix's width is only knowable here — see acrossfile.go.
	fromFile, err := resolveFileAxes(ctx, label, step, r.bw)
	if err != nil {
		return stepResult{}, err
	}

	cells, err := config.ExpandAcrossValues(label, step, fromFile)
	if err != nil {
		return stepResult{}, err //nolint:wrapcheck // ExpandAcrossValues already carries the job/step label
	}

	content, err := merkle.AcrossNodeContent(r.cfg, step, cells)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (across): %w", i, err)
	}

	hash, err := merkle.HashNode(merkle.NodeKindAcross, content, parentHash)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (across): %w", i, err)
	}

	reportCellCount(ctx, r.jobName, i, step, len(cells))

	// A collecting block owns its artifact wholesale: reset it to an empty
	// directory before any cell captures. That is what keeps a stale
	// same-named artifact — an earlier step's, or a wider expansion's from an
	// earlier visit of this block — from silently merging into this run's
	// collection, and what makes the artifact exist even when zero cells
	// survive, so the consumer walks what survived (possibly nothing) rather
	// than failing to materialize a missing input.
	err = resetCollectedArtifacts(ctx, label, step, r.bw)
	if err != nil {
		return stepResult{}, err
	}

	// Cells are parented on the block's OWN parent, not on the block hash.
	// The block hash folds in every cell's content, so parenting cells under
	// it would make one cell's edit change every cell's identity — which is
	// precisely the whole-matrix re-run this feature exists to avoid.
	cellErr := runAcrossCells(ctx, r, i, step, cells, config.AcrossWidths(step, fromFile), parentHash)

	err = gatherCollectedArtifacts(ctx, label, step, r.bw)
	if err != nil {
		return stepResult{}, errors.Join(cellErr, err)
	}

	node := merkle.Node{
		Hash: hash, ParentHash: parentHash, Kind: merkle.NodeKindAcross,
		StepIndex: i, Resource: executedStepName(step), Content: content,
	}
	recordBlock(ctx, r, node, nil, cellErr)

	return settled(hash, cellErr), cellErr
}

// resetCollectedArtifacts replaces each artifact a collecting matrix captures
// into with a fresh empty directory — see the call site in runAcrossStep for
// why. A no-op for a matrix that does not collect.
func resetCollectedArtifacts(ctx context.Context, label string, step config.Step, bw workspace.BuildWorkspace) error {
	artifacts := config.CollectedArtifacts(step)
	if len(artifacts) == 0 {
		return nil
	}

	_, err := holdArtifacts(ctx, true)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}

	for _, name := range artifacts {
		err := bw.ResetArtifact(ctx, name)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
	}

	return nil
}

// gatherCollectedArtifacts makes each collected artifact one tree for the steps after the block. Not once the run is ending: a resume runs the block, and so the reset, again.
func gatherCollectedArtifacts(ctx context.Context, label string, step config.Step, bw workspace.BuildWorkspace) error {
	if ctx.Err() != nil {
		return nil //nolint:nilerr // the cells' own error says why the run is ending
	}

	for _, name := range config.CollectedArtifacts(step) {
		err := bw.GatherHeld(ctx, name)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
	}

	return nil
}

// reportCellCount announces how wide the matrix turned out to be.
//
// A matrix that expands to NOTHING says so, naming the file it read: a
// from_file: axis over an empty array is a legitimate success ("the scan found
// nothing"), and the plan carries on — but a block that ran no cells and a
// block whose cells all passed are otherwise the same silence. An author who
// wants an empty list to fail asserts it where the file is written, which is
// the step that knows what empty means.
func reportCellCount(ctx context.Context, jobName string, i int, step config.Step, cells int) {
	kind := cellBlockKind(step)

	if cells > 0 {
		events.CellsNote(ctx, fmt.Sprintf("%s: %d cells", kind, cells), cells)
		slog.DebugContext(ctx, "job.step", "job", jobName, "index", i, "kind", kind, "cells", cells)

		return
	}

	notef(ctx, "across: 0 cells (%s is empty); nothing to run", emptyAxisSource(step))
	slog.WarnContext(ctx, "across.empty", "job", jobName, "index", i, "source", emptyAxisSource(step))
}

// cellBlockKind names a matrix block the way its author wrote it: the
// desugared Parallelism field is the one trace that this across: began as
// parallelism:, and the run report and the published step kind (stepKindName)
// speak that word back. The zero-cell branch above stays across-only — a
// parallelism: matrix is static, so it is never empty.
func cellBlockKind(step config.Step) string {
	if step.Sharded() {
		return "parallelism"
	}

	return "across"
}

// emptyAxisSource names what a zero-cell matrix read, for the line above. The
// first file axis, since a static axis cannot be empty (load-time error) — so
// an empty product is always some file's doing.
func emptyAxisSource(step config.Step) string {
	for _, axis := range step.Across {
		if axis.Runtime() {
			return axis.FromFile
		}
	}

	return "the matrix"
}

// runAcrossCells runs each cell, skipping any that has already succeeded with
// identical content.
//
// Serial in declaration order by default: cells commonly share a workspace, and
// the value of a matrix is mostly in not hand-maintaining the copies. A step
// that says max_in_flight: gets the concurrent walk below instead — a runtime
// fan-out over N independent agent cells has no ordering between them, and
// serializing it costs N times one cell's wall clock for nothing.
func runAcrossCells(
	ctx context.Context, r stepRunner, i int, step config.Step, cells []config.Step, widths []int, cellParent string,
) error {
	plans := planCells(ctx, r, cells, cellParent)
	inFlight := step.CellsInFlight(widths)

	// Deferred so a matrix that stopped early (fail_fast, a budget, a deadline) still says how full it ran; average slots in use is cell time over the span's length.
	clock := &cellClock{}
	defer func() {
		events.MeasureStep(ctx,
			events.IntMeasure("steps.across.cells", int64(len(cells))),
			events.IntMeasure("steps.across.max_in_flight", int64(inFlight)),
			events.FloatMeasure("steps.across.cell_time_s", clock.total().Seconds()),
		)
	}()

	if inFlight > 1 {
		return runAcrossCellsConcurrently(ctx, r, i, step, cells, plans, widths, cellParent, clock)
	}

	var (
		failures []error
		errored  bool
	)

	cellCtx, spend := newBlockBudget(ctx, r.cfg, step, cells)

	for index, cell := range cells {
		if stopAdmitting(ctx, r.jobName, spend, index, len(cells)) {
			// A budget: stop is the plan carrying on by design; a deadline stop leaves cells that never ran, which the block must not report as a success.
			deadlineErr := jobDeadlinePassed(ctx, r.jobName)
			if deadlineErr != nil {
				for _, unrun := range cells[index:] {
					failures = append(failures, fmt.Errorf("cell %q: %w", executedStepName(unrun), deadlineErr))
				}
			}

			break
		}

		var err error

		clock.time(func() { err = runAcrossCell(cellCtx, r, i, cell, plans[index], cellParent) })

		// Settled here rather than deferred: the serial walk holds one cell at
		// a time, and its spend is in the accumulator the moment this returns.
		spend.settle()

		if err != nil {
			failures = append(failures, fmt.Errorf("cell %q: %w", executedStepName(cell), err))
			errored = errored || outcome.Classify(ctx, err) != outcome.Failed

			// Without fail_fast a failing cell does not stop the rest: a matrix is asking "which of these combinations work", and stopping at the first red one answers that for exactly one cell.
			if step.AcrossFailsFast() {
				break
			}
		}
	}

	return joinWorst(failures, errored)
}

// runAcrossCellsConcurrently runs up to max_in_flight cells at a time.
//
// It borrows in_parallel:'s machinery wholesale — the same fan-out, the same
// per-branch execution log merged in declaration order, the same fail_fast
// cancellation — because a cell running beside its siblings has exactly the
// hazards a branch does.
func runAcrossCellsConcurrently(
	ctx context.Context, r stepRunner, i int, step config.Step, cells []config.Step, plans []cellPlan, widths []int, cellParent string, clock *cellClock,
) error {
	results := make([]branchResult, len(cells))

	for index := range cells {
		results[index] = branchResult{index: index, name: executedStepName(cells[index])}
	}

	budgetCtx, spend := newBlockBudget(ctx, r.cfg, step, cells)
	spend.warnIfUnbindable(ctx, r.jobName, step.CellsInFlight(widths), len(cells))

	cellCtx, cancelCause := context.WithCancelCause(budgetCtx)
	defer cancelCause(nil)

	// Settled before the cancel, so the cell that failed never reads as one its matrix cancelled.
	settle := func(index int, err error) {
		results[index].err = cancelledByFailFast(ctx, cellCtx, err)

		if err != nil && step.AcrossFailsFast() {
			cancelCause(errFailFast)
		}
	}

	// Not an index: under per-variable limits the cells still to start are not all after the one being asked about.
	started, ran := make([]bool, len(cells)), 0

	fanOutThrough(cellCtx, cellGate(step, widths, len(cells)),
		func(index int) bool {
			if cellCtx.Err() != nil {
				return false
			}

			// Checked in the PARENT, before the cell starts, so the block stops admitting new cells while the ones already in flight run to completion and keep what they recorded.
			//
			// The gate gives the slot BEFORE this ceiling check, not after. Acquiring blocks until a cell finishes and rolls its usage up, so the check reads spend that includes it. Checked first instead, every admission until the limit saturates sees a total of ~0 — the cells it is deciding against are still running — so a matrix could launch max_in_flight cells before the ceiling meant anything at all.
			if !stopAdmitting(ctx, r.jobName, spend, ran, len(cells)) {
				started[index] = true
				ran++

				return true
			}

			if jobDeadlinePassed(ctx, r.jobName) != nil {
				for unrun := range results {
					if !started[unrun] {
						stampNotAdmitted(ctx, r.jobName, results[unrun:unrun+1])
					}
				}
			}

			return false
		},
		func(runCtx context.Context, index int) {
			// Runs before the slot is released (defers are LIFO), so the next cell admitted in the parent reads a settled reservation and this cell's real spend rather than both at once.
			defer spend.settle()

			var err error

			clock.time(func() { err = runAcrossCell(runCtx, r, i, cells[index], plans[index], cellParent) })

			settle(index, err)
		},
		settle,
	)

	return joinCells(ctx, results)
}

// cellGate is the step's own max_in_flight: over the whole matrix, and each axis's over its values.
func cellGate(step config.Step, widths []int, cells int) *gate {
	limits := step.AcrossLimits()
	if limits == nil {
		return newGate(step.MaxInFlight, axisSlots{width: cells})
	}

	axes := make([]axisSlots, len(widths))
	for i, width := range widths {
		axes[i] = axisSlots{width: width, limit: limits[i]}
	}

	return newGate(step.MaxInFlight, axes...)
}

// cellClock sums how long a matrix's cells ran, panicking ones included.
type cellClock struct {
	nanos atomic.Int64
}

func (c *cellClock) time(run func()) {
	start := time.Now()
	defer func() { c.nanos.Add(int64(time.Since(start))) }()

	run()
}

func (c *cellClock) total() time.Duration { return time.Duration(c.nanos.Load()) }

// joinCells is a concurrent matrix's error from its cells', in declaration order; a cell fail_fast cancelled reports but never escalates the matrix, as in combineBranchErrors.
func joinCells(ctx context.Context, results []branchResult) error {
	var (
		failures []error
		errored  bool
	)

	for _, result := range results {
		if result.err != nil {
			failures = append(failures, fmt.Errorf("cell %q: %w", result.name, result.err))
			errored = errored || (outcome.Classify(ctx, result.err) != outcome.Failed && !errors.As(result.err, new(siblingCancelled)))
		}
	}

	return joinWorst(failures, errored)
}

// cellPlan is a cell's cache identity, worked out for the whole matrix before
// any cell runs so the matrix asks the store once rather than once per cell.
type cellPlan struct {
	hash      string
	cacheable bool
	err       error
	// known is whether done was prefetched; a cell without it asks at its own
	// turn.
	known, done bool
}

// planCells hashes every cell and reads which cacheable ones already
// succeeded in one query. A hash two cells share is not prefetched: the first
// may record it before the second looks, so the second still asks at its own
// turn. A failed prefetch prefetches nothing, leaving each cell to ask — and
// fail — on its own, as it did before there was a prefetch.
func planCells(ctx context.Context, r stepRunner, cells []config.Step, cellParent string) []cellPlan {
	plans, seen := hashCells(r, cells, cellParent)
	hashes := make([]string, 0, len(seen))

	for hash, count := range seen {
		if count == 1 {
			hashes = append(hashes, hash)
		}
	}

	if !cellReuse(ctx) || len(hashes) == 0 {
		return plans
	}

	done, err := r.st.HasNodesSucceeded(ctx, r.jobName, hashes)
	if err != nil {
		return plans
	}

	for index, plan := range plans {
		if seen[plan.hash] == 1 && plan.err == nil && plan.cacheable {
			plans[index].known, plans[index].done = true, done[plan.hash]
		}
	}

	return plans
}

// hashCells is each cell's plan without a prefetch, and how many cacheable
// cells hold each hash.
func hashCells(r stepRunner, cells []config.Step, cellParent string) ([]cellPlan, map[string]int) {
	plans := make([]cellPlan, len(cells))
	seen := map[string]int{}

	for index, cell := range cells {
		hash, cacheable, err := merkle.CellHash(r.cfg, cell, cellParent)
		plans[index] = cellPlan{hash: hash, cacheable: cacheable, err: err}

		if err == nil && cacheable {
			seen[hash]++
		}
	}

	return plans, seen
}

// runAcrossCell runs one cell unless its exact content already succeeded.
func runAcrossCell(ctx context.Context, r stepRunner, i int, cell config.Step, plan cellPlan, cellParent string) error {
	if plan.err != nil {
		return plan.err
	}

	if plan.cacheable && cellReuse(ctx) {
		done := plan.done

		if !plan.known {
			var lookupErr error

			done, lookupErr = r.st.HasNodeSucceeded(ctx, r.jobName, plan.hash)
			if lookupErr != nil {
				return fmt.Errorf("cell cache: %w", lookupErr)
			}
		}

		if done {
			// Said as it is passed over, not when the block ends: a reader counting what is left would otherwise wait on cells that will never start.
			events.CellCachedNote(ctx, fmt.Sprintf("skip: %s (unchanged)", executedStepName(cell)))

			return nil
		}
	}

	// Each cell's captures are its own, as in Concourse.
	_, err := runNonGetStep(shell.WithCommandKey(withCellVars(ctx), "cell"+plan.hash), r, i, cell, nil, cellParent)

	return err
}

type cellReuseKey struct{}

// withoutCellReuse marks a chain whose hash no longer says what a cell reads: a cell's key is its chain, and an agent's or a volatile: step's node hashes what it was told, not what it wrote.
func withoutCellReuse(ctx context.Context) context.Context {
	return context.WithValue(ctx, cellReuseKey{}, true)
}

// cellReuse reports whether a matrix may skip a cell an earlier run already succeeded at.
func cellReuse(ctx context.Context) bool {
	off, _ := ctx.Value(cellReuseKey{}).(bool)

	return !off && !forced(ctx)
}

// foldCellReuse is ctx for the step after step: without cell reuse once step is one merkle.UncacheableReason names, or reads something undeclared.
func foldCellReuse(ctx context.Context, cfg *config.Config, step config.Step) context.Context {
	if !cellReuse(ctx) {
		return ctx
	}

	reason, err := merkle.UncacheableReason(cfg, step)
	if err != nil || reason != "" || holdsVolatile(step) {
		return withoutCellReuse(ctx)
	}

	return ctx
}

// holdsVolatile reports whether step, or any step it runs, is volatile:.
func holdsVolatile(step config.Step) bool {
	if step.Volatile || (step.Try != nil && holdsVolatile(*step.Try)) {
		return true
	}

	return slices.ContainsFunc(merkle.ContainerBranches(step), holdsVolatile)
}
