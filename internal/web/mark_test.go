package web

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

// TestMarkDiscsRankByHowLoudlyTheyClaimAReader: folding two scopes keeps the
// louder disc. One row per adjacent pair, so swapping any two ranks fails.
func TestMarkDiscsRankByHowLoudlyTheyClaimAReader(t *testing.T) {
	t.Parallel()

	order := []disc{discNone, discQueued, discSuperseded, discAborted, discPassed, discPaused, discFailed, discErrored}

	for i := 1; i < len(order); i++ {
		quiet, loud := mark{Disc: order[i-1]}, mark{Disc: order[i]}

		if got := quiet.fold(loud).Disc; got != loud.Disc {
			t.Errorf("%q folded with %q kept %q", quiet.Glyph(), loud.Glyph(), mark{Disc: got}.Glyph())
		}

		if got := loud.fold(quiet).Disc; got != loud.Disc {
			t.Errorf("%q folded into %q kept %q", quiet.Glyph(), loud.Glyph(), mark{Disc: got}.Glyph())
		}
	}
}

func TestMarkFoldSumsWhatWaitsAndKeepsAnyRing(t *testing.T) {
	t.Parallel()

	folded := mark{Needs: 2}.fold(mark{Ring: true, Needs: 3}).fold(mark{})

	if folded.Needs != 5 || !folded.Ring {
		t.Errorf("folded = %+v, want 5 waiting and the ring", folded)
	}
}

func TestMarkTitlePrefix(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		mark mark
		want string
	}{
		{mark{}, ""},
		{mark{Disc: discFailed}, "✗ "},
		{mark{Ring: true}, "◐ "},
		{mark{Disc: discFailed, Ring: true}, "✗ "},
		{mark{Disc: discPassed, Needs: 2}, "(2) ✓ "},
		{mark{Needs: 1}, "(1) "},
	} {
		if got := tc.mark.TitlePrefix(); got != tc.want {
			t.Errorf("%+v.TitlePrefix() = %q, want %q", tc.mark, got, tc.want)
		}
	}
}

// TestMarkWordsSayTheRingWithoutALeadingComma: Words is the screen reader's copy of the glyphs, and a running scope with no finished disc yet has only the ring to say.
func TestMarkWordsSayTheRingWithoutALeadingComma(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		mark mark
		want string
	}{
		{mark{Ring: true}, "running"},
		{mark{Disc: discFailed, Ring: true}, "failed, running"},
		{mark{Disc: discFailed}, "failed"},
	} {
		if got := tc.mark.Words(); got != tc.want {
			t.Errorf("%+v.Words() = %q, want %q", tc.mark, got, tc.want)
		}
	}
}

// TestMarkFavicon reads the icon's parts back out of its URI: the disc's
// color, the ring only while something runs, and a needs-you count that
// takes the disc yellow and caps at 9+.
func TestMarkFavicon(t *testing.T) {
	t.Parallel()

	const ring = "fill=%27none%27%20stroke=%27%23d6a43d%27"

	for _, tc := range []struct {
		name    string
		mark    mark
		want    []string
		notWant []string
	}{
		{"failed", mark{Disc: discFailed}, []string{"fill=%27%23e0645a%27"}, []string{ring, "%3Ctext"}},
		{"passed and running", mark{Disc: discPassed, Ring: true}, []string{ring, "fill=%27%23a4cb82%27"}, nil},
		{"paused", mark{Disc: discPaused}, []string{"fill=%27%234e93ff%27"}, nil},
		{"waiting", mark{Disc: discFailed, Needs: 3}, []string{"fill=%27%23d6a43d%27", "%3E3%3C/text%3E"}, []string{"%23e0645a"}},
		{"overflowing", mark{Needs: 12}, []string{"%3E9+%3C/text%3E"}, []string{"12"}},
		{"nine still fits", mark{Needs: 9}, []string{"font-size=%279%27", "%3E9%3C/text%3E"}, []string{"9+"}},
		{"ringed count", mark{Ring: true, Needs: 9}, []string{ring, "font-size=%277%27", "%3E9%3C/text%3E"}, nil},
		{"ringed overflow", mark{Ring: true, Needs: 10}, []string{ring, "font-size=%275%27", "%3E9+%3C/text%3E"}, nil},
	} {
		icon := string(tc.mark.Favicon())

		if !strings.HasPrefix(icon, "data:image/svg+xml,") {
			t.Errorf("%s: %q is not an svg data uri", tc.name, icon)
		}

		for _, want := range tc.want {
			if !strings.Contains(icon, want) {
				t.Errorf("%s: icon lacks %s:\n%s", tc.name, want, icon)
			}
		}

		for _, unwanted := range tc.notWant {
			if strings.Contains(icon, unwanted) {
				t.Errorf("%s: icon carries %s:\n%s", tc.name, unwanted, icon)
			}
		}
	}
}

// TestARedJobBeingRebuiltStaysRed is Concourse's dashboard rule: a job is
// colored by its latest FINISHED run, so a fix in flight reads as red AND
// running rather than merely busy.
func TestARedJobBeingRebuiltStaysRed(t *testing.T) {
	t.Parallel()

	_, pipeline := testPipeline(t)
	ctx := context.Background()

	finishedRun(t, pipeline, "b-1", "build", "failed")

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "b-2", JobName: "build"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	got := pipelineMark(ctx, newReads(pipeline), 0)
	if got.Disc != discFailed || !got.Ring {
		t.Errorf("rebuilding a red job reads %q, want ✗ ringed", got.Glyph())
	}

	err = pipeline.Store.FinishRun(ctx, "b-2", "succeeded")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	if got := pipelineMark(ctx, newReads(pipeline), 0); got.Disc != discPassed || got.Ring {
		t.Errorf("the fix landing reads %q, want ✓", got.Glyph())
	}
}

// TestAJobGoneFromTheConfigIsNotFolded: its last failure would otherwise be
// a red the pipeline can never clear.
func TestAJobGoneFromTheConfigIsNotFolded(t *testing.T) {
	t.Parallel()

	_, pipeline := testPipeline(t)

	finishedRun(t, pipeline, "b-1", "build", "succeeded")
	finishedRun(t, pipeline, "r-1", "retired", "failed")

	if got := pipelineMark(context.Background(), newReads(pipeline), 0); got.Disc != discPassed {
		t.Errorf("a removed job's failure reads %q, want ✓", got.Glyph())
	}
}

// TestPausedSitsBetweenGreenAndRed: a paused pipeline is not moving, which
// outranks green — but a failure under it still shows through.
func TestPausedSitsBetweenGreenAndRed(t *testing.T) {
	t.Parallel()

	_, pipeline := testPipeline(t)
	ctx := context.Background()

	finishedRun(t, pipeline, "b-1", "build", "succeeded")

	err := pipeline.Store.Pause(ctx)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}

	if got := pipelineMark(ctx, newReads(pipeline), 0); got.Disc != discPaused {
		t.Errorf("a paused green pipeline reads %q, want ⏸", got.Glyph())
	}

	finishedRun(t, pipeline, "d-1", "deploy", "failed")

	if got := pipelineMark(ctx, newReads(pipeline), 0); got.Disc != discFailed {
		t.Errorf("a paused pipeline with a red job reads %q, want ✗", got.Glyph())
	}
}

func finishedRun(t *testing.T, pipeline *Pipeline, id, job, status string) {
	t.Helper()

	ctx := context.Background()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: id, JobName: job})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	err = pipeline.Store.FinishRun(ctx, id, store.RunStatus(status))
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
}

// TestTheDoneFrameCarriesTheFinishedMark: a backgrounded tab may defer the
// closing reload indefinitely, so the outcome reaches its title and icon
// through the frame — rendered by the server, the same mark a reload draws.
func TestTheDoneFrameCarriesTheFinishedMark(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)

	finishedRun(t, pipeline, "b-bad", "build", "failed")

	body := streamOf(t, server, "/p/demo/runs/b-bad/events")

	_, page := get(t, server, "/p/demo/runs/b-bad")

	at := strings.Index(body, "event: done\ndata: ")
	if at < 0 {
		t.Fatalf("no done frame in:\n%s", body)
	}

	var done struct {
		Icon  string `json:"icon"`
		Title string `json:"title"`
	}

	err := json.Unmarshal([]byte(strings.SplitN(body[at+len("event: done\ndata: "):], "\n", 2)[0]), &done)
	if err != nil {
		t.Fatalf("done frame: %v", err)
	}

	if want := runMark(store.RunRow{Status: "failed"}).Favicon(); done.Icon != string(want) {
		t.Errorf("done icon = %q, want the failed run's %q", done.Icon, want)
	}

	if !strings.Contains(page, "<title>"+html.EscapeString(done.Title)+"</title>") {
		t.Errorf("done title %q is not the title the reloaded page draws", done.Title)
	}
}

var carrierTag = regexp.MustCompile(`<span id="mark"[^>]*></span>`)

// TestAHiddenTabAsksForWhatThePageWouldDraw: the mark route is the page's
// own #mark and nothing else, so a tab refreshed while hidden ends up exactly
// where a visible poll would have put it.
func TestAHiddenTabAsksForWhatThePageWouldDraw(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "app", "infra")

	// Fixed since: the pipeline is green, so only the run's own route can
	// still answer red.
	finishedRun(t, pipelines[0], "b-bad", "app-job", "failed")
	finishedRun(t, pipelines[0], "b-ok", "app-job", "succeeded")

	for _, tc := range []struct{ page, route, color string }{
		{"/", "/mark", "%23a4cb82"},
		{"/p/app", "/p/app/mark", "%23a4cb82"},
		{"/p/app/runs/b-bad", "/p/app/runs/b-bad/mark", "%23e0645a"},
	} {
		_, page := get(t, server, tc.page)

		drawn := carrierTag.FindString(page)
		if !strings.Contains(drawn, `hx-get="`+tc.route+`"`) {
			t.Errorf("%s: carrier %q does not ask %s", tc.page, drawn, tc.route)
		}

		code, answer := get(t, server, tc.route)
		if code != http.StatusOK || strings.TrimSpace(answer) != drawn {
			t.Errorf("%s answered %d:\n%s\nwant the page's own carrier:\n%s", tc.route, code, answer, drawn)
		}

		if !strings.Contains(drawn, tc.color) {
			t.Errorf("%s: carrier %q is not colored %s", tc.page, drawn, tc.color)
		}
	}
}

// TestTheCarrierPollsOnlyWhileHidden pins the spelling, which is the whole
// behavior: htmx 4 reads `every 30s` as a nested path (and polls at
// milliseconds), and a filter detached from the event name is dropped.
// Visible, the page's own poll carries #mark; hidden, only this asks.
func TestTheCarrierPollsOnlyWhileHidden(t *testing.T) {
	t.Parallel()

	server, _ := testPipeline(t)

	_, page := get(t, server, "/p/demo")
	drawn := carrierTag.FindString(page)

	for _, want := range []string{
		`hx-trigger="every[document.hidden] 30000ms"`,
		`hx-swap="outerMorph"`,
		`hx-status:4xx="swap:none"`,
		`hx-status:5xx="swap:none"`,
	} {
		if !strings.Contains(drawn, want) {
			t.Errorf("carrier lacks %s:\n%s", want, drawn)
		}
	}

	_, docs := get(t, server, "/docs/web.md")
	if quiet := carrierTag.FindString(docs); quiet == "" || strings.Contains(quiet, "hx-get") {
		t.Errorf("a page about no pipeline carries %q, want a carrier that never polls", quiet)
	}
}

// TestAMarkRouteAnswersNothingForWhatIsGone: htmx swaps error bodies too,
// and the carrier declines them — but a body would still be rendered and
// sent for nobody, and an error PAGE over the carrier is what kills its poll.
func TestAMarkRouteAnswersNothingForWhatIsGone(t *testing.T) {
	t.Parallel()

	server, _ := testPipeline(t)

	for _, route := range []string{"/p/demo/runs/nosuch/mark", "/p/nosuch/mark"} {
		code, body := get(t, server, route)
		if code != http.StatusNotFound || body != "" {
			t.Errorf("%s = %d %q, want an empty 404", route, code, body)
		}
	}
}

// TestTheSwitcherCountsWhatIsInFlight: activity is drawn dim and only while
// there is some — a quiet pipeline's row is its glyph and its name.
func TestTheSwitcherCountsWhatIsInFlight(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)

	_, quiet := get(t, server, "/p/demo")
	if strings.Contains(quiet, `class="inflight"`) {
		t.Error("an idle pipeline's switcher row draws an in-flight count")
	}

	for _, job := range []string{"build", "deploy"} {
		err := pipeline.Store.EnqueueJob(context.Background(), job, "new version", "")
		if err != nil {
			t.Fatalf("EnqueueJob: %v", err)
		}
	}

	_, busy := get(t, server, "/p/demo")
	if !strings.Contains(busy, `<span class="inflight" title="2 running or queued"><span aria-hidden="true">◐</span>2<span class="visually-hidden"> running or queued</span></span>`) {
		t.Error("two queued jobs are not counted, dim, on the switcher row")
	}
}

// TestTheSwitcherButtonIsAboutThePipeline: on a run page the tab marks the
// run, but the switcher is about pipelines — an old red run must not paint
// a pipeline that has since gone green.
func TestTheSwitcherButtonIsAboutThePipeline(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)

	finishedRun(t, pipeline, "b-bad", "build", "failed")
	finishedRun(t, pipeline, "b-ok", "build", "succeeded")

	_, page := get(t, server, "/p/demo/runs/b-bad")

	button := between(t, page, `id="pipebtn"`, "</button>")

	if !strings.Contains(button, `class="st-passed"`) || strings.Contains(button, "st-failed") {
		t.Errorf("the switcher button on a red run of a green pipeline reads:\n%s", button)
	}

	if !strings.HasPrefix(titleText(page), "✗ ") {
		t.Errorf("the tab of a red run reads %q, want ✗", titleText(page))
	}
}

// TestARunningMarkIsOneGlyph: a red job being rebuilt drew "✗◐", two glyphs jammed together; the ring now circles the disc, as the favicon and the jobs graph draw it, and ◐ stands alone only when there is no disc to circle.
func TestARunningMarkIsOneGlyph(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)

	err := pipeline.Store.StartRun(context.Background(), store.NewRun{ID: "d-1", JobName: "deploy"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	_, page := get(t, server, "/p/demo")
	button := between(t, page, `id="pipebtn"`, "</button>")

	if !strings.Contains(button, `<span class="st-running">◐</span>`) || strings.Contains(button, `class="mk ring"`) {
		t.Errorf("a running pipeline with nothing finished should show ◐ alone, unringed:\n%s", button)
	}

	finishedRun(t, pipeline, "b-1", "build", "failed")

	err = pipeline.Store.StartRun(context.Background(), store.NewRun{ID: "b-2", JobName: "build"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	_, page = get(t, server, "/p/demo")
	button = between(t, page, `id="pipebtn"`, "</button>")

	if !strings.Contains(button, `class="mk ring"`) || !strings.Contains(button, `class="st-failed"`) || strings.Contains(button, "◐") {
		t.Errorf("a red pipeline being rebuilt should be a ringed ✗ with no ◐ beside it:\n%s", button)
	}

	if title := titleText(page); !strings.HasPrefix(title, "✗ ") {
		t.Errorf("the tab of a red pipeline being rebuilt reads %q, want a lone ✗", title)
	}
}

// TestNoGlyphSitsBesideAMark: the ring that replaced ◐ is CSS, and so was the › that led the open pipeline's switcher row — sat against the mark, it read as a second glyph.
func TestNoGlyphSitsBesideAMark(t *testing.T) {
	t.Parallel()

	css, err := assets.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}

	if !regexp.MustCompile(`\.mk\.ring [^{]*\{[^}]*border:`).Match(css) {
		t.Error("app.css draws no ring for .mk.ring, so a running red pipeline reads as merely red")
	}

	if strings.Contains(string(css), `.pipemenu a[aria-current="page"]::before`) {
		t.Error("the open pipeline's switcher row draws a glyph beside its mark")
	}
}

// TestABrokenPipelineIsMarkedErrored: a pipeline the daemon cannot serve
// does no work at all, which the root's tab and the switcher both say.
func TestABrokenPipelineIsMarkedErrored(t *testing.T) {
	t.Parallel()

	server, _ := testPipelines(t, "app", "infra")
	server.MarkBroken(BrokenPipeline{Name: "gone", Reason: "workspace: root is not writable"})

	_, root := get(t, server, "/")

	if !strings.HasPrefix(titleText(root), "! ") {
		t.Errorf("the root over a broken pipeline is titled %q, want !", titleText(root))
	}

	row := between(t, root, `class="broken"`, "not serving")

	if !strings.Contains(row, `class="st-errored"`) {
		t.Errorf("the broken pipeline's switcher row reads:\n%s", row)
	}
}

func titleText(page string) string {
	start := strings.Index(page, "<title>") + len("<title>")

	return page[start : start+strings.Index(page[start:], "</title>")]
}
