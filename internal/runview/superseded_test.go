package runview

import (
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

// A step stopped because a newer version replaced its run did not fail: it is not where the run broke, it does not open, and it says superseded. The same abort under a run somebody stopped still reads as the failure it is.
func TestAStepStoppedBySupersedingIsNotAFailure(t *testing.T) {
	t.Parallel()

	rows := []store.RunEventRow{
		started(1, 0, "get", "pr"),
		started(2, 1, "task", "test"),
		finished(2, 1, "task", "test", "aborted"),
		finished(1, 0, "get", "pr", "aborted"),
	}

	for i := range rows {
		rows[i].Seq = int64(i + 1)
	}

	for _, tc := range []struct {
		status     store.RunStatus
		superseded bool
	}{
		{store.RunSuperseded, true},
		{store.RunAborted, false},
	} {
		view := Build(store.RunRow{ID: "R", Status: tc.status}, rows, nil)

		for _, step := range view.Steps {
			if step.Superseded() != tc.superseded || step.Failed() == tc.superseded || step.OpenByDefault() == tc.superseded {
				t.Errorf("%s run, step %s: superseded %v, failed %v, open %v", tc.status, step.Name, step.Superseded(), step.Failed(), step.OpenByDefault())
			}
		}

		if failure := view.InnermostFailure(); (failure == nil) != tc.superseded {
			t.Errorf("%s run: innermost failure = %v", tc.status, failure)
		}
	}
}
