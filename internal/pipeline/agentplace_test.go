package pipeline

// The crossing between resolving a worker and dialling it.

import (
	"context"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
)

// TestPlaceAgentSpecCarriesTheResolvedWorker is the seam, tested as a seam. The lease resolving a worker and the dialer parsing a URL were each well covered when the venue work shipped a step that dialled nothing, because no test carried the resolved worker ACROSS. internal/agent cannot know what a tag means, so this is the only place the mapping and the runner meet.
func TestPlaceAgentSpecCarriesTheResolvedWorker(t *testing.T) {
	t.Parallel()

	ctx, err := WithWorkers(t.Context(), map[string]string{"box": "local:"})
	if err != nil {
		t.Fatalf("WithWorkers: %v", err)
	}

	step := config.Step{Agent: "hand", Tags: []string{"box"}}

	// Only what the agent itself knows goes in; what comes out is the closure's whole contribution.
	worker, got, err := placeAgentSpec(ctx, step, shell.RunnerSpec{Image: "alpine:3", Cwd: t.TempDir(), Subdir: "code"})
	if err != nil {
		t.Fatalf("placeAgentSpec: %v", err)
	}

	if worker.Address() != "local:" {
		t.Errorf("Worker = %q, want the machine the tag resolved to — the agent's runner would dial nothing", worker.Address())
	}

	if got.WorkerTag != "box" {
		t.Errorf("WorkerTag = %q, want %q so the placement record names the mapping that chose the machine", got.WorkerTag, "box")
	}

	if got.Image != "alpine:3" || got.Subdir != "code" {
		t.Errorf("Image/Subdir = %q/%q, want the agent's own to survive the crossing", got.Image, got.Subdir)
	}
}

// TestPlaceAgentSpecLeavesAnUntaggedStepAlone keeps the common case honest: with no tags: nothing is added, or every local agent would start dialling a venue.
func TestPlaceAgentSpecLeavesAnUntaggedStepAlone(t *testing.T) {
	t.Parallel()

	ctx, err := WithWorkers(t.Context(), map[string]string{"box": "local:"})
	if err != nil {
		t.Fatalf("WithWorkers: %v", err)
	}

	worker, got, err := placeAgentSpec(ctx, config.Step{Agent: "hand"}, shell.RunnerSpec{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("placeAgentSpec: %v", err)
	}

	if !worker.Here() || got.WorkerTag != "" {
		t.Errorf("Worker/WorkerTag = %q/%q, want empty for a step that named no tag", worker.URL, got.WorkerTag)
	}
}

// A conversation is never re-placed, so reading its dead warm machine as reclaimed would only relabel the failure.
func TestPlaceAgentSpecDoesNotPresumeAWarmMachineReclaimed(t *testing.T) {
	fake := &sequenced{machines: []string{"local:"}}
	ctx, _ := withJobLeases(warmRegistry(t, warmRungs["launch"], fake, true))
	t.Cleanup(func() { _ = leasesFrom(ctx).ReleaseAll(context.WithoutCancel(ctx)) })

	step := config.Step{Agent: "hand", Tags: []string{"box"}}

	worker, err := leasesFrom(ctx).Resolve(ctx, "box")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if reusedWarm(ctx, step, worker) == nil {
		t.Fatal("the fixture's machine is not a warm reuse, so this proves nothing")
	}

	_, got, err := placeAgentSpec(ctx, step, shell.RunnerSpec{Image: "alpine:3", Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("placeAgentSpec: %v", err)
	}

	if got.ReusedWarm != nil {
		t.Error("an agent's spec is marked a warm reuse, and nothing would re-place it")
	}
}
