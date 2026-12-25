package web

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// The browser tier of the accessibility checks: what only a rendered page can say — computed contrast over real layout, focus order, what a script does on a keypress. It runs whenever a Chrome or Chromium is on the machine (CHROME_PATH names one explicitly) and skips cleanly when none is, the way the docker-backed tests do. axe-core is vendored in testdata/axe, unmodified, under its MPL-2.0 licence beside it.

func chromeOrSkip(t *testing.T) string {
	t.Helper()

	if path := os.Getenv("CHROME_PATH"); path != "" {
		return path
	}

	for _, path := range []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	} {
		_, err := os.Stat(path)
		if err == nil {
			return path
		}
	}

	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
		path, err := exec.LookPath(name)
		if err == nil {
			return path
		}
	}

	t.Skip("no Chrome or Chromium found; set CHROME_PATH to run the browser accessibility checks")

	return ""
}

func browser(t *testing.T) context.Context {
	t.Helper()

	exe := chromeOrSkip(t)

	// The defaults are what make it headless, with no first-run or default-browser prompt; NewExecAllocator does not apply them itself, and without them every run opened a visible Chrome asking to be the default browser.
	alloc, cancelAlloc := chromedp.NewExecAllocator(context.Background(), append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(exe), chromedp.WindowSize(1280, 900))...)
	ctx, cancelCtx := chromedp.NewContext(alloc)
	ctx, cancelTimeout := context.WithTimeout(ctx, 3*time.Minute)

	t.Cleanup(func() {
		cancelTimeout()
		cancelCtx()
		cancelAlloc()
	})

	err := chromedp.Do(ctx)
	if err != nil {
		t.Skipf("Chrome at %s did not start: %v", exe, err)
	}

	return ctx
}

// a11yPages is a daemon with something on every page: a passed run and a failed one with steps, an approval and a question waiting, and a second pipeline so the root is the overview rather than a redirect.
func a11yPages(t *testing.T) (base string, pages []string) {
	t.Helper()

	server, pipelines := lanePipelines(t, nil, "demo", twoJobs, "other", oneManualJob)
	demo := pipelines[0]

	// The served configuration is recorded and the runs are pinned to it, so every page carries its config links and the config page has blocks to land on.
	sha := recordServed(t, demo)

	for _, run := range []struct{ id, status string }{{"run-ok", "succeeded"}, {"run-bad", "failed"}} {
		err := demo.Store.StartRun(t.Context(), store.NewRun{ID: run.id, JobName: "build", Workspace: "/tmp/ws", ConfigSHA: sha})
		if err != nil {
			t.Fatal(err)
		}

		appendEvents(t, demo.Store, run.id, []store.RunEventRow{
			{Type: events.TypeJobStarted, StepIndex: -1},
			{Type: events.TypeStepStarted, StepIndex: 0, StepName: "compile", StepKind: "task", StepID: 1},
			{Type: events.TypeStepOutput, StepIndex: 0, StepName: "compile", StepKind: "task", StepID: 1, Text: "building\nhttps://example.com/" + strings.Repeat("unbroken", 60) + "\n"},
			{Type: events.TypeStepFinished, StepIndex: 0, StepName: "compile", StepKind: "task", StepID: 1, Status: run.status, Hash: "beef7654321", DurationMS: 42},
		})

		err = demo.Store.FinishRun(t.Context(), run.id, store.RunStatus(run.status))
		if err != nil {
			t.Fatal(err)
		}
	}

	transitionsRun(t, demo, "run-loop", sha)

	// Two passed agents, drawn closed with their bodies deferred; the page is also listed opened at one, whose body loads.
	recordRun(t, demo.Store, "run-agents", "succeeded", append(passedAgent(1, "review", "A"), passedAgent(2, "judge", "B")...))

	_, err := demo.Store.RequestApproval(t.Context(), "build", "ship it?")
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = demo.Store.AskQuestion(t.Context(), store.Question{RunID: "run-ok", JobName: "build", AgentName: "review", Question: "which branch?"})
	if err != nil {
		t.Fatal(err)
	}

	listener := httptest.NewServer(server.Handler())
	t.Cleanup(listener.Close)

	return listener.URL, []string{
		"/",
		"/wall",
		"/p/demo",
		"/p/demo/runs",
		"/p/demo/runs/run-ok",
		"/p/demo/runs/run-bad",
		"/p/demo/runs/run-loop",
		"/p/demo/runs/run-agents",
		"/p/demo/runs/run-agents#step-1-review",
		"/p/demo/jobs/build/detail",
		"/p/demo/resources",
		"/p/demo/resources/repo",
		"/p/demo/config/" + sha,
		"/p/demo/config/" + sha + "#job-build:plan.1",
		"/p/demo/approvals",
		"/p/demo/questions",
		"/docs/resources.md",
		"/nosuch",
	}
}

const runAxe = `axe.run(document, {
  runOnly: {type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice']},
  rules: {'target-size': {enabled: true}}
}).then(r => r.violations.flatMap(v => v.nodes
  // A graph node's spoken label reads "passed 2 minutes ago" where the box draws "2m": the visible name leads the label, and the status words are spelled out for speech rather than abbreviated (WCAG 2.5.3 asks for the visible LABEL, which is the job's name).
  .filter(n => !(v.id === 'label-content-name-mismatch' && n.html.startsWith('<a class="dagnode')))
  .map(n => v.id + ' (' + v.impact + '): ' + n.target.join(' ') + ' — ' + (n.failureSummary || '').split('\n').slice(1).join(' ').trim())))`

func media(scheme string, forced bool) chromedp.Action[chromedp.Void] {
	features := []*emulation.MediaFeature{{Name: "prefers-color-scheme", Value: scheme}, {Name: "prefers-reduced-motion", Value: "reduce"}}
	if forced {
		features = append(features, &emulation.MediaFeature{Name: "forced-colors", Value: "active"})
	}

	return func(ctx context.Context, _ *chromedp.Target) (chromedp.Void, error) {
		_, err := chromedp.Call(ctx, emulation.SetEmulatedMedia, emulation.SetEmulatedMediaParams{Features: features})
		if err != nil {
			return chromedp.Void{}, fmt.Errorf("emulate %s media: %w", scheme, err)
		}

		return chromedp.Void{}, nil
	}
}

// TestEveryPagePassesAxe: every page, in light, dark and forced colors, with the header's menus and the jump palette opened too, has no axe-core violation at WCAG 2.2 AA plus axe's best practices. A rule is waived only by name in runAxe, with the reason beside it.
func TestEveryPagePassesAxe(t *testing.T) {
	ctx := browser(t)
	base, pages := a11yPages(t)

	axeSrc, err := os.ReadFile("testdata/axe/axe.min.js")
	if err != nil {
		t.Fatal(err)
	}

	check := func(label string, actions ...chromedp.Action[chromedp.Void]) {
		t.Helper()

		// Two frames first: app.js marks overflowing boxes from a ResizeObserver, whose callback lands before the next paint, not before load.
		settle := chromedp.Evaluate[chromedp.Void](`new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done)))`, chromedp.EvalAwaitPromise)

		err := chromedp.Do(ctx, append(actions, settle, chromedp.Evaluate[chromedp.Void](string(axeSrc)))...)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}

		found, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](runAxe, chromedp.EvalAwaitPromise))
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}

		for _, violation := range found {
			t.Errorf("%s: %s", label, violation)
		}
	}

	for _, mode := range []struct {
		name   string
		scheme string
		forced bool
	}{{"light", "light", false}, {"dark", "dark", false}, {"forced colors", "dark", true}} {
		for _, path := range pages {
			actions := []chromedp.Action[chromedp.Void]{media(mode.scheme, mode.forced), chromedp.Navigate(base + path)}
			if _, step, ok := strings.Cut(path, "#step-"); ok {
				actions = append(actions, untilGone("#step-"+step+"_body .steplazy"))
			}

			check(path+" ["+mode.name+"]", actions...)
		}
	}

	check("/p/demo with the switcher open", media("light", false), chromedp.Navigate(base+"/p/demo"), chromedp.Click(chromedp.CSS("#pipebtn")))
	check("/p/demo with the palette open", media("light", false), chromedp.Navigate(base+"/p/demo"), chromedp.Click(chromedp.CSS("#jumpbtn")), chromedp.KeyEvent("b"), chromedp.Evaluate[chromedp.Void](`new Promise(done => setTimeout(done, 400))`, chromedp.EvalAwaitPromise))

	for _, mode := range []struct{ name, scheme string }{{"light", "light"}, {"dark", "dark"}} {
		check("/p/demo on a phone with the sections menu open ["+mode.name+"]", chromedp.EmulateViewport(375, 812, chromedp.EmulateMobile, chromedp.EmulateTouch), media(mode.scheme, false), chromedp.Navigate(base+"/p/demo"), chromedp.Click(chromedp.CSS("#navbtn")))
	}
}

type tabStop struct {
	Index    int     `json:"index"`
	Name     string  `json:"name"`
	Ring     bool    `json:"ring"`
	Skip     bool    `json:"skip"`
	Hidden   bool    `json:"hidden"`
	Obscured bool    `json:"obscured"`
	Width    float64 `json:"width"`
}

func (stop *tabStop) check(t *testing.T, path string) {
	t.Helper()

	if !stop.Ring && !stop.Hidden {
		t.Errorf("%s: %q takes focus without a visible ring (outline %gpx)", path, stop.Name, stop.Width)
	}

	if stop.Obscured {
		t.Errorf("%s: %q is focused under the sticky header", path, stop.Name)
	}
}

// readStop names the focused element by the order it was FIRST reached, so a repeat is a cycle and not two links with the same text.
const readStop = `(() => {
  const e = document.activeElement;
  if (!e || e === document.body || e === document.documentElement) return null;
  window.__stops = window.__stops || new Map();
  if (!window.__stops.has(e)) window.__stops.set(e, window.__stops.size + 1);
  const cs = getComputedStyle(e), r = e.getBoundingClientRect();
  const ring = (cs.outlineStyle !== 'none' && parseFloat(cs.outlineWidth) >= 2) || cs.boxShadow !== 'none' ||
    [...e.querySelectorAll('rect')].some(x => parseFloat(getComputedStyle(x).strokeWidth) >= 2);
  const header = document.querySelector('body > header');
  return {
    index: window.__stops.get(e),
    name: (e.getAttribute('aria-label') || e.innerText || e.title || e.tagName).trim().slice(0, 50),
    ring, skip: e.getAttribute('href') === '#main',
    hidden: r.width === 0 && r.height === 0,
    obscured: (() => { const x = r.left + r.width / 2, y = r.top + r.height / 2; if (y < 0 || y > innerHeight) return false; const top = document.elementFromPoint(x, y); return !!top && !e.contains(top) && !top.contains(e) && !!header && header.contains(top); })(),
    width: parseFloat(cs.outlineWidth)
  };
})()`

// TestTheKeyboardReachesEverythingVisibly walks each page with Tab: the first stop skips to the content (2.4.1), every stop shows a ring at least 2px wide (2.4.7, 2.4.13), none sits under the sticky header (2.4.11), and the walk comes back around rather than getting stuck (2.1.2).
func TestTheKeyboardReachesEverythingVisibly(t *testing.T) {
	ctx := browser(t)
	base, pages := a11yPages(t)

	for _, path := range pages {
		// A page opened at a fragment starts its walk there, which TestTheKeyboardContinuesFromALandedBlock holds; the same page without one is in this list.
		if !strings.Contains(path, "#") {
			walkTabs(ctx, t, base, path)
		}
	}
}

// TestTheKeyboardContinuesFromALandedBlock: a reader who followed a link to one step of the config is AT that step, so their first Tab goes to the next link after it — not back to the top of the page — and it shows its ring clear of the sticky header.
func TestTheKeyboardContinuesFromALandedBlock(t *testing.T) {
	ctx := browser(t)
	base, pages := a11yPages(t)

	landed := pages[slices.IndexFunc(pages, func(path string) bool { return strings.Contains(path, "#") })]

	after := must(ctx, t, chromedp.Evaluate[bool](`!!(document.querySelector(':target').compareDocumentPosition(document.activeElement) & Node.DOCUMENT_POSITION_FOLLOWING)`), media("light", false), chromedp.Navigate(base+landed), chromedp.KeyEvent(kb.Tab))
	if !after {
		t.Errorf("%s: the first Tab does not land after the block the link opened", landed)
	}

	stop := must(ctx, t, chromedp.Evaluate[*tabStop](readStop))
	if stop == nil {
		t.Fatalf("%s: the first Tab focused nothing", landed)
	}

	stop.check(t, landed)
}

func walkTabs(ctx context.Context, t *testing.T, base, path string) {
	t.Helper()

	// Every main pre and table counts too: app.js gives an overflowing one a tab stop from a ResizeObserver, which on a loaded machine has not fired yet when this is read.
	count := must(ctx, t, chromedp.Evaluate[int](`document.querySelectorAll('a[href], button, input, select, textarea, summary, [tabindex]:not([tabindex="-1"]), main pre, main table').length`), media("light", false), chromedp.Navigate(base+path))

	for press := range count + 5 {
		stop := must(ctx, t, chromedp.Evaluate[*tabStop](readStop), chromedp.KeyEvent(kb.Tab))
		if stop == nil || (press > 0 && stop.Index == 1) {
			return
		}

		if press == 0 && !stop.Skip {
			t.Errorf("%s: the first Tab lands on %q, not the skip link", path, stop.Name)
		}

		if stop.Index <= press {
			t.Errorf("%s: Tab returned to %q mid-walk — a trap or a loop", path, stop.Name)

			return
		}

		stop.check(t, path)
	}

	t.Errorf("%s: %d Tabs never came back around", path, count+5)
}

// must runs the steps, then reads what the action returns, and fails the test on any error.
func must[T any](ctx context.Context, t *testing.T, read chromedp.Action[T], steps ...chromedp.Action[chromedp.Void]) T {
	t.Helper()

	err := chromedp.Do(ctx, steps...)
	if err != nil {
		t.Fatal(err)
	}

	v, err := chromedp.Run(ctx, read)
	if err != nil {
		t.Fatal(err)
	}

	return v
}

// TestTheRunPageScriptKeepsItsPromises: what app.js owes a keyboard and a screen reader on the run page — a toggle that says whether its row is open, single-key shortcuts that stop when switched off and stay off across a reload (2.1.4), and a wide output box that can be focused to scroll it (2.1.1).
func TestTheRunPageScriptKeepsItsPromises(t *testing.T) {
	ctx := browser(t)
	base, _ := a11yPages(t)

	str := chromedp.Evaluate[string]
	toggle := `document.querySelector('button.steptoggle')`

	before := must(ctx, t, str(toggle+`.getAttribute('aria-expanded')`), media("light", false), chromedp.Navigate(base+"/p/demo/runs/run-ok"))
	after := must(ctx, t, str(toggle+`.getAttribute('aria-expanded')`), chromedp.Click(chromedp.CSS("button.steptoggle")))
	expanded := must(ctx, t, str(`String(`+toggle+`.closest('.step').classList.contains('open'))`))
	focusableWide := must(ctx, t, chromedp.Evaluate[bool](`new Promise(done => requestAnimationFrame(() => requestAnimationFrame(() => done([...document.querySelectorAll('main pre')].some(p => p.scrollWidth > p.clientWidth && p.tabIndex === 0)))))`, chromedp.EvalAwaitPromise))
	openAfterC := must(ctx, t, str(`String(document.querySelectorAll('.step.open').length)`), chromedp.Click(chromedp.CSS(".keystoggle")), chromedp.Evaluate[chromedp.Void](`document.activeElement.blur()`), chromedp.KeyEvent("c"))
	keysAfterReload := must(ctx, t, str(`document.documentElement.dataset.keys || ''`), chromedp.Reload())

	if before == after || after != expanded {
		t.Errorf("the step toggle read aria-expanded=%s, then %s after a click that left the row open=%s", before, after, expanded)
	}

	if !focusableWide {
		t.Error("an output box wider than its column cannot take focus, so a keyboard cannot scroll it")
	}

	if expanded == "true" && openAfterC == "0" {
		t.Error("c still collapsed every row after the keys were switched off")
	}

	if keysAfterReload != "off" {
		t.Errorf("switching the keys off did not survive a reload (data-keys=%q)", keysAfterReload)
	}
}

// TestThePaletteSaysWhichResultEnterOpens: focus stays in the palette's text box, so the only way a screen reader learns which result the arrows are on is aria-activedescendant naming a drawn option.
func TestThePaletteSaysWhichResultEnterOpens(t *testing.T) {
	ctx := browser(t)
	base, _ := a11yPages(t)

	named := must(ctx, t, chromedp.Evaluate[string](`new Promise(done => setTimeout(() => {
	  const input = document.getElementById('palette-input');
	  const id = input.getAttribute('aria-activedescendant');
	  const option = id && document.getElementById(id);
	  done(input.getAttribute('aria-expanded') + ' ' + (option ? option.getAttribute('role') + ' ' + option.getAttribute('aria-selected') + ' ' + option.textContent : 'none'));
	}, 500))`, chromedp.EvalAwaitPromise), media("light", false), chromedp.Navigate(base+"/p/demo"), chromedp.Click(chromedp.CSS("#jumpbtn")), chromedp.KeyEvent("build"))

	if !strings.HasPrefix(named, "true option true") || !strings.Contains(named, "build") {
		t.Errorf("after typing build, the palette reads %q; want it expanded, naming a selected option for build", named)
	}
}

// transitionsRun records a run that left straight-line order every way a page draws with tabs or a decision: a retried step, a to: loop, a tolerated try:.
func transitionsRun(t *testing.T, pipeline *Pipeline, runID, sha string) {
	t.Helper()

	err := pipeline.Store.StartRun(t.Context(), store.NewRun{ID: runID, JobName: "build", Workspace: "/tmp/ws", ConfigSHA: sha})
	if err != nil {
		t.Fatal(err)
	}

	step := func(id int64, index int, name, status string) []store.RunEventRow {
		return []store.RunEventRow{
			{Type: events.TypeStepStarted, StepIndex: index, StepName: name, StepKind: "task", StepID: id},
			{Type: events.TypeStepOutput, StepIndex: index, StepName: name, StepKind: "task", StepID: id, Text: name + " said this\n"},
			{Type: events.TypeStepFinished, StepIndex: index, StepName: name, StepKind: "task", StepID: id, Status: status, Text: map[bool]string{true: "exit 1"}[status == "failed"]},
		}
	}

	rows := make([]store.RunEventRow, 0, 24)
	rows = append(rows, []store.RunEventRow{
		{Type: events.TypeJobStarted, StepIndex: -1},
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "fetch", StepKind: "task", StepID: 1},
		{Type: events.TypeStepOutput, StepIndex: 0, StepName: "fetch", StepKind: "task", StepID: 1, Text: "timed out\n"},
		{Type: events.TypeStepNote, StepIndex: -1, StepID: 1, Status: events.NoteInfo, Name: events.NoteAttempt, Detail: "2/2", Text: "task: fetch (attempt 2/2)"},
		{Type: events.TypeStepOutput, StepIndex: 0, StepName: "fetch", StepKind: "task", StepID: 1, Text: "fetched\n"},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "fetch", StepKind: "task", StepID: 1, Status: "succeeded"},
	}...)
	rows = append(rows, step(2, 1, "editor", "succeeded")...)
	rows = append(rows, step(3, 2, "gate", "failed")...)
	rows = append(rows, store.RunEventRow{Type: events.TypeStepNote, StepIndex: -1, StepID: 3, Status: events.NoteInfo, Name: events.NoteRoute, Detail: "editor", Text: "route: gate --failure--> editor (visit 1/3)"})
	rows = append(rows, step(4, 1, "editor", "succeeded")...)
	rows = append(rows, step(5, 2, "gate", "succeeded")...)
	rows = append(rows,
		store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 3, StepName: "notify", StepKind: "try", StepID: 6},
		store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 3, StepName: "notify", StepKind: "task", StepID: 7, ParentStepID: 6},
		store.RunEventRow{Type: events.TypeStepFinished, StepIndex: 3, StepName: "notify", StepKind: "task", StepID: 7, ParentStepID: 6, Status: "failed", Text: "exit 1"},
		store.RunEventRow{Type: events.TypeStepFinished, StepIndex: 3, StepName: "notify", StepKind: "try", StepID: 6, Status: "failed", Text: "exit 1"},
		store.RunEventRow{Type: events.TypeStepNote, StepIndex: -1, StepID: 6, Status: events.NoteInfo, Name: events.NoteTolerated, Text: "try: notify failed (tried, continuing)"},
	)

	appendEvents(t, pipeline.Store, runID, rows)

	err = pipeline.Store.FinishRun(t.Context(), runID, store.RunSucceeded)
	if err != nil {
		t.Fatal(err)
	}
}

// TestTheTabsKeepTheirPromises: a strip shows its newest panel until the reader picks another; a pick is a click or an arrow, moves focus with it, opens a folded row rather than toggling it shut, and survives the reload a finished run makes.
func TestTheTabsKeepTheirPromises(t *testing.T) {
	ctx := browser(t)
	base, _ := a11yPages(t)

	str := chromedp.Evaluate[string]
	shown := str(`[...document.querySelectorAll('#loop-3_substeps > [role="tabpanel"]')].map(p => p.offsetParent ? 'shown' : 'hidden').join(',')`)

	aligned := must(ctx, t, chromedp.Evaluate[bool](`new Set([...document.querySelectorAll('.transcript > .step > .stephead > .steptabs')].map(s => Math.round(s.getBoundingClientRect().left))).size === 1`), media("light", false), chromedp.Navigate(base+"/p/demo/runs/run-loop"))
	initial := must(ctx, t, shown, chromedp.Click(chromedp.CSS("#loop-3 > .stephead .steptoggle")))
	picked := must(ctx, t, shown, chromedp.Click(chromedp.CSS("#pass-2_tab")))
	open := must(ctx, t, str(`String(document.getElementById('loop-3').classList.contains('open'))`))
	arrowed := must(ctx, t, str(`document.activeElement.id + ':' + document.activeElement.getAttribute('aria-selected')`), chromedp.KeyEvent(kb.ArrowRight))
	afterArrow := must(ctx, t, shown)
	reloaded := must(ctx, t, shown, chromedp.Click(chromedp.CSS("#pass-2_tab")), chromedp.Reload())
	attempts := must(ctx, t, str(`[...document.querySelectorAll('#step-1-fetch_body [role="tabpanel"]')].map(p => p.offsetParent ? 'shown' : 'hidden').join(',') + ':' + document.getElementById('step-1-fetch').classList.contains('open')`), chromedp.Click(chromedp.CSS("#step-1-fetch_try1_tab")))
	// A morph draws the server's selection again; the pick has to come back after it.
	swapped := must(ctx, t, str(`[...document.querySelectorAll('#step-1-fetch_body [role="tabpanel"]')].map(p => p.offsetParent ? 'shown' : 'hidden').join(',')`), chromedp.Evaluate[chromedp.Void](`document.querySelectorAll('.picked, .picking').forEach(n => n.classList.remove('picked', 'picking')); document.dispatchEvent(new Event('htmx:after:swap'))`))

	if !aligned {
		t.Error("the tab strips of rows at one depth start at different places; a scan down the rows should read one column")
	}

	if initial != "hidden,shown" {
		t.Errorf("before a pick the passes are %s, want the newest alone", initial)
	}

	if picked != "shown,hidden" || open != "true" {
		t.Errorf("picking pass 1 showed %s with the loop open=%s, want pass 1 alone in an open loop", picked, open)
	}

	if arrowed != "pass-4_tab:true" || afterArrow != "hidden,shown" {
		t.Errorf("ArrowRight left focus on %s showing %s, want pass 2 selected, focused and shown", arrowed, afterArrow)
	}

	if reloaded != "shown,hidden" {
		t.Errorf("after a reload the passes are %s, want the reader's pick kept", reloaded)
	}

	if attempts != "shown,hidden:true" {
		t.Errorf("picking attempt 1 on a folded row gave %s, want attempt 1 alone in an opened row", attempts)
	}

	if swapped != "shown,hidden" {
		t.Errorf("after a swap the attempts are %s, want the reader's pick re-applied", swapped)
	}
}
