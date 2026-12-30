package web

import (
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// A failed build's error is recorded on the step, on the get that started the build, and on the job.
func TestRunPageShowsANestedFailureOnce(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()
	reason := "exit status 1\nvfs.c is missing"

	seeded(t, pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-nested", JobName: "build", Workspace: t.TempDir()}))
	appendEvents(t, pipeline.Store, "run-nested", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepName: "repo", StepKind: "get", StepID: 1},
		{Type: events.TypeStepStarted, StepName: "deploy", StepKind: "put", StepID: 2, ParentStepID: 1},
		{Type: events.TypeStepFinished, StepName: "deploy", StepKind: "put", StepID: 2, ParentStepID: 1, Status: events.StatusFailed, Text: reason},
		{Type: events.TypeStepFinished, StepName: "repo", StepKind: "get", StepID: 1, Status: events.StatusFailed, Text: "step 0: " + reason},
		{Type: events.TypeJobFinished, StepIndex: -1, Status: events.StatusFailed, Text: "job: step 0: " + reason},
	})
	seeded(t, pipeline.Store.FinishRun(ctx, "run-nested", store.RunFailed))

	code, page := get(t, server, "/p/demo/runs/run-nested")
	if shown := strings.Count(page, "vfs.c is missing"); code != 200 || shown != 1 {
		t.Errorf("GET = %d with the reason shown %d times, want once:\n%s", code, shown, page)
	}
}
