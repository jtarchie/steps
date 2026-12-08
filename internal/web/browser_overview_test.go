package web

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// threeLanes is spinel-watch's shape: three named jobs beside a cron time and a named trigger, the row that pushed the root's table sideways in a 1000px window.
const threeLanes = `
resources:
  - name: nightly
    type: cron
    source: {expression: "0 7 * * *"}
  - name: wa-inbox
    type: git
    source: {uri: /tmp/nowhere}
jobs:
  - name: build-image
    plan:
      - get: nightly
        trigger: true
      - get: wa-inbox
        trigger: true
  - name: investigate
    plan:
      - get: wa-inbox
        passed: [build-image]
  - name: fix
    plan:
      - get: wa-inbox
        trigger: true
`

// handOff is bumps' shape: a job with a long name whose run sets the width of Latest.
const handOff = `
resources:
  - name: topbanana-push
    type: git
    source: {uri: /tmp/nowhere}
jobs:
  - name: topbanana
    plan:
      - get: topbanana-push
        trigger: true
  - name: topbanana-deploy
    plan:
      - get: topbanana-push
        passed: [topbanana]
        trigger: true
`

// fiveLanes is knowhere-ship's shape: enough named jobs that the Jobs column reaches its cap.
const fiveLanes = `
jobs:
  - name: build
    plan: [{task: a, run: "true"}]
  - name: deploy
    plan: [{task: a, run: "true"}]
  - name: echo
    plan: [{task: a, run: "true"}]
  - name: nifc
    plan: [{task: a, run: "true"}]
  - name: nfhl
    plan: [{task: a, run: "true"}]
`

// thirtyJobs is drawn as a job map, and its name is the widest the overview sees; with the pause column beside it, the table was 123px over at 1000px.
const thirtyJobs = `
jobs:
  - name: build-image
    plan:
      - task: t
        run: "true"
  - name: lint-everything
    plan:
      - task: t
        run: "true"
  - name: unit-tests
    plan:
      - task: t
        run: "true"
  - name: integration-tests
    plan:
      - task: t
        run: "true"
  - name: e2e-browser
    plan:
      - task: t
        run: "true"
  - name: package-linux
    plan:
      - task: t
        run: "true"
  - name: package-darwin
    plan:
      - task: t
        run: "true"
  - name: publish-artifacts
    plan:
      - task: t
        run: "true"
  - name: deploy-staging
    plan:
      - task: t
        run: "true"
  - name: smoke-staging
    plan:
      - task: t
        run: "true"
  - name: deploy-production
    plan:
      - task: t
        run: "true"
  - name: smoke-production
    plan:
      - task: t
        run: "true"
  - name: notify-release
    plan:
      - task: t
        run: "true"
  - name: update-docs
    plan:
      - task: t
        run: "true"
  - name: tag-release
    plan:
      - task: t
        run: "true"
  - name: bump-homebrew
    plan:
      - task: t
        run: "true"
  - name: bump-scoop
    plan:
      - task: t
        run: "true"
  - name: security-scan
    plan:
      - task: t
        run: "true"
  - name: license-audit
    plan:
      - task: t
        run: "true"
  - name: benchmark
    plan:
      - task: t
        run: "true"
  - name: fuzz-nightly
    plan:
      - task: t
        run: "true"
  - name: mutation-sweep
    plan:
      - task: t
        run: "true"
  - name: report-coverage
    plan:
      - task: t
        run: "true"
  - name: cleanup-caches
    plan:
      - task: t
        run: "true"
  - name: rotate-keys
    plan:
      - task: t
        run: "true"
  - name: backup-db
    plan:
      - task: t
        run: "true"
  - name: restore-check
    plan:
      - task: t
        run: "true"
  - name: approve-release
    plan:
      - task: t
        run: "true"
  - name: ask-owner
    plan:
      - task: t
        run: "true"
  - name: archive-logs
    plan:
      - task: t
        run: "true"
`

// classicScrollbar opens an expression that gives the page the 15px scrollbar Windows and Linux draw, which headless Chrome's overlay one does not: it takes the main column from 958px to 943px, and a table that fit with one overflowed with the other.
const classicScrollbar = `(document.head.append(Object.assign(document.createElement('style'), {textContent: 'html { overflow-y: scroll } ::-webkit-scrollbar { width: 15px }'})), document.body.offsetWidth, `

// The root's tables never scroll sideways, the recent runs on a phone included (they read as cards there, as every list does). The pipelines table stacks below 1000px each row is a card, and from there every column has to fit in the ~960px main column, which it did not at any width once a row named a time and a trigger.
func TestTheRootsTableFitsAboveWhereItStacks(t *testing.T) {
	ctx := browser(t)

	fire := time.Now().Add(56 * time.Minute)
	opts := []Option{WithCronNext(askedAbout(new([]string), fire))}
	_, pipelines := lanePipelines(t, opts,
		"prowalk-release", threeLanes, "spinel-watch", threeLanes, "bumps", handOff, "knowhere-ship", fiveLanes, "ship-everything-monorepo", thirtyJobs)
	server := controlled(t, pipelines, opts)
	startFinishedRun(t, pipelines[2], "RUNTHREE", "topbanana-deploy", "failed")
	startFinishedRun(t, pipelines[0], "RUNONE", "fix", "failed")
	startFinishedRun(t, pipelines[1], "RUNTWO", "fix", "failed")

	// A paused row that is also failing carries a "paused" chip beside its name, and the columns are as wide as their widest row: this one sets Pipeline, prowalk-release sets Next, bumps sets Latest and knowhere-ship sets Jobs.
	err := pipelines[1].Store.Pause(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	listener := httptest.NewServer(server.Handler())
	t.Cleanup(listener.Close)

	type size struct {
		name string
		view chromedp.Action[chromedp.Void]
	}

	widths := []int64{961, 1000, 1024, 1100, 1280}
	sizes := make([]size, 0, 2+len(widths))
	sizes = append(sizes, size{"phone", onPhone()}, size{"768px", chromedp.EmulateViewport(768, 1024)})

	for _, width := range widths {
		sizes = append(sizes, size{fmt.Sprintf("%dpx", width), chromedp.EmulateViewport(width, 900)})
	}

	for _, size := range sizes {
		over := must(ctx, t, chromedp.Evaluate[[]float64](classicScrollbar+overflowOf+")"), size.view, media("dark", false), chromedp.Navigate(listener.URL+"/"))

		torn := must(ctx, t, chromedp.Evaluate[[]string](`[...document.querySelectorAll('.pipelines td.next > *, .pipelines .pname .pid, .pipelines .lastrun .w')].filter(e => new Set([...e.getClientRects()].map(r => Math.round(r.top))).size > 1).map(e => e.textContent)`))
		if len(torn) > 0 {
			t.Errorf("at %s %q broke inside itself rather than between its parts", size.name, torn)
		}

		for i, px := range over {
			if px > 0 {
				what := fmt.Sprintf("table %d", i)
				if i == len(over)-1 {
					what = "the page"
				}

				t.Errorf("at %s %s scrolls sideways by %.0fpx", size.name, what, px)
			}
		}
	}
}

// A metaline breaks at its separators: drawn as margins, they were no break at all, so "3 jobs·/Users/…/pipeline.yml" was one word and a phone broke it after the "3".
func TestAMetalineBreaksAtItsSeparators(t *testing.T) {
	ctx := browser(t)
	server, _ := testPipeline(t)

	listener := httptest.NewServer(server.Handler())
	t.Cleanup(listener.Close)

	lines := must(ctx, t, chromedp.Evaluate[int](`(() => {
  const range = document.createRange();
  range.selectNodeContents(document.querySelector('#jobs-meta').firstChild);
  return new Set([...range.getClientRects()].map(r => Math.round(r.top))).size;
})()`), onPhone(), media("dark", false), chromedp.Navigate(listener.URL+"/p/demo"))

	if lines != 1 {
		t.Errorf("the job count broke across %d lines", lines)
	}
}

// "2 of 4 steps" is one phrase: at whatever width the outcome line wraps, it wraps around the count, never inside it.
func TestTheRunsStepCountIsNeverBroken(t *testing.T) {
	ctx := browser(t)
	server, pipeline := testPipeline(t)

	err := pipeline.Store.StartRun(t.Context(), store.NewRun{ID: "run-count", JobName: "build", Workspace: "/tmp/ws", ConfigSHA: recordServed(t, pipeline)})
	if err != nil {
		t.Fatal(err)
	}

	appendEvents(t, pipeline.Store, "run-count", []store.RunEventRow{
		{Type: events.TypeJobStarted, StepIndex: -1},
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "repo", StepKind: "get", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "repo", StepKind: "get", StepID: 1, Status: "failed"},
	})

	err = pipeline.Store.FinishRun(t.Context(), "run-count", "failed")
	if err != nil {
		t.Fatal(err)
	}

	listener := httptest.NewServer(server.Handler())
	t.Cleanup(listener.Close)

	for width := int64(300); width <= 480; width += 12 {
		lines := must(ctx, t, chromedp.Evaluate[int](`(() => {
  const count = document.querySelector('#run-progress > :last-child');
  if (!count) return -1;
  const range = document.createRange();
  range.selectNodeContents(count);
  return new Set([...range.getClientRects()].map(r => Math.round(r.top))).size;
})()`), chromedp.EmulateViewport(width, 800), media("dark", false), chromedp.Navigate(listener.URL+"/p/demo/runs/run-count"))

		if lines != 1 {
			t.Errorf("at %dpx the step count drew on %d lines", width, lines)
		}
	}
}

// Pause lies over the row's right edge on a screen that hovers, shown only on the row a pointer or the keys are on; a touch screen shows it on every row, so there it would sit on Next for good, and the rows stack instead.
func TestPauseNeverCoversNextOnATouchScreen(t *testing.T) {
	ctx := browser(t)

	fire := time.Now().Add(56 * time.Minute)
	opts := []Option{WithCronNext(askedAbout(new([]string), fire))}
	_, pipelines := lanePipelines(t, opts, "prowalk-release", threeLanes, "bumps", handOff)
	server := controlled(t, pipelines, opts)

	listener := httptest.NewServer(server.Handler())
	t.Cleanup(listener.Close)

	const covered = `[...document.querySelectorAll('.pipelines tbody tr')].filter(tr => {
		const pause = tr.querySelector('.rowextra button'), next = tr.querySelector('td.next');
		if (pause && getComputedStyle(tr.querySelector('.rowextra')).opacity !== '1') return true;
		if (!pause || !next || !next.textContent.trim()) return false;
		const range = document.createRange(); range.selectNodeContents(next);
		const a = pause.getBoundingClientRect(), b = range.getBoundingClientRect();
		return a.left < b.right && b.left < a.right && a.top < b.bottom && b.top < a.bottom;
	}).length`

	if n := must(ctx, t, chromedp.Evaluate[int](covered), chromedp.EmulateViewport(1280, 900, chromedp.EmulateTouch), chromedp.Navigate(listener.URL+"/")); n > 0 {
		t.Errorf("on a touch screen at 1280px, Pause is hidden or covers Next on %d rows", n)
	}
}

// controlled serves pipelines with a runner, so every row carries its Pause button as a daemon's does: without one the server is read-only and the column is empty.
func controlled(t *testing.T, pipelines []*Pipeline, opts []Option) *Server {
	t.Helper()

	server, err := New(pipelines, stubRunner{}, opts...)
	if err != nil {
		t.Fatal(err)
	}

	return server
}

// A job's history offers Retry on each row; on a phone its table ran 340px past the screen, so Retry, Duration and Config were reached only by swiping the table sideways.
func TestAJobsRetryIsOnThePhonesScreen(t *testing.T) {
	ctx := browser(t)

	_, pipeline := testPipeline(t)
	startFinishedRun(t, pipeline, "RUNRETRY", "build", "failed")

	listener := httptest.NewServer(controlled(t, []*Pipeline{pipeline}, nil).Handler())
	t.Cleanup(listener.Close)

	const past = `[...document.querySelectorAll('.jobruns td.rowextra button, .jobruns td')].filter(e => { const r = e.getBoundingClientRect(); return r.width > 0 && (r.right > innerWidth || r.left < 0); }).map(e => e.textContent.trim()).concat(document.querySelectorAll('.jobruns td.rowextra button').length ? [] : ['no Retry'])`

	if off := must(ctx, t, chromedp.Evaluate[[]string](past), onPhone(), media("dark", false), chromedp.Navigate(listener.URL+"/p/demo/jobs/build/detail")); len(off) > 0 {
		t.Errorf("on a phone, the job's history runs off the screen: %q", off)
	}
}

// The trigger queue's Abort and the history's Retry are a phone's to press: a queued row ran past the screen like the history once did, so Abort was reached only by swiping the table, and a row's button was 29px tall, under a fingertip's 44.
func TestAQueuedRunsAbortIsOnThePhonesScreen(t *testing.T) {
	ctx := browser(t)

	f := newAbortFixture(t)
	f.enqueue(t, "build")
	f.pin(t)
	startFinishedRun(t, f.target, "RUNRETRY", "build", "failed")

	listener := httptest.NewServer(f.server.Handler())
	t.Cleanup(listener.Close)

	const unreachable = `[...document.querySelectorAll('.jobruns td')].filter(e => { const r = e.getBoundingClientRect(); return r.width > 0 && (r.right > innerWidth || r.left < 0); }).map(e => e.textContent.trim())
		.concat([...document.querySelectorAll('.jobruns td.rowextra button')].filter(b => b.getBoundingClientRect().height < 44).map(b => b.textContent.trim() + ' under 44px'))
		.concat(document.querySelectorAll('.jobruns td.rowextra button').length >= WANT ? [] : ['missing buttons'])`

	for _, page := range []struct{ path, want string }{{"/p/demo", "2"}, {"/p/demo/jobs/build/detail", "3"}} {
		read := chromedp.Evaluate[[]string](strings.ReplaceAll(unreachable, "WANT", page.want))
		if off := must(ctx, t, read, onPhone(), media("dark", false), chromedp.Navigate(listener.URL+page.path)); len(off) > 0 {
			t.Errorf("on a phone, %s's rows are out of reach: %q", page.path, off)
		}
	}
}
