package web

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// One run with every section the page can point at, so the seam between the head and the body is the thing under test.
func startAuditedRun(t *testing.T, pipeline *Pipeline, runID string) {
	t.Helper()

	ctx := context.Background()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: runID, JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, runID, []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "review", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "review", StepKind: "agent", StepID: 1, Status: "succeeded"},
	})

	hash := strings.Repeat("b", 64)
	mustRecordResult(t, pipeline, hash, map[string]any{"response": "fine"})

	cost := 1.2

	err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
		RunID: runID, StepIndex: 0, StepName: "review", JobName: "build",
		NodeHash: hash, ModelReq: "opus", Total: 412_000, Cached: 250_000, CostUSD: &cost, FinishReason: "end_turn",
	})
	if err != nil {
		t.Fatalf("RecordAgentUsage: %v", err)
	}

	err = pipeline.Store.RecordPlacement(ctx, store.Placement{
		RunID: runID, StepIndex: 0, StepName: "review", JobName: "build",
		NodeHash: hash, Slot: hash, Tag: "gpu", Address: "ssh://jt@box", GOOS: "linux", GOARCH: "arm64",
		Workdir: "/var/tmp/steps/work",
	})
	if err != nil {
		t.Fatalf("RecordPlacement: %v", err)
	}

	err = pipeline.Store.FinishRun(ctx, runID, "succeeded")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
}

var inPageLink = regexp.MustCompile(`href="#([^"]+)"`)

// What a step spent and where it ran are facts about that step, so they are read on its row: a table below the transcript made the reader find the step twice. Every in-page link still names an id the page draws, and the head keeps the run's total, which is a question about the run.
func TestAStepCarriesWhatItSpentAndWhereItRan(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	startAuditedRun(t, pipeline, "run-audited")

	code, body := get(t, server, "/p/demo/runs/run-audited")
	body = openBodies(t, server, body)
	if code != http.StatusOK {
		t.Fatalf("run page = %d", code)
	}

	for _, match := range inPageLink.FindAllStringSubmatch(body, -1) {
		if !strings.Contains(body, `id="`+match[1]+`"`) {
			t.Errorf("the page links #%s and draws no such id", match[1])
		}
	}

	_, transcript, found := strings.Cut(body, `id="transcript"`)
	transcript, _, _ = strings.Cut(transcript, `id="run-empty"`)

	if !found {
		t.Fatalf("no transcript:\n%s", body)
	}

	for _, said := range []string{"opus", "250,000 cached (60%)", FormatUSD(1.2), "end_turn", "ssh://jt@box", "linux/arm64"} {
		if !strings.Contains(transcript, said) {
			t.Errorf("the step row does not say %q:\n%s", said, transcript)
		}
	}

	for _, gone := range []string{`id="spend"`, `id="machines"`, `href="#spend"`, `href="#machines"`} {
		if strings.Contains(body, gone) {
			t.Errorf("the page still carries %s", gone)
		}
	}

	if !strings.Contains(body, `spend 412k tokens · 60% cached · $1.20`) {
		t.Errorf("the head does not total the run's spend:\n%s", body)
	}
}

// One figure on the row itself: tokens, cache share and price on every row of a matrix was a wall of numbers, and the price is the one a reader scans for. The rest is the step's own spend line, one fold in.
func TestAStepsRowCarriesOneSpendFigure(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	startAuditedRun(t, pipeline, "run-onefigure")

	_, body := get(t, server, "/p/demo/runs/run-onefigure")

	_, head, found := strings.Cut(body, `class="headmeta"`)
	head, _, _ = strings.Cut(head, `class="dur"`)

	if !found || !strings.Contains(head, FormatUSD(1.2)) || strings.Contains(head, "cached<") || strings.Contains(head, "tokens<") {
		t.Errorf("the row's head should carry the price and nothing else of the spend:\n%s", head)
	}
}

// The first line answers what happened and where; the second says what it ran against and what it cost. A reader triaging reads the first and stops, so nothing from the second may be on it.
func TestTheHeadReadsOutcomeThenProvenance(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := context.Background()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-lines", JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-lines", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "boom", StepKind: "task", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "boom", StepKind: "task", StepID: 1, Status: "failed", Text: "exit 1"},
		{Type: events.TypeJobFinished, Status: "failed", Text: "step 1 (task boom): exit 1"},
	})

	err = pipeline.Store.FinishRun(ctx, "run-lines", "failed")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	_, body := get(t, server, "/p/demo/runs/run-lines")

	lines := regexp.MustCompile(`(?s)<p class="metaline[^"]*">(.*?)</p>`).FindAllStringSubmatch(body, -1)
	if len(lines) != 2 {
		t.Fatalf("the head has %d metalines, want outcome then provenance:\n%s", len(lines), body)
	}

	outcome, provenance := lines[0][1], lines[1][1]

	if !strings.Contains(outcome, "failed at") || strings.Contains(outcome, "/tmp/ws") {
		t.Errorf("the outcome line is not outcome only:\n%s", outcome)
	}

	if !strings.Contains(provenance, "/tmp/ws") || strings.Contains(provenance, "failed at") {
		t.Errorf("the provenance line is not provenance only:\n%s", provenance)
	}
}

// A container holding every agent the run had would repeat the head's spend to the token, so it says only its rollup; the step inside still says its own.
func TestAContainerHoldingTheWholeSpendDoesNotRepeatTheHead(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := context.Background()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-whole", JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	hash := strings.Repeat("c", 64)

	appendEvents(t, pipeline.Store, "run-whole", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "outer", StepKind: "do", StepID: 1},
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "review", StepKind: "agent", StepID: 2, ParentStepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "review", StepKind: "agent", StepID: 2, ParentStepID: 1, Status: "succeeded", Hash: hash},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "outer", StepKind: "do", StepID: 1, Status: "succeeded"},
	})

	mustRecordResult(t, pipeline, hash, map[string]any{"response": "fine"})

	err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
		RunID: "run-whole", StepName: "review", JobName: "build", NodeHash: hash, ModelReq: "opus", Total: 777_000,
	})
	if err != nil {
		t.Fatalf("RecordAgentUsage: %v", err)
	}

	err = pipeline.Store.FinishRun(ctx, "run-whole", "succeeded")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	_, body := get(t, server, "/p/demo/runs/run-whole")

	if got := strings.Count(body, "777k tokens"); got != 2 {
		t.Errorf("777k tokens is said %d times, want twice (the head and the agent's row):\n%s", got, body)
	}
}
