package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jtarchie/steps/internal/store"
)

// SaveRunTree replaces what one build tree of a run records as held outside itself. Reached through runs, which is where the pipeline is.
func (s *Store) SaveRunTree(ctx context.Context, runID string, tree store.RunTree) error {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO run_trees (run_id, tree, filed, holds)
		SELECT $1, $2, $3, $4
		WHERE EXISTS (SELECT 1 FROM runs WHERE id = $1 AND pipeline_id = $5)
		ON CONFLICT (run_id, tree) DO UPDATE SET filed = excluded.filed, holds = excluded.holds
	`, runID, tree.Name, tree.Filed, tree.Holds, s.pipelineID)
	if err != nil {
		return fmt.Errorf("could not record what tree %q of run %q holds: %w", tree.Name, runID, err)
	}

	return s.requireRun(ctx, result, runID)
}

// RunTree reads a tree's record back, false when the run saved none.
func (s *Store) RunTree(ctx context.Context, runID, name string) (store.RunTree, bool, error) {
	tree := store.RunTree{Name: name}

	err := s.db.QueryRowContext(ctx, `
		SELECT t.filed, t.holds FROM run_trees t
		JOIN runs r ON r.id = t.run_id
		WHERE t.run_id = $1 AND t.tree = $2 AND r.pipeline_id = $3
	`, runID, name, s.pipelineID).Scan(&tree.Filed, &tree.Holds)
	if errors.Is(err, sql.ErrNoRows) {
		return store.RunTree{}, false, nil
	}

	if err != nil {
		return store.RunTree{}, false, fmt.Errorf("could not read what tree %q of run %q holds: %w", name, runID, err)
	}

	return tree, true, nil
}
