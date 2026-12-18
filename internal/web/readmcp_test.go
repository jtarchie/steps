package web

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// A run past runEventLimit is read whole, as the live stream reads it: the step that failed after the 5,000th event is the one an agent most needs, and one bounded read would leave it out.
func TestReadingARunGoesPastTheRunEventLimit(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	shrinkRunEventLimit(server, 10)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-long", JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatal(err)
	}

	rows := make([]store.RunEventRow, 0, server.runEventLimit+14)
	rows = append(rows, store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 0, StepName: "chatty", StepKind: "agent", StepID: 1})

	for range server.runEventLimit + 10 {
		rows = append(rows, store.RunEventRow{Type: events.TypeAgentText, StepIndex: 0, StepName: "chatty", StepID: 1, Text: "turn"})
	}

	rows = append(rows,
		store.RunEventRow{Type: events.TypeStepFinished, StepIndex: 0, StepName: "chatty", StepKind: "agent", StepID: 1, Status: "succeeded"},
		store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 1, StepName: "late", StepKind: "task", StepID: 2},
		store.RunEventRow{Type: events.TypeStepFinished, StepIndex: 1, StepName: "late", StepKind: "task", StepID: 2, Status: "failed", Text: "exit 3"},
	)

	appendEvents(t, pipeline.Store, "run-long", rows)

	err = pipeline.Store.FinishRun(ctx, "run-long", store.RunFailed)
	if err != nil {
		t.Fatal(err)
	}

	detail, err := readSource{server: server}.Run(ctx, pipeline.Slug, "run-long")
	if err != nil {
		t.Fatal(err)
	}

	if detail.FailedStep == nil || detail.FailedStep.Name != "late" {
		t.Errorf("the failed step past the event limit = %+v, want late", detail.FailedStep)
	}
}

// A run past runEventLimit is drawn whole: an audit's first get holds the build, so its close is the run's last event, and an across closed past the limit read "did not report an end" with every later step folded under it.
func TestTheRunPageGoesPastTheRunEventLimit(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	shrinkRunEventLimit(server, 10)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-long", JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatal(err)
	}

	rows := make([]store.RunEventRow, 0, server.runEventLimit+19)
	rows = append(rows,
		store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 0, StepName: "skill", StepKind: "get", StepID: 1},
		store.RunEventRow{Type: events.TypeStepFetched, StepIndex: 0, StepName: "skill", StepKind: "get", StepID: 1, Status: "succeeded"},
		store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 1, StepName: "worker", StepKind: "across", StepID: 2, ParentStepID: 1},
		store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 0, StepName: "cell", StepKind: "agent", StepID: 3, ParentStepID: 2},
	)

	for range server.runEventLimit + 10 {
		rows = append(rows, store.RunEventRow{Type: events.TypeAgentText, StepIndex: 0, StepName: "cell", StepKind: "agent", StepID: 3, Text: "turn"})
	}

	rows = append(rows,
		store.RunEventRow{Type: events.TypeStepFinished, StepIndex: 0, StepName: "cell", StepKind: "agent", StepID: 3, ParentStepID: 2, Status: "errored", Text: "boom"},
		store.RunEventRow{Type: events.TypeStepFinished, StepIndex: 1, StepName: "worker", StepKind: "across", StepID: 2, ParentStepID: 1, Status: "errored", Text: "boom"},
		store.RunEventRow{Type: events.TypeStepStarted, StepIndex: 2, StepName: "late", StepKind: "task", StepID: 4, ParentStepID: 1},
		store.RunEventRow{Type: events.TypeStepFinished, StepIndex: 2, StepName: "late", StepKind: "task", StepID: 4, ParentStepID: 1, Status: "succeeded"},
		store.RunEventRow{Type: events.TypeStepFinished, StepIndex: 0, StepName: "skill", StepKind: "get", StepID: 1, Status: "succeeded"},
	)

	appendEvents(t, pipeline.Store, "run-long", rows)

	err = pipeline.Store.FinishRun(ctx, "run-long", store.RunSucceeded)
	if err != nil {
		t.Fatal(err)
	}

	code, body := get(t, server, "/p/demo/runs/run-long")
	if code != http.StatusOK {
		t.Fatalf("GET run = %d: %s", code, body)
	}

	if strings.Contains(body, "did not report an end") || strings.Contains(body, ` unreported`) {
		t.Error("a step closed past the event limit reads unreported")
	}

	if !strings.Contains(body, "late") {
		t.Error("the step after the event limit is missing")
	}

	if tag := openingTag(t, body, "step-2-worker"); !strings.Contains(tag, " failed") {
		t.Errorf("worker row = %s, want it failed", tag)
	}
}

// A step's output longer than one read holds is cut, and the cut says so: a log that silently ends reads as a log that ended.
func TestAnOutputPastTheReadLimitSaysItWasCut(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	server.readCap = 100
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-big", JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatal(err)
	}

	appendEvents(t, pipeline.Store, "run-big", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "compile", StepKind: "task", StepID: 1},
		{Type: events.TypeStepOutput, StepIndex: 0, StepName: "compile", StepKind: "task", StepID: 1, Text: "the head of it", Detail: "0"},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "compile", StepKind: "task", StepID: 1, Status: "failed"},
	})

	err = pipeline.Store.AppendStepOutput(ctx, "run-big", 1, 0, 0, []byte(strings.Repeat("x", 1000)))
	if err != nil {
		t.Fatal(err)
	}

	text, err := readSource{server: server}.StepOutput(ctx, pipeline.Slug, "run-big", 1)
	if err != nil {
		t.Fatal(err)
	}

	if text != strings.Repeat("x", 100)+readCutNote {
		t.Errorf("a 1000-byte output under a 100-byte read = %d bytes, ending %q", len(text), text[max(len(text)-60, 0):])
	}
}

// Repeated reads of one pipeline with one tool are one activity entry, so an agent that polls cannot push people's actions out of a log bounded by count.
func TestRepeatedReadsAreOneEntry(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	source := readSource{server: server}

	for range 5 {
		source.Record(t.Context(), "list_pipelines", []string{pipeline.Slug})
	}

	source.Record(t.Context(), "get_run", []string{pipeline.Slug})

	entries, err := pipeline.Store.Reader().Activity(t.Context(), store.ActivityFilter{Action: readAction})
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 2 {
		t.Errorf("five list_pipelines and a get_run recorded %d entries, want 2", len(entries))
	}
}

// readTokenFor issues an access and a refresh token under a read grant, as a consent would have.
func readTokenFor(t *testing.T, server *Server, accounts store.Accounts, who string) (string, string) {
	t.Helper()

	client := "client-" + who

	err := accounts.RegisterClient(t.Context(), store.OAuthClient{ID: client, Name: "agent", RedirectURIs: []string{"https://agent.example/cb"}, CreatedAt: time.Now()}, maxClients)
	if err != nil {
		t.Fatal(err)
	}

	grant := store.Grant{Kind: store.GrantRead, ClientID: client, Actor: "local:" + who}
	suffix := "." + base64.RawURLEncoding.EncodeToString([]byte(who))
	access, refresh := "access-"+who+suffix, "refresh-"+who+suffix

	for _, token := range []store.OAuthToken{
		{TokenHash: server.digest(access), Kind: store.TokenAccess, Grant: grant, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)},
		{TokenHash: server.digest(refresh), Kind: store.TokenRefresh, Grant: grant, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)},
	} {
		err := accounts.IssueToken(t.Context(), token)
		if err != nil {
			t.Fatal(err)
		}
	}

	return access, refresh
}

func readCall(t *testing.T, server *Server, token string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, readPath, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	return rec
}

func refreshWith(t *testing.T, server *Server, who, refresh string) *httptest.ResponseRecorder {
	t.Helper()

	return serve(t, server, http.MethodPost, tokenPath, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {"client-" + who}}.Encode(), "")
}

// Whether a person may read is asked on every call and every refresh, from the daemon's record: carol has no viewer role, so a token she holds is refused at once and cannot be renewed, while bob's works.
func TestReadAccessIsAskedOnEveryCallAndRefresh(t *testing.T) {
	t.Parallel()

	roles, err := CompileRoles([]string{`admin=UserID == "alex"`, `viewer=UserID == "alex" || UserID == "bob"`})
	if err != nil {
		t.Fatal(err)
	}

	server, accounts := exportServer(t, WithRoles(roles))

	bobAccess, bobRefresh := readTokenFor(t, server, accounts, "bob")
	carolAccess, carolRefresh := readTokenFor(t, server, accounts, "carol")

	if rec := readCall(t, server, bobAccess); rec.Code != http.StatusOK {
		t.Errorf("bob's read = %d %s", rec.Code, rec.Body.String())
	}

	if rec := readCall(t, server, carolAccess); rec.Code != http.StatusForbidden {
		t.Errorf("carol's read with no viewer role = %d, want 403", rec.Code)
	}

	if rec := refreshWith(t, server, "bob", bobRefresh); rec.Code != http.StatusOK {
		t.Errorf("bob's refresh = %d %s", rec.Code, rec.Body.String())
	}

	if rec := refreshWith(t, server, "carol", carolRefresh); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_grant") {
		t.Errorf("carol's refresh = %d %s, want invalid_grant", rec.Code, rec.Body.String())
	}
}

// --mcp-access is asked on every call too, apart from the role: bob may view, and still not read through an agent.
func TestMCPAccessIsAskedOnEveryCall(t *testing.T) {
	t.Parallel()

	rule, err := CompileMCPAccess(`UserID == "alex"`)
	if err != nil {
		t.Fatal(err)
	}

	server, accounts := exportServer(t, WithMCPAccess(rule))

	alex, _ := readTokenFor(t, server, accounts, "alex")
	bob, bobRefresh := readTokenFor(t, server, accounts, "bob")

	if rec := readCall(t, server, alex); rec.Code != http.StatusOK {
		t.Errorf("alex's read = %d", rec.Code)
	}

	if rec := readCall(t, server, bob); rec.Code != http.StatusForbidden {
		t.Errorf("bob's read outside --mcp-access = %d, want 403", rec.Code)
	}

	if rec := refreshWith(t, server, "bob", bobRefresh); rec.Code != http.StatusBadRequest {
		t.Errorf("bob's refresh outside --mcp-access = %d, want refused", rec.Code)
	}
}

// With no token the read server says where to get one: the protected-resource metadata, which names the authorization server.
func TestAnUnauthenticatedReadIsToldWhereToSignIn(t *testing.T) {
	t.Parallel()

	server, _ := exportServer(t)

	rec := readCall(t, server, "")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("WWW-Authenticate"), `resource_metadata="https://steps.example/.well-known/oauth-protected-resource/mcp"`) {
		t.Fatalf("no token = %d, %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	meta := serve(t, server, http.MethodGet, readResourceMetaPath, "", "")
	if meta.Code != http.StatusOK || !strings.Contains(meta.Body.String(), `"resource":"https://steps.example/mcp"`) {
		t.Errorf("metadata = %d %s", meta.Code, meta.Body.String())
	}
}

// A daemon with only the Basic prompt cannot issue a read token, so it serves no read server rather than one an agent would need a password for.
func TestABasicOnlyDaemonServesNoReads(t *testing.T) {
	t.Parallel()

	server, err := New(nil, nil, WithBasicAuth("alex", "a"))
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, readPath, strings.NewReader(`{}`))
	req.SetBasicAuth("alex", "a")

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /mcp on a Basic-only daemon = %d, want it not served", rec.Code)
	}
}

// --mcp-access on a daemon nobody signs in to would decide about nobody, so the daemon refuses to start with it.
func TestMCPAccessNeedsSomebodyToSignIn(t *testing.T) {
	t.Parallel()

	rule, err := CompileMCPAccess("true")
	if err != nil {
		t.Fatal(err)
	}

	_, err = New(nil, nil, WithMCPAccess(rule))
	if err == nil || !strings.Contains(err.Error(), "nobody can sign in") {
		t.Errorf("New with --mcp-access and no sign-in = %v", err)
	}
}

// A failure a to: route consumed is not what a passed run's reader is pointed at as its failure, and the step says where the route went instead.
func TestReadingARunDoesNotCallARoutedFailureTheFailure(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	err := pipeline.Store.StartRun(ctx, store.NewRun{ID: "run-loop", JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatal(err)
	}

	appendEvents(t, pipeline.Store, "run-loop", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "gate", StepKind: "task", StepID: 1},
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "gate", StepKind: "task", StepID: 1, Status: "failed", Text: "exit 1"},
		{Type: events.TypeStepNote, StepIndex: -1, StepID: 1, Status: events.NoteInfo, Name: events.NoteRoute, Detail: "editor", Text: "route: gate --failure--> editor (visit 1/3)"},
	})

	err = pipeline.Store.FinishRun(ctx, "run-loop", store.RunSucceeded)
	if err != nil {
		t.Fatal(err)
	}

	detail, err := readSource{server: server}.Run(ctx, pipeline.Slug, "run-loop")
	if err != nil {
		t.Fatal(err)
	}

	if detail.FailedStep != nil {
		t.Errorf("FailedStep = %+v, want none: the route consumed the failure", detail.FailedStep)
	}

	if len(detail.Steps) != 1 || detail.Steps[0].RoutedTo != "editor" {
		t.Errorf("steps = %+v, want gate routed to editor", detail.Steps)
	}
}
