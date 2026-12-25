package e2e

// The web UI, end to end: a real run through the whole stack (CLI → config →
// merkle → workspace → agent conversation → store), then the pages that read
// it back.
//
// It lives in the root package for the same reason every other e2e test does:
// only cli.Run spans the whole stack, and source.endpoint: is the sole
// injection point for a scripted model. What it adds over the pure web tests
// in internal/web is that nothing here is hand-fed — the events, the node
// results, and the agent transcript are all whatever an actual run produced.

import (
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/web"
)

// TestWebUIRendersARealAgentRun runs an agent pipeline against the fake
// provider, then asserts the UI shows what the run actually did: the steps in
// plan order, the agent's turns and tool calls beneath its step, and the
// verdict it reached.
func TestWebUIRendersARealAgentRun(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fake := newFakeLLM(t, happyPathScript()...)
	path := e2ePipeline(t, dir, fake.URL)

	mustRun(t, "run", path, "--job", "build")

	server, pipeline := webServerFor(t, path)

	// The board lists the job with its recorded outcome.
	code, board := webGet(t, server, "/p/"+pipeline.Slug)
	if code != http.StatusOK {
		t.Fatalf("jobs board = %d", code)
	}

	if !strings.Contains(board, "build") {
		t.Error("jobs board does not list the job that ran")
	}

	runs, err := pipeline.Store.ListRuns(t.Context(), "build", 10)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}

	if len(runs) == 0 {
		t.Fatal("the run recorded no history row")
	}

	run := runs[0]
	if run.Status != "succeeded" || run.FinishedAt.IsZero() {
		t.Errorf("recorded run = %+v, want succeeded with a finish time", run)
	}

	code, body := webGet(t, server, "/p/"+pipeline.Slug+"/runs/"+run.ID)
	if code != http.StatusOK {
		t.Fatalf("run transcript = %d: %s", code, body)
	}

	assertAgentTranscript(t, openedRows(t, server, body))
}

var deferredBody = regexp.MustCompile(`<div class="steplazy" hx-get="([^"]+)"[^>]*>[^<]*</div>`)

// openedRows is markup as a reader who opened every row has it: each deferred step body (#433) fetched into its placeholder.
func openedRows(t *testing.T, server *web.Server, markup string) string {
	t.Helper()

	return deferredBody.ReplaceAllStringFunc(markup, func(placeholder string) string {
		src := html.UnescapeString(deferredBody.FindStringSubmatch(placeholder)[1])

		code, body := webGet(t, server, src)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", src, code, body)
		}

		return body
	})
}

// assertAgentTranscript checks a run transcript carries the plan's steps and
// the agent's own conversation traffic — the two things the terminal only
// ever showed as it scrolled past.
func assertAgentTranscript(t *testing.T, body string) {
	t.Helper()

	for _, want := range []string{"repo", "prepare", "reviewer", "results"} {
		if !strings.Contains(body, `class="name">`+want+`</span>`) {
			t.Errorf("transcript missing step %q", want)
		}
	}

	for _, want := range []string{"read_file", "write_file", "verdict"} {
		if !strings.Contains(body, want) {
			t.Errorf("transcript missing agent tool call %q", want)
		}
	}

	if !strings.Contains(body, "approve") {
		t.Error("transcript does not show the verdict the agent reached")
	}
}

// TestWebUILiveStreamDrawsTheSameRunThePageDoes is the live path over data
// nothing here hand-fed: a real agent conversation, real tool-call payloads,
// real node results. The stream renders each changed step with the page's own
// template, so the property worth asserting end to end is that the two agree
// — for years they did not, and each divergence (the agent's answer, the
// "stopped early" badge, the worker, the node link) was found by a reader who
// had to reload.
func TestWebUILiveStreamDrawsTheSameRunThePageDoes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fake := newFakeLLM(t, happyPathScript()...)
	path := e2ePipeline(t, dir, fake.URL)

	mustRun(t, "run", path, "--job", "build")

	server, pipeline := webServerFor(t, path)

	runs, err := pipeline.Store.ListRuns(t.Context(), "build", 10)
	if err != nil || len(runs) == 0 {
		t.Fatalf("ListRuns: %v (%d runs)", err, len(runs))
	}

	run := runs[0]

	_, page := webGet(t, server, "/p/"+pipeline.Slug+"/runs/"+run.ID)

	// after=0: a reader whose page holds nothing yet, so the stream has to
	// draw the whole run — which is what makes the comparison total.
	code, raw := webGet(t, server, "/p/"+pipeline.Slug+"/runs/"+run.ID+"/events?after=0")
	if code != http.StatusOK {
		t.Fatalf("event stream = %d: %s", code, raw)
	}

	var markup []string

	for _, line := range strings.Split(raw, "\n") {
		if after, found := strings.CutPrefix(line, "data: "); found {
			markup = append(markup, after)
		}
	}

	stream := strings.Join(markup, "\n")

	// The transcript the page draws, drawn again by the stream: same steps,
	// same conversation, same verdict.
	assertAgentTranscript(t, openedRows(t, server, stream))

	// And the rows themselves are the page's, not a second rendering of them.
	for _, want := range []string{"reviewer", "prepare"} {
		anchor := `class="name">` + want + `</span>`

		at := strings.Index(page, anchor)
		if at < 0 {
			t.Fatalf("the page never draws %q", want)
		}

		row := page[strings.LastIndex(page[:at], `<div id="step-`):at]
		if !strings.Contains(strings.ReplaceAll(stream, ` hx-swap-oob="beforeend:#transcript"`, ""), row) {
			t.Errorf("the stream draws %q differently from the page:\npage: %s", want, row)
		}
	}

	// The stream closes rather than holding a socket open on a run that is
	// over, and it says how the run ended.
	if !strings.Contains(raw, "event: done") {
		t.Error("the stream never closes for a finished run")
	}
}

// TestWebUIShowsCachedStepsAsSkipped is the product's central mechanism seen
// through the UI: rerun the same pipeline and the second run's transcript
// must distinguish what it replayed from what it paid for.
func TestWebUIShowsCachedStepsAsSkipped(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	pipelinePath := filepath.Join(dir, "cached.yml")

	writeE2EPipeline(t, pipelinePath, `
jobs:
- name: build
  plan:
  - task: compile
    run: echo compiling
  - task: verify
    run: echo verifying
`)

	mustRun(t, "run", pipelinePath, "--job", "build")
	mustRun(t, "run", pipelinePath, "--job", "build")

	server, pipeline := webServerFor(t, pipelinePath)

	runs, err := pipeline.Store.ListRuns(t.Context(), "build", 10)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}

	if len(runs) != 2 {
		t.Fatalf("got %d runs, want 2", len(runs))
	}

	// runs is newest-first: the second invocation is the cached one.
	_, cached := webGet(t, server, "/p/"+pipeline.Slug+"/runs/"+runs[0].ID)
	if !strings.Contains(cached, "unchanged — replayed from cache") {
		t.Error("the rerun's transcript does not say its steps were replayed")
	}

	if !strings.Contains(cached, `class="step skipped`) {
		t.Error("the rerun's transcript does not render replayed steps as skipped")
	}

	_, first := webGet(t, server, "/p/"+pipeline.Slug+"/runs/"+runs[1].ID)
	if strings.Contains(first, "unchanged — replayed from cache") {
		t.Error("the first run's transcript claims it replayed steps it actually ran")
	}

	if !strings.Contains(first, `class="step passed`) {
		t.Error("the first run's transcript does not render its steps as executed")
	}
}

// TestWebUIFailedRunOpensWithTheError covers triage: a failed run must lead
// with what broke, and mark the failing step rather than leaving a reader to
// expand every step looking for it.
func TestWebUIFailedRunOpensWithTheError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	pipelinePath := filepath.Join(dir, "failing.yml")

	writeE2EPipeline(t, pipelinePath, `
jobs:
- name: build
  plan:
  - task: ok
    run: echo fine
  - task: boom
    run: exit 3
`)

	err := stepsRun(t, []string{"run", pipelinePath, "--job", "build"})
	if err == nil {
		t.Fatal("expected the failing pipeline to fail")
	}

	server, pipeline := webServerFor(t, pipelinePath)

	runs, listErr := pipeline.Store.ListRuns(t.Context(), "build", 10)
	if listErr != nil || len(runs) == 0 {
		t.Fatalf("ListRuns: %v (%d runs)", listErr, len(runs))
	}

	if runs[0].Status != "failed" {
		t.Errorf("recorded status = %q, want failed", runs[0].Status)
	}

	_, body := webGet(t, server, "/p/"+pipeline.Slug+"/runs/"+runs[0].ID)

	if !strings.Contains(body, `class="step failed`) {
		t.Error("failed run does not mark the failing step")
	}

	// The plan wraps a step's error and returns it as the job's, so the two are the same text; it is read on the step that raised it, once, because a red block above the strip repeating it pushed the transcript below the fold on the page a reader reaches while triaging.
	failing := strings.Index(body, `class="name">boom</span>`)
	errText := strings.Index(body, "exit status 3")

	if failing < 0 || errText < failing {
		t.Errorf("the failing step's error is not shown under the step (step at %d, error at %d)", failing, errText)
	}

	if strings.Count(body, "exit status 3") != 1 {
		t.Errorf("the failure text appears %d times, want once", strings.Count(body, "exit status 3"))
	}

	// The step that succeeded before it is still shown, so the run reads as a
	// sequence rather than as its failure alone.
	if !strings.Contains(body, `class="name">ok</span>`) {
		t.Error("failed run does not show the steps that ran before the failure")
	}
}

// webServerFor opens a read-only server over an already-run pipeline, the way
// `steps web --read-only` would.
func webServerFor(t *testing.T, pipelinePath string) (*web.Server, *web.Pipeline) {
	t.Helper()

	cfg, err := config.LoadConfig(pipelinePath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	st := openStoreFor(t, pipelinePath)

	pipeline := web.NewPipeline(cli.PipelineName(pipelinePath), pipelinePath, cfg, st, events.New(nil))

	server, err := web.New([]*web.Pipeline{pipeline}, nil)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	return server, pipeline
}

// webGet performs a GET against the server and returns status and body.
func webGet(t *testing.T, server *web.Server, target string) (int, string) {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	return rec.Code, rec.Body.String()
}

// writeE2EPipeline writes a pipeline fixture.
func writeE2EPipeline(t *testing.T, path, body string) {
	t.Helper()

	err := os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// turnBlock is one transcript turn's markup: from its opening div to the next turn's.
func turnBlock(t *testing.T, page, role string) string {
	t.Helper()

	start := strings.Index(page, `<div class="turn `+role)
	if start < 0 {
		t.Fatalf("the run page draws no %s turn", role)
	}

	end := strings.Index(page[start+1:], `<div class="turn `)
	if end < 0 {
		return page[start:]
	}

	return page[start : start+1+end]
}

// TestARealAgentRunFoldsItsPromptsToOneLine: an agent's system and opening prompts are the same on every run of a job, so the page shows each as one line that opens in place, and what the agent DID is on the reader's first screen instead of a screen below them.
func TestARealAgentRunFoldsItsPromptsToOneLine(t *testing.T) {
	t.Parallel()

	fake := newFakeLLM(t, happyPathScript()...)
	path := e2ePipeline(t, t.TempDir(), fake.URL)

	mustRun(t, "run", path, "--job", "build")

	server, pipeline := webServerFor(t, path)

	runs, err := pipeline.Store.ListRuns(t.Context(), "build", 1)
	if err != nil || len(runs) == 0 {
		t.Fatalf("ListRuns = %v, %v", runs, err)
	}

	_, page := webGet(t, server, "/p/"+pipeline.Slug+"/runs/"+runs[0].ID)
	page = openedRows(t, server, page)

	for _, role := range []string{"system", "user"} {
		block := turnBlock(t, page, role)
		if !strings.Contains(block, `<details class="jsonbox msg"`) || !strings.Contains(block, `<span class="msgfirst">`) {
			t.Errorf("the %s prompt is not folded to one line:\n%s", role, block)
		}
	}
}
