package web

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// The staleness probe.
//
// Every page here answers a question whose answer changes while somebody is
// looking at it: a job starts, an agent parks a question, a check records a
// version. htmx re-reads the page every 2.5s and swaps the elements named in
// hx-select and hx-select-oob, so anything that changes and is NOT inside one
// of them is a line the reader can only get by reloading — which is exactly
// how the job page sat there saying "No runs recorded yet" through a run it
// had itself triggered.
//
// The test renders each page, changes the state behind it, renders again, and
// insists every line that appeared lies inside a refreshed region. It is a
// probe for a whole class of bug rather than one instance of it: a new page,
// or a new stateful section on an old one, fails here until htmx is pointed
// at it.

// liveRegions returns the byte spans of every element htmx refreshes on this
// page, read the way htmx itself reads them: an element that polls names its
// own target in hx-select and everything else it swaps out of band in
// hx-select-oob, and both name ids.
//
// A tag-depth scan rather than a parser: internal/web renders its own
// templates, the markup is balanced, and adding an HTML parser to this
// package's dependency list to check a nesting question is a poor trade.
func liveRegions(t *testing.T, body string) [][2]int {
	t.Helper()

	var spans [][2]int

	for _, id := range refreshedIDs(body) {
		mark := strings.Index(body, `id="`+id+`"`)
		if mark < 0 {
			t.Errorf("htmx refreshes #%s, but nothing on the page has that id", id)

			continue
		}

		open := strings.LastIndex(body[:mark], "<")
		if open < 0 {
			t.Fatalf("id=%q at %d is not inside a tag", id, mark)
		}

		name := body[open+1:]
		if end := strings.IndexAny(name, " \t\r\n>"); end >= 0 {
			name = name[:end]
		}

		spans = append(spans, [2]int{open, closeOf(t, body, open, name)})
	}

	return spans
}

// refreshedIDs reads the ids named by every hx-select and hx-select-oob on
// the page.
func refreshedIDs(body string) []string {
	var ids []string

	for _, attr := range []string{` hx-select="`, ` hx-select-oob="`} {
		for at := 0; ; {
			mark := strings.Index(body[at:], attr)
			if mark < 0 {
				break
			}

			mark += at + len(attr)

			shut := strings.Index(body[mark:], `"`)
			if shut < 0 {
				break
			}

			for _, ref := range strings.Split(body[mark:mark+shut], ",") {
				// An entry may name its swap style after a colon
				// (`#nav-tabs:outerMorph`); the id is what precedes it.
				id, _, _ := strings.Cut(strings.TrimSpace(ref), ":")
				ids = append(ids, strings.TrimPrefix(id, "#"))
			}

			at = mark + shut
		}
	}

	return ids
}

// nextOpen is the offset of the next <name tag, or -1.
//
// The name has to be followed by a delimiter, because a prefix match is not a
// tag match: with name "p" — the job page's metaline is a <p> and job.html
// names it in hx-select-oob — every <pre>, <path> and <progress> after it
// counts as another open that no </p> ever closes, so the span runs to the end
// of the document. An over-wide span makes within() true for every line, and
// the staleness probe passes while checking nothing.
func nextOpen(body, name string) int {
	for at := 0; ; {
		mark := strings.Index(body[at:], "<"+name)
		if mark < 0 {
			return -1
		}

		mark += at

		if rest := mark + len(name) + 1; rest >= len(body) || strings.IndexByte(" \t\r\n>/", body[rest]) >= 0 {
			return mark
		}

		at = mark + 1
	}
}

// closeOf finds the index just past the element's closing tag, counting
// nested opens of the same name.
func closeOf(t *testing.T, body string, open int, name string) int {
	t.Helper()

	depth := 0

	for at := open; at < len(body); {
		next := nextOpen(body[at:], name)
		shut := strings.Index(body[at:], "</"+name+">")

		if shut < 0 {
			t.Fatalf("element <%s> opened at %d is never closed", name, open)
		}

		if next >= 0 && next < shut {
			depth++
			at += next + 1

			continue
		}

		depth--
		at += shut + len(name) + 3

		if depth == 0 {
			return at
		}
	}

	t.Fatalf("element <%s> opened at %d is never closed", name, open)

	return 0
}

// timeText blanks what the browser's own ticker rewrites: two renders seconds
// apart legitimately disagree about "4s ago", and that is not staleness.
var timeText = regexp.MustCompile(`<time[^>]*>[^<]*</time>`)

// tagsAndSpace strips tags, which is how a line with nothing a reader can read is
// told from one carrying a fact.
var tagsAndSpace = regexp.MustCompile(`(?s)<[^>]*>|\s+`)

func TestNothingThatChangesLivesOutsideALiveRegion(t *testing.T) {
	t.Parallel()

	// The mcp tab is the one case whose change is made to a collaborator rather than to the store, so setup has to hand it to change. A local, not a package variable: the subtests below run in parallel, and one case's fixture reachable from all of them is a race waiting for the second case to want it.
	var mcpTab *mcpAuthorizer

	cases := []struct {
		name   string
		path   string
		setup  func(t *testing.T) (*Server, *Pipeline)
		change func(t *testing.T, pipeline *Pipeline)
	}{
		{
			// The reported bug: a run triggered while this page is open has to
			// show up in the history without a reload.
			name:  "job page",
			path:  "/p/demo/jobs/build/detail",
			setup: testPipeline,
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()
				startRunningBuild(t, pipeline)
			},
		},
		{
			// The strip on a run: a sibling run started while a reader is on
			// this one has to appear without a reload, or "is it done" from
			// an older run of the job means reloading until it is.
			name: "run strip",
			path: "/p/demo/runs/run-0",
			setup: func(t *testing.T) (*Server, *Pipeline) {
				t.Helper()

				server, pipeline := testPipeline(t)
				startFinishedRun(t, pipeline, "run-0", "build", "succeeded")

				return server, pipeline
			},
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()
				startRunningBuild(t, pipeline)
			},
		},
		{
			name:  "jobs board",
			path:  "/p/demo",
			setup: testPipeline,
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()
				startRunningBuild(t, pipeline)
			},
		},
		{
			name:  "runs page",
			path:  "/p/demo/runs",
			setup: testPipeline,
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()
				startRunningBuild(t, pipeline)
			},
		},
		{
			name:  "approvals page",
			path:  "/p/demo/approvals",
			setup: testPipeline,
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()

				_, err := pipeline.Store.RequestApproval(context.Background(), "build", "ship it?")
				if err != nil {
					t.Fatalf("RequestApproval: %v", err)
				}
			},
		},
		{
			name:  "questions page",
			path:  "/p/demo/questions",
			setup: testPipeline,
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()
				startRunningBuild(t, pipeline)

				_, _, err := pipeline.Store.AskQuestion(context.Background(), store.Question{
					RunID: "run-1", JobName: "build", AgentName: "review",
					Question: "which branch?",
				})
				if err != nil {
					t.Fatalf("AskQuestion: %v", err)
				}
			},
		},
		{
			// The attention surface changes under a reader who is not on the
			// page that owns the change: a check starts failing while they are
			// looking at the runs page, and the banner and the badge are the
			// only things that can tell them.
			name:  "runs page while a check starts failing",
			path:  "/p/demo/runs",
			setup: testPipeline,
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()

				err := pipeline.Store.RecordCheckError(context.Background(), "repo", "dial tcp: connection refused")
				if err != nil {
					t.Fatalf("RecordCheckError: %v", err)
				}
			},
		},
		{
			name:  "resources page",
			path:  "/p/demo/resources",
			setup: testPipeline,
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()

				err := pipeline.Store.RecordCheckedVersion(context.Background(), "repo", `{"ref":"abc123"}`)
				if err != nil {
					t.Fatalf("RecordCheckedVersion: %v", err)
				}
			},
		},
		{
			name:  "resource detail",
			path:  "/p/demo/resources/repo",
			setup: testPipeline,
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()

				// RecordVersions, not RecordCheckedVersion: the detail page
				// reads resource_versions (the history table), and only
				// RecordVersions writes it — RecordCheckedVersion writes just
				// the check cursor, the collection page's latest-only read.
				_, err := pipeline.Store.RecordVersions(context.Background(), "repo", []map[string]any{{"ref": "abc123"}}, 0)
				if err != nil {
					t.Fatalf("RecordVersions: %v", err)
				}
			},
		},
		{
			// A version already on the page gaining a run: the cell that
			// changes is inside the region, and so is the job header it sits
			// under.
			name:  "resource detail, a run lands",
			path:  "/p/demo/resources/repo",
			setup: resourceWithAVersion,
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()

				recordRunOf(t, pipeline, "run-live", "build", map[string]any{"ref": "abc123"}, "")
			},
		},
		{
			// The tab's own changing parts: a login that finishes and a probe that lands, both of which happen after the request that started them and neither of which publishes anything the reader's page would otherwise hear about.
			name: "mcp tab",
			path: "/p/demo/mcp",
			setup: func(t *testing.T) (*Server, *Pipeline) {
				t.Helper()

				server, pipeline, authorizer := mcpServerPipeline(t, stubRunner{})
				mcpTab = authorizer

				return server, pipeline
			},
			change: func(t *testing.T, _ *Pipeline) {
				t.Helper()

				mcpTab.credential = MCPCredential{Connected: true, Detail: "connected, renews automatically"}
				mcpTab.probe = &MCPProbe{OK: true, Detail: "7 tools", At: time.Now()}
			},
		},
		{
			// The banner, which is chrome rather than page content: it is
			// drawn by the layout for every pipeline page, so unless each one
			// names it out of band, a pipeline paused from a terminal
			// announces itself only to whoever reloads.
			name:  "paused banner",
			path:  "/p/demo/runs",
			setup: testPipeline,
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()

				err := pipeline.Store.Pause(context.Background())
				if err != nil {
					t.Fatalf("Pause: %v", err)
				}
			},
		},
		{
			name: "wall",
			path: "/wall",
			setup: func(t *testing.T) (*Server, *Pipeline) {
				t.Helper()

				server, pipelines := testPipelines(t, "app", "infra")

				return server, pipelines[0]
			},
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()
				startRunningBuild(t, pipeline)
			},
		},
		{
			name: "overview",
			path: "/",
			setup: func(t *testing.T) (*Server, *Pipeline) {
				t.Helper()

				server, pipelines := testPipelines(t, "app", "infra")

				return server, pipelines[0]
			},
			change: func(t *testing.T, pipeline *Pipeline) {
				t.Helper()
				startRunningBuild(t, pipeline)
			},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			server, pipeline := test.setup(t)

			_, before := get(t, server, test.path)
			test.change(t, pipeline)
			_, after := get(t, server, test.path)

			assertChangesAreLive(t, test.path, before, after)
		})
	}
}

// assertChangesAreLive fails for every line the second render added that the
// refresh would not reach.
func assertChangesAreLive(t *testing.T, path, before, after string) {
	t.Helper()

	// Counted, not a set, over the lines that carry TEXT. A set says "was
	// already there" about the second copy of a line, so a whole new run row
	// spelled the same way as the one above it passed a probe written to
	// catch exactly that. Structural lines (a bare </div>, a blank) are
	// exempt in the other direction: a page that grows gains more of them
	// everywhere, and none of them is something a reader misses.
	was := map[string]int{}
	for _, line := range strings.Split(timeText.ReplaceAllString(before, "<time/>"), "\n") {
		was[strings.TrimSpace(line)]++
	}

	regions := liveRegions(t, after)
	mirror := headMirror(after, regions)
	fresh := 0
	at := 0

	for _, line := range strings.Split(after, "\n") {
		start := at
		at += len(line) + 1

		if tagsAndSpace.ReplaceAllString(line, "") == "" {
			continue
		}

		if key := strings.TrimSpace(timeText.ReplaceAllString(line, "<time/>")); was[key] > 0 {
			was[key]--

			continue
		}

		fresh++

		// <head> is never swapped; app.js copies #mark into it after every
		// swap, so a head line is live exactly when it equals what a live
		// #mark says.
		if mirror[strings.TrimSpace(line)] {
			continue
		}

		if !within(regions, start) {
			t.Errorf("this line changed but sits outside every region htmx refreshes,\n"+
				"so a reader only sees it by reloading %s:\n\t%s", path, strings.TrimSpace(line))
		}
	}

	if fresh == 0 {
		t.Fatal("the state change did not alter this page at all — the probe proves nothing")
	}

	// Something on the page has to actually ASK. Every id above could be
	// named by an hx-select on a page whose poller sits in the chrome, or on
	// no element at all — regions nothing polls are regions nothing refreshes.
	if !strings.Contains(after, "hx-trigger=") {
		t.Error("no hx-trigger on this page, so it never polls at all")
	}
}

var (
	markCarrier = regexp.MustCompile(`<span id="mark" hidden data-icon="([^"]*)" data-prefix="([^"]*)"`)
	titleBase   = regexp.MustCompile(`<meta name="title-base" content="([^"]*)">`)
)

// headMirror is the head lines a live #mark accounts for: the title and the
// favicon link it would copy, and nothing at all when #mark is not inside a
// refreshed region.
func headMirror(body string, regions [][2]int) map[string]bool {
	at := markCarrier.FindStringSubmatchIndex(body)
	if at == nil || !within(regions, at[0]) {
		return nil
	}

	base := titleBase.FindStringSubmatch(body)
	if base == nil {
		return nil
	}

	icon, title := body[at[2]:at[3]], body[at[4]:at[5]]+base[1]

	return map[string]bool{
		"<title>" + title + "</title>":                       true,
		`<link rel="icon" id="favicon" href="` + icon + `">`: true,
	}
}

func within(spans [][2]int, at int) bool {
	for _, span := range spans {
		if at >= span[0] && at < span[1] {
			return true
		}
	}

	return false
}

// startRunningBuild leaves the run RUNNING, which is the state a page open
// across a trigger has to show.
func startRunningBuild(t *testing.T, pipeline *Pipeline) {
	t.Helper()

	err := pipeline.Store.StartRun(context.Background(), store.NewRun{ID: "run-1", JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
}

// TestLiveRegionsAreDrivenByHtmx: the attributes above are inert markup
// unless the library that reads them is actually on the page and actually
// served, which is the seam a template-only assertion never crosses.
//
// The two modifiers are load-bearing and neither is htmx's default. outerMorph
// reconciles the existing DOM instead of replacing it, which is what lets the
// approvals and questions regions — forms somebody is typing a reason into —
// be refreshed at all; a plain outerHTML swap empties the input every 2.5
// seconds. The filter is what stops a forgotten background tab polling this
// server forever. Overlapping polls need no guard of ours: hx-sync defaults to
// `queue first`, so a poll issued while one is in flight is queued rather than
// stacked — serialized, which is what kills the stale-response race — and the
// one after that is dropped.
//
// The SPELLING of the trigger is asserted on every polling page, and it is
// not cosmetic. htmx 4 parses the modifiers with HCON, where a bare token
// holding a dot is a nested PATH: `every 2.5s` becomes {"2":{"5s":true}}, the
// interval is read as the first non-name key, integer-like keys sort first,
// and the poll runs at 2 MILLISECONDS. And a filter is only a filter when it
// is attached to the event name — `every 2.5s [x]` parses the bracket as junk
// and drops the guard. Both shipped, both were invisible to a test that
// checked the attribute was present rather than what it parses to.
func TestLiveRegionsAreDrivenByHtmx(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	startFinishedRun(t, pipeline, "run-live", "build", "succeeded")

	// `/` needs more than one pipeline to be the overview rather than a
	// redirect into the only one.
	overview, _ := testPipelines(t, "app", "infra")

	mcpTab, _, _ := mcpServerPipeline(t, stubRunner{})

	for _, page := range []struct {
		server *Server
		path   string
	}{
		{overview, "/"},
		{overview, "/wall"},
		{server, "/p/demo"},
		{server, "/p/demo/runs"},
		{server, "/p/demo/jobs/build/detail"},
		{server, "/p/demo/runs/run-live"},
		{server, "/p/demo/resources"},
		{server, "/p/demo/approvals"},
		{server, "/p/demo/questions"},
		{mcpTab, "/p/demo/mcp"},
	} {
		path := page.path

		_, body := get(t, page.server, path)

		if !strings.Contains(body, `<script src="/static/htmx.min.js"`) {
			t.Errorf("%s carries hx- attributes but never loads htmx", path)
		}

		for want, cost := range map[string]string{
			`hx-swap="outerMorph"`:                        "a swap empties the form under a reader",
			`hx-trigger="every[!document.hidden] 2500ms"`: "the trigger is not the spelling htmx 4 parses — see above",
			`hx-select-oob="`:                             "nothing outside the region refreshes, so the nav badges go stale",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s is missing %s: %s", path, want, cost)
			}
		}

		assertOOBEntriesMorph(t, path, body)
	}

	for _, asset := range []string{"/static/htmx.min.js", "/static/hx-sse.min.js"} {
		code, _ := get(t, server, asset)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d — the library is referenced but not served", asset, code)
		}
	}

	_, htmx := get(t, server, "/static/htmx.min.js")
	if !strings.Contains(htmx, "hx-select-oob") {
		t.Error("the served htmx does not know hx-select-oob, which every page depends on")
	}

	// Pinned, because every attribute spelling above was verified against
	// THIS parser and 4.x changed the grammar from 2.x without warning. An
	// upgrade should fail here and be re-read, not swap the poll interval out
	// from under seven pages.
	if !strings.Contains(htmx, `version="4.0.0"`) {
		t.Error("the vendored htmx is not the 4.0.0 these attribute spellings were verified against")
	}

	// The run page's transcript rides the EXTENSION, not htmx proper, and the
	// two are separate files: deleting hx-sse.min.js left every poll working
	// and every live run frozen.
	_, ext := get(t, server, "/static/hx-sse.min.js")
	if !strings.Contains(ext, "hx-sse:connect") {
		t.Error("the served extension does not know hx-sse:connect, which the live transcript depends on")
	}
}

// TestResultBoxFetchesItsBodyOnEveryOpen pins the spelling of a lazy result
// box, for the same reason as the poll's above: HCON has broken a trigger in
// this repo before, and presence is not parsing. No `once`: a row re-sent by
// the stream morphs a CLOSED box back to its placeholder, so a box fetched
// once would reopen empty — and reopening is also the retry after a failed
// fetch. The target is the <pre> by id, never the <details>: replacing the
// <summary> drops a keyboard reader's focus to <body>.
func TestResultBoxFetchesItsBodyOnEveryOpen(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-box", JobName: "build"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-box", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "review", StepKind: "agent"},
		{Type: events.TypeAgentResult, StepIndex: 0, StepName: "review", Name: "read_file", Detail: bulkyResult},
	})

	_, body := get(t, server, "/p/demo/runs/run-box")
	box := elementAt(t, body, `class="jsonbox" hx-get=`)

	for _, want := range []string{`hx-trigger="toggle[this.open]"`, `hx-target="#turn-`, `hx-swap="innerHTML"`, `<pre class="json" id="turn-`} {
		if !strings.Contains(box, want) {
			t.Errorf("the result box is missing %s:\n%s", want, box)
		}
	}

	if strings.Contains(box, "once") {
		t.Errorf("the result box fetches only once, so a morphed box reopens empty:\n%s", box)
	}
}

// assertOOBEntriesMorph: an out-of-band entry with no style of its own is
// REPLACED, not morphed. The nav's tabs and the graph's links are focusable,
// and a replacement dropped a keyboard reader's focus to <body> on every poll
// — htmx restores focus only to an element with an id, and then to a
// different node.
func assertOOBEntriesMorph(t *testing.T, path, body string) {
	t.Helper()

	for _, entry := range oobEntries(body) {
		if !strings.HasSuffix(entry, ":outerMorph") {
			t.Errorf("%s refreshes %s by replacement, which drops focus inside it every poll", path, entry)
		}
	}
}

// oobEntries is every hx-select-oob entry on the page, as written.
func oobEntries(body string) []string {
	var entries []string

	for at := 0; ; {
		mark := strings.Index(body[at:], ` hx-select-oob="`)
		if mark < 0 {
			return entries
		}

		mark += at + len(` hx-select-oob="`)

		shut := strings.Index(body[mark:], `"`)
		if shut < 0 {
			return entries
		}

		for _, ref := range strings.Split(body[mark:mark+shut], ",") {
			entries = append(entries, strings.TrimSpace(ref))
		}

		at = mark + shut
	}
}

// #240: htmx 4 processes the page on a 0ms timer when it runs after parsing ended, which is when a deferred script runs — and an extension that had not arrived by then never sees the page, so a run page loaded that way never opened its event stream and showed no output until a reload re-rolled the race. As parser-blocking scripts, in this order, htmx waits for DOMContentLoaded and the extension has registered before it; but a blocking htmx reads its meta config while constructing, so the meta must now precede it.
func TestHtmxAndItsExtensionLoadBeforeThePageIsProcessed(t *testing.T) {
	t.Parallel()

	server, _ := testPipeline(t)

	code, page := get(t, server, "/p/demo")
	if code != http.StatusOK {
		t.Fatalf("GET /p/demo = %d", code)
	}

	core, sse := strings.Index(page, `<script src="/static/htmx.min.js"></script>`), strings.Index(page, `<script src="/static/hx-sse.min.js"></script>`)
	if core < 0 || sse < core {
		t.Error("htmx and its sse extension must load in that order with no defer or async: deferred, the extension can miss htmx's first pass and a live run page never streams")
	}

	if meta := strings.Index(page, `<meta name="htmx-config"`); meta < 0 || meta > core {
		t.Error("the htmx-config meta must come before the htmx script: a blocking htmx reads it while constructing, so a meta below it is never applied")
	}

	_, htmx := get(t, server, "/static/htmx.min.js")
	if !strings.Contains(htmx, `"loading"===document.readyState`) {
		t.Error("the vendored htmx no longer starts by document.readyState: re-read how it initializes before trusting the script order above")
	}
}
