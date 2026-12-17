package pipeline

import (
	"context"
	"errors"
	"testing"

	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/store"
)

// TestFailedStatusKeepsErroredApart: a run the machinery broke (a get with no version, docker) is recorded errored, not failed, so every surface reading runs.status can say which fix it needs.
func TestFailedStatusKeepsErroredApart(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		canceled bool
		err      error
		want     store.RunStatus
	}{
		{"a step said no", false, outcome.Fail(errors.New("exit 1")), store.RunFailed},
		{"the machinery said no", false, errors.New(`get "morning": no versions available`), store.RunErrored},
		{"a person stopped it", true, errors.New("canceled"), store.RunAborted},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		if tc.canceled {
			cancel()
		}

		got := failedStatus(ctx, tc.err)

		cancel()

		if got != tc.want {
			t.Errorf("%s: failedStatus = %q, want %q", tc.name, got, tc.want)
		}
	}

	if !store.RunErrored.Unfinished() || !store.RunFailed.Unfinished() || store.RunAborted.Unfinished() {
		t.Error("Unfinished: failed and errored resume, aborted does not")
	}
}
