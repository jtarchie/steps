package runview

import (
	"testing"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

func failedWith(id, parent int64, kind, name, text string) store.RunEventRow {
	row := finished(id, parent, kind, name, events.StatusFailed)
	row.Text = text

	return row
}

// A get's row contains the build it started, so the build's error arrives on both.
func TestAContainersErrorIsReadOnTheStepInsideIt(t *testing.T) {
	t.Parallel()

	view := foldEnded(
		started(1, 0, "get", "repo"), started(2, 1, "put", "deploy"),
		failedWith(2, 1, "put", "deploy", "exit status 1\nvfs.c is missing"),
		failedWith(1, 0, "get", "repo", "step 0: exit status 1\nvfs.c is missing"),
	)

	for name, want := range map[string]bool{"repo": true, "deploy": false} {
		for _, step := range view.Steps {
			if step.Name == name && step.Relayed() != want {
				t.Errorf("%s: Relayed = %v, want %v", name, step.Relayed(), want)
			}
		}
	}
}

func TestAContainersOwnErrorIsItsOwn(t *testing.T) {
	t.Parallel()

	view := foldEnded(
		started(1, 0, "get", "repo"), started(2, 1, "put", "deploy"),
		finished(2, 1, "put", "deploy", events.StatusSucceeded),
		failedWith(1, 0, "get", "repo", "could not record"),
	)

	for _, step := range view.Steps {
		if step.Relayed() {
			t.Errorf("%s: an error no step inside carries was hidden", step.Name)
		}
	}
}
