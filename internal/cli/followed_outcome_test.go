package cli

import (
	"testing"

	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/store"
)

// TestFollowedOutcomeExitsAsStepsRunDoes: a followed run's exit code is the one `steps run` would have given it, so an errored run exits 2 and a failed one 1.
func TestFollowedOutcomeExitsAsStepsRunDoes(t *testing.T) {
	t.Parallel()

	for status, want := range map[store.RunStatus]int{
		store.RunSucceeded: 0,
		store.RunFailed:    outcome.ExitFailed,
		store.RunErrored:   outcome.ExitErrored,
	} {
		got := outcome.ExitCode(followedOutcome(store.RunRow{ID: "R1", Status: status}))
		if got != want {
			t.Errorf("%s: exit %d, want %d", status, got, want)
		}
	}
}
