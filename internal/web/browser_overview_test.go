package web

import (
	"fmt"
	"net/http/httptest"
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

// The root's tables never scroll sideways, the recent runs on a phone included (they read as cards there, as every list does). The pipelines table stacks below 1000px each row is a card, and from there every column has to fit in the ~960px main column, which it did not at any width once a row named a time and a trigger.
func TestTheRootsTableFitsAboveWhereItStacks(t *testing.T) {
	ctx := browser(t)

	fire := time.Now().Add(56 * time.Minute)
	server, pipelines := lanePipelines(t, []Option{WithCronNext(askedAbout(new([]string), fire))},
		"prowalk-release", threeLanes, "spinel-watch", threeLanes, "bumps", handOff, "knowhere-ship", fiveLanes)
	startFinishedRun(t, pipelines[2], "RUNTHREE", "topbanana-deploy", "succeeded")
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
		over := must(ctx, t, chromedp.Evaluate[[]float64](overflowOf), size.view, media("dark", false), chromedp.Navigate(listener.URL+"/"))

		torn := must(ctx, t, chromedp.Evaluate[[]string](`[...document.querySelectorAll('.pipelines td.next > *, .pipelines .pname .pid')].filter(e => new Set([...e.getClientRects()].map(r => Math.round(r.top))).size > 1).map(e => e.textContent)`))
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
