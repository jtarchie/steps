package agent

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/redact"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// TestRunAgentConversationRecordsTranscript walks the same two-turn
// conversation as TestRunAgentConversationMultiTurnToolCalling and asserts
// the transcript captured the full exchange in order: the opening user
// message, the tool call, its result, and the final text — the parts the
// bounded trajectory drops. newTestConversation sets no system prompt, so no
// "system" event is expected here (see TestRunAgentConversationRecordsSystemPrompt).
func TestRunAgentConversationRecordsTranscript(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	fake := &fakeLLM{
		responses: []*model.LLMResponse{
			{Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{
					{Text: "let me check"},
					{FunctionCall: &genai.FunctionCall{ID: "call1", Name: "run_shell", Args: map[string]any{"command": "echo hi"}}},
				},
			}},
			{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{{Text: "done"}},
			}},
		},
	}

	res, err := runAgentConversation(context.Background(), fake, newTestConversation(t, "do the thing", dir))
	if err != nil {
		t.Fatalf("runAgentConversation: %v", err)
	}

	types := make([]string, 0, len(res.transcript))
	for _, ev := range res.transcript {
		types = append(types, ev.Type)
	}

	want := []string{"user", "text", "call", "result", "text"}
	if strings.Join(types, ",") != strings.Join(want, ",") {
		t.Fatalf("transcript event types = %v, want %v", types, want)
	}

	assertTranscriptText(t, res.transcript, 0, "do the thing")
	assertTranscriptText(t, res.transcript, 1, "let me check")
	assertTranscriptText(t, res.transcript, 4, "done")

	if res.transcript[2].Name != "run_shell" || res.transcript[2].Args["command"] != "echo hi" {
		t.Errorf("call event = %+v, want run_shell echo hi", res.transcript[2])
	}

	if res.transcript[3].Name != "run_shell" || !strings.Contains(res.transcript[3].Content, "hi") {
		t.Errorf("result event = %+v, want run_shell output containing %q", res.transcript[3], "hi")
	}
}

// assertTranscriptText checks one recorded event's Text field, pulled out of
// TestRunAgentConversationRecordsTranscript so that test's per-event checks
// don't each cost it a branch.
func assertTranscriptText(t *testing.T, transcript []transcriptEvent, i int, want string) {
	t.Helper()

	if got := transcript[i].Text; got != want {
		t.Errorf("transcript[%d].Text = %q, want %q", i, got, want)
	}
}

// TestRunAgentConversationRecordsSystemPrompt asserts a non-empty system:
// leads the transcript, ahead of the opening user message.
func TestRunAgentConversationRecordsSystemPrompt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	fake := &fakeLLM{
		responses: []*model.LLMResponse{textResponse("done")},
	}

	conv := newTestConversation(t, "do the thing", dir)
	conv.system = "you are a careful reviewer"

	res, err := runAgentConversation(context.Background(), fake, conv)
	if err != nil {
		t.Fatalf("runAgentConversation: %v", err)
	}

	if len(res.transcript) < 2 || res.transcript[0].Type != "system" || res.transcript[1].Type != "user" {
		t.Fatalf("transcript = %+v, want it to lead with a system then a user event", res.transcript)
	}

	if res.transcript[0].Text != conv.system {
		t.Errorf("system event text = %q, want %q", res.transcript[0].Text, conv.system)
	}
}

// TestRunAgentConversationRecordsSyntheticExchanges asserts the
// upstream:/context_paths: synthetic call/result pairs built into the
// opening request — the same content the model is handed — are recorded
// like any other tool exchange, not silently absorbed into the request.
func TestRunAgentConversationRecordsSyntheticExchanges(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	fake := &fakeLLM{responses: []*model.LLMResponse{textResponse("done")}}

	conv := newTestConversation(t, "do the thing", dir)
	conv.upstream = []contextBlock{{path: "build", content: "verdict: pass"}}
	conv.contextBlocks = []contextBlock{{path: "notes.md", content: "read me"}}

	res, err := runAgentConversation(context.Background(), fake, conv)
	if err != nil {
		t.Fatalf("runAgentConversation: %v", err)
	}

	types := make([]string, 0, len(res.transcript))
	for _, ev := range res.transcript {
		types = append(types, ev.Type)
	}

	want := []string{"user", "call", "result", "call", "result", "text"}
	if strings.Join(types, ",") != strings.Join(want, ",") {
		t.Fatalf("transcript event types = %v, want %v", types, want)
	}

	if res.transcript[1].Name != readStepToolName || res.transcript[1].Args["step"] != "build" {
		t.Errorf("upstream call event = %+v, want read_step for build", res.transcript[1])
	}

	if res.transcript[2].Content != "verdict: pass" {
		t.Errorf("upstream result event = %+v, want content %q", res.transcript[2], "verdict: pass")
	}

	if res.transcript[3].Name != "read_file" || res.transcript[3].Args["path"] != "notes.md" {
		t.Errorf("context call event = %+v, want read_file for notes.md", res.transcript[3])
	}

	if res.transcript[4].Content != "read me" {
		t.Errorf("context result event = %+v, want content %q", res.transcript[4], "read me")
	}
}

// TestRunAgentConversationBoundsSyntheticExchangeContent proves an oversized
// upstream/context_paths block is capped the same way a model-issued tool
// result is (renderResultContent -> maxRecordedResultBytes), instead of
// landing in node_transcripts raw — context_paths: alone allows up to
// max_context_bytes (100,000 by default, unbounded at 0), far past what a
// transcript result normally carries.
func TestRunAgentConversationBoundsSyntheticExchangeContent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	fake := &fakeLLM{responses: []*model.LLMResponse{textResponse("done")}}

	conv := newTestConversation(t, "do the thing", dir)
	conv.contextBlocks = []contextBlock{{path: "big.md", content: strings.Repeat("x", maxRecordedResultBytes*2)}}

	res, err := runAgentConversation(context.Background(), fake, conv)
	if err != nil {
		t.Fatalf("runAgentConversation: %v", err)
	}

	var resultEvent *transcriptEvent

	for i := range res.transcript {
		if res.transcript[i].Type == "result" {
			resultEvent = &res.transcript[i]
		}
	}

	if resultEvent == nil {
		t.Fatalf("transcript = %+v, want a result event", res.transcript)
	}

	if len(resultEvent.Content) >= maxRecordedResultBytes*2 {
		t.Errorf("context block result = %d bytes, want it capped near maxRecordedResultBytes (%d), not stored raw", len(resultEvent.Content), maxRecordedResultBytes)
	}
}

// TestRunAgentConversationRecordsLaterMessages asserts every messages: entry
// past the first is recorded as its own "user" event when advance sends it,
// in order.
func TestRunAgentConversationRecordsLaterMessages(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	fake := &fakeLLM{
		responses: []*model.LLMResponse{textResponse("first done"), textResponse("second done")},
	}

	conv := newTestConversation(t, "first ask", dir)
	conv.messages = []string{"first ask", "second ask"}

	res, err := runAgentConversation(context.Background(), fake, conv)
	if err != nil {
		t.Fatalf("runAgentConversation: %v", err)
	}

	types := make([]string, 0, len(res.transcript))
	texts := make([]string, 0, len(res.transcript))

	for _, ev := range res.transcript {
		types = append(types, ev.Type)
		texts = append(texts, ev.Text)
	}

	wantTypes := []string{"user", "text", "user", "text"}
	if strings.Join(types, ",") != strings.Join(wantTypes, ",") {
		t.Fatalf("transcript event types = %v, want %v", types, wantTypes)
	}

	wantTexts := []string{"first ask", "first done", "second ask", "second done"}
	if strings.Join(texts, "|") != strings.Join(wantTexts, "|") {
		t.Fatalf("transcript event texts = %v, want %v", texts, wantTexts)
	}
}

// TestBuildAgentRequestRecordsSystemAndUserOnceAcrossACascade pins the exact
// seam a failover cascade relies on to avoid double-recording: buildAgentRequest
// is the ONLY call site that records the system prompt and opening message,
// and it does so only on the fresh branch — never when conv.resume carries a
// prior source's checkpoint. Since a cascade (failover.go) reuses the same
// recorder across every source it tries, gating recording on conv.resume is
// what keeps the transcript from repeating the opening once per source.
func TestBuildAgentRequestRecordsSystemAndUserOnceAcrossACascade(t *testing.T) {
	t.Parallel()

	rec := &transcriptRecorder{}
	conv := agentConversation{
		system:   "you are a writer",
		messages: []string{"write it"},
		env:      toolEnv{transcript: rec},
		tools:    agentTools{decls: &genai.Tool{}}, //nolint:exhaustruct // zero value tool declarations are fine for this request-shape test
		recorder: rec,
	}

	req := buildAgentRequest(conv)

	want := []string{"system", "user"}
	if got := eventTypes(rec.events); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("after the fresh branch, transcript = %v, want %v", got, want)
	}

	// A cascade swap sets conv.resume from the prior source's checkpoint and
	// calls buildAgentRequest again on the SAME recorder — simulated here
	// directly, the way failover.go's loop does it.
	conv.resume = &resumeCheckpoint{contents: req.Contents}
	buildAgentRequest(conv)

	if got := eventTypes(rec.events); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("after the resumed branch, transcript = %v, want unchanged %v (no re-recording)", got, want)
	}
}

// eventTypes projects a transcript's event Type field, for assertions that
// only care about the shape of the sequence.
func eventTypes(events []transcriptEvent) []string {
	types := make([]string, 0, len(events))
	for _, ev := range events {
		types = append(types, ev.Type)
	}

	return types
}

// TestTranscriptRecorderNilSafe covers the contract toolEnv.transcript
// documents: a toolImpl invoked outside a conversation carries no recorder,
// and every method must be a no-op rather than a panic.
func TestTranscriptRecorderNilSafe(t *testing.T) {
	t.Parallel()

	var rec *transcriptRecorder

	rec.text("x")
	rec.call("y", nil)
	rec.results([]*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: "z"}}})
	rec.subagent("a", "b", nil)
}

// TestTranscriptSubagentNesting asserts a delegation lands in the parent
// recorder as one nested event carrying the child's own events.
func TestTranscriptSubagentNesting(t *testing.T) {
	t.Parallel()

	rec := &transcriptRecorder{}
	rec.call("helper", map[string]any{"request": "check it"})
	rec.subagent("helper", "check it", []transcriptEvent{{Type: "text", Text: "child says hi"}})

	if len(rec.events) != 2 {
		t.Fatalf("got %d events, want 2", len(rec.events))
	}

	sub := rec.events[1]
	if sub.Type != "subagent" || sub.Agent != "helper" || sub.Request != "check it" {
		t.Fatalf("subagent event = %+v", sub)
	}

	if len(sub.Events) != 1 || sub.Events[0].Text != "child says hi" {
		t.Fatalf("nested events = %+v, want the child's text event", sub.Events)
	}
}

// TestTranscriptRecorderSystemAndUserTruncate pins the same persistence cap
// on system()/user() as result() gets via renderResultContent — the CLI
// path's recordCLIOpening records the fully-rendered prompt here
// (renderCLIPrompt folds in every upstream/context block with no cap of its
// own), so without this an oversized system_file: or CLI prompt would be
// persisted to node_transcripts raw.
func TestTranscriptRecorderSystemAndUserTruncate(t *testing.T) {
	t.Parallel()

	rec := &transcriptRecorder{}
	big := strings.Repeat("x", maxRecordedResultBytes*2)

	rec.system(big)
	rec.user(big)

	if len(rec.events) != 2 {
		t.Fatalf("got %d events, want 2", len(rec.events))
	}

	for _, ev := range rec.events {
		if len(ev.Text) >= maxRecordedResultBytes*2 {
			t.Errorf("%s event text = %d bytes, want it capped near maxRecordedResultBytes (%d)", ev.Type, len(ev.Text), maxRecordedResultBytes)
		}

		if !strings.Contains(ev.Text, "[truncated") {
			t.Errorf("%s event text has no truncation marker", ev.Type)
		}
	}
}

// TestTranscriptRecorderInsertUserAt pins insertUserAt's contract: it lands
// text at the reserved position, shifting whatever was already appended at
// or after it, rather than at the end — the mechanism cli.go's
// recordCLIMessageDelivery needs because it only learns a resumed prompt was
// delivered after the child's reply to it has already been recorded (see
// pendingIndex's own doc comment).
func TestTranscriptRecorderInsertUserAt(t *testing.T) {
	t.Parallel()

	rec := &transcriptRecorder{}

	at := rec.pendingIndex()
	if at != 0 {
		t.Fatalf("pendingIndex on an empty recorder = %d, want 0", at)
	}

	rec.text("a reply that arrived before delivery of the prompt was confirmed")
	rec.insertUserAt(at, "the prompt")

	want := []string{"user", "text"}
	if got := eventTypes(rec.events); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("event order = %v, want %v", got, want)
	}

	if rec.events[0].Text != "the prompt" {
		t.Errorf("events[0].Text = %q, want %q", rec.events[0].Text, "the prompt")
	}

	// A nil recorder stays a no-op, matching every other recorder method.
	var nilRec *transcriptRecorder

	nilRec.insertUserAt(0, "text")

	if got := nilRec.pendingIndex(); got != 0 {
		t.Errorf("pendingIndex on a nil recorder = %d, want 0", got)
	}
}

// TestRenderResultContentTruncates pins the persistence cap: one oversized
// tool result must not dominate a stored transcript, and it must say it was
// cut — using the package's own truncation marker rather than a private one.
func TestRenderResultContentTruncates(t *testing.T) {
	t.Parallel()

	content := renderResultContent(map[string]any{"output": strings.Repeat("x", maxRecordedResultBytes*2)})

	// The cap plus one marker's worth of slack: values are bounded before the
	// map is marshaled, so the JSON around them is the only overshoot.
	limit := maxRecordedResultBytes + 2*len("\n... [truncated 999999 bytes]")
	if len(content) > limit {
		t.Fatalf("rendered content length = %d, want ≤ %d", len(content), limit)
	}

	if !strings.Contains(content, "[truncated") {
		t.Fatalf("expected a truncation marker, got tail %q", content[max(0, len(content)-40):])
	}
}

// TestRenderResultContentBoundsTheLargestRealResult is the reason the cap
// moved ahead of the marshal: a 100KB read_file result (the largest read_file
// itself will return) must not be JSON-escaped in full on every turn just to
// keep 4KB of it. The output bound is the observable proxy — the encoder never
// sees more than the already-bounded map.
//
// Which fields survive is NOT asserted: a total cap has always cut whatever
// ran past it, alphabetically-later keys included, and that predates this
// change.
func TestRenderResultContentBoundsTheLargestRealResult(t *testing.T) {
	t.Parallel()

	content := renderResultContent(map[string]any{
		"content": strings.Repeat("y", maxReadFileBytes),
		"path":    "big.go",
	})

	limit := maxRecordedResultBytes + 2*len("\n... [truncated 999999 bytes]")
	if len(content) > limit {
		t.Fatalf("rendered content length = %d, want ≤ %d", len(content), limit)
	}
}

// TestRecorderResultDoesNotReTruncate pins the seam between the two paths that
// feed the recorder. Both bound their own content before handing it over, and
// a second cap here does not shorten anything usefully — it cuts the marker
// the FIRST cap appended and replaces it with one reporting that marker's own
// length, so a 100KB result claimed 25 bytes had been dropped.
func TestRecorderResultDoesNotReTruncate(t *testing.T) {
	t.Parallel()

	rec := &transcriptRecorder{}
	bounded := renderResultContent(map[string]any{"content": strings.Repeat("x", maxReadFileBytes)})

	rec.result("read_file", bounded)

	if len(rec.events) != 1 {
		t.Fatalf("recorded %d events, want 1", len(rec.events))
	}

	got := rec.events[0].Content
	if got != bounded {
		t.Errorf("result re-bounded content it was handed: %d bytes in, %d out", len(bounded), len(got))
	}

	// One marker, naming the real overflow. Two means the second cap ate the
	// first one's and counted itself.
	if n := strings.Count(got, "[truncated"); n != 1 {
		t.Errorf("content carries %d truncation markers, want 1: tail %q", n, got[max(0, len(got)-60):])
	}
}

// TestTranscriptRecorderInsertClampsOutOfRange pins what insert does with an
// index outside the events it holds: it appends, rather than panicking on the
// copy. Unreachable from insertUserAt today — pendingIndex returns a length of
// a slice that only grows — which is exactly why it is worth a test: the
// clamp is the contract the next caller of insert will rely on without
// checking, and a panic here would take down a run mid-conversation.
func TestTranscriptRecorderInsertClampsOutOfRange(t *testing.T) {
	t.Parallel()

	rec := &transcriptRecorder{}
	rec.text("first")

	rec.insertUserAt(99, "past the end")
	rec.insertUserAt(-1, "before the start")

	got := rec.recorded()
	if len(got) != 3 {
		t.Fatalf("recorded %d events, want 3: %+v", len(got), got)
	}

	for i, want := range []string{"first", "past the end", "before the start"} {
		if got[i].Text != want {
			t.Errorf("event %d text = %q, want %q", i, got[i].Text, want)
		}
	}
}

// Every recorded text is masked BEFORE it is cut: masking replaces only a whole value, so a secret straddling the cut would otherwise be stored, and published, with all but its tail in clear.
func TestTranscriptMasksASecretStraddlingTheCut(t *testing.T) {
	t.Parallel()

	const secret = "s3cr3t-straddles-the-cut"

	straddling := strings.Repeat("x", maxRecordedResultBytes-len(secret)/2) + secret + " tail"

	for name, record := range map[string]func(rec *transcriptRecorder){
		"system":      func(rec *transcriptRecorder) { rec.system(straddling) },
		"user":        func(rec *transcriptRecorder) { rec.user(straddling) },
		"compaction":  func(rec *transcriptRecorder) { rec.compaction("older turns", straddling) },
		"insert user": func(rec *transcriptRecorder) { rec.insertUserAt(0, straddling) },
		"call":        func(rec *transcriptRecorder) { rec.call("run_shell", map[string]any{"command": straddling}) },
		"bounded":     func(rec *transcriptRecorder) { rec.result("read_file", rec.bounded(straddling)) },
		"cli result": func(rec *transcriptRecorder) {
			var event cliEvent

			event.Message.Content = []cliContentBlock{{Type: "tool_result", ToolUseID: "c1", Content: json.RawMessage(strconv.Quote(straddling))}}
			recordCLIResults(rec, []recordedToolCall{{name: "Read"}}, map[string]int{"c1": 0}, event)
		},
		"cli fork": func(rec *transcriptRecorder) {
			recordCLIFork(rec, cliEvent{Subtype: "task_started", TaskID: "t1", Description: "review", Prompt: straddling})
			recordCLIFork(rec, cliEvent{Subtype: "task_notification", TaskID: "t1"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			secrets := &redact.Secrets{}
			secrets.Add(secret)

			bus := events.New(nil)
			live, cancel := bus.Subscribe()

			defer cancel()

			rec := &transcriptRecorder{live: liveContext{bus: bus, secrets: secrets}}
			record(rec)

			stored, err := json.Marshal(rec.recorded())
			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(string(stored), "xxxxxxxx") {
				t.Fatalf("nothing was recorded: %s", stored)
			}

			if strings.Contains(string(stored), secret[:8]) {
				t.Errorf("the stored transcript holds the head of the secret")
			}

			for len(live) > 0 {
				event := <-live
				if strings.Contains(event.Text+event.Detail, secret[:8]) {
					t.Errorf("the published %s event holds the head of the secret", event.Type)
				}
			}
		})
	}
}

// The trajectory kept in a node's result is masked by the pipeline after this package cut it, so the cut has to come second here too.
func TestRecordedTrajectoryMasksASecretStraddlingTheCut(t *testing.T) {
	t.Parallel()

	const secret = "s3cr3t-straddles-the-cut"

	secrets := &redact.Secrets{}
	secrets.Add(secret)

	command := strings.Repeat("x", maxRecordedArgBytes-len(secret)/2) + secret

	got := recordedTrajectory([]recordedToolCall{{name: "run_shell", args: map[string]any{"command": command}}}, secrets)

	stored, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(stored), secret[:8]) || !strings.Contains(string(stored), "xxxxxxxx") {
		t.Errorf("the trajectory holds the head of the secret, or nothing at all")
	}

	// A CLI's calls are cut as they arrive off its stream, the same way.
	var (
		event  cliEvent
		result cliRunResult
	)

	event.Message.Content = []cliContentBlock{{Type: "tool_use", ID: "c1", Name: "Bash", Input: map[string]any{"command": command}}}
	recordCLIToolCalls(&result, map[string]int{}, event, secrets)

	stored, err = json.Marshal(result.trajectory[0].args)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(stored), secret[:8]) || !strings.Contains(string(stored), "xxxxxxxx") {
		t.Errorf("the CLI trajectory holds the head of the secret, or nothing at all")
	}
}

// What a conversation is handed before its first turn (memory, an upstream step's decision, a context_paths: file) is recorded as a tool result nothing masked on the way in.
func TestRunAgentConversationMasksInjectedContentBeforeTheCut(t *testing.T) {
	t.Parallel()

	const secret = "s3cr3t-straddles-the-cut"

	secrets := &redact.Secrets{}
	secrets.Add(secret)

	straddling := strings.Repeat("x", maxRecordedResultBytes-len(secret)/2) + secret + " tail"

	conv := newTestConversation(t, "do the thing", t.TempDir())
	conv.recorder = &transcriptRecorder{live: liveContext{secrets: secrets}}
	conv.memory = &contextBlock{path: "memory", content: straddling}
	conv.upstream = []contextBlock{{path: "review", content: straddling}}
	conv.contextBlocks = []contextBlock{{path: "big.md", content: straddling}}

	res, err := runAgentConversation(context.Background(), &fakeLLM{responses: []*model.LLMResponse{textResponse("done")}}, conv)
	if err != nil {
		t.Fatalf("runAgentConversation: %v", err)
	}

	var results int

	for _, event := range res.transcript {
		if event.Type != "result" {
			continue
		}

		results++

		if strings.Contains(event.Content, secret[:8]) {
			t.Errorf("the recorded %s result holds the head of the secret", event.Name)
		}
	}

	if results != 3 {
		t.Errorf("recorded %d injected results, want memory, upstream and context", results)
	}
}
