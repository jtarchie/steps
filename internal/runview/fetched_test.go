package runview

import (
	"reflect"
	"testing"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// A get's step_fetched is for a trace alone (#400): the transcript, and what the live stream would send, are the same with it as without it, the build still folded under the get.
func TestAGetsFetchChangesNoTranscript(t *testing.T) {
	t.Parallel()

	fetched := store.RunEventRow{Type: events.TypeStepFetched, StepID: 1, StepKind: "get", StepName: "repo", Status: events.StatusSucceeded}
	with := []store.RunEventRow{
		started(1, 0, "get", "repo"),
		fetched,
		started(2, 1, "task", "last"),
		finished(2, 1, "task", "last", events.StatusFailed),
		finished(1, 0, "get", "repo", events.StatusFailed),
	}

	for i := range with {
		with[i].Seq = int64(i + 1)
	}

	without := append([]store.RunEventRow{with[0]}, with[2:]...)

	withFold, withoutFold := NewFolder(), NewFolder()
	withoutFold.Add(without, nil)

	changes := map[string]Change{}
	for _, row := range with {
		for key, change := range withFold.Add([]store.RunEventRow{row}, nil) {
			if row.Type == events.TypeStepFetched {
				changes[key] = change
			}
		}
	}

	if len(changes) != 0 {
		t.Errorf("step_fetched changed %v, want no row the live stream would send", changes)
	}

	a, b := withFold.View(store.RunRow{ID: "R"}), withoutFold.View(store.RunRow{ID: "R"})
	if !reflect.DeepEqual(a, b) {
		t.Errorf("with step_fetched: %+v\nwithout: %+v", a, b)
	}

	if len(b.Roots) != 1 || len(b.Roots[0].Children) != 1 || b.Roots[0].Status != events.StatusFailed {
		t.Errorf("the get does not fold its build: %+v", b.Roots)
	}
}
