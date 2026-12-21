package web

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/sqlite"
)

// testPipelines builds a server over several pipelines sharing one state
// file, which is what one daemon holding several pipelines
// produces. Each gets one job named after itself, so a page can be checked
// for having reached the right one.
func testPipelines(t *testing.T, names ...string) (*Server, []*Pipeline) {
	t.Helper()

	dir := t.TempDir()
	statePath := filepath.Join(dir, ".steps", "shared.db")
	pipelines := make([]*Pipeline, 0, len(names))

	for _, name := range names {
		path := filepath.Join(dir, name+".yml")
		writeFile(t, path, `
jobs:
  - name: `+name+`-job
    plan:
      - task: work
        run: "true"
`)

		cfg, err := config.LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig(%s): %v", name, err)
		}

		st, err := sqlite.OpenStore(statePath, name)
		if err != nil {
			t.Fatalf("OpenStore(%s): %v", name, err)
		}

		t.Cleanup(func() { _ = st.Close() })

		pipelines = append(pipelines, NewPipeline(name, path, cfg, st, events.New(nil)))
	}

	server, err := New(pipelines, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return server, pipelines
}

// TestRootRedirectsForASinglePipeline is the common case, and the reason the
// root adapts rather than always becoming a feed: with one pipeline served,
// an overview is a list of one and a click in front of everything useful.
func TestRootRedirectsForASinglePipeline(t *testing.T) {
	t.Parallel()

	server, _ := testPipeline(t)

	code, _ := get(t, server, "/")
	if code != http.StatusFound {
		t.Fatalf("GET / = %d, want a redirect straight to the only pipeline", code)
	}
}

// TestRootListsWhatTheStateFileHolds: with several pipelines served, the root
// stops guessing. It used to redirect to whichever slug sorted first, which
// is an arbitrary answer to a question the operator did not ask.
func TestRootListsEveryServedPipeline(t *testing.T) {
	t.Parallel()

	server, _ := testPipelines(t, "app", "infra")

	code, body := get(t, server, "/")
	if code != http.StatusOK {
		t.Fatalf("GET / = %d, want an overview rather than a redirect", code)
	}

	for _, slug := range []string{"app", "infra"} {
		if !strings.Contains(body, `/p/`+slug) {
			t.Errorf("the overview does not link to /p/%s", slug)
		}
	}
}

// TestPipelinesAreListedByName: set order is an accident of who typed first, and every list of pipelines — the overview, the switcher, `steps pipeline list` — reads the same way whatever it was.
func TestPipelinesAreListedByName(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "infra", "app")

	_, page := get(t, server, "/")

	for what, pair := range map[string][2]string{
		"overview": {`<a href="/p/app">app</a>`, `<a href="/p/infra">infra</a>`},
		"switcher": {`<span class="slug">app</span>`, `<span class="slug">infra</span>`},
	} {
		first, second := strings.Index(page, pair[0]), strings.Index(page, pair[1])
		if first < 0 || second < 0 || first > second {
			t.Errorf("the %s does not list app before infra", what)
		}
	}

	_, api := get(t, server, "/api/pipelines")

	first, second := strings.Index(api, `"name":"app"`), strings.Index(api, `"name":"infra"`)
	if first < 0 || second < 0 || first > second {
		t.Errorf("the API does not list app before infra: %s", api)
	}

	if !strings.Contains(api, `"from":"`+pipelines[0].Path()+`"`) || pipelines[0].Path() == "" {
		t.Errorf("the API does not say where infra was set from: %s", api)
	}
}

// TestRootFeedSpansPipelines is the view #85 exists for: one feed, newest
// first, every row saying which pipeline it belongs to. A row that cannot
// name its pipeline is a row nobody can follow.
func TestRootFeedSpansPipelines(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "app", "infra")
	ctx := t.Context()

	for _, seed := range []struct {
		pipeline *Pipeline
		id       string
		job      string
	}{
		{pipelines[0], "app-1", "app-job"},
		{pipelines[1], "infra-1", "infra-job"},
		{pipelines[0], "app-2", "app-job"},
	} {
		err := seed.pipeline.Store.StartRun(ctx, store.NewRun{ID: seed.id, JobName: seed.job, Workspace: t.TempDir()})
		if err != nil {
			t.Fatalf("StartRun(%s): %v", seed.id, err)
		}
	}

	_, body := get(t, server, "/")

	for _, id := range []string{"app-1", "infra-1", "app-2"} {
		if !strings.Contains(body, id) {
			t.Errorf("the feed is missing run %s", id)
		}
	}

	// Newest first, and interleaved — ordering by pipeline would put both of
	// app's runs together and still contain all three ids.
	first := strings.Index(body, "app-2")
	second := strings.Index(body, "infra-1")
	third := strings.Index(body, "app-1")

	if first >= second || second >= third {
		t.Errorf("feed order is app-2@%d, infra-1@%d, app-1@%d; want newest first", first, second, third)
	}

	// Each run has to be reachable, which means the row carries its pipeline.
	for _, want := range []string{"/p/app/runs/app-2", "/p/infra/runs/infra-1"} {
		if !strings.Contains(body, want) {
			t.Errorf("the feed does not link %s", want)
		}
	}
}

// TestRootFeedIgnoresUnservedPipelines: a state file may hold a pipeline this
// process was not given. Showing its runs would put rows on the page with no
// route behind them, and — because the feed is bounded — would crowd out runs
// of pipelines the operator IS looking at.
func TestRootFeedIgnoresUnservedPipelines(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "app", "infra")

	// A third pipeline writing into the same file, served by nobody here.
	other, err := sqlite.OpenStore(filepath.Join(filepath.Dir(pipelines[0].Path()), ".steps", "shared.db"), "unserved")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	t.Cleanup(func() { _ = other.Close() })

	err = other.StartRun(t.Context(), store.NewRun{ID: "unserved-1", JobName: "secret", Workspace: t.TempDir()})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	_, body := get(t, server, "/")

	if strings.Contains(body, "unserved-1") {
		t.Error("the feed shows a run from a pipeline this process does not serve")
	}
}

// TestSearchSpansServedPipelines: the palette used to answer only about the
// pipeline whose page you happened to be on, so finding a job in the other
// one meant knowing it existed and navigating there first — the jump palette
// could not jump anywhere it had not already taken you.
func TestSearchSpansServedPipelines(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "app", "infra")

	err := pipelines[1].Store.StartRun(t.Context(), store.NewRun{ID: "infra-run", JobName: "infra-job", Workspace: t.TempDir()})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	// Searching from app's page for something only infra has.
	code, body := get(t, server, "/p/app/search?q=infra-job")
	if code != http.StatusOK {
		t.Fatalf("search = %d", code)
	}

	if !strings.Contains(body, `"url":"/p/infra/jobs/infra-job"`) {
		t.Errorf("search from app did not find infra's job: %s", body)
	}

	if !strings.Contains(body, `"url":"/p/infra/runs/infra-run"`) {
		t.Errorf("search from app did not find infra's run: %s", body)
	}

	// A hit in another pipeline has to say so, or the palette offers two
	// identically-named jobs with no way to tell them apart. Asserted on the
	// hint VALUE: "the body mentions infra" was already implied by the two
	// assertions above, so it could not fail.
	if !strings.Contains(body, `"name":"infra-job","hint":"infra"`) {
		t.Errorf("a cross-pipeline job hit does not name its pipeline: %s", body)
	}

	if !strings.Contains(body, `"hint":"infra running"`) {
		t.Errorf("a cross-pipeline run hit does not name its pipeline: %s", body)
	}

	// ...and the current pipeline's own hits do not, since repeating the page
	// you are already on is noise.
	_, own := get(t, server, "/p/infra/search?q=infra-job")
	if !strings.Contains(own, `"name":"infra-job","hint":""`) {
		t.Errorf("a hit in the current pipeline carries a redundant hint: %s", own)
	}
}

// TestSearchReachesOtherPipelinesPastTheCap is the defect the first version
// of this feature shipped with: the cap is global and the current pipeline
// went first, so its own runs — up to searchRunDepth of them — filled every
// slot and no neighbour was ever reached. Only a fixture with no history
// could miss it.
func TestSearchReachesOtherPipelinesPastTheCap(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "app", "infra")

	for i := range searchHitLimit + 5 {
		id := fmt.Sprintf("app-run-%02d", i)

		err := pipelines[0].Store.StartRun(t.Context(), store.NewRun{ID: id, JobName: "app-job", Workspace: t.TempDir()})
		if err != nil {
			t.Fatalf("StartRun(%s): %v", id, err)
		}
	}

	_, body := get(t, server, "/p/app/search?q=job")

	if !strings.Contains(body, `"url":"/p/infra/jobs/infra-job"`) {
		t.Errorf("a pipeline with more than a screenful of runs never reaches its neighbour: %s", body)
	}
}

// TestSearchFiltersOnThePipelineFromEitherSide: the hint carries the slug
// only for OTHER pipelines, so filtering on what is RENDERED made the same
// query answer differently depending on which page it was typed on — and it
// stopped working on the one page where an operator is most likely to type
// that pipeline's name.
func TestSearchFiltersOnThePipelineFromEitherSide(t *testing.T) {
	t.Parallel()

	server, _ := testPipelines(t, "app", "infra")

	for _, from := range []string{"app", "infra"} {
		_, body := get(t, server, "/p/"+from+"/search?q=infra")

		if !strings.Contains(body, `"url":"/p/infra/jobs/infra-job"`) {
			t.Errorf("searching for infra from %s did not find its job: %s", from, body)
		}
	}
}

// TestSearchPrefersTheCurrentPipeline pins the ordering the result cap makes
// matter. Results are bounded, so a busy neighbour must not push the jobs of
// the pipeline you are actually looking at off the end.
func TestSearchPrefersTheCurrentPipeline(t *testing.T) {
	t.Parallel()

	server, _ := testPipelines(t, "app", "infra")

	// "-job" matches both pipelines' jobs.
	_, body := get(t, server, "/p/infra/search?q=-job")

	own := strings.Index(body, `"/p/infra/jobs/infra-job"`)
	other := strings.Index(body, `"/p/app/jobs/app-job"`)

	if own < 0 || other < 0 {
		t.Fatalf("search did not return both jobs: %s", body)
	}

	if own > other {
		t.Errorf("the current pipeline's job ranked after the other one's (%d vs %d)", own, other)
	}
}

// TestRunPageMarksAWrappedUpStep: a step that ran out of turns and was asked
// to answer from what it had is a DEGRADED answer, and afterwards it is
// indistinguishable from a confident one. The runner records wrapped_up for
// exactly that reason (see agentResultRecord) and the page never showed it,
// so the one signal that tells "the model had nothing more to say" from "the
// model was cut off" existed only in the database.
func TestRunPageMarksAWrappedUpStep(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-wrap", JobName: "build", Workspace: t.TempDir()})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-wrap", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1, Status: "succeeded", Hash: "wrap-hash"},
	})

	mustRecordResult(t, pipeline, "wrap-hash", map[string]any{"response": "partial", "turns": 30, "wrapped_up": true})

	code, body := get(t, server, "/p/demo/runs/run-wrap")
	if code != http.StatusOK {
		t.Fatalf("run page = %d", code)
	}

	if !strings.Contains(body, `<span class="note spendwarn"`) {
		t.Errorf("the run page does not mark a wrapped-up step: %s", body)
	}
}

// TestRunPageLeavesAnOrdinaryStepAlone is the other half: the marker means
// something only if a step that finished on its own does not carry it.
func TestRunPageLeavesAnOrdinaryStepAlone(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-ok", JobName: "build", Workspace: t.TempDir()})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-ok", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1, Status: "succeeded", Hash: "ok-hash"},
	})

	mustRecordResult(t, pipeline, "ok-hash", map[string]any{"response": "all done", "turns": 4})

	_, body := get(t, server, "/p/demo/runs/run-ok")
	if strings.Contains(body, `<span class="note spendwarn"`) {
		t.Error("a step that finished on its own was marked as stopped early")
	}
}

// mustRecordResult records a node carrying one agent step's result, which is
// where the runner puts wrapped_up.
func mustRecordResult(t *testing.T, pipeline *Pipeline, hash string, result map[string]any) {
	t.Helper()

	err := pipeline.Store.RecordNode(t.Context(),
		store.NodeRecord{Hash: hash, Kind: "agent", Resource: "reviewer"},
		"build", "succeeded", result, nil)
	if err != nil {
		t.Fatalf("RecordNode(%s): %v", hash, err)
	}
}

// agentJobPipeline is one job whose plan runs an agent, with the dials split
// across the agent and the step the way a real pipeline splits them.
func agentJobPipeline(t *testing.T) *Server {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "demo.yml")

	// Three agents because the budget column has three states and they are not
	// interchangeable: a hosted agent takes budget.tokens, a cli agent takes
	// budget.usd (validation rejects each on the other), and an agent with
	// neither must read as uncapped rather than as zero.
	writeFile(t, path, `
agents:
  - name: reviewer
    source: { model: openrouter/qwen/qwen3.7-flash }
    max_turns: 17
    max_context_bytes: 400000
    budget: { tokens: 2000000 }
  - name: builder
    source: { model: "@claude/sonnet" }
    budget: { usd: 12.5 }
  - name: drifter
    source: { model: openrouter/qwen/qwen3.7-flash }

jobs:
  - name: review
    plan:
      - agent: reviewer
        max_turns: 8
        timeout: 20m
        messages: ["go"]
      - agent: reviewer
        messages: ["again"]
      - agent: builder
        messages: ["build"]
      - agent: drifter
        messages: ["drift"]
`)

	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	st, err := sqlite.OpenStore(filepath.Join(dir, ".steps", "state.db"), "demo")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	t.Cleanup(func() { _ = st.Close() })

	server, err := New([]*Pipeline{NewPipeline("demo", path, cfg, st, events.New(nil))}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return server
}

// agentSpendPipeline is a pipeline whose agent step has a budget, LOADED from
// disk so the config carries a real revision — the step's ceiling is
// gated on the run's sha matching it, and a hand-built Config has none.
func agentSpendPipeline(t *testing.T) (*Server, *Pipeline) {
	t.Helper()

	return serverFromYAML(t, `
agents:
  - name: reviewer
    source: { model: openrouter/qwen/qwen3.7-flash }
    budget: { tokens: 2000000 }
  - name: drifter
    source: { model: openrouter/qwen/qwen3.7-flash }

jobs:
  - name: review
    plan:
      - agent: reviewer
        messages: ["go"]
      - agent: drifter
        messages: ["go"]
`)
}

// serverFromYAML serves one pipeline written from the YAML, loaded from disk
// the way `steps web` loads it, so the config carries a real revision and the
// store knows it.
func serverFromYAML(t *testing.T, yaml string) (*Server, *Pipeline) {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "demo.yml")

	writeFile(t, path, yaml)

	cfg, err := config.Load(path, "demo", nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	st, err := sqlite.OpenStore(filepath.Join(dir, ".steps", "state.db"), "demo")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	t.Cleanup(func() { _ = st.Close() })

	// Interned the way a real load interns it: runs.revision_id is resolved by
	// looking the sha up in pipeline_revisions, so a run started against a
	// revision nobody recorded reads back with no config sha at all.
	err = st.RecordRevision(t.Context(), cfg.Revision.SHA, cfg.Revision.Source, nil)
	if err != nil {
		t.Fatalf("RecordRevision: %v", err)
	}

	pipeline := NewPipeline("demo", path, cfg, st, events.New(nil))

	server, err := New([]*Pipeline{pipeline}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return server, pipeline
}

// TestJobPageShowsResolvedAgentDials answers "why did this step stop at N
// turns" on the page, rather than by cross-referencing the step, the agent,
// and a default constant in Go. The values shown are the RESOLVED ones, which
// is the whole point — the step's 8 turns win over the agent's 30, and the
// agent's context ceiling applies because the step states none.
func TestJobPageShowsResolvedAgentDials(t *testing.T) {
	t.Parallel()

	server := agentJobPipeline(t)

	code, body := get(t, server, "/p/demo/jobs/review/detail")
	if code != http.StatusOK {
		t.Fatalf("job page = %d", code)
	}

	// The step's own max_turns wins over the agent's...
	if !strings.Contains(body, ">8<") {
		t.Errorf("the job page does not show the resolved turn cap of 8: %s", body)
	}

	// ...and the second step, which states none, inherits the AGENT's. 17
	// rather than 30 on purpose: 30 is defaultMaxAgentTurns, so a fixture
	// using it cannot tell the agent tier from the built-in constant, and a
	// regression dropping the agent lookup entirely would pass.
	if !strings.Contains(body, ">17<") {
		t.Errorf("the job page does not show the agent's own turn cap: %s", body)
	}

	// Inherited from the agent, since the step states none.
	if !strings.Contains(body, "400,000") {
		t.Error("the job page does not show the inherited context ceiling")
	}

	if !strings.Contains(body, "20m") {
		t.Error("the job page does not show the step's deadline")
	}
}

// TestJobPageShowsTheBudgetEachStepRunsUnder is the other half of "why did
// this step stop", and the half the page could not answer at all.
//
// A budget is the ceiling that binds when max_turns: does not, and for a CLI
// agent it is the ONLY one that binds: budget.tokens is a load error for a
// @cli source (nothing counts tokens until the subprocess exits) and a job
// budget is tokens-only, so a cli agent with no budget.usd is held by wall
// clock alone. A page that lists every other dial and omits this one is at its
// least useful for the step most able to spend.
func TestJobPageShowsTheBudgetEachStepRunsUnder(t *testing.T) {
	t.Parallel()

	server := agentJobPipeline(t)

	code, body := get(t, server, "/p/demo/jobs/review/detail")
	if code != http.StatusOK {
		t.Fatalf("job page = %d", code)
	}

	// A hosted agent's ceiling, in the unit it is actually metered in.
	if !strings.Contains(body, "2,000,000 tokens") {
		t.Errorf("the job page does not show the hosted agent's token budget: %s", body)
	}

	// A cli agent's, in the other unit — and not silently rendered as tokens,
	// which is the mistake one shared column invites.
	if !strings.Contains(body, "$12.50") {
		t.Errorf("the job page does not show the cli agent's dollar budget: %s", body)
	}

	// And the state that matters most: no ceiling at all reads as a word. A 0
	// in a limit column says "nothing allowed", the exact opposite — and the
	// cell is matched with its delimiters because every token figure on the
	// page ends in "0 tokens".
	if strings.Contains(body, ">0 tokens<") {
		t.Errorf("an agent with no budget renders a zero ceiling: %s", body)
	}

	if !strings.Contains(body, "uncapped") {
		t.Errorf("an agent with no budget does not read as uncapped: %s", body)
	}
}

// TestJobPageSaysWhatATurnIs guards a word that means two different things in
// one column.
//
// A hosted agent's turn is one request/tool-execute round driven in this
// process. A CLI agent's is whatever the child reports as num_turns -- one per
// tool ROUND, pooled across every message: in the step -- which in practice
// runs an order of magnitude higher for the same work. The column cannot show
// two units, so it says which is which; without that, 30 beside a @claude
// source reads as generous and is not.
func TestJobPageSaysWhatATurnIs(t *testing.T) {
	t.Parallel()

	server := agentJobPipeline(t)

	_, body := get(t, server, "/p/demo/jobs/review/detail")

	if !strings.Contains(body, "tool round") {
		t.Errorf("the Turns column does not say a cli counts turns differently: %s", body)
	}
}

// TestSpendRowMarksAStepThatFailedAfterItsLastAnswer keeps a step's spend
// from contradicting the run beside it.
//
// finish_reason is the PROVIDER's word about the last request that completed,
// and for a cli agent it is the last INVOCATION's -- so a step whose first
// message finished cleanly and then died against a pooled ceiling, before the
// second message was ever asked, records "success" on a step that failed. The
// panel rendered that verbatim next to a failed run.
//
// The provider's word is not overwritten: it is a fact about a request, and
// replacing it with steps' verdict on the step would put two vocabularies in
// one column. A second signal is added instead, which is what the neighbouring
// "truncated" decoration already does.
func TestSpendRowMarksAStepThatFailedAfterItsLastAnswer(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-ceiling", JobName: "build", Workspace: t.TempDir()})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-ceiling", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 2, StepName: "implementer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 2, StepName: "implementer", StepKind: "agent", StepID: 1, Status: "failed"},
	})

	mustRecordResult(t, pipeline, "ceiling-hash", map[string]any{"response": "a plan"})

	// What the run actually recorded: the child's first message succeeded and
	// reported its own spend, and the step then died on the pooled ceiling.
	err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
		RunID: "run-ceiling", StepIndex: 2, StepName: "implementer", JobName: "build",
		NodeHash: "ceiling-hash", ModelReq: "opus", Total: 2333801, FinishReason: "success",
	})
	if err != nil {
		t.Fatalf("RecordAgentUsage: %v", err)
	}

	code, body := get(t, server, "/p/demo/runs/run-ceiling")
	if code != http.StatusOK {
		t.Fatalf("run page = %d", code)
	}

	// The premise, asserted rather than assumed: without the spend row there
	// is no column for either signal to be wrong in, and the test would pass
	// against a page that rendered neither.
	if !strings.Contains(body, `class="note usage"`) {
		t.Fatalf("the step row carries no spend to assert about: %s", body)
	}

	// The whole cell, not either word alone: "failed" appears on the step row
	// as a CSS class and "success" is the reason being annotated, so matching
	// either separately passes against a page that draws neither signal.
	if !strings.Contains(body, "success \u2014 step failed") {
		t.Errorf("the step's spend reports success on a step that failed, with nothing saying otherwise: %s", body)
	}
}

// TestSpendRowLeavesASucceededStepAlone is the other half: the marker says
// something only if the ordinary case does not carry it. Every agent step that
// works reports a finish reason, so a marker that fires on all of them is
// noise on every run in the pipeline.
func TestSpendRowLeavesASucceededStepAlone(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-fine", JobName: "build", Workspace: t.TempDir()})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-fine", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 2, StepName: "implementer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 2, StepName: "implementer", StepKind: "agent", StepID: 1, Status: "succeeded"},
	})

	mustRecordResult(t, pipeline, "fine-hash", map[string]any{"response": "done"})

	err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
		RunID: "run-fine", StepIndex: 2, StepName: "implementer", JobName: "build",
		NodeHash: "fine-hash", ModelReq: "opus", Total: 1200, FinishReason: "success",
	})
	if err != nil {
		t.Fatalf("RecordAgentUsage: %v", err)
	}

	_, body := get(t, server, "/p/demo/runs/run-fine")

	if strings.Contains(body, "step failed") {
		t.Errorf("a step that succeeded carries the failed-after marker: %s", body)
	}
}

// TestSpendPanelShowsTheCeilingWhenTheConfigStillMatches puts the number
// beside the ceiling it was spent against.
//
// A cost with nothing to read it against answers no question: $2.83 of
// unlimited and $2.83 of $3 are the same cell, and the run page is where a
// reader is standing when a step dies on a ceiling.
//
// The ceiling comes from the LIVE configuration, which is only the truth for a
// run that opened against it — so it is shown only when the run's recorded
// config sha still matches, and withheld otherwise. That gate is the whole
// design: a revision stores its source but not its include files, and
// internal/config can only load from a path, so a historical run's ceiling
// cannot honestly be reconstructed today. Silently rendering today's ceiling
// on last week's failure would be wrong exactly when the column is consulted.
func TestSpendPanelShowsTheCeilingWhenTheConfigStillMatches(t *testing.T) {
	t.Parallel()

	server, pipeline := agentSpendPipeline(t)
	ctx := t.Context()

	sha := pipeline.Config().Revision.SHA
	if sha == "" {
		t.Fatal("the loaded config carries no revision to match against")
	}

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-cap", JobName: "review", Workspace: t.TempDir(), ConfigSHA: sha})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-cap", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1, Status: "succeeded"},
	})

	mustRecordResult(t, pipeline, "cap-hash", map[string]any{"response": "done"})

	err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
		RunID: "run-cap", StepIndex: 0, StepName: "reviewer", JobName: "review",
		NodeHash: "cap-hash", ModelReq: "opus", Total: 500000, FinishReason: "success",
	})
	if err != nil {
		t.Fatalf("RecordAgentUsage: %v", err)
	}

	_, body := get(t, server, "/p/demo/runs/run-cap")
	body = openBodies(t, server, body)

	if !strings.Contains(body, "2,000,000") {
		t.Errorf("the step's spend does not show the ceiling the step ran under: %s", body)
	}
}

// TestAgentCeilingsRecordsUncappedAgentsToo is the producing half of that
// doctrine: absence from the map has to keep meaning "unresolved", so an agent
// the configuration says has no ceiling is present with an empty value rather
// than left out. Dropping it makes every uncapped agent indistinguishable from
// a step whose name resolves to no agent at all.
func TestAgentCeilingsRecordsUncappedAgentsToo(t *testing.T) {
	t.Parallel()

	_, pipeline := agentSpendPipeline(t)
	cfg := pipeline.Config()

	ceilings, drifted := agentCeilings(cfg, "review", cfg.Revision.SHA)
	if drifted {
		t.Fatal("the loaded config reports as drifted against its own sha")
	}

	if got := ceilings["reviewer"]; got != "2,000,000 tokens" {
		t.Errorf("ceilings[reviewer] = %q, want the agent's budget", got)
	}

	got, known := ceilings["drifter"]
	if !known {
		t.Error("an agent with no budget is absent from the map, which reads as unresolved")
	}

	if got != "" {
		t.Errorf("ceilings[drifter] = %q, want empty — it has no ceiling", got)
	}
}

// TestSpendPanelNeverCallsAnUnknownCeilingUncapped is the doctrine of this
// column, asserted against the case that keeps finding a way around it.
//
// Ceilings are the AGENT's, and agent_usage records a STEP name. Those agree
// for an ordinary step and disagree for an across: cell — which renames itself
// "<agent> [k=v]" unless its name: template references an axis, in which case
// it takes an arbitrary name matching neither. A lookup miss that renders as
// "uncapped" states the opposite of the truth for a step that has a ceiling,
// on the run where the ceiling is why it died. Unknown must read as unknown.
func TestSpendPanelNeverCallsAnUnknownCeilingUncapped(t *testing.T) {
	t.Parallel()

	view := runView{
		Ceilings: map[string]string{"reviewer": "$3.00", "drifter": ""},
	}

	if got, known := view.ceilingFor("reviewer"); !known || got != "$3.00" {
		t.Errorf("ceilingFor(agent) = %q/%v, want the agent's own ceiling", got, known)
	}

	// A cell that renamed itself resolves through the agent underneath it.
	if got, known := view.ceilingFor("reviewer [shard=a]"); !known || got != "$3.00" {
		t.Errorf("ceilingFor(cell) = %q/%v, want the agent's ceiling", got, known)
	}

	// An agent the config says has no ceiling is KNOWN to be uncapped.
	if got, known := view.ceilingFor("drifter"); !known || got != "" {
		t.Errorf("ceilingFor(uncapped agent) = %q/%v, want known and empty", got, known)
	}

	// A name that resolves to no agent at all is not uncapped, it is unknown —
	// an across: cell whose name: template names an axis takes a name matching
	// neither the agent nor the "[k=v]" shape.
	if _, known := view.ceilingFor("review-shard-a"); known {
		t.Error("a step whose ceiling could not be resolved reports as uncapped")
	}
}

// TestSpendPanelWithholdsTheCeilingAfterAnEdit is the half that keeps the
// column honest, and the reason it exists at all.
//
// "What was this capped at when it failed?" is the question the column is
// consulted for, so answering it with a number from a configuration the run
// never saw is worse than answering nothing. A run whose sha does not match
// says the config changed instead.
func TestSpendPanelWithholdsTheCeilingAfterAnEdit(t *testing.T) {
	t.Parallel()

	server, pipeline := agentSpendPipeline(t)
	ctx := t.Context()

	// Interned, so the run genuinely carries the older sha rather than none —
	// runs.revision_id resolves by lookup, and an unrecorded sha reads back
	// empty, which is a different state (see agentCeilings).
	err := pipeline.Store.RecordRevision(ctx, "a-sha-from-an-older-file", "agents: []\n", nil)
	if err != nil {
		t.Fatalf("RecordRevision: %v", err)
	}

	err = pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-old", JobName: "review", Workspace: t.TempDir(), ConfigSHA: "a-sha-from-an-older-file"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-old", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1, Status: "succeeded"},
	})

	mustRecordResult(t, pipeline, "old-hash", map[string]any{"response": "done"})

	err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
		RunID: "run-old", StepIndex: 0, StepName: "reviewer", JobName: "review",
		NodeHash: "old-hash", ModelReq: "opus", Total: 500000, FinishReason: "success",
	})
	if err != nil {
		t.Fatalf("RecordAgentUsage: %v", err)
	}

	_, body := get(t, server, "/p/demo/runs/run-old")
	body = openBodies(t, server, body)

	if strings.Contains(body, "2,000,000") {
		t.Errorf("the step's spend shows a ceiling from a config this run never opened against: %s", body)
	}

	if !strings.Contains(body, "config changed") {
		t.Errorf("the step's spend withholds the ceiling without saying why: %s", body)
	}
}

// TestJobPageOmitsDialsWithoutAgents keeps the section off a job that has no
// agent step, rather than rendering an empty table on every ordinary job.
func TestJobPageOmitsDialsWithoutAgents(t *testing.T) {
	t.Parallel()

	server, _ := testPipeline(t)

	_, body := get(t, server, "/p/demo/jobs/build/detail")
	if strings.Contains(body, "Agent dials") {
		t.Error("a job with no agent steps renders the dials section")
	}
}

// TestLiveStreamCarriesWrappedUp is internal/web's standing rule asserted:
// anything the server draws for a finished step, the stream has to draw too.
// The marker was reload-only, so a reader watching an agent exhaust its turn
// budget saw the wrap-up answer arrive looking exactly like a confident one
// — and the fact was already in the map answerFor decodes, dropped on the
// floor beside the response it did take.
func TestLiveStreamCarriesWrappedUp(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-live-wrap", JobName: "build"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-live-wrap", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1, Status: "succeeded", Hash: "live-wrap-hash"},
	})

	mustRecordResult(t, pipeline, "live-wrap-hash", map[string]any{"response": "partial", "wrapped_up": true})

	err = pipeline.Store.FinishRun(ctx, "run-live-wrap", "succeeded")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	stream := sseHTML(streamOf(t, server, "/p/demo/runs/run-live-wrap/events"))
	if !strings.Contains(stream, `<span class="note spendwarn"`) {
		t.Errorf("the stream does not mark a wrapped-up step: %q", stream)
	}
}

// TestLiveStreamCarriesWrappedUpForACachedStep is the same invariant for the
// case a "finished" gate misses. An agent step that HITS THE CACHE publishes
// step.skipped carrying its node hash, and the server-rendered page reads
// that node's result for a skipped row exactly as it does for a finished one
// — so the badge appeared on reload and not live, which is the divergence
// this package's rule exists to forbid.
func TestLiveStreamCarriesWrappedUpForACachedStep(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-cached-wrap", JobName: "build"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-cached-wrap", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepSkipped, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1, Status: "skipped", Hash: "cached-wrap-hash", Text: "cached"},
	})

	mustRecordResult(t, pipeline, "cached-wrap-hash", map[string]any{"response": "partial", "wrapped_up": true})

	err = pipeline.Store.FinishRun(ctx, "run-cached-wrap", "succeeded")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	// The page a reader who reloaded sees.
	_, page := get(t, server, "/p/demo/runs/run-cached-wrap")
	if !strings.Contains(page, `<span class="note spendwarn"`) {
		t.Fatalf("the rendered page does not mark a cached wrapped-up step: %s", page)
	}

	// ...and the stream a reader who watched sees.
	stream := sseHTML(streamOf(t, server, "/p/demo/runs/run-cached-wrap/events"))
	if !strings.Contains(stream, `<span class="note spendwarn"`) {
		t.Errorf("the stream does not mark a cached wrapped-up step: %q", stream)
	}
}

// TestGlobalPagesKeepAWayBack: the overview and /docs both sit above
// `/p/:pipeline`, so there is no current pipeline to build the shell's tabs,
// switcher and jump palette from. Rendered raw they emit "/p//..." links,
// every one of which 404s — and the palette's own error handling then
// swallows the HTML error page, so it shows nothing and says nothing. The
// page that lists the pipelines was the worst place to lose the way to them.
func TestGlobalPagesKeepAWayBack(t *testing.T) {
	t.Parallel()

	server, _ := testPipelines(t, "app", "infra")

	for _, page := range []string{"/", "/docs/README.md"} {
		_, body := get(t, server, page)

		for _, dead := range []string{`href="/p/"`, "/p//approvals", "/p//resources", "/p//search"} {
			if strings.Contains(body, dead) {
				t.Errorf("%s renders the dead link %q", page, dead)
			}
		}
	}
}

// TestSpendPanelCeilingReachesAnAcrossCell crosses the seam the ceiling
// column is built on: ceilings are keyed by the AGENT a step resolves through
// and spend is recorded under the name the step is KNOWN by, and an across:
// cell is the case where those two are different strings (config.nameCell
// renames it to "<agent> [k=v]"). A missed lookup does not render as a blank
// — it falls through to "uncapped", which is the opposite of the truth and
// the one word this column exists to avoid printing.
func TestSpendPanelCeilingReachesAnAcrossCell(t *testing.T) {
	t.Parallel()

	server, pipeline := agentSpendPipeline(t)
	ctx := t.Context()

	sha := pipeline.Config().Revision.SHA

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-cell", JobName: "review", Workspace: t.TempDir(), ConfigSHA: sha})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-cell", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer [shard=a]", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer [shard=a]", StepKind: "agent", StepID: 1,
			Status: "succeeded"},
	})

	mustRecordResult(t, pipeline, "cell-hash", map[string]any{"response": "done"})

	err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
		RunID: "run-cell", StepIndex: 0, StepName: "reviewer [shard=a]", JobName: "review",
		NodeHash: "cell-hash", ModelReq: "opus", Total: 500000, FinishReason: "success",
	})
	if err != nil {
		t.Fatalf("RecordAgentUsage: %v", err)
	}

	_, body := get(t, server, "/p/demo/runs/run-cell")
	body = openBodies(t, server, body)

	if !strings.Contains(body, "2,000,000") {
		t.Errorf("a matrix cell's row does not show the ceiling its agent runs under: %s", body)
	}

	if strings.Contains(body, "uncapped") {
		t.Errorf("a capped matrix cell is reported as uncapped: %s", body)
	}
}

// TestSpendPanelDoesNotBlameASiblingCell: every cell of an across: and every
// member of an ensemble: is handed the block's OWN plan index, so a `failed`
// set keyed on the index alone marked all of them when one failed — the
// "step failed" annotation drawn beside four rows that succeeded, which the
// marker is worthless if it does.
func TestSpendPanelDoesNotBlameASiblingCell(t *testing.T) {
	t.Parallel()

	server, pipeline := agentSpendPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-cells", JobName: "review", Workspace: t.TempDir()})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-cells", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer [shard=a]", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer [shard=b]", StepKind: "agent", StepID: 2},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer [shard=a]", StepKind: "agent", StepID: 1,
			Status: "succeeded"},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer [shard=b]", StepKind: "agent", StepID: 2,
			Status: "failed", Text: "the model gave up"},
	})

	for _, cell := range []string{"reviewer [shard=a]", "reviewer [shard=b]"} {
		mustRecordResult(t, pipeline, "hash-"+cell, map[string]any{"response": "done"})

		err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
			RunID: "run-cells", StepIndex: 0, StepName: cell, JobName: "review",
			NodeHash: "hash-" + cell, ModelReq: "opus", Total: 10, FinishReason: "stop",
		})
		if err != nil {
			t.Fatalf("RecordAgentUsage: %v", err)
		}
	}

	_, body := get(t, server, "/p/demo/runs/run-cells")

	// The exact cell text, not the bare words: `class="step failed"` on the
	// transcript row above it matches a looser search.
	if marked := strings.Count(body, "— step failed"); marked != 1 {
		t.Errorf("one cell failed and %d spend rows say so: %s", marked, body)
	}
}

// TestSpendPanelSaysNothingWithoutAFinishReason: a provider that reported
// nothing gets a row of zeros on purpose (saveAgentUsage), and a step killed
// by timeout: is the common producer of one. Annotating that empty cell drew
// a dangling " — step failed" under a tooltip quoting a word never said.
func TestSpendPanelSaysNothingWithoutAFinishReason(t *testing.T) {
	t.Parallel()

	server, pipeline := agentSpendPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-quiet", JobName: "review", Workspace: t.TempDir()})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-quiet", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1,
			Status: "aborted", Text: "context deadline exceeded"},
	})

	mustRecordResult(t, pipeline, "quiet-hash", map[string]any{"response": "done"})

	err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
		RunID: "run-quiet", StepIndex: 0, StepName: "reviewer", JobName: "review",
		NodeHash: "quiet-hash", ModelReq: "opus", Total: 10,
	})
	if err != nil {
		t.Fatalf("RecordAgentUsage: %v", err)
	}

	_, body := get(t, server, "/p/demo/runs/run-quiet")

	if strings.Contains(body, "— step failed") {
		t.Errorf("a row with no finish reason is annotated as if the provider had said one: %s", body)
	}
}

// TestSpendPanelDoesNotBlameASiblingMember is the collision the cell's
// coordinates cannot save: every member of an ensemble: (and every branch of
// an in_parallel:) is handed the block's index, and two of them may name the
// SAME agent — so the pair a spend row is joined on is shared, and one
// member's failure was drawn beside the one that succeeded. The node tells
// them apart: a usage row always records its hash, and a step publishes the
// same hash on its finish, failed or not. A step with no hash — a failure
// before its node, or a run recorded before failures published one — falls
// back to its (index, name) for the rows no hashed step claimed.
func TestSpendPanelDoesNotBlameASiblingMember(t *testing.T) {
	t.Parallel()

	server, pipeline := agentSpendPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-members", JobName: "review", Workspace: t.TempDir()})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-members", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 2},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1,
			Status: "succeeded", Hash: "hash-for"},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 2,
			Status: "failed", Hash: "hash-against", Text: "the model gave up"},
		{Type: events.TypeStepStarted, StepIndex: 1, StepName: "fixer", StepKind: "agent", StepID: 3},
		{Type: events.TypeStepFinished, StepIndex: 1, StepName: "fixer", StepKind: "agent", StepID: 3,
			Status: "failed", Text: "the fixer gave up"},
	})

	mustRecordResult(t, pipeline, "hash-orphan", map[string]any{"response": "done"})

	err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
		RunID: "run-members", StepIndex: 1, StepName: "fixer", JobName: "review",
		NodeHash: "hash-orphan", ModelReq: "haiku", Total: 10,
	})
	if err != nil {
		t.Fatalf("RecordAgentUsage: %v", err)
	}

	for _, hash := range []string{"hash-for", "hash-against"} {
		mustRecordResult(t, pipeline, hash, map[string]any{"response": "done"})

		err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
			RunID: "run-members", StepIndex: 0, StepName: "reviewer", JobName: "review",
			NodeHash: hash, ModelReq: "opus", Total: 10, FinishReason: "stop",
		})
		if err != nil {
			t.Fatalf("RecordAgentUsage: %v", err)
		}
	}

	_, body := get(t, server, "/p/demo/runs/run-members")

	if marked := strings.Count(body, "— step failed"); marked != 1 {
		t.Errorf("one member failed and %d spend rows say so: %s", marked, body)
	}

	// The right one: the mark sits on the row of the member that failed, which is the row holding its error.
	if at := strings.Index(body, "— step failed"); at >= 0 && !strings.Contains(body[strings.LastIndex(body[:at], "data-step="):at], "the model gave up") {
		t.Errorf("the member that succeeded is the one blamed: %s", body)
	}

	// The hashless failure still owns the spend recorded under its index and name.
	if row := stepRowHolding(t, body, "the fixer gave up"); !strings.Contains(row, "haiku") {
		t.Errorf("the hashless step lost the spend only it could own: %s", row)
	}
}

// stepRowHolding is the markup of the one step row whose body contains text.
func stepRowHolding(t *testing.T, body, text string) string {
	t.Helper()

	at := strings.Index(body, text)
	if at < 0 {
		t.Fatalf("%q is not on the page: %s", text, body)
	}

	row := body[strings.LastIndex(body[:at], "data-step="):]
	if next := strings.Index(row[1:], "data-step="); next >= 0 {
		row = row[:next+1]
	}

	return row
}

// TestJobPageShowsTheMatrixBudgetBesideThePerCellOne: an across: block's own
// budget: is the ceiling the runner enforces on the matrix — it stops
// admitting cells once they have spent it together — and it lives on the
// STEP, which ResolveAgentInvocation never reads. So the one step whose
// spend the pipeline actively bounds read "uncapped", and the doc's gloss on
// that word ("held by its deadline and nothing else") was false for it.
func TestJobPageShowsTheMatrixBudgetBesideThePerCellOne(t *testing.T) {
	t.Parallel()

	server, _ := serverFromYAML(t, `
agents:
  - name: reviewer
    source: { model: openrouter/qwen/qwen3.7-flash }

jobs:
  - name: sweep
    plan:
      - agent: reviewer
        across:
          - var: dim
            values: [a, b, c]
        budget: { tokens: 50000 }
        messages: ["look at {{.vars.dim}}"]
`)

	code, body := get(t, server, "/p/demo/jobs/sweep/detail")
	if code != http.StatusOK {
		t.Fatalf("job page = %d", code)
	}

	if !strings.Contains(body, "50,000 tokens for the matrix") {
		t.Errorf("the job page does not show the block budget the matrix runs under: %s", body)
	}

	// The per-cell word stays, qualified: the agent itself has no ceiling,
	// and saying so without the qualifier is what read as "held by nothing".
	if !strings.Contains(body, "uncapped per cell") {
		t.Errorf("the per-cell ceiling is not said to be per cell: %s", body)
	}
}

// ensembleJudgePipeline is a job whose ensemble decides with a judge: an
// agent step the plan never spells out, built at run time from decide:.
func ensembleJudgePipeline(t *testing.T) (*Server, *Pipeline) {
	t.Helper()

	return serverFromYAML(t, `
agents:
  - name: reviewer-a
    source: { model: openrouter/qwen/qwen3.7-flash }
  - name: reviewer-b
    source: { model: openrouter/qwen/qwen3.7-flash }
  - name: arbiter
    source: { model: openrouter/qwen/qwen3.7-flash }
    budget: { tokens: 123456 }

jobs:
  - name: gate
    plan:
      - ensemble:
          verdicts:
            - reject: revise
            - approve: publish
          decide: arbiter
          agents:
            - {agent: reviewer-a, messages: ["Review for correctness."]}
            - {agent: reviewer-b, messages: ["Review for style."]}
      - task: revise
        run: echo sending back
      - task: publish
        run: echo shipping
`)
}

// TestJobPageListsTheEnsembleJudge: the judge runs — and spends — as an agent
// step of its own, so its limits are as worth seeing as any member's. The
// walk the dials table is built from yields only the members, and the judge
// was missing from the one table that exists to answer "what was this
// allowed to spend".
func TestJobPageListsTheEnsembleJudge(t *testing.T) {
	t.Parallel()

	server, _ := ensembleJudgePipeline(t)

	code, body := get(t, server, "/p/demo/jobs/gate/detail")
	if code != http.StatusOK {
		t.Fatalf("job page = %d", code)
	}

	if !strings.Contains(body, "(judge)") || !strings.Contains(body, "123,456 tokens") {
		t.Errorf("the dials table does not list the judge and its budget: %s", body)
	}
}

// TestSpendPanelKnowsTheEnsembleJudgesCeiling crosses the seam the judge's
// row crosses: its spend is recorded under the judge's name, and the ceiling
// column looked that name up in a map the judge was never put in — so it
// printed "unknown", with a tooltip saying the name resolves to no agent in
// the loaded configuration, about the one agent the block cannot load
// without.
func TestSpendPanelKnowsTheEnsembleJudgesCeiling(t *testing.T) {
	t.Parallel()

	server, pipeline := ensembleJudgePipeline(t)
	ctx := t.Context()

	sha := pipeline.Config().Revision.SHA
	if sha == "" {
		t.Fatal("the loaded config carries no revision to match against")
	}

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-judge", JobName: "gate", Workspace: t.TempDir(), ConfigSHA: sha})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-judge", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "arbiter", StepKind: "agent", StepID: 4},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "arbiter", StepKind: "agent", StepID: 4,
			Status: "succeeded", Hash: "judge-hash"},
	})

	mustRecordResult(t, pipeline, "judge-hash", map[string]any{"response": "approve", "verdict": "approve"})

	err = pipeline.Store.RecordAgentUsage(ctx, store.AgentUsage{
		RunID: "run-judge", StepIndex: 0, StepName: "arbiter", JobName: "gate",
		NodeHash: "judge-hash", ModelReq: "opus", Total: 4000, FinishReason: "stop",
	})
	if err != nil {
		t.Fatalf("RecordAgentUsage: %v", err)
	}

	_, body := get(t, server, "/p/demo/runs/run-judge")
	body = openBodies(t, server, body)

	if !strings.Contains(body, "123,456 tokens") {
		t.Errorf("the step's spend does not show the judge's ceiling: %s", body)
	}

	if strings.Contains(body, ">unknown<") {
		t.Errorf("the judge's ceiling is called unknown on a run whose configuration is the loaded one: %s", body)
	}
}

// timeoutPipeline is two agents differing only in timeout: — one left unset
// (the implicit 30m default resolves to a real deadline) and one set to "0"
// (unlimited) — for TestRunPageShowsATimeoutCountdown.
func timeoutPipeline(t *testing.T) (*Server, *Pipeline) {
	t.Helper()

	return serverFromYAML(t, `
agents:
  - name: reviewer
    source: { model: openrouter/qwen/qwen3.7-flash }
  - name: patient
    source: { model: openrouter/qwen/qwen3.7-flash }

jobs:
  - name: review
    plan:
      - agent: reviewer
        messages: ["go"]
      - agent: patient
        messages: ["go"]
        timeout: "0"
`)
}

// TestJobPageCallsAZeroTimeoutUncapped: `timeout: "0"` is the documented way to lift the deadline, and printed as-is it reads as the tightest one possible.
func TestJobPageCallsAZeroTimeoutUncapped(t *testing.T) {
	t.Parallel()

	server, _ := timeoutPipeline(t)

	_, body := get(t, server, "/p/demo/jobs/review/detail")

	if got := strings.Count(body, `<td class="dim"><span class="faint">uncapped</span></td>`); got != 1 {
		t.Errorf("%d deadlines read uncapped, want only the step that set timeout: \"0\":\n%s", got, body)
	}

	// The unset one is the 30m default, and calling that uncapped is the same misreading in the other direction.
	if got := strings.Count(body, `<td class="dim"><span class="faint">default</span></td>`); got != 1 {
		t.Errorf("%d deadlines read default, want the one step that set none:\n%s", got, body)
	}
}

// timeoutPipelineSHA loads timeoutPipeline and fails the test outright if it
// somehow carries no revision to match runs against — every test below
// needs one to start a run under.
func timeoutPipelineSHA(t *testing.T) (*Server, *Pipeline, string) {
	t.Helper()

	server, pipeline := timeoutPipeline(t)

	sha := pipeline.Config().Revision.SHA
	if sha == "" {
		t.Fatal("the loaded config carries no revision to match against")
	}

	return server, pipeline, sha
}

// TestRunPageShowsATimeoutCountdownForABoundedRunningAgentStep is the
// producing half of attachStepDeadlines: a countdown appears for a running
// agent step with a resolved (non-unlimited) timeout, and nowhere else —
// not for a step whose timeout: is explicitly unlimited, not for a
// non-agent step.
func TestRunPageShowsATimeoutCountdownForABoundedRunningAgentStep(t *testing.T) {
	t.Parallel()

	server, pipeline, sha := timeoutPipelineSHA(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-deadline", JobName: "review", Workspace: t.TempDir(), ConfigSHA: sha})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-deadline", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepStarted, StepIndex: 1, StepName: "patient", StepKind: "agent", StepID: 2},
		{Type: events.TypeStepStarted, StepIndex: 2, StepName: "build", StepKind: "task", StepID: 3},
	})

	_, body := get(t, server, "/p/demo/runs/run-deadline")

	if !strings.Contains(body, "data-deadline=") {
		t.Errorf("expected a countdown for the default-timeout running agent step: %s", body)
	}

	if got := strings.Count(body, "data-deadline="); got != 1 {
		t.Errorf("got %d countdowns, want exactly 1 (the unlimited agent and the task step must not get one): %s", got, body)
	}
}

// TestRunPageOmitsTheCountdownOnceAStepHasFinished is the other half: the
// countdown is a property of a step still running, not of the agent it
// named.
func TestRunPageOmitsTheCountdownOnceAStepHasFinished(t *testing.T) {
	t.Parallel()

	server, pipeline, sha := timeoutPipelineSHA(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-done", JobName: "review", Workspace: t.TempDir(), ConfigSHA: sha})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-done", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1, Status: "succeeded"},
	})

	_, body := get(t, server, "/p/demo/runs/run-done")

	if strings.Contains(body, "data-deadline=") {
		t.Errorf("a finished step must not show a countdown: %s", body)
	}
}

// TestTheOverviewSaysWhatEachPipelineIsDoing: this table named a pipeline,
// counted its jobs and printed its file — none of which changes when
// everything stops. A paused pipeline read exactly like a quiet one on the
// first page an operator opens, and the state that answers "is it moving, and
// if not, why" was a click away on each pipeline's own board.
func TestTheOverviewSaysWhatEachPipelineIsDoing(t *testing.T) {
	t.Parallel()

	_, pipelines := testPipelines(t, "app", "infra")

	server, err := New(pipelines, stubRunner{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	pausedWithHistory(t, pipelines[0])

	code, page := get(t, server, "/")
	if code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", code)
	}

	app := pipelineRow(t, page, "app")

	for _, want := range []string{"paused", "passed", `action="/p/app/unpause"`} {
		if !strings.Contains(app, want) {
			t.Errorf("the overview's row for a paused pipeline with one passed run and a queued job lacks %q:\n\t%s", want, app)
		}
	}

	// One queued row, as a number: the count is what says the queue is not
	// being drained, and nothing else on this page does. It is the switcher's
	// in-flight count, drawn beside the name. The job count is the strip's
	// length: one cell per job.
	if !strings.Contains(app, `<span class="inflight" title="1 running or queued">`) {
		t.Errorf("the row does not count its queued run:\n\t%s", app)
	}

	if got := strings.Count(app, `<a class="cell `); got != 1 {
		t.Errorf("the strip has %d cells for a pipeline of 1 job:\n\t%s", got, app)
	}

	infra := pipelineRow(t, page, "infra")

	for _, want := range []string{"never ran", `action="/p/infra/pause"`} {
		if !strings.Contains(infra, want) {
			t.Errorf("the overview's row for an untouched pipeline lacks %q:\n\t%s", want, infra)
		}
	}

	if strings.Contains(infra, "paused") {
		t.Errorf("a running pipeline's row claims to be paused:\n\t%s", infra)
	}
}

// TestTheOverviewDoesNotPrintTheFileName: a daemon's pipeline is the name
// somebody set it under, so the file it was read from is noise on the root —
// and on a broken row as much as a served one.
func TestTheOverviewDoesNotPrintTheFileName(t *testing.T) {
	t.Parallel()

	server, _ := testPipelines(t, "app")
	server.MarkBroken(BrokenPipeline{Name: "gone", From: "/src/gone.yml", Reason: "workspace: root is not writable"})

	_, page := get(t, server, "/")

	table := between(t, page, `id="pipelines-table"`, "</table>")
	if !strings.Contains(table, "gone") || strings.Contains(table, ".yml") {
		t.Errorf("the overview's pipeline table names a file, or lost the broken row:\n\t%s", table)
	}
}

// TestTheOverviewHeaderCountsOnlyWhatIsNotNormal: "10 recent runs" counted
// the feed's own page size, which the feed below already shows. The line
// says how many pipelines there are and then only the states that want a
// person — none at all when nothing does.
func TestTheOverviewHeaderCountsOnlyWhatIsNotNormal(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "held", "red", "fine")
	server.MarkBroken(BrokenPipeline{Name: "gone", From: "/src/gone.yml", Reason: "workspace: root is not writable"})

	err := pipelines[0].Store.Pause(t.Context())
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}

	seedRun(t, pipelines[1], "run-red", "red-job", "failed")
	seedRun(t, pipelines[2], "run-fine", "fine-job", "succeeded")

	_, page := get(t, server, "/")

	line := between(t, page, `<p class="metaline">`, "</p>")
	for _, want := range []string{"4 pipelines", "1 paused", "1 failing", "1 broken"} {
		if !strings.Contains(line, want) {
			t.Errorf("the overview's header lacks %q: %s", want, line)
		}
	}

	if strings.Contains(line, "recent runs") {
		t.Errorf("the overview's header still counts the feed's page size: %s", line)
	}

	quiet, _ := testPipelines(t, "a", "b")

	_, page = get(t, quiet, "/")
	if line := between(t, page, `<p class="metaline">`, "</p>"); strings.Contains(line, "0 ") || !strings.Contains(line, "2 pipelines") {
		t.Errorf("a healthy daemon's header should say only how many pipelines it holds: %s", line)
	}
}

// TestAPausedRowKeepsItsUnpauseInView: the row's controls hide until hover
// because a healthy pipeline's Pause is rarely wanted, but Unpause is the
// one thing a paused row is for.
func TestAPausedRowKeepsItsUnpauseInView(t *testing.T) {
	t.Parallel()

	_, pipelines := testPipelines(t, "held", "live")

	server, err := New(pipelines, stubRunner{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	err = pipelines[0].Store.Pause(t.Context())
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}

	_, page := get(t, server, "/")
	table := between(t, page, `id="pipelines-table"`, "</table>")

	if !strings.Contains(table, `<tr class="paused" data-slug="held">`) || strings.Count(table, `<tr class="paused"`) != 1 {
		t.Errorf("exactly the paused row should be marked paused:\n%s", table)
	}

	_, css := get(t, server, "/static/app.css")
	if !cssRule(css, ".pipelines tr.paused .rowextra", "opacity: 1") {
		t.Error("a paused row's Unpause still hides until hover")
	}
}

// TestLongDurationsCountDays: "110h 13m ago" makes a reader divide by 24.
// The script re-renders every ago on a timer, so it carries the same tier or
// the server's text is replaced thirty seconds later.
func TestLongDurationsCountDays(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   time.Duration
		want string
	}{
		{59*time.Minute + 59*time.Second, "59m 59s"},
		{23*time.Hour + 59*time.Minute, "23h 59m"},
		{24 * time.Hour, "1d 00h"},
		{110*time.Hour + 13*time.Minute, "4d 14h"},
	} {
		if got := formatDuration(tc.in); got != tc.want {
			t.Errorf("formatDuration(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}

	js, err := assets.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(js), `+ 'd ' +`) {
		t.Error("app.js's relative-time formatter has no day tier, so it undoes the server's")
	}
}

// pausedWithHistory is a pipeline in every state the overview's row reports at once: stopped, having run, and owing the queue a job the pause is holding back.
func pausedWithHistory(t *testing.T, pipeline *Pipeline) {
	t.Helper()

	ctx := context.Background()

	err := pipeline.Store.Pause(ctx)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}

	err = pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-1", JobName: "app-job", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	err = pipeline.Store.FinishRun(ctx, "run-1", "succeeded")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	err = pipeline.Store.EnqueueJob(ctx, "app-job", "new version", "")
	if err != nil {
		t.Fatalf("EnqueueJob: %v", err)
	}
}

// pipelineRow slices one row of the overview's pipeline table. Scoped to that
// table: the run feed underneath links every pipeline too, so a page-wide
// search would let one pipeline's state answer for another's.
func pipelineRow(t *testing.T, page, slug string) string {
	t.Helper()

	table := strings.Index(page, `id="pipelines-table"`)
	if table < 0 {
		t.Fatalf("the overview has no pipeline table:\n%s", page)
	}

	rest := page[table:]

	mark := strings.Index(rest, `href="/p/`+slug+`"`)
	if mark < 0 {
		t.Fatalf("the overview's pipeline table has no row for %q:\n%s", slug, page)
	}

	open := strings.LastIndex(rest[:mark], "<tr")

	shut := strings.Index(rest[mark:], "</tr>")
	if open < 0 || shut < 0 {
		t.Fatalf("the overview's row for %q is not a table row:\n%s", slug, page)
	}

	return rest[open : mark+shut]
}

// TestRunPageMarksACompactedStep: compaction changes what the model worked
// from, so the step says it happened — and a step that never compacted says
// nothing.
func TestRunPageMarksACompactedStep(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	for _, run := range []struct {
		id     string
		result map[string]any
	}{
		{id: "run-compacted", result: map[string]any{"response": "ok", "compactions": 2, "compaction_stalled": true}},
		{id: "run-plain", result: map[string]any{"response": "ok"}},
	} {
		err := pipeline.Store.StartRun(ctx, store.NewRun{ID: run.id, JobName: "build", Workspace: t.TempDir()})
		if err != nil {
			t.Fatalf("StartRun: %v", err)
		}

		appendEvents(t, pipeline.Store, run.id, []store.RunEventRow{
			{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
			{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1, Status: "succeeded", Hash: run.id + "-hash"},
		})

		mustRecordResult(t, pipeline, run.id+"-hash", run.result)
	}

	_, body := get(t, server, "/p/demo/runs/run-compacted")
	for _, want := range []string{"compacted ×2", "compaction stalled"} {
		if !strings.Contains(body, want) {
			t.Errorf("the run page does not say %q: %s", want, body)
		}
	}

	_, body = get(t, server, "/p/demo/runs/run-plain")
	for _, unwanted := range []string{"compacted ×", "compaction stalled"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("a step that never compacted says %q", unwanted)
		}
	}
}

// TestLiveStreamCarriesCompacted: what the page draws for a finished step,
// the stream draws too.
func TestLiveStreamCarriesCompacted(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-live-compact", JobName: "build"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-live-compact", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1},
		{Type: events.TypeAgentCompaction, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1,
			Name: "compacted: 4 messages summarized", Text: "SUMMARY-MARKER"},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "reviewer", StepKind: "agent", StepID: 1, Status: "succeeded", Hash: "live-compact-hash"},
	})

	mustRecordResult(t, pipeline, "live-compact-hash", map[string]any{"response": "ok", "compactions": 1})

	err = pipeline.Store.FinishRun(ctx, "run-live-compact", "succeeded")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	stream := sseHTML(streamOf(t, server, "/p/demo/runs/run-live-compact/events"))
	stream = openBodies(t, server, stream)
	for _, want := range []string{"compacted ×1", `class="turn compaction`, "SUMMARY-MARKER"} {
		if !strings.Contains(stream, want) {
			t.Errorf("the stream does not carry %q: %q", want, stream)
		}
	}
}

// TestRootShowsEachPipelinesJobsAsCells: the root is where an operator looks
// first, and the one page that can rank pipelines — so each row is a strip of
// its jobs, one cell each, colored by its latest run and linked to its
// transcript. A red job is named again in words, since a cell names its job
// only on hover. A job that never ran is an empty cell, not absent: the row
// must say what the pipeline holds, not only what has happened to it.
func TestRootShowsEachPipelinesJobsAsCells(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "app", "infra")
	startFinishedRun(t, pipelines[0], "run-1", "app-job", "failed")

	_, body := get(t, server, "/")

	for cell, cost := range map[string]string{
		`<a class="cell st-failed" href="/p/app/jobs/app-job" title="app-job: failed" aria-label="app-job, failed" tabindex="-1"><span class="glyph" aria-hidden="true">✗</span>`:            "a failed job is not a red cell",
		`<a class="cell st-none" href="/p/infra/jobs/infra-job" title="infra-job: never ran" aria-label="infra-job, never ran" tabindex="-1"><span class="glyph" aria-hidden="true"></span>`: "a job that never ran is not a cell with no glyph",
	} {
		if !strings.Contains(body, cell) {
			t.Errorf("%s: missing %s in %s", cost, cell, body)
		}
	}
}

// TestARedRowCarriesTheWeight: the root keeps its rows in name order through
// every refresh, so emphasis is the only thing that finds the red one. A row
// with a failed job is marked red; a healthy one is not, and steps back.
func TestARedRowCarriesTheWeight(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "app", "infra")
	startFinishedRun(t, pipelines[0], "run-1", "app-job", "failed")
	startFinishedRun(t, pipelines[1], "run-2", "infra-job", "passed")

	_, body := get(t, server, "/")

	if !strings.Contains(pipelineRow(t, body, "app"), `<tr class="red" data-slug="app">`) {
		t.Errorf("a pipeline with a failed job is not a red row:\n%s", pipelineRow(t, body, "app"))
	}

	if strings.Contains(pipelineRow(t, body, "infra"), `class="red`) {
		t.Errorf("a passing pipeline is a red row:\n%s", pipelineRow(t, body, "infra"))
	}
}

// TestTheRootAnnouncesOnlyWhatTurnedRed: the live region holds one keyed
// line per red pipeline, inside the region the page refreshes, so a morph
// adds a line only when a pipeline newly turns red and that addition is what
// a screen reader hears. A healthy pipeline never has a line, and the region
// is on the page even when empty, or the first failure is announced to nobody.
func TestTheRootAnnouncesOnlyWhatTurnedRed(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "app", "infra")

	_, quiet := get(t, server, "/")
	region := between(t, quiet, `id="overview-region"`, `id="pipelines-table"`)

	if !strings.Contains(region, `<div class="visually-hidden" id="red-news" role="status" aria-atomic="false" aria-relevant="additions" aria-label="Pipelines that turned red"></div>`) {
		t.Errorf("an all-green root has no empty live region inside the refreshed one:\n%s", region)
	}

	startFinishedRun(t, pipelines[0], "run-1", "app-job", "failed")
	startFinishedRun(t, pipelines[1], "run-2", "infra-job", "passed")

	_, loud := get(t, server, "/")
	region = between(t, loud, `id="red-news"`, `</div>`)

	if !strings.Contains(region, `<p id="red-app">app is failing: app-job failed</p>`) {
		t.Errorf("a pipeline that turned red has no line of its own:\n%s", region)
	}

	if strings.Contains(region, "infra") {
		t.Errorf("a passing pipeline has a line in the red region:\n%s", region)
	}

	// The same line is what the row's name says when j/k land on it, so a
	// screen reader walking the table hears why a row is red, not only its name.
	if !strings.Contains(pipelineRow(t, loud, "app"), `<a href="/p/app" aria-describedby="red-app">app</a>`) {
		t.Errorf("a red row's name is not described by its line:\n%s", pipelineRow(t, loud, "app"))
	}

	if strings.Contains(pipelineRow(t, loud, "infra"), "aria-describedby") {
		t.Error("a passing row's name is described by a line that does not exist")
	}
}

// TestARedCellStaysRedWhileItsFixRuns: a cell is colored by the job's latest
// FINISHED run and barred while another is in flight, the rule the
// pipeline's mark folds by. Colored by the running one, a red job would read
// as merely busy the moment someone retried it, beside a mark still red.
func TestARedCellStaysRedWhileItsFixRuns(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "app", "infra")
	startFinishedRun(t, pipelines[0], "run-1", "app-job", "failed")

	err := pipelines[0].Store.StartRun(t.Context(), store.NewRun{ID: "run-2", JobName: "app-job", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	_, body := get(t, server, "/")

	want := `<a class="cell st-failed live" href="/p/app/jobs/app-job" title="app-job: failed, running" aria-label="app-job, failed, running" tabindex="-1"><span class="glyph" aria-hidden="true">✗</span>`
	if !strings.Contains(body, want) {
		t.Errorf("a failed job being rebuilt is not a red, barred cell:\n%s", pipelineRow(t, body, "app"))
	}
}

// TestTheRootShowsABrokenPipeline: with one served and one broken, redirecting straight to the served one hid the broken one from everybody who opened the root. Its reason is new browser-visible text, so it is escaped, and it has no page, so the switcher entry is no link.
func TestTheRootShowsABrokenPipeline(t *testing.T) {
	t.Parallel()

	server, _ := testPipelines(t, "app")
	server.MarkBroken(BrokenPipeline{Name: "gone", From: "/src/gone.yml", Reason: "<script>alert(1)</script>\nsecond line"})

	code, body := get(t, server, "/")
	if code != http.StatusOK {
		t.Fatalf("GET / = %d, want the overview rather than a redirect past the broken pipeline", code)
	}

	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") || strings.Contains(body, "<script>alert(1)") {
		t.Error("the broken pipeline's reason is not on the root, or is not escaped")
	}

	if !strings.Contains(body, `<span class="broken">`) || strings.Contains(body, `href="/p/gone"`) {
		t.Error("the broken pipeline's switcher entry is a link rather than plain text")
	}

	code, body = get(t, server, "/p/gone")
	if code != http.StatusNotFound || !strings.Contains(body, "not being served") {
		t.Errorf("GET /p/gone = %d, want 404 saying it is not being served", code)
	}

	// The webhook route skips this server's credentials, so the reason — paths, variable names — must not reach whoever can post to it.
	code, body = call(t, server, http.MethodPost, "/p/gone/hooks/repo", "{}")
	if code != http.StatusUnauthorized || body != "unauthorized\n" {
		t.Errorf("a webhook delivery to the broken pipeline = %d %s, want the bare 401 any refused delivery gets", code, body)
	}
}

// TestTheOverviewShowsHeldJobs: the breaker holding a job is a pipeline not
// moving on its own, which the root used to say only on the pipeline's board.
// The row says it once, in the strip: a ⊘ cell, the job named beside it and
// the red row. A separate "1 held" beside the name was a fourth saying of it,
// counting what the attention badge already counts.
func TestTheOverviewShowsHeldJobs(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "app", "infra")

	held, _, err := pipelines[0].Store.RecordJobOutcome(t.Context(), "app-job", false, 1)
	if err != nil || !held {
		t.Fatalf("RecordJobOutcome = %v, %v: the job was not held", held, err)
	}

	_, page := get(t, server, "/")
	app := pipelineRow(t, page, "app")

	for want, cost := range map[string]string{
		`<a class="cell st-held" href="/p/app/jobs/app-job" title="app-job: held" aria-label="app-job, held" tabindex="-1"><span class="glyph" aria-hidden="true">⊘</span><span aria-hidden="true">app-job</span></a>`: "app's held job is not a held, named cell",
		`<tr class="red" data-slug="app">`: "a pipeline with a held job is not a red row",
	} {
		if !strings.Contains(app, want) {
			t.Errorf("%s:\n%s", cost, app)
		}
	}

	if strings.Contains(app, " held</span>") {
		t.Errorf("the row still counts its held jobs beside the name, a fourth saying of one fact:\n%s", app)
	}

	if strings.Contains(pipelineRow(t, page, "infra"), "held") {
		t.Error("the overview shows a held job on a pipeline with none")
	}
}

// TestTheRootFeedIsTenRunsUntilAskedForMore: the root is the glance, so its
// feed is the newest ten; ?runs= asks for up to fifty, a refresh keeps what
// was asked for, and a value that is not a number, or is out of range, is
// read as the nearest one that is rather than refused.
func TestTheRootFeedIsTenRunsUntilAskedForMore(t *testing.T) {
	t.Parallel()

	_, pipelines := testPipelines(t, "app", "infra")

	server, err := New(pipelines, stubRunner{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for i := range 60 {
		seedRun(t, pipelines[0], fmt.Sprintf("run-%02d", i), "app-job", "succeeded")
	}

	for _, tc := range []struct {
		path string
		rows int
		more bool
	}{
		{"/", 10, true},
		{"/?runs=abc", 10, true},
		{"/?runs=3", 10, true},
		{"/?runs=25", 25, true},
		{"/?runs=50", 50, false},
		{"/?runs=999", 50, false},
	} {
		_, page := get(t, server, tc.path)

		feed := between(t, page, `id="recent-runs"`, "</table>")
		if rows := strings.Count(feed, "<tr>") - 1; rows != tc.rows {
			t.Errorf("%s: %d feed rows, want %d", tc.path, rows, tc.rows)
		}

		if more := strings.Contains(page, `<a class="more" href="/?runs=50">show 50 runs</a>`); more != tc.more {
			t.Errorf("%s: more link drawn = %v, want %v", tc.path, more, tc.more)
		}
	}

	_, long := get(t, server, "/?runs=50")
	if !strings.Contains(long, `hx-get="/?runs=50"`) {
		t.Error("the long feed's refresh does not keep ?runs=50, so it snaps back to ten")
	}

	if !strings.Contains(pipelineRow(t, long, "app"), `<input type="hidden" name="return" value="/?runs=50">`) {
		t.Error("pausing from the long feed returns to the short one")
	}
}

// TestAFeedOfExactlyTenOffersNoMore: "show 50 runs" promises runs the feed is not showing, and with exactly ten there are none.
func TestAFeedOfExactlyTenOffersNoMore(t *testing.T) {
	t.Parallel()

	_, pipelines := testPipelines(t, "app", "infra")

	server, err := New(pipelines, stubRunner{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for i := range feedLength {
		seedRun(t, pipelines[0], fmt.Sprintf("run-%02d", i), "app-job", "succeeded")
	}

	_, page := get(t, server, "/")
	if strings.Contains(page, `class="more"`) {
		t.Error("a feed showing every run there is offers more")
	}

	if row := pipelineRow(t, page, "app"); !strings.Contains(row, `href="/p/app/runs/run-09"`) {
		t.Errorf("the pipeline's row does not link its latest run:\n%s", row)
	}
}

// TestTheOverviewTalliesEachRowThatWantsAPerson: a broken row counts as broken and nothing else, because it has no state of its own to be paused or failing in.
func TestTheOverviewTalliesEachRowThatWantsAPerson(t *testing.T) {
	t.Parallel()

	got := tallyOverview([]overviewPipeline{
		{Slug: "gone", Broken: "workspace: root is not writable", Paused: true, Mark: mark{Disc: discFailed}},
		{Slug: "held", Paused: true, Mark: mark{Disc: discFailed}},
		{Slug: "red", Mark: mark{Disc: discErrored}},
		{Slug: "green", Mark: mark{Disc: discPassed}},
	})

	if want := (overviewTally{Paused: 1, Failing: 2, Broken: 1}); got != want {
		t.Errorf("tally = %+v, want %+v", got, want)
	}
}

// A pipeline with no webhook resources answers a delivery as one with them answers a resource that is not a webhook, so the hook route says nothing about what a pipeline declares.
func TestADeliveryToAPipelineWithNoWebhooksIsTheBareRefusal(t *testing.T) {
	t.Parallel()

	server, _ := testPipelines(t, "app")

	code, body := call(t, server, http.MethodPost, "/p/app/hooks/repo", "{}")
	if code != http.StatusUnauthorized || body != "unauthorized\n" {
		t.Errorf("a delivery to a pipeline with no webhooks = %d %q, want the bare 401", code, body)
	}
}
