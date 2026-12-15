package pipeline

// The crossing between resolving a worker and dialling it.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/venue"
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

// An agent dials its machine only once its conversation is under way, where nothing can re-place it, so a warm machine its cloud already calls gone is left before the conversation starts (#381); an ask that says running or fails leaves it where it was.
func TestPlaceAgentSpecLeavesAWarmMachineItsCloudCallsGone(t *testing.T) {
	for name, c := range map[string]struct {
		gone   bool
		err    error
		starts int
	}{
		"gone":    {gone: true, starts: 2},
		"running": {starts: 1},
		"failed":  {gone: true, err: errors.New("RequestLimitExceeded"), starts: 1},
	} {
		for rung, mapping := range warmRungs {
			t.Run(rung+"/"+name, func(t *testing.T) {
				placeAgentOnWarm(t, mapping, c.gone, c.err, c.starts)
			})
		}
	}
}

// placeAgentOnWarm places an agent on mapping's machine, left warm by an earlier job, whose cloud answers gone and askErr; starts is how many machines that should take.
func placeAgentOnWarm(t *testing.T, mapping string, gone bool, askErr error, starts int) {
	t.Helper()

	var asks atomic.Int32

	// Two disks, so the replacement is not the dead machine by identity: Abandon matches by it.
	fake := &sequenced{machines: []string{"local:" + t.TempDir(), "local:" + t.TempDir()}}
	registry := venue.NewRegistryAsking(fake.acquire, func(context.Context, venue.Worker) (string, bool, error) {
		asks.Add(1)

		return "EC2 reports the instance terminated", gone, askErr
	})

	ctx, release := withJobLeases(warmRegistryOn(t, mapping, registry, true))
	t.Cleanup(func() { release(context.WithoutCancel(ctx)) })

	worker, spec, err := placeAgentSpec(ctx, config.Step{Agent: "hand", Tags: []string{"box"}}, shell.RunnerSpec{Image: "alpine:3", Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("placeAgentSpec: %v", err)
	}

	if got, _ := fake.counts(); got != starts {
		t.Errorf("%d acquisitions, want %d", got, starts)
	}

	if want := fake.machines[starts-1]; worker.URL != want {
		t.Errorf("placed on %q, want %q", worker.URL, want)
	}

	if asks.Load() != 1 || spec.ReusedWarm != nil {
		t.Errorf("asked %d times, ReusedWarm set %v; want one ask before the conversation and none after", asks.Load(), spec.ReusedWarm != nil)
	}
}
