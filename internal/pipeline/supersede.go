package pipeline

// supersede: stops an older build of a group once a newer version of the same group arrives (#316). Concourse has no such setting; see docs/conformance.md.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/store"
)

// Superseded is the cause a superseded run is cancelled with. It is also the caller's Abort, so every path that tells somebody stopping a run from a shutdown keeps telling them apart.
type Superseded struct {
	Reason string
	Abort  error
}

func (s *Superseded) Error() string { return "superseded by " + s.Reason }

func (s *Superseded) Unwrap() []error { return []error{outcome.ErrSuperseded, s.Abort} }

// groupOf is the version's value for field, JSON-encoded so "7" and 7 stay two groups. A version without the field is in no group: it is never superseded and supersedes nothing.
func groupOf(version map[string]any, field string) (string, bool) {
	value, ok := version[field]
	if !ok || value == nil {
		return "", false
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		return "", false
	}

	return string(encoded), true
}

// newestPerGroup keeps, of the waiting versions in build order, only the last of each group, and every version in no group; it reports how many it dropped. Dropped ones need no take of their own: the cursor is a high-water mark, and building a later version passes them.
func newestPerGroup(versions []map[string]any, field string) ([]map[string]any, int) {
	last := map[string]int{}

	for i, version := range versions {
		if group, ok := groupOf(version, field); ok {
			last[group] = i
		}
	}

	kept := make([]map[string]any, 0, len(versions))

	for i, version := range versions {
		if group, ok := groupOf(version, field); ok && last[group] != i {
			continue
		}

		kept = append(kept, version)
	}

	return kept, len(versions) - len(kept)
}

// SupersededBy names the newer version that replaces runID's build, found false when there is none: the job declares no supersede:, the run has not taken its version yet, that version is in no group, or nothing newer in its group is a version the job could build.
func SupersededBy(ctx context.Context, st store.Versions, job *config.Job, runID string) (string, bool, error) {
	step, declared := job.SupersedeGet()
	if !declared {
		return "", false, nil
	}

	inputs, err := st.RunInputs(ctx, runID)
	if err != nil {
		return "", false, fmt.Errorf("run %s: %w", runID, err)
	}

	for _, input := range inputs {
		if input.Input == step.Get {
			return newerInGroup(ctx, st, job, step, input)
		}
	}

	return "", false, nil
}

func newerInGroup(ctx context.Context, st store.Versions, job *config.Job, step config.Step, taken store.RunInput) (string, bool, error) {
	version, err := store.DecodeVersion(taken.Version)
	if err != nil {
		return "", false, fmt.Errorf("get %q: %w", step.Get, err)
	}

	group, grouped := groupOf(version, step.Supersede)
	if !grouped {
		return "", false, nil
	}

	orders, err := st.VersionOrders(ctx, taken.Resource)
	if err != nil {
		return "", false, err //nolint:wrapcheck // the store names the resource
	}

	takenOrder, known := orders[taken.Version]
	if !known {
		return "", false, nil
	}

	// The versions the job resolves from, so a newer one a passed: gate still holds back cannot stop a build it would not replace.
	history, err := loadResourceHistory(ctx, st, job)
	if err != nil {
		return "", false, err
	}

	newer, found := newestInGroupAfter(history.versions[taken.Resource], orders, takenOrder, step.Supersede, group)
	if !found {
		return "", false, nil
	}

	return fmt.Sprintf("%s %s=%s: newer version %s", step.Get, step.Supersede, group, newer), true, nil
}

func newestInGroupAfter(
	candidates []map[string]any, orders map[store.VersionKey]int64, after int64, field, group string,
) (store.VersionKey, bool) {
	for _, candidate := range candidates {
		key, ok := encodeVersion(candidate)
		if !ok || orders[key] <= after {
			continue
		}

		if other, ok := groupOf(candidate, field); ok && other == group {
			return key, true
		}
	}

	return "", false
}
