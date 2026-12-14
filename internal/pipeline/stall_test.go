package pipeline

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jtarchie/steps/internal/venue"
)

// A step's setup failing on a worker that answered is ErrUnreachable all the same, and must not stall it: only what the venue marked as the worker not answering counts.
func TestOnlyAnUnansweredWorkerCountsTowardAStall(t *testing.T) {
	ctx, err := WithWorkers(context.Background(), map[string]string{"box": "ssh://box"})
	if err != nil {
		t.Fatal(err)
	}

	ctx, closeRegistry := WithWorkerRegistry(ctx, "")
	defer closeRegistry()

	ctx, release := withLeases(ctx, (*venue.Registry).Leases)
	defer release(ctx)

	setup := fmt.Errorf("%w %q: the worker did not describe itself (exit 1)", venue.ErrUnreachable, "box")
	for range 5 {
		noteUnanswered(ctx, "box", setup)
	}

	registry, _ := ctx.Value(registryKey{}).(*venue.Registry)
	if _, stalled := registry.Stalled("box"); stalled {
		t.Errorf("five setup failures on a worker that answered stalled it")
	}

	if !errors.Is(setup, venue.ErrUnreachable) {
		t.Fatal("the fixture is not ErrUnreachable, so it proves nothing")
	}
}
