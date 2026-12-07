package trigger

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/jtarchie/steps/internal/config"
)

// TestAGreenBuildReleasesOnlyTheJobsGatedOnIt: a build going green judges the jobs that name it in passed:, not every gated job in the pipeline (which at a thousand jobs was most of a daemon's CPU); a poll still judges them all.
func TestAGreenBuildReleasesOnlyTheJobsGatedOnIt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	versions := filepath.Join(dir, "versions.json")
	writeVersions(t, versions, `[{"r":"v1"}]`)

	cfg := &config.Config{
		ResourceTypes: []config.ResourceType{feedType("listing", versions)},
		Resources:     []config.Resource{{Name: "repo", Type: "listing"}},
		Jobs: []config.Job{
			{Name: "test", Plan: []config.Step{{Get: "repo", Trigger: true}}},
			{Name: "lint", Plan: []config.Step{{Get: "repo", Trigger: true}}},
			{Name: "ship", Plan: []config.Step{{Get: "repo", Trigger: true, Passed: []string{"test"}}}},
			{Name: "publish", Plan: []config.Step{{Get: "repo", Trigger: true, Passed: []string{"lint"}}}},
		},
	}

	st := mustOpenStore(t, dir)

	_, err := pollOnce(t.Context(), cfg, st)
	if err != nil {
		t.Fatalf("pollOnce (baseline): %v", err)
	}

	pass(t, st, "test", "b1", "repo", "v1")
	pass(t, st, "lint", "b2", "repo", "v1")

	released, err := releaseConstrainedJobs(t.Context(), cfg, st, nil, "test")
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(released, []string{"ship"}) {
		t.Errorf("test going green released %v, want only ship", released)
	}

	released, err = releaseConstrainedJobs(t.Context(), cfg, st, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(released, []string{"publish"}) {
		t.Errorf("a poll after it released %v, want publish: ship is queued already", released)
	}
}
