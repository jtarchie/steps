package web

// A deferred agent body in a real browser (#433): what loads it, what must not, and what its arrival must not disturb.

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// untilGone waits until nothing on the page matches selector, failing after ten seconds.
func untilGone(selector string) chromedp.Action[chromedp.Void] {
	return chromedp.Evaluate[chromedp.Void](`new Promise((done, fail) => {
  const began = Date.now();
  (function poll() {
    if (!document.querySelector(`+strconv.Quote(selector)+`)) return done();
    if (Date.now() - began > 10000) return fail(new Error('still on the page: ' + `+strconv.Quote(selector)+`));
    setTimeout(poll, 20);
  })();
})`, chromedp.EvalAwaitPromise)
}

func pause(ms int) chromedp.Action[chromedp.Void] {
	return chromedp.Evaluate[chromedp.Void](`new Promise(done => setTimeout(done, `+strconv.Itoa(ms)+`))`, chromedp.EvalAwaitPromise)
}

// countedBodies is a listener over server that counts the step-body requests it answers, and can hold each one for delay first.
func countedBodies(t *testing.T, server *Server, delay time.Duration) (string, *atomic.Int64) {
	t.Helper()

	var asked atomic.Int64

	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/steps/") {
			asked.Add(1)
			time.Sleep(delay)
		}

		server.Handler().ServeHTTP(w, r)
	}))
	// A live run's page holds its stream open, and Close waits for every request.
	t.Cleanup(func() {
		listener.CloseClientConnections()
		listener.Close()
	})

	return listener.URL, &asked
}

// manyAgents is a finished run of n passed agents, tall enough that most rows are below the fold.
func manyAgents(t *testing.T, pipeline *Pipeline, runID string, n int) {
	t.Helper()

	var rows []store.RunEventRow
	for i := 1; i <= n; i++ {
		rows = append(rows, passedAgent(int64(i), "agent-"+strconv.Itoa(i), "MARKER-"+strconv.Itoa(i))...)
	}

	recordRun(t, pipeline.Store, runID, "succeeded", rows)
}

// TestOpeningAPassedAgentLoadsItsBody: a click on the toggle, and a link to the step, each load the conversation; a page with every row closed asks for nothing.
func TestOpeningAPassedAgentLoadsItsBody(t *testing.T) {
	ctx := browser(t)
	server, pipeline := testPipeline(t)
	manyAgents(t, pipeline, "run-many", 30)

	base, asked := countedBodies(t, server, 0)
	str := chromedp.Evaluate[string]

	idle := must(ctx, t, str(`String(document.querySelectorAll('.steplazy').length)`), media("light", false), chromedp.Navigate(base+"/p/demo/runs/run-many"), pause(500))
	if idle != "30" || asked.Load() != 0 {
		t.Errorf("a page with every row closed drew %s placeholders and asked for %d bodies, want 30 and none", idle, asked.Load())
	}

	opened := must(ctx, t, str(`(() => {
  const body = document.getElementById('step-1-agent-1_body');
  return [body.textContent.includes('Done with MARKER-1'), !!body.querySelector('[aria-busy]')].join(',');
})()`), chromedp.Click(chromedp.CSS(`#step-1-agent-1_head button.steptoggle`)), untilGone(`#step-1-agent-1_body .steplazy`))
	if opened != "true,false" {
		t.Errorf("clicking the toggle loaded the body = %q, want the conversation and no busy marker", opened)
	}

	if asked.Load() != 1 {
		t.Errorf("opening one row asked for %d bodies, want 1", asked.Load())
	}

	linked := must(ctx, t, str(`document.getElementById('step-25-agent-25_body').textContent.includes('Done with MARKER-25') ? 'loaded' : 'not loaded'`),
		chromedp.Navigate(base+"/p/demo/runs/run-many#step-25-agent-25"), untilGone(`#step-25-agent-25_body .steplazy`))
	if linked != "loaded" {
		t.Errorf("a link to a step: its body is %s", linked)
	}
}

// TestALateBodyDoesNotOverwriteNewerMarkup: a placeholder replaced while its request was in flight — the stream re-sending the row — keeps what replaced it.
func TestALateBodyDoesNotOverwriteNewerMarkup(t *testing.T) {
	ctx := browser(t)
	server, pipeline := testPipeline(t)
	manyAgents(t, pipeline, "run-late", 1)

	base, asked := countedBodies(t, server, 500*time.Millisecond)

	got := must(ctx, t, chromedp.Evaluate[string](`new Promise(done => setTimeout(() => {
  const body = document.getElementById('step-1-agent-1_body');
  done(body.innerHTML);
}, 1200))`, chromedp.EvalAwaitPromise),
		media("light", false),
		chromedp.Navigate(base+"/p/demo/runs/run-late"),
		chromedp.Click(chromedp.CSS(`#step-1-agent-1_head button.steptoggle`)),
		pause(100),
		chromedp.Evaluate[chromedp.Void](`document.getElementById('step-1-agent-1_body').innerHTML = '<div id="newer">newer</div>'`),
	)

	if asked.Load() != 1 {
		t.Fatalf("the click asked for %d bodies, want 1, or this tests nothing", asked.Load())
	}

	if got != `<div id="newer">newer</div>` {
		t.Errorf("a late response overwrote the markup that replaced its placeholder:\n%s", got)
	}
}

// TestOpeningTheLastStepDoesNotFollowTheStream: on a live run the page follows the stream for a reader at the bottom, and a body they opened arriving is not the stream.
func TestOpeningTheLastStepDoesNotFollowTheStream(t *testing.T) {
	ctx := browser(t)
	server, pipeline := testPipeline(t)

	var rows []store.RunEventRow
	for i := 1; i < 30; i++ {
		rows = append(rows, passedAgent(int64(i), "agent-"+strconv.Itoa(i), strings.Repeat("long conversation ", 200))...)
	}

	// The last body is short: a tall one leaves the reader more than the follow-scroll's slack below them, and it would not fire either way.
	rows = append(rows,
		store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 30, StepName: "agent-30", StepKind: "agent", StepID: 30},
		store.RunEventRow{Type: events.TypeAgentText, StepIndex: 30, StepName: "agent-30", StepID: 30, Text: "ok"},
		store.RunEventRow{Type: events.TypeStepFinished, StepIndex: 30, StepName: "agent-30", StepKind: "agent", StepID: 30, Status: "succeeded"},
	)

	// Still running, so the page carries the stream and its follow-scroll.
	rows = append(rows, store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 99, StepName: "tail", StepKind: "task", StepID: 99})
	recordRun(t, pipeline.Store, "run-follow", "", rows)

	base, _ := countedBodies(t, server, 0)

	moved := must(ctx, t, chromedp.Evaluate[string](`(() => {
  const before = Number(document.body.dataset.before);
  return String(Math.abs(window.scrollY - before));
})()`),
		media("light", false),
		chromedp.Navigate(base+"/p/demo/runs/run-follow"),
		chromedp.Evaluate[chromedp.Void](`window.scrollTo(0, document.documentElement.scrollHeight); document.body.dataset.before = String(window.scrollY)`),
		chromedp.Evaluate[chromedp.Void](`document.querySelector('#step-30-agent-30_head button.steptoggle').click()`),
		untilGone(`#step-30-agent-30_body .steplazy`),
		pause(200),
	)

	if n, _ := strconv.Atoi(moved); n > 1 {
		t.Errorf("opening the last step scrolled the reader %spx, past what they opened", moved)
	}
}

// TestARetryKeepsTheKeyboardOnTheRow: the retry button is the one focusable thing a body's swap removes, so activating it must not drop focus to the page.
func TestARetryKeepsTheKeyboardOnTheRow(t *testing.T) {
	ctx := browser(t)
	server, pipeline, spy := spiedServer(t)
	manyAgents(t, pipeline, "run-retry", 1)

	listener := httptest.NewServer(server.Handler())
	t.Cleanup(listener.Close)

	str := chromedp.Evaluate[string]

	must(ctx, t, str(`document.title`), media("light", false), chromedp.Navigate(listener.URL+"/p/demo/runs/run-retry"))
	spy.failing.Store(true)

	stub := must(ctx, t, str(`document.querySelector('#step-1-agent-1_body .steplazy button') ? 'retry' : document.getElementById('step-1-agent-1_body').innerHTML`),
		chromedp.Click(chromedp.CSS(`#step-1-agent-1_head button.steptoggle`)),
		untilGone(`#step-1-agent-1_body .steplazy[aria-busy]`),
	)
	if stub != "retry" {
		t.Fatalf("a failed load did not draw a retry: %s", stub)
	}

	spy.failing.Store(false)

	focused := must(ctx, t, str(`(() => {
  const el = document.activeElement;
  return el && el.closest('#step-1-agent-1_head') && el.classList.contains('steptoggle') ? 'toggle' : (el ? el.tagName + '.' + el.className : 'none');
})()`),
		chromedp.Evaluate[chromedp.Void](`document.querySelector('#step-1-agent-1_body .steplazy button').focus()`),
		chromedp.KeyEvent("\r"),
		untilGone(`#step-1-agent-1_body .steplazy`),
	)
	if focused != "toggle" {
		t.Errorf("after a retry, focus is on %s, want the row's toggle", focused)
	}
}
