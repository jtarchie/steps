package e2e

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
)

// This file is the end-to-end test harness: a scriptable stand-in for the
// OpenAI-compatible endpoint an agent step talks to, plus assertion helpers
// for the layers a run passes through on the way there and back.
//
// It exists because agent.PreparedStep.Run builds its LLM client internally (there is
// no injectable model.LLM at the CLI boundary — a deliberate credential
// boundary, see docs/agents.md), so the only seam for a full-stack test is
// the HTTP endpoint itself. Pointing an agent's source.endpoint: at an
// httptest.Server is therefore the *only* way to exercise CLI → config →
// merkle → resource → workspace → agent-conversation → route → store as one
// pass. The pre-existing agent tests each hand-rolled a single-response
// server inline; this generalizes that into a scripted, recording one so a
// multi-turn tool-calling conversation can be driven and inspected.
//
// Nothing here needs the network, docker, or an API key: newFakeLLM is the
// whole provider.

// scriptedCall is one tool call the fake makes the model request. args is
// marshaled into the OpenAI `arguments` string verbatim, so a test can send
// a deliberately wrong shape to exercise the tool layer's own validation.
type scriptedCall struct {
	name string
	args map[string]any
}

// Why so many fixtures in this package carry
// `defaults: {preflight: {disabled: true}}`: `steps run` probes every model a
// job reaches before running any step (see internal/pipeline's preflight), and
// that probe is a real provider request. Left on, it would pop a scripted turn
// and shift every request count in every test that is about something else.
// preflight_test.go is where the probe itself is exercised, deliberately.

// turn is one scripted provider response, popped in order — one per request
// the run makes. Exactly one of its modes applies: a plain assistant message
// (text), a tool-call message (calls), an HTTP error (status), or a verbatim
// body (body, for malformed-response cases).
type turn struct {
	text   string
	calls  []scriptedCall
	status int
	body   string
	// usage, when non-zero, adds the provider's own token accounting to the
	// response. Real providers report it on every completion; scripting it is
	// what lets a test drive budget: enforcement, which counts reported usage
	// and never an estimate.
	usage int
	// cost and cacheWrite ride in the usage block the way OpenRouter reports them: its own dollar price for the request, and the prompt tokens it wrote into the cache.
	cost       float64
	cacheWrite int
}

// costing returns tn with the provider pricing it at usd and reporting cacheWrite prompt tokens written to its cache. Only meaningful on a turn that is also spending.
func (tn turn) costing(usd float64, cacheWrite int) turn {
	tn.cost, tn.cacheWrite = usd, cacheWrite

	return tn
}

// spending returns tn with the provider reporting total tokens for it.
func (tn turn) spending(total int) turn {
	tn.usage = total

	return tn
}

// usageJSON renders the usage block, split across prompt and completion the
// way a real completion does. Empty when the turn scripts no usage, so the
// no-usage-reported path stays exercised too.
func (tn turn) usageJSON() string {
	if tn.usage == 0 {
		return ""
	}

	prompt := tn.usage * 8 / 10

	priced := ""
	if tn.cost > 0 {
		priced = fmt.Sprintf(`,"cost":%g,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":%d}`, tn.cost, tn.cacheWrite)
	}

	return fmt.Sprintf(`,"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d%s}`,
		prompt, tn.usage-prompt, tn.usage, priced)
}

// says scripts a plain assistant reply — the message that ends a
// conversation, provided every required tool has already been satisfied.
func says(text string) turn {
	return turn{text: text}
}

// callsTool scripts an assistant turn requesting one tool call.
func callsTool(name string, args map[string]any) turn {
	return turn{calls: []scriptedCall{{name: name, args: args}}}
}

// callsTools scripts an assistant turn requesting several tool calls at once
// — the parallel-tool-call shape a real provider emits, which the
// conversation loop must execute in order and answer with one tool-result
// message per call.
func callsTools(calls ...scriptedCall) turn {
	return turn{calls: calls}
}

// call is one entry for callsTools.
func call(name string, args map[string]any) scriptedCall {
	return scriptedCall{name: name, args: args}
}

// failsWith scripts a transport-level failure: the endpoint answers with an
// HTTP status instead of a completion. Used to prove an LLM outage
// classifies as errored (infrastructure) rather than failed (task-level),
// and — for a non-retryable status — that fallback:'s mid-run cascade
// leaves a model's own rejection alone.
func failsWith(status int) turn {
	return turn{status: status}
}

// render writes this turn as an OpenAI chat-completion response. The shape
// mirrors what a real provider sends, verified against the client in use
// (adk-utils-go's genai/openai adapter, non-streaming): an assistant message
// carries either content or tool_calls, and finish_reason distinguishes them.
func (tn turn) render(w http.ResponseWriter) {
	if tn.status != 0 {
		http.Error(w, "scripted provider failure", tn.status)

		return
	}

	w.Header().Set("Content-Type", "application/json")

	if tn.body != "" {
		_, _ = io.WriteString(w, tn.body)

		return
	}

	if len(tn.calls) == 0 {
		_, _ = fmt.Fprintf(w, `{"id":"fake","object":"chat.completion","created":0,"model":"test-model",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":%s}}]%s}`,
			mustJSON(tn.text), tn.usageJSON())

		return
	}

	calls := make([]string, 0, len(tn.calls))

	for i, call := range tn.calls {
		args, err := json.Marshal(call.args)
		if err != nil {
			args = []byte("{}")
		}

		calls = append(calls, fmt.Sprintf(
			`{"id":"call_%d","type":"function","function":{"name":%s,"arguments":%s}}`,
			i+1, mustJSON(call.name), mustJSON(string(args))))
	}

	_, _ = fmt.Fprintf(w, `{"id":"fake","object":"chat.completion","created":0,"model":"test-model",
		"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[%s]}}]%s}`,
		strings.Join(calls, ","), tn.usageJSON())
}

// mustJSON renders v as a JSON literal for embedding in a response template.
// Only ever called with strings the test itself authored, so a marshal
// failure is impossible; it degrades to an empty string rather than panicking
// inside an HTTP handler goroutine.
func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return `""`
	}

	return string(data)
}

// capturedToolCall is one tool call as it appeared on the wire in a request's
// message history — i.e. what the conversation loop echoed back to the model.
type capturedToolCall struct {
	ID       string               `json:"id"`
	Function capturedCallFunction `json:"function"`
}

type capturedCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// capturedMessage is one message from a captured request's history. content
// arrives as a JSON string (or null on an assistant tool-call message, which
// unmarshals to ""), or — on a user message carrying an image — as an array of
// parts, whose text is joined into Content and whose image URLs land in Images.
type capturedMessage struct {
	Role       string             `json:"role"`
	Content    string             `json:"-"`
	Images     []string           `json:"-"`
	ToolCallID string             `json:"tool_call_id"`
	ToolCalls  []capturedToolCall `json:"tool_calls"`
}

func (m *capturedMessage) UnmarshalJSON(data []byte) error {
	type plain capturedMessage

	var wire struct {
		plain
		Content json.RawMessage `json:"content"`
	}

	err := json.Unmarshal(data, &wire)
	if err != nil {
		return err //nolint:wrapcheck // the fake reports the body alongside
	}

	*m = capturedMessage(wire.plain)

	if len(wire.Content) == 0 || wire.Content[0] != '[' {
		_ = json.Unmarshal(wire.Content, &m.Content) // null leaves ""

		return nil
	}

	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}

	err = json.Unmarshal(wire.Content, &parts)
	if err != nil {
		return err //nolint:wrapcheck // the fake reports the body alongside
	}

	for _, part := range parts {
		switch part.Type {
		case "text":
			m.Content += part.Text
		case "image_url":
			m.Images = append(m.Images, part.ImageURL.URL)
		}
	}

	return nil
}

type capturedToolFunction struct {
	Name       string          `json:"name"`
	Parameters json.RawMessage `json:"parameters"`
}

type capturedTool struct {
	Function capturedToolFunction `json:"function"`
}

// capturedRequest is one parsed request the run sent the provider. It is the
// wire-layer assertion surface: which tools were compiled and offered, what
// the system message said, what tool results were fed back, and whether a
// required tool was being forced.
type capturedRequest struct {
	Model      string            `json:"model"`
	Messages   []capturedMessage `json:"messages"`
	Tools      []capturedTool    `json:"tools"`
	ToolChoice json.RawMessage   `json:"tool_choice"`
	Raw        string            `json:"-"`
	// Authorization is the header the request carried: which credential the model client was handed.
	Authorization string `json:"-"`
}

// toolNames returns the names of every tool offered on this request, in
// order — the compiled result of the agent's tools: grant plus anything
// synthesized (a verdict tool, a sub-agent tool).
func (r capturedRequest) toolNames() []string {
	names := make([]string, 0, len(r.Tools))

	for _, tool := range r.Tools {
		names = append(names, tool.Function.Name)
	}

	return names
}

// systemMessage returns the request's system prompt, or "" if it has none.
func (r capturedRequest) systemMessage() string {
	for _, msg := range r.Messages {
		if msg.Role == "system" {
			return msg.Content
		}
	}

	return ""
}

// toolResults returns the content of every tool-result message in the
// request's history, in order — what the agent's tool execution actually fed
// back to the model.
func (r capturedRequest) toolResults() []string {
	var results []string

	for _, msg := range r.Messages {
		if msg.Role == "tool" {
			results = append(results, msg.Content)
		}
	}

	return results
}

// userMessageContains reports whether any user message in the request's
// history carries text — how a routed fake pins that a prompt (inline, from a
// file, or from a fetched artifact) actually reached the wire.
func (r capturedRequest) userMessageContains(text string) bool {
	for _, msg := range r.Messages {
		if msg.Role == "user" && strings.Contains(msg.Content, text) {
			return true
		}
	}

	return false
}

// images is every image URL the request's user messages carry, in order —
// how a fake tells that a tool read an image the model was actually shown.
func (r capturedRequest) images() []string {
	var urls []string

	for _, msg := range r.Messages {
		if msg.Role == "user" {
			urls = append(urls, msg.Images...)
		}
	}

	return urls
}

// toolResultContains reports whether any tool result in the request's history
// carries text — how a routed fake gates its answer on a tool having actually
// delivered content, rather than merely having been requested.
func (r capturedRequest) toolResultContains(text string) bool {
	for _, result := range r.toolResults() {
		if strings.Contains(result, text) {
			return true
		}
	}

	return false
}

// historyCalled reports whether the request's history carries an assistant
// tool call of this name — the other half of "a completed tool turn is
// present", alongside toolResults.
func (r capturedRequest) historyCalled(name string) bool {
	for _, msg := range r.Messages {
		for _, call := range msg.ToolCalls {
			if call.Function.Name == name {
				return true
			}
		}
	}

	return false
}

// historyCallCount is how many times the request's history already shows this
// tool being CALLED — what a routed fake needs when a step calls one tool
// several times and "has it been called at all" no longer distinguishes the
// turns.
func (r capturedRequest) historyCallCount(name string) int {
	count := 0

	for _, msg := range r.Messages {
		for _, call := range msg.ToolCalls {
			if call.Function.Name == name {
				count++
			}
		}
	}

	return count
}

// forcedTool returns the name of the tool this request's tool_choice forces,
// or "" when the model was left free to choose. A non-empty value is the
// observable signal that the conversation loop caught the model trying to
// stop with a required tool unsatisfied (see forceRequiredTool).
func (r capturedRequest) forcedTool() string {
	if len(r.ToolChoice) == 0 {
		return ""
	}

	var choice struct {
		Function capturedToolFunction `json:"function"`
	}

	err := json.Unmarshal(r.ToolChoice, &choice)
	if err != nil {
		return ""
	}

	return choice.Function.Name
}

// fakeLLM is a scripted, recording OpenAI-compatible endpoint. Point an
// agent's source.endpoint: at URL + "/v1/".
type fakeLLM struct {
	URL string

	t      *testing.T
	mu     sync.Mutex
	script []turn
	repeat bool
	next   int
	// route, when set, answers each request from its CONTENT instead of its
	// position. See newRoutedFakeLLM.
	route    func(capturedRequest) turn
	requests []capturedRequest
	// overrun suppresses the "script exhausted" test failure, still
	// answering 500. Set only by the mutation harness (dsl_mutation_test.go),
	// where a mutant is EXPECTED to make a step fail and retry: an extra
	// request there is the mutation working, not the fixture being wrong.
	// It suppresses the "script left unconsumed" failure too, for the same reason.
	overrun bool
	// stopsEarly suppresses the "script left unconsumed" failure. Set by mayStopEarly.
	stopsEarly bool
}

// mayStopEarly lets the run end before consuming every scripted turn. For a test whose subject is the run stopping short (a budget, a cancel, a failed step); every caller names why on the line.
func (f *fakeLLM) mayStopEarly() *fakeLLM {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.stopsEarly = true

	return f
}

// tolerateOverrun returns a scenario whose provider does not fail the test
// when a run asks for more turns than the script holds.
func (s docScenario) tolerateOverrun() docScenario {
	if s.fake == nil {
		return s
	}

	inner := s.fake

	s.fake = func(t *testing.T) *fakeLLM {
		t.Helper()

		fake := inner(t)

		fake.mu.Lock()
		fake.overrun = true
		fake.mu.Unlock()

		return fake
	}

	if s.fallbackFake != nil {
		innerFallback := s.fallbackFake

		s.fallbackFake = func(t *testing.T) *fakeLLM {
			t.Helper()

			fake := innerFallback(t)

			fake.mu.Lock()
			fake.overrun = true
			fake.mu.Unlock()

			return fake
		}
	}

	return s
}

// newFakeLLM starts a fake provider that answers the run's requests with
// script, in order. A request past the end of the script fails the test
// rather than hanging or silently looping — an agent that asks for more
// turns than the fixture anticipated is itself a regression worth catching.
// So does a script the run never reached the end of (an agent stopping after turn 1 of 3), unless the test opts out with mayStopEarly.
func newFakeLLM(t *testing.T, script ...turn) *fakeLLM {
	t.Helper()

	return startFakeLLM(t, false, script)
}

// newRepeatingFakeLLM starts a fake provider that answers every request with
// the same turn, however many the run makes. For tests whose subject is how
// often (or whether) the agent was reached rather than what it was told —
// there is no script to exhaust, so requestCount is the assertion.
func newRepeatingFakeLLM(t *testing.T, only turn) *fakeLLM {
	t.Helper()

	return startFakeLLM(t, true, []turn{only})
}

// newRoutedFakeLLM starts a fake provider that answers each request from what
// it ASKS rather than from its position in a script.
//
// Position stops being a usable key the moment a pipeline runs agents
// concurrently: `max_in_flight:` cells reach the provider in whatever order
// their goroutines get scheduled, so turn 3 belongs to whichever cell got
// there first, which is exactly what a fixture must not depend on. Routing on
// content is order-independent, so the same assertions hold however the run
// interleaves.
//
// route runs on the server's goroutines and must therefore be safe to call
// concurrently — read the request, return a turn, keep no state.
func newRoutedFakeLLM(t *testing.T, route func(capturedRequest) turn) *fakeLLM {
	t.Helper()

	fake := startFakeLLM(t, false, nil)
	fake.route = route

	return fake
}

func startFakeLLM(t *testing.T, repeat bool, script []turn) *fakeLLM {
	t.Helper()

	fake := &fakeLLM{t: t, script: script, repeat: repeat}

	server := httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(server.Close)
	t.Cleanup(fake.checkConsumed)

	fake.URL = server.URL

	return fake
}

// checkConsumed fails the test when the run stopped short of its script. It still reports on a test that failed for another reason: guarding on t.Failed() let one fake's report hide the next fake's.
func (f *fakeLLM) checkConsumed() {
	if f.t.Skipped() {
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.repeat || f.route != nil || f.overrun || f.stopsEarly || f.next >= len(f.script) {
		return
	}

	f.t.Errorf("fake provider: the run made %d request(s) but the script has %d turns: it stopped short of turn %d (call mayStopEarly if that is the point)", f.next, len(f.script), f.next+1)
}

func (f *fakeLLM) handle(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("fake provider: read request body: %v", err)
		http.Error(w, "unreadable body", http.StatusBadRequest)

		return
	}

	req := capturedRequest{Raw: string(data)}

	err = json.Unmarshal(data, &req)
	req.Authorization = r.Header.Get("Authorization")
	if err != nil {
		f.t.Errorf("fake provider: request is not valid JSON: %v\n%s", err, data)
		http.Error(w, "unparseable body", http.StatusBadRequest)

		return
	}

	f.mu.Lock()
	f.requests = append(f.requests, req)
	index := f.next
	f.next++
	route := f.route
	overrun := f.overrun
	f.mu.Unlock()

	if route != nil {
		route(req).render(w)

		return
	}

	if index >= len(f.script) {
		if f.repeat {
			f.script[len(f.script)-1].render(w)

			return
		}

		// t.Errorf (not Fatalf) — this runs on the server's goroutine, where
		// FailNow would abandon the handler mid-response and leave the run
		// blocked on a reply that never comes.
		if !overrun {
			f.t.Errorf("fake provider: request %d has no scripted turn (script has %d)", index+1, len(f.script))
		}

		http.Error(w, "script exhausted", http.StatusInternalServerError)

		return
	}

	f.script[index].render(w)
}

// requestCount is how many requests the run made to the provider.
func (f *fakeLLM) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.requests)
}

// request returns the 1-indexed nth captured request, failing the test if
// the run never made it. 1-indexed to match how the scripts and assertions
// read ("on the second turn the model...").
func (f *fakeLLM) request(n int) capturedRequest {
	f.t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	if n < 1 || n > len(f.requests) {
		f.t.Fatalf("no request %d: the run made %d provider request(s)", n, len(f.requests))
	}

	return f.requests[n-1]
}

// allRequests is every captured request, in arrival order — for a routed fake,
// where which request carried something depends on how the run went.
func (f *fakeLLM) allRequests() []capturedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]capturedRequest(nil), f.requests...)
}

// nodeRow is one row of the store's nodes table: a step's recorded outcome.
type nodeRow struct {
	Kind      string
	Resource  string
	StepIndex int
	Status    string
	Error     string
}

// jobRunRow is one row of the store's job_runs table: a chain that went
// green, which is what a later run consults to decide whether to skip. A
// failed chain is no row at all — its classification is on the node.
type jobRunRow struct {
	JobName  string
	RootHash string
}

// openStateDB opens the state database colocated with a pipeline YAML, for
// reading. It fails the test when the database doesn't exist — sql.Open
// would happily create an empty one, turning "the run recorded nothing" into
// a silently passing assertion.
func openStateDB(t *testing.T, pipelinePath string) *sql.DB {
	t.Helper()

	dbPath := string(cli.StatePath(pipelinePath, ""))

	_, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("no state db at %s: %v", dbPath, err)
	}

	// The "sqlite" driver is registered transitively via internal/store,
	// which main imports — package main may not import modernc.org/sqlite
	// directly (see .golangci.yml's depguard Main rule).
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open state db: %v", err)
	}

	t.Cleanup(func() {
		_ = db.Close()
	})

	return db
}

// storeTranscript is an agent step's conversation as run_events holds it, rendered as one JSON array so a test can look for a turn by its fields, "" when the step published none.
func storeTranscript(t *testing.T, pipelinePath, resource string) string {
	t.Helper()

	rows, err := openStateDB(t, pipelinePath).QueryContext(t.Context(), `
		SELECT substr(type, 7), COALESCE(text, ''), COALESCE(name, ''), COALESCE(detail, '') FROM run_events
		WHERE step_name = ? AND type LIKE 'agent_%' ORDER BY seq`, resource)
	if err != nil {
		t.Fatalf("query transcript for %q: %v", resource, err)
	}

	defer func() { _ = rows.Close() }()

	type turn struct {
		Type    string          `json:"type"`
		Text    string          `json:"text,omitempty"`
		Name    string          `json:"name,omitempty"`
		Args    json.RawMessage `json:"args,omitempty"`
		Content string          `json:"content,omitempty"`
	}

	var turns []turn

	for rows.Next() {
		var got turn

		err = rows.Scan(&got.Type, &got.Text, &got.Name, &got.Content)
		if err != nil {
			t.Fatalf("scan transcript for %q: %v", resource, err)
		}

		if got.Type == "call" && json.Valid([]byte(got.Content)) {
			got.Args, got.Content = json.RawMessage(got.Content), ""
		}

		turns = append(turns, got)
	}

	err = rows.Err()
	if err != nil {
		t.Fatalf("read transcript for %q: %v", resource, err)
	}

	if len(turns) == 0 {
		return ""
	}

	encoded, err := json.Marshal(turns)
	if err != nil {
		t.Fatal(err)
	}

	return string(encoded)
}

// storeNodeResult returns the most recent nodes.result JSON recorded for a
// step, "" when the step recorded none.
func storeNodeResult(t *testing.T, pipelinePath, resource string) string {
	t.Helper()

	db := openStateDB(t, pipelinePath)

	var result string

	err := db.QueryRowContext(t.Context(), `
		SELECT COALESCE(result, '') FROM nodes
		WHERE resource = ? ORDER BY created_at DESC LIMIT 1`, resource).Scan(&result)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}

	if err != nil {
		t.Fatalf("query result for %q: %v", resource, err)
	}

	return result
}

// storeNodes returns every node the run recorded, in step order — the
// persistence layer's view of what executed and how it ended.
func storeNodes(t *testing.T, pipelinePath string) []nodeRow {
	t.Helper()

	db := openStateDB(t, pipelinePath)

	rows, err := db.QueryContext(t.Context(), `SELECT kind, resource, step_index, status, COALESCE(error, '') FROM nodes ORDER BY step_index, created_at`)
	if err != nil {
		t.Fatalf("query nodes: %v", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var nodes []nodeRow

	for rows.Next() {
		var node nodeRow

		err = rows.Scan(&node.Kind, &node.Resource, &node.StepIndex, &node.Status, &node.Error)
		if err != nil {
			t.Fatalf("scan node: %v", err)
		}

		nodes = append(nodes, node)
	}

	err = rows.Err()
	if err != nil {
		t.Fatalf("iterate nodes: %v", err)
	}

	return nodes
}

// storeJobRuns returns every green chain in the skip index.
func storeJobRuns(t *testing.T, pipelinePath string) []jobRunRow {
	t.Helper()

	db := openStateDB(t, pipelinePath)

	rows, err := db.QueryContext(t.Context(), `SELECT job_name, root_hash FROM job_runs ORDER BY rowid`)
	if err != nil {
		t.Fatalf("query job_runs: %v", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var runs []jobRunRow

	for rows.Next() {
		var run jobRunRow

		err = rows.Scan(&run.JobName, &run.RootHash)
		if err != nil {
			t.Fatalf("scan job_run: %v", err)
		}

		runs = append(runs, run)
	}

	err = rows.Err()
	if err != nil {
		t.Fatalf("iterate job_runs: %v", err)
	}

	return runs
}

// findNode returns the recorded node for a given kind and resource/task
// name. Steps are addressed by name rather than index so a fixture can grow
// a step without renumbering every assertion.
func findNode(t *testing.T, nodes []nodeRow, kind, resource string) nodeRow {
	t.Helper()

	for _, node := range nodes {
		if node.Kind == kind && node.Resource == resource {
			return node
		}
	}

	t.Fatalf("no %s node recorded for %q; recorded: %+v", kind, resource, nodes)

	return nodeRow{}
}

// writePipeline writes a pipeline YAML into dir and returns its path.
func writePipeline(t *testing.T, dir, yaml string) string {
	t.Helper()

	path := pipelinePath(t, dir)

	err := os.WriteFile(path, []byte(yaml), 0o600)
	if err != nil {
		t.Fatalf("write pipeline: %v", err)
	}

	return path
}

// wsRoot is the durable --workspace-root a test keeps beside its pipeline file.
func wsRoot(path string) string {
	return filepath.Join(filepath.Dir(path), "ws")
}

// readFileString returns path's contents, failing the test if it's missing.
// Used to assert on the side effects a pipeline's own shell commands left in
// the test's directory — the only durable view of a run's filesystem work,
// since step workspaces are torn down when the build closes.
func readFileString(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // path is a t.TempDir()-scoped file the test itself arranged
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}

	return string(data)
}

// assertNoFile fails the test if path exists — the way to prove a step did
// NOT run, given each step's side effect is a file it appends to.
func assertNoFile(t *testing.T, path string) {
	t.Helper()

	_, err := os.Stat(path)
	if err == nil {
		t.Errorf("%s exists, but the step that writes it should not have run", filepath.Base(path))
	}
}

// captureStderr collects, until the test ends, what the invocations t makes through stepsRun write to stderr: a step's stderr, a warning, and the log lines of everything done under the invocation's context. A buffer per test, so tests reading their own stderr can run side by side. A line logged with no context is not in it — that is captureProcessStderr's, which swaps the process's stream and keeps its test serial.
func captureStderr(t *testing.T) func() string {
	t.Helper()

	buffer := &lockedBuffer{}

	stderrCaptures.Store(t.Name(), buffer)
	t.Cleanup(func() { stderrCaptures.Delete(t.Name()) })

	return buffer.String
}

// captureProcessStderr redirects os.Stderr to a temp file for the rest of the test
// and returns a reader for what was written. The logger writes there
// (initLogging), and cli.Run installs its own handler, so an in-process
// slog.SetDefault would be overwritten the moment the CLI starts — the file
// swap is what lets a test assert on what an operator would actually see.
func captureProcessStderr(t *testing.T) func() string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "stderr.log")

	file, err := os.Create(path) //nolint:gosec // path is under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}

	prev := os.Stderr
	os.Stderr = file

	t.Cleanup(func() {
		os.Stderr = prev
		_ = file.Close()
	})

	return func() string {
		body, readErr := os.ReadFile(path) //nolint:gosec // path is under t.TempDir()
		if readErr != nil {
			t.Fatal(readErr)
		}

		return string(body)
	}
}

// TestFakeLLMFailsARunThatStopsShort re-executes this binary into shortStopHelper, because the failure under test is the helper test's own: in-process, it would fail this one.
func TestFakeLLMFailsARunThatStopsShort(t *testing.T) {
	t.Parallel()

	for name, earlyOK := range map[string]bool{"strict": false, "mayStopEarly": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFakeLLMShortStopHelper$", "-test.count=1") //nolint:gosec // this test binary, re-executed
			cmd.Env = append(os.Environ(), "STEPS_TEST_SHORT_STOP_HELPER="+strconv.FormatBool(earlyOK))

			out, err := cmd.CombinedOutput()

			if earlyOK {
				if err != nil {
					t.Fatalf("a mayStopEarly fake failed its test: %v\n%s", err, out)
				}

				return
			}

			if err == nil || !strings.Contains(string(out), "stopped short of turn 2") {
				t.Fatalf("an agent that ended on turn 1 of a 2-turn script passed: err=%v\n%s", err, out)
			}
		})
	}
}

// TestFakeLLMShortStopHelper is a real pipeline whose agent ends on turn 1 of a 2-turn script. It runs only under TestFakeLLMFailsARunThatStopsShort.
func TestFakeLLMShortStopHelper(t *testing.T) {
	mode := os.Getenv("STEPS_TEST_SHORT_STOP_HELPER")
	if mode == "" {
		t.Skip("run by TestFakeLLMFailsARunThatStopsShort")
	}

	fake := newFakeLLM(t, says("done"), says("never asked for"))
	if mode == "true" {
		fake.mayStopEarly()
	}

	path := pipelinePath(t, t.TempDir())

	pipeline := fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

agents:
- name: reviewer
  source:
    endpoint: %s/v1/
    model: test-model
    api_key_env: STEPS_TEST_AGENT_API_KEY

jobs:
- name: build
  plan:
  - agent: reviewer
    inputs: []
    messages:
      - hello
`, fake.URL)

	err := os.WriteFile(path, []byte(pipeline), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	mustRun(t, path)
}
