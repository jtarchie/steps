package sqlite

import (
	"path/filepath"
	"testing"
)

// TestAConfigurationFiledBeforeItsTimeWasKeptHasNoBeginning: every upgraded database holds such rows, and every poll of every resource reads one. It reads as no beginning, stays so while the configuration does, and is dated once the configuration changes.
func TestAConfigurationFiledBeforeItsTimeWasKeptHasNoBeginning(t *testing.T) {
	t.Parallel()

	st, err := OpenStore(filepath.Join(t.TempDir(), "state.db"), "app")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = st.Close() }()

	ctx := t.Context()

	file := func(hash string) {
		t.Helper()

		_, err := st.RecordResourceConfigs(ctx, map[string]string{"items": hash})
		if err != nil {
			t.Fatal(err)
		}
	}

	file("a")

	_, err = st.db.ExecContext(ctx, `UPDATE resource_configs SET filed_at = NULL WHERE pipeline_id = ?`, st.pipelineID)
	if err != nil {
		t.Fatal(err)
	}

	for _, step := range []struct {
		why  string
		hash string
		zero bool
	}{
		{"as upgraded", "", true},
		{"the same configuration filed again", "a", true},
		{"a changed configuration", "b", false},
	} {
		if step.hash != "" {
			file(step.hash)
		}

		at, err := st.ResourceConfiguredAt(ctx, "items")
		if err != nil || at.IsZero() != step.zero {
			t.Errorf("%s: configured at %s, %v; want zero = %v", step.why, at, err, step.zero)
		}
	}
}
