package web

// A finished agent the page draws closed is drawn as its head and a placeholder, and its body loads when the row is opened (#433): a 215-agent audit's page was 24 MB of rows nobody had opened.

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

var lazyBody = regexp.MustCompile(`<div class="steplazy" hx-get="([^"]+)"[^>]*>[^<]*</div>`)

// openBodies is markup with every deferred body loaded, as a reader opening every row sees it.
func openBodies(t *testing.T, server *Server, markup string) string {
	t.Helper()

	return lazyBody.ReplaceAllStringFunc(markup, func(placeholder string) string {
		src := html.UnescapeString(lazyBody.FindStringSubmatch(placeholder)[1])

		code, body := getHX(t, server, src)
		if code != http.StatusOK {
			t.Errorf("GET %s = %d, want the body:\n%s", src, code, body)
		}

		return body
	})
}

// stepBody is one row's body, as opening it fetches it.
func stepBody(t *testing.T, server *Server, pipeline, run, anchor string) string {
	t.Helper()

	path := stepBodyURL(pipeline, run, anchor)

	code, body := getHX(t, server, path)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d, want the body:\n%s", path, code, body)
	}

	return body
}

// passedAgent is an agent that called a tool, answered and passed, as rows for appendEvents.
func passedAgent(id int64, name string, marker string) []store.RunEventRow {
	return []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: int(id), StepName: name, StepKind: "agent", StepID: id},
		{Type: events.TypeAgentText, StepIndex: int(id), StepName: name, StepID: id, Text: "Reading " + marker},
		{Type: events.TypeAgentCall, StepIndex: int(id), StepName: name, StepID: id, Name: "read_file", Detail: `{"path":"main.go"}`},
		{Type: events.TypeAgentResult, StepIndex: int(id), StepName: name, StepID: id, Name: "read_file", Detail: bulkyResult},
		{Type: events.TypeAgentText, StepIndex: int(id), StepName: name, StepID: id, Text: "Done with " + marker},
		{Type: events.TypeStepFinished, StepIndex: int(id), StepName: name, StepKind: "agent", StepID: id, Status: "succeeded"},
	}
}

func recordRun(t *testing.T, st store.Store, runID, status string, rows []store.RunEventRow) {
	t.Helper()

	err := st.StartRun(t.Context(), store.NewRun{ID: runID, JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, st, runID, rows)

	if status != "" {
		err = st.FinishRun(t.Context(), runID, store.RunStatus(status))
		if err != nil {
			t.Fatalf("FinishRun: %v", err)
		}
	}
}

// TestAPassedAgentsBodyLoadsWhenOpened: the page carries the row and a placeholder, and the placeholder's URL serves the conversation.
func TestAPassedAgentsBodyLoadsWhenOpened(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	recordRun(t, pipeline.Store, "run-lazy", "succeeded", passedAgent(1, "review", "LAZY-MARKER"))

	_, page := get(t, server, "/p/demo/runs/run-lazy")

	if !strings.Contains(page, `id="step-1-review_head"`) {
		t.Fatalf("the page does not draw the agent's row:\n%s", page)
	}

	if strings.Contains(page, "LAZY-MARKER") || strings.Contains(page, "read_file") {
		t.Errorf("the page draws a closed, passed agent's conversation:\n%s", page)
	}

	placeholders := lazyBody.FindAllStringSubmatch(page, -1)
	if len(placeholders) != 1 || !strings.Contains(placeholders[0][0], `aria-busy="true"`) || !strings.Contains(placeholders[0][0], `hx-trigger="intersect"`) {
		t.Fatalf("the page carries %d placeholders, want one that loads on sight: %v", len(placeholders), placeholders)
	}

	opened := openBodies(t, server, page)
	for _, want := range []string{"Reading LAZY-MARKER", "read_file", "Done with LAZY-MARKER"} {
		if !strings.Contains(opened, want) {
			t.Errorf("opening the row does not show %q", want)
		}
	}
}

// TestPageBytesDoNotGrowWithAPassedAgentsTurns asserts the curve, not a byte count: doubling a closed agent's turns must not move the page.
func TestPageBytesDoNotGrowWithAPassedAgentsTurns(t *testing.T) {
	t.Parallel()

	pageWith := func(turns int) int {
		server, pipeline := testPipeline(t)

		rows := make([]store.RunEventRow, 0, 2+2*turns)
		rows = append(rows, store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 0, StepName: "review", StepKind: "agent", StepID: 1})
		for i := range turns {
			rows = append(rows,
				store.RunEventRow{Type: events.TypeAgentCall, StepIndex: 0, StepName: "review", StepID: 1, Name: "read_file", Detail: fmt.Sprintf(`{"path":"file-%d.go"}`, i)},
				store.RunEventRow{Type: events.TypeAgentResult, StepIndex: 0, StepName: "review", StepID: 1, Name: "read_file", Detail: bulkyResult},
			)
		}

		rows = append(rows, store.RunEventRow{Type: events.TypeStepFinished, StepIndex: 0, StepName: "review", StepKind: "agent", StepID: 1, Status: "succeeded"})
		recordRun(t, pipeline.Store, "run-bytes", "succeeded", rows)

		_, page := get(t, server, "/p/demo/runs/run-bytes")

		return len(page)
	}

	small, large := pageWith(50), pageWith(100)
	if ratio := float64(large) / float64(small); ratio > 1.05 {
		t.Errorf("doubling a closed agent's turns grew the page %.2fx (%d → %d bytes), want flat", ratio, small, large)
	}
}

// TestOpenAgentsStillDrawInline: what the page draws open, and what the stream appends into, keeps its body; so does a run recorded before step ids, whose anchors can repeat.
func TestOpenAgentsStillDrawInline(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, status string
		rows         []store.RunEventRow
	}{
		{"failed", "failed", []store.RunEventRow{
			{Type: events.TypeStepStarted, StepIndex: 0, StepName: "review", StepKind: "agent", StepID: 1},
			{Type: events.TypeAgentText, StepIndex: 0, StepName: "review", StepID: 1, Text: "INLINE-MARKER"},
			{Type: events.TypeStepFinished, StepIndex: 0, StepName: "review", StepKind: "agent", StepID: 1, Status: "failed", Text: "boom"},
		}},
		{"unreported", "failed", []store.RunEventRow{
			{Type: events.TypeStepStarted, StepIndex: 0, StepName: "review", StepKind: "agent", StepID: 1},
			{Type: events.TypeAgentText, StepIndex: 0, StepName: "review", StepID: 1, Text: "INLINE-MARKER"},
		}},
		{"running with turns", "", []store.RunEventRow{
			{Type: events.TypeStepStarted, StepIndex: 0, StepName: "review", StepKind: "agent", StepID: 1},
			{Type: events.TypeAgentText, StepIndex: 0, StepName: "review", StepID: 1, Text: "INLINE-MARKER"},
		}},
		{"running with no turns", "", []store.RunEventRow{
			{Type: events.TypeStepStarted, StepIndex: 0, StepName: "review", StepKind: "agent", StepID: 1},
			{Type: events.TypeStepNote, StepIndex: 0, StepName: "review", StepID: 1, Text: "INLINE-MARKER"},
		}},
		{"no step ids", "succeeded", []store.RunEventRow{
			{Type: events.TypeStepStarted, StepIndex: 0, StepName: "review", StepKind: "agent"},
			{Type: events.TypeAgentText, StepIndex: 0, StepName: "review", Text: "INLINE-MARKER"},
			{Type: events.TypeStepFinished, StepIndex: 0, StepName: "review", StepKind: "agent", Status: "succeeded"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server, pipeline := testPipeline(t)
			recordRun(t, pipeline.Store, "run-inline", tc.status, tc.rows)

			_, page := get(t, server, "/p/demo/runs/run-inline")
			if strings.Contains(page, `class="steplazy"`) {
				t.Errorf("the page defers a body it must draw:\n%s", page)
			}

			if !strings.Contains(page, "INLINE-MARKER") {
				t.Errorf("the page does not draw the body inline:\n%s", page)
			}
		})
	}
}

// TestStepBodyRouteDrawsWhatTheRowWould: for a row the page draws inline, the route answers exactly what is inside its body, so the two cannot drift.
func TestStepBodyRouteDrawsWhatTheRowWould(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	rows := passedAgent(1, "review", "SAME-MARKER")
	rows[len(rows)-1].Status = "failed"
	rows[len(rows)-1].Text = "the agent gave up"
	recordRun(t, pipeline.Store, "run-same-body", "failed", rows)

	_, page := get(t, server, "/p/demo/runs/run-same-body")
	inline := elementAt(t, page, `id="step-1-review_body"`)
	inline = strings.TrimSuffix(inline[strings.Index(inline, ">")+1:], "</div>")

	if body := stepBody(t, server, "demo", "run-same-body", "step-1-review"); body != inline {
		t.Errorf("the route does not draw what the row does.\nroute:\n%s\n\nrow:\n%s", body, inline)
	}
}

// eventsSpy records whether a request reached the run's events, by the read a fold starts with.
type eventsSpy struct {
	store.Store

	reads   atomic.Int64
	failing atomic.Bool
}

var errAlwaysLocked = errors.New("database is locked")

func (s *eventsSpy) RunStepEvents(ctx context.Context, runID string, afterSeq int64, limit int) ([]store.RunEventRow, error) {
	s.reads.Add(1)

	if s.failing.Load() {
		return nil, errAlwaysLocked
	}

	return s.Store.RunStepEvents(ctx, runID, afterSeq, limit) //nolint:wrapcheck // a test passthrough
}

// spiedServer is testPipeline's server over a store that counts event reads.
func spiedServer(t *testing.T) (*Server, *Pipeline, *eventsSpy) {
	t.Helper()

	_, inner := testPipeline(t)
	spy := &eventsSpy{Store: inner.Store}
	pipeline := NewPipeline("demo", inner.Path(), inner.Config(), spy, events.New(nil))

	server, err := New([]*Pipeline{pipeline}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return server, pipeline, spy
}

// TestStepBodyRouteRefuses: the route answers a step of this run with a body and nothing else, each refusal as a line the placeholder can take, and a junk anchor costs no read of the run.
func TestStepBodyRouteRefuses(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "alpha", "beta")
	alpha, beta := pipelines[0], pipelines[1]

	recordRun(t, alpha.Store, "run-a", "succeeded", append(passedAgent(1, "review", "A"),
		store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 2, StepName: "quiet", StepKind: "task", StepID: 2},
		store.RunEventRow{Type: events.TypeStepFinished, StepIndex: 2, StepName: "quiet", StepKind: "task", StepID: 2, Status: "succeeded"},
	))
	recordRun(t, beta.Store, "run-b", "succeeded", passedAgent(1, "review", "B"))
	recordRun(t, alpha.Store, "run-old", "succeeded", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 1, StepName: "review", StepKind: "agent"},
		{Type: events.TypeAgentText, StepIndex: 1, StepName: "review", Text: "OLD"},
		{Type: events.TypeStepFinished, StepIndex: 1, StepName: "review", StepKind: "agent", Status: "succeeded"},
	})

	if code, _ := getHX(t, server, "/p/alpha/runs/run-a/steps/step-1-review"); code != http.StatusOK {
		t.Fatalf("a step of this run = %d, want 200", code)
	}

	for _, tc := range []struct{ what, path string }{
		{"another pipeline's run", "/p/alpha/runs/run-b/steps/step-1-review"},
		{"an unknown pipeline", "/p/nope/runs/run-a/steps/step-1-review"},
		{"an unknown run", "/p/alpha/runs/run-z/steps/step-1-review"},
		{"an unknown anchor", "/p/alpha/runs/run-a/steps/step-9-review"},
		{"an anchor with the wrong name", "/p/alpha/runs/run-a/steps/step-1-other"},
		{"a step with no body", "/p/alpha/runs/run-a/steps/step-2-quiet"},
		{"a step recorded before step ids, whose anchor can repeat", "/p/alpha/runs/run-old/steps/step-1-review"},
		{"not an anchor", "/p/alpha/runs/run-a/steps/x"},
		{"a zero id", "/p/alpha/runs/run-a/steps/step-0-review"},
		{"upper case", "/p/alpha/runs/run-a/steps/step-1-REVIEW"},
		{"an escaped slash", "/p/alpha/runs/run-a/steps/step-1-a%2F.."},
		{"markup", "/p/alpha/runs/run-a/steps/step-1-%3Cscript%3E"},
		{"very long", "/p/alpha/runs/run-a/steps/step-1-" + strings.Repeat("a", 5000)},
	} {
		code, body := getHX(t, server, tc.path)
		if code != http.StatusNotFound {
			t.Errorf("%s: GET %s = %d, want 404", tc.what, tc.path, code)
		}

		for _, page := range []string{"<html", "<script", "statusline", "hx-get"} {
			if strings.Contains(body, page) {
				t.Errorf("%s: the 404 carries %s, not a line for the placeholder:\n%s", tc.what, page, body)
			}
		}
	}
}

// TestAJunkAnchorReadsNothing: any viewer can send URLs as fast as they like, and a whole-run fold is the expensive thing this route does, so an anchor no step could have is refused before the run is read.
func TestAJunkAnchorReadsNothing(t *testing.T) {
	t.Parallel()

	server, pipeline, spy := spiedServer(t)
	recordRun(t, pipeline.Store, "run-spied", "succeeded", passedAgent(1, "review", "S"))

	for _, anchor := range []string{"x", "step-0-review", "step-1-REVIEW", "step-1-" + strings.Repeat("a", 5000)} {
		before := spy.reads.Load()

		code, _ := getHX(t, server, "/p/demo/runs/run-spied/steps/"+anchor)
		if code != http.StatusNotFound {
			t.Errorf("anchor %.40q = %d, want 404", anchor, code)
		}

		if spy.reads.Load() != before {
			t.Errorf("anchor %.40q read the run's events before refusing it", anchor)
		}
	}

	// The control: a well-formed anchor does read, or the loop above proves nothing.
	before := spy.reads.Load()
	stepBody(t, server, "demo", "run-spied", "step-1-review")

	if spy.reads.Load() == before {
		t.Error("a well-formed anchor did not read the run; the spy is not on the route's path")
	}
}

// TestStepBodyRouteServerErrorIsARetry: a failure that may pass swaps in a stub that asks again when clicked and never on sight; a refusal swaps in a line, which asks nothing.
func TestStepBodyRouteServerErrorIsARetry(t *testing.T) {
	t.Parallel()

	server, pipeline, spy := spiedServer(t)
	recordRun(t, pipeline.Store, "run-broken", "succeeded", passedAgent(1, "review", "R"))

	spy.failing.Store(true)

	code, body := getHX(t, server, "/p/demo/runs/run-broken/steps/step-1-review")
	if code != http.StatusInternalServerError {
		t.Fatalf("a failed read = %d, want 500", code)
	}

	for _, want := range []string{`class="steplazy"`, `<button type="button"`, `hx-get="/p/demo/runs/run-broken/steps/step-1-review"`, `hx-trigger="click"`, `hx-target="closest .steplazy"`, "Try again"} {
		if !strings.Contains(body, want) {
			t.Errorf("the 500 does not carry %s:\n%s", want, body)
		}
	}

	for _, refuse := range []string{"intersect", "database is locked", "<html", "statusline"} {
		if strings.Contains(body, refuse) {
			t.Errorf("the 500 carries %q:\n%s", refuse, body)
		}
	}

	_, gone := getHX(t, server, "/p/demo/runs/run-gone/steps/step-1-review")
	if strings.Contains(gone, "hx-") || strings.Contains(gone, "<") {
		t.Errorf("a 404 asks again, or is markup:\n%s", gone)
	}
}

// TestStepBodyRouteEscapesThePipelineName: a # in the pipeline's name must not end the placeholder's path early, nor the retry's.
func TestStepBodyRouteEscapesThePipelineName(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "rev#2")
	recordRun(t, pipelines[0].Store, "run-escaped", "succeeded", passedAgent(1, "review", "ESCAPED-MARKER"))

	_, page := get(t, server, "/p/rev%232/runs/run-escaped")

	found := lazyBody.FindStringSubmatch(page)
	if found == nil {
		t.Fatalf("no placeholder:\n%s", page)
	}

	// A browser splits the URL before it asks; httptest does not.
	src, err := url.Parse(html.UnescapeString(found[1]))
	if err != nil || src.Fragment != "" || src.RawQuery != "" {
		t.Fatalf("a browser reads %q as path %q (%v)", found[1], src.Path, err)
	}

	if _, body := getHX(t, server, src.EscapedPath()); !strings.Contains(body, "Done with ESCAPED-MARKER") {
		t.Errorf("the placeholder's URL does not reach the body:\n%s", body)
	}
}

// TestBodyFoldsShareOneFold: e on a big run asks for every visible body at once, and they wait on one fold rather than each starting their own.
func TestBodyFoldsShareOneFold(t *testing.T) {
	t.Parallel()

	gate := newBodyFolds(2)
	release := make(chan struct{})

	var folds atomic.Int64

	fold := func() (runView, error) { //nolint:unparam // the gate's signature
		folds.Add(1)
		<-release

		return runView{ComparedTo: "shared"}, nil
	}

	const readers = 8

	var wg sync.WaitGroup

	results := make(chan string, readers)

	for range readers {
		wg.Go(func() {
			view, err := gate.view(t.Context(), "demo\x00run", fold)
			if err != nil {
				t.Errorf("view: %v", err)
			}

			results <- view.ComparedTo
		})
	}

	waitFor(t, func() bool { return waitersOf(gate, "demo\x00run") == readers-1 })
	close(release)
	wg.Wait()
	close(results)

	if n := folds.Load(); n != 1 {
		t.Errorf("%d readers of one run folded it %d times, want once", readers, n)
	}

	for got := range results {
		if got != "shared" {
			t.Errorf("a reader got %q, not the shared fold", got)
		}
	}
}

// waitersOf is how many readers wait on the fold in flight for key, -1 for none in flight.
func waitersOf(gate *bodyFolds, key string) int {
	gate.mu.Lock()
	defer gate.mu.Unlock()

	if running, ok := gate.inflight[key]; ok {
		return running.waiters
	}

	return -1
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(streamHangBound)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("the condition never held")
		}

		time.Sleep(time.Millisecond)
	}
}

// TestBodyFoldsBoundsConcurrentFolds: folds of different runs share nothing, so the bound is what keeps a burst from holding every transcript in memory at once.
func TestBodyFoldsBoundsConcurrentFolds(t *testing.T) {
	t.Parallel()

	gate := newBodyFolds(1)

	var running, most atomic.Int64

	fold := func() (runView, error) { //nolint:unparam // the gate's signature
		now := running.Add(1)
		for {
			seen := most.Load()
			if now <= seen || most.CompareAndSwap(seen, now) {
				break
			}
		}

		time.Sleep(20 * time.Millisecond)
		running.Add(-1)

		return runView{}, nil
	}

	var wg sync.WaitGroup

	for i := range 4 {
		wg.Go(func() {
			_, err := gate.view(t.Context(), fmt.Sprintf("demo\x00run-%d", i), fold)
			if err != nil {
				t.Errorf("view: %v", err)
			}
		})
	}

	wg.Wait()

	if n := most.Load(); n != 1 {
		t.Errorf("%d folds ran at once under a bound of 1", n)
	}
}

// TestBodyFoldsSurvivesALeaderCancelled: the reader whose request started the fold navigates away; a reader still waiting gets a view, not that reader's cancellation.
func TestBodyFoldsSurvivesALeaderCancelled(t *testing.T) {
	t.Parallel()

	gate := newBodyFolds(2)
	leaderCtx, leave := context.WithCancel(t.Context())
	started := make(chan struct{})

	leaderDone := make(chan error, 1)

	go func() {
		_, err := gate.view(leaderCtx, "k", func() (runView, error) {
			close(started)
			<-leaderCtx.Done()

			return runView{}, leaderCtx.Err()
		})
		leaderDone <- err
	}()

	<-started

	waiterDone := make(chan runView, 1)

	go func() {
		view, err := gate.view(t.Context(), "k", func() (runView, error) { return runView{ComparedTo: "refolded"}, nil })
		if err != nil {
			t.Errorf("the waiter inherited an error: %v", err)
		}

		waiterDone <- view
	}()

	// The waiter must be waiting on the leader's fold before it is abandoned, or this tests nothing.
	waitFor(t, func() bool { return waitersOf(gate, "k") == 1 })
	leave()

	err := <-leaderDone
	if !errors.Is(err, context.Canceled) {
		t.Errorf("the leader got %v, want its own cancellation", err)
	}

	if view := <-waiterDone; view.ComparedTo != "refolded" {
		t.Errorf("the waiter got %q, want a fold of its own", view.ComparedTo)
	}
}

// TestBodyFoldsShareAnError: a fold that failed for a reason other than its reader leaving fails every reader who waited on it, rather than each trying again at once.
func TestBodyFoldsShareAnError(t *testing.T) {
	t.Parallel()

	gate := newBodyFolds(2)
	release := make(chan struct{})

	var folds atomic.Int64

	fold := func() (runView, error) { //nolint:unparam // the gate's signature
		folds.Add(1)
		<-release

		return runView{}, errors.New("locked")
	}

	errs := make(chan error, 2)

	for range 2 {
		go func() {
			_, err := gate.view(t.Context(), "k", fold)
			errs <- err
		}()
	}

	waitFor(t, func() bool { return waitersOf(gate, "k") == 1 })
	close(release)

	for range 2 {
		err := <-errs
		if err == nil {
			t.Error("a reader of a failed fold got no error")
		}
	}

	if n := folds.Load(); n != 1 {
		t.Errorf("a failed fold was run %d times, want once", n)
	}
}

// TestStepBodyRouteSharesAFoldAcrossRequests crosses the seam: concurrent requests for two bodies of one run, through the handler, read the run's events once.
func TestStepBodyRouteSharesAFoldAcrossRequests(t *testing.T) {
	t.Parallel()

	server, pipeline, spy := spiedServer(t)
	recordRun(t, pipeline.Store, "run-shared", "succeeded", append(passedAgent(1, "one", "1"), passedAgent(2, "two", "2")...))

	server.bodyFolds = newBodyFolds(1)
	// Holding the only slot keeps the first request's fold from starting, so the second finds it in flight.
	server.bodyFolds.slots <- struct{}{}

	var wg sync.WaitGroup

	const anchor = "step-1-one"

	for range 2 {
		wg.Go(func() {
			code, body := getHX(t, server, "/p/demo/runs/run-shared/steps/"+anchor)
			if code != http.StatusOK {
				t.Errorf("%s = %d:\n%s", anchor, code, body)
			}
		})
	}

	waitFor(t, func() bool { return waitersOf(server.bodyFolds, "demo\x00run-shared\x00"+anchor) == 1 })
	<-server.bodyFolds.slots
	wg.Wait()

	// One fold of a run this short reads its events in one batch.
	if n := spy.reads.Load(); n != 1 {
		t.Errorf("two requests for one body read the run's events %d times, want one fold's read", n)
	}
}

// TestStreamNeverAppendsIntoADeferredBody: once an agent's row is drawn with a placeholder, nothing the stream sends may append turns into that body, which no longer holds any.
func TestStreamNeverAppendsIntoADeferredBody(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	server.liveBatch = 1
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-defer", JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-defer", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "block", StepKind: "do", StepID: 1},
		{Type: events.TypeStepStarted, StepIndex: 1, StepName: "review", StepKind: "agent", StepID: 2, ParentStepID: 1},
		{Type: events.TypeAgentText, StepIndex: 1, StepName: "review", StepID: 2, ParentStepID: 1, Text: "first"},
	})

	_, page := get(t, server, "/p/demo/runs/run-defer")
	after := regexp.MustCompile(`/events\?after=(\d+)"`).FindStringSubmatch(page)

	if after == nil || strings.Contains(page, `class="steplazy"`) {
		t.Fatalf("a running agent's page is drawn deferred, or names no sequence:\n%s", page)
	}

	appendEvents(t, pipeline.Store, "run-defer", []store.RunEventRow{
		{Type: events.TypeAgentText, StepIndex: 1, StepName: "review", StepID: 2, ParentStepID: 1, Text: "second"},
		{Type: events.TypeStepFinished, StepIndex: 1, StepName: "review", StepKind: "agent", StepID: 2, ParentStepID: 1, Status: "succeeded"},
		{Type: events.TypeAgentText, StepIndex: 1, StepName: "review", StepID: 2, ParentStepID: 1, Text: "late"},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "block", StepKind: "do", StepID: 1, Status: "succeeded"},
	})

	err = pipeline.Store.FinishRun(ctx, "run-defer", "succeeded")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	stream := sseHTML(streamOf(t, server, "/p/demo/runs/run-defer/events?after="+after[1]))

	deferred := strings.Index(stream, `class="steplazy"`)
	if deferred < 0 {
		t.Fatalf("the stream never draws the finished agent deferred:\n%s", stream)
	}

	if strings.Contains(stream[deferred:], `beforeend:#step-2-review_body`) {
		t.Errorf("the stream appends into a body it drew deferred:\n%s", stream)
	}

	if !strings.Contains(stream[:deferred], `beforeend:#step-2-review_body`) {
		t.Errorf("the stream did not append the running agent's turn, so this proves nothing:\n%s", stream)
	}
}

// accessHidden is a signed-in server whose demo pipeline hides itself from its one user.
func accessHidden(t *testing.T) (*Server, string) {
	t.Helper()

	roles, err := CompileRoles([]string{`admin=false`, `viewer=true`})
	if err != nil {
		t.Fatal(err)
	}

	server, pipeline, _, _ := liveRunServer(t, WithRoles(roles))
	recordRun(t, pipeline.Store, "run-hidden", "succeeded", passedAgent(1, "review", "HIDDEN"))

	return server, tokenOf(server, "alex")
}

// TestStepBodyRouteAnswersAHiddenPipelineAsUnknown: the route sits behind the same door as the page, which answers a pipeline its rules hide from someone as a name nobody set.
func TestStepBodyRouteAnswersAHiddenPipelineAsUnknown(t *testing.T) {
	t.Parallel()

	server, token := accessHidden(t)

	ask := func() (int, string) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/p/demo/runs/run-hidden/steps/step-1-review", nil)
		req.Header.Set("HX-Request", "true")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})

		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)

		return rec.Code, rec.Body.String()
	}

	if code, body := ask(); code != http.StatusOK || !strings.Contains(body, "Done with HIDDEN") {
		t.Fatalf("the control: a viewer's request = %d:\n%s", code, body)
	}

	pipeline := server.Lookup("demo")
	narrowed := *pipeline.Config()
	narrowed.Access = &config.Access{Viewer: `ID == "somebody else"`}
	pipeline.SetConfig(&narrowed)

	code, body := ask()
	if code != http.StatusNotFound || strings.Contains(body, "HIDDEN") || strings.Contains(body, "<html") {
		t.Errorf("a hidden pipeline's step body = %d, want a bare 404:\n%s", code, body)
	}
}

// TestBodyFoldsLetAReaderLeave: a reader who navigates away stops waiting, whether on another reader's fold or for a slot, and costs nothing the readers still there need.
func TestBodyFoldsLetAReaderLeave(t *testing.T) {
	t.Parallel()

	gate := newBodyFolds(1)
	release := make(chan struct{})
	led := make(chan runView, 1)

	go func() {
		view, _ := gate.view(t.Context(), "k", func() (runView, error) {
			<-release

			return runView{ComparedTo: "led"}, nil
		})
		led <- view
	}()

	waitFor(t, func() bool { return waitersOf(gate, "k") == 0 })

	waiting, leave := context.WithCancel(t.Context())
	left := make(chan error, 1)

	go func() {
		_, err := gate.view(waiting, "k", func() (runView, error) { return runView{}, nil })
		left <- err
	}()

	waitFor(t, func() bool { return waitersOf(gate, "k") == 1 })
	leave()

	var err error

	select {
	case err = <-left:
	case <-time.After(streamHangBound):
		close(release)
		t.Fatal("a waiter who left is still waiting on the fold")
	}

	if !errors.Is(err, context.Canceled) {
		t.Errorf("a waiter who left got %v, want its own cancellation", err)
	}

	// The only slot is the leader's, so a second run's reader queues for it; leaving frees them without a fold.
	waitFor(t, func() bool { return len(gate.slots) == 1 })

	queued, giveUp := context.WithCancel(t.Context())
	giveUp()

	var folded atomic.Bool

	_, err = gate.view(queued, "other", func() (runView, error) {
		folded.Store(true)

		return runView{}, nil
	})
	if !errors.Is(err, context.Canceled) || folded.Load() {
		t.Errorf("a reader who left while queued for a slot got %v and folded=%v, want its cancellation and no fold", err, folded.Load())
	}

	close(release)

	if view := <-led; view.ComparedTo != "led" {
		t.Errorf("the leader got %q after a waiter left, want its own fold", view.ComparedTo)
	}
}

// TestBodyFoldsSurviveAPanickedFold: the router recovers a panic and keeps serving, so a fold that panics must still leave the gate, or every later request for its run waits forever.
func TestBodyFoldsSurviveAPanickedFold(t *testing.T) {
	t.Parallel()

	gate := newBodyFolds(1)
	release := make(chan struct{})
	panicked := make(chan any, 1)

	go func() {
		defer func() { panicked <- recover() }()

		_, _ = gate.view(t.Context(), "k", func() (runView, error) {
			<-release

			panic("fold broke")
		})
	}()

	waitFor(t, func() bool { return waitersOf(gate, "k") == 0 })

	waited := make(chan runView, 1)

	go func() {
		view, _ := gate.view(t.Context(), "k", func() (runView, error) { return runView{ComparedTo: "waiter"}, nil })
		waited <- view
	}()

	waitFor(t, func() bool { return waitersOf(gate, "k") == 1 })
	close(release)

	if got := <-panicked; got == nil {
		t.Fatal("the leader's fold did not panic")
	}

	select {
	case view := <-waited:
		if view.ComparedTo != "waiter" {
			t.Errorf("a waiter on a panicked fold got %q, want its own fold", view.ComparedTo)
		}
	case <-time.After(streamHangBound):
		t.Fatal("a waiter on a panicked fold is still waiting")
	}

	later, cancel := context.WithTimeout(t.Context(), streamHangBound)
	defer cancel()

	view, err := gate.view(later, "k", func() (runView, error) { return runView{ComparedTo: "later"}, nil })
	if err != nil || view.ComparedTo != "later" {
		t.Errorf("a reader after a panicked fold got %q, %v; want its own fold", view.ComparedTo, err)
	}
}
