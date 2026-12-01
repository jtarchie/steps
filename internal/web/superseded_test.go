package web

import (
	"context"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// A superseded run was replaced, not broken: the head says by what in a neutral note, names no step as where it failed, and the run list can filter for it.
func TestASupersededRunSaysWhatReplacedItAndNotWhereItFailed(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := context.Background()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-replaced", JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	const cause = `superseded by pr number="7": newer version {"number":"7","sha":"b2"}`

	appendEvents(t, pipeline.Store, "run-replaced", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "test", StepKind: "task", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "test", StepKind: "task", StepID: 1, Status: "aborted", Text: "context canceled"},
		{Type: events.TypeJobFinished, Status: events.StatusSuperseded, Text: cause},
	})

	err = pipeline.Store.FinishRun(ctx, "run-replaced", store.RunSuperseded)
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	_, body := get(t, server, "/p/demo/runs/run-replaced")

	if !strings.Contains(body, `<span class="st st-superseded">superseded</span>`) {
		t.Errorf("the run's status is not drawn superseded:\n%s", body)
	}

	if strings.Contains(body, "failed at") {
		t.Errorf("a superseded run names a step it failed at:\n%s", body)
	}

	if !strings.Contains(body, `<div class="errblock superseded">`+htmlQuoted(cause)+`</div>`) {
		t.Errorf("the cause is not in the neutral superseded note:\n%s", body)
	}

	assertStepsNotFailed(t, body)
	assertSupersededChip(t, server, pipeline)
}

func assertStepsNotFailed(t *testing.T, body string) {
	t.Helper()

	for _, drawn := range []string{`class="step failed`, `aria-label="failed"`, `class="err"`} {
		if strings.Contains(body, drawn) {
			t.Errorf("a step the superseding stopped is drawn as a failure (%s):\n%s", drawn, body)
		}
	}

	if !strings.Contains(body, `class="step superseded`) || !strings.Contains(body, `aria-label="superseded">»</span>`) {
		t.Errorf("the stopped step is not drawn superseded:\n%s", body)
	}
}

func assertSupersededChip(t *testing.T, server *Server, pipeline *Pipeline) {
	t.Helper()

	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-green", JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	err = pipeline.Store.FinishRun(ctx, "run-green", store.RunSucceeded)
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	_, list := get(t, server, "/p/demo/runs?status=superseded")

	if !strings.Contains(list, "run-replaced") || strings.Contains(list, "run-green") {
		t.Errorf("the superseded chip does not narrow the list to the superseded run:\n%s", list)
	}

	_, all := get(t, server, "/p/demo/runs")

	if !strings.Contains(all, "status=superseded") {
		t.Errorf("the runs page offers no superseded chip:\n%s", all)
	}
}

func htmlQuoted(text string) string {
	return strings.NewReplacer(`"`, "&#34;").Replace(text)
}
