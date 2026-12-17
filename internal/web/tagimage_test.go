package web

import (
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// TestATagImagesGetRendersInsideTheStepItServes: the get a run publishes for a step's image: tag (#403) is a row folded under that step, says the digest it resolved to, and links to no resource, since no resource of that name is declared.
func TestATagImagesGetRendersInsideTheStepItServes(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)

	err := pipeline.Store.StartRun(t.Context(), store.NewRun{ID: "tagged", JobName: "build"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	const shown = "golang:1.23@sha256:0f1a73a2c9d1a6b0e4ad8a1a3d3e0c1b2f6f0b8e9c5d4a3b2c1d0e9f8a7b6c5d"

	appendEvents(t, pipeline.Store, "tagged", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "compile", StepKind: "task", StepID: 1},
		{Type: events.TypeStepStarted, StepIndex: -1, StepName: "golang:1.23", StepKind: "get", StepID: 2, ParentStepID: 1},
		{Type: events.TypeStepNote, StepIndex: -1, StepName: "golang:1.23", StepKind: "get", StepID: 2, ParentStepID: 1, Status: events.NoteInfo, Text: "image: " + shown},
		{Type: events.TypeStepFinished, StepIndex: -1, StepName: "golang:1.23", StepKind: "get", StepID: 2, ParentStepID: 1, Status: events.StatusSucceeded},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "compile", StepKind: "task", StepID: 1, Status: events.StatusSucceeded},
	})

	_, page := get(t, server, "/p/demo/runs/tagged")

	task, image := strings.Index(page, ">compile<"), strings.Index(page, ">golang:1.23<")
	if task < 0 || image < task {
		t.Fatalf("want the image's get row after its step's own head:\n%s", page)
	}

	if !strings.Contains(page, shown) {
		t.Errorf("the run page does not say the digest the tag resolved to:\n%s", page)
	}

	if strings.Contains(page, "/resources/golang") {
		t.Errorf("the image's get links to a resource page no resource backs:\n%s", page)
	}
}
