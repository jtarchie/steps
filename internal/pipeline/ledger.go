package pipeline

// A run's holds live in its row of the state database (steps#412), so a failed run's tree need not stay on disk to carry them.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/workspace"
)

type runLedgerKey struct{}

// runLedger is workspace.HoldLedger over one run's trees.
type runLedger struct {
	//nolint:containedctx // a hold is recorded as a step ends and as a failed run is filed, which is when the run's own context is likeliest to be done
	ctx context.Context
	st  store.Runs
	run string
}

func withRunLedger(ctx context.Context, st store.Runs, runID string) context.Context {
	return context.WithValue(ctx, runLedgerKey{}, runLedger{ctx: context.WithoutCancel(ctx), st: st, run: runID})
}

// ledgerFrom is nil outside a run, where a build records its holds nowhere.
func ledgerFrom(ctx context.Context) workspace.HoldLedger {
	ledger, ok := ctx.Value(runLedgerKey{}).(runLedger)
	if !ok {
		return nil
	}

	return ledger
}

func (l runLedger) SaveHolds(tree string, filed bool, holds []byte) error {
	return l.st.SaveRunTree(l.ctx, l.run, store.RunTree{Name: tree, Filed: filed, Holds: string(holds)}) //nolint:wrapcheck // SaveRunTree names the run and the tree
}

func (l runLedger) Holds(tree string) ([]byte, error) {
	record, _, err := l.st.RunTree(l.ctx, l.run, tree)

	return []byte(record.Holds), err
}

// keptTree reads what a run recorded for the tree its row names, and whether that tree can be continued in: it is on disk, or it was removed with everything in it filed.
func keptTree(ctx context.Context, st store.Runs, run store.RunRow) (store.RunTree, bool, error) {
	tree, _, err := st.RunTree(ctx, run.ID, filepath.Base(run.Workspace))
	if err != nil {
		return store.RunTree{}, false, err //nolint:wrapcheck // RunTree names the run and the tree
	}

	_, err = os.Stat(run.Workspace)
	if err == nil || (tree.Filed && errors.Is(err, fs.ErrNotExist)) {
		return tree, true, nil
	}

	return tree, false, nil
}

// continuable reports that a run's tree is kept and the store still has everything the run filed there: the tree may be gone by design, so the store is what says a resume has something to continue from.
func continuable(ctx context.Context, st store.Runs, run store.RunRow) bool {
	tree, there, err := keptTree(ctx, st, run)
	if err != nil || !there {
		return false
	}

	gone, err := workspace.ShelvedGone(run.Workspace, []byte(tree.Holds))

	return err == nil && gone == ""
}

// TreeKept reports whether a run's tree can be continued in, as a resume asks before it puts the run back in flight.
func TreeKept(ctx context.Context, st store.Runs, runID string) (bool, error) {
	run, found, err := st.FindRunRow(ctx, runID)
	if err != nil || !found {
		return false, err //nolint:wrapcheck // FindRunRow names the run
	}

	_, kept, err := keptTree(ctx, st, run)

	return kept, err
}
