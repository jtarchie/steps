package web

// The endpoints `steps pipeline` talks to, and the registry they mutate.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/store"
)

// fakeManager lets a route be tested with no store driver and no workspace behind it.
type fakeManager struct {
	set      []string
	destroy  []string
	renamed  [][2]string
	setErr   error
	otherErr error
}

func (f *fakeManager) Set(_ context.Context, name string, _ SetRequest) (SetResult, error) {
	f.set = append(f.set, name)

	if f.setErr != nil {
		return SetResult{}, f.setErr
	}

	return SetResult{SHA: "sha-one", Created: true}, nil
}

func (f *fakeManager) Destroy(_ context.Context, name string) error {
	f.destroy = append(f.destroy, name)

	return f.otherErr
}

func (f *fakeManager) Rename(_ context.Context, from, to string) error {
	f.renamed = append(f.renamed, [2]string{from, to})

	return f.otherErr
}

func (f *fakeManager) SetWorkerFloor(context.Context, string, int) error { return f.otherErr }

func (f *fakeManager) OneOff(_ context.Context, req OneOffRequest) (OneOffResult, error) {
	f.set = append(f.set, "one-off:"+req.Job)

	return OneOffResult{Pipeline: "one-off.x", Job: req.Job}, f.setErr
}

// managedServer is a daemon as it starts: a manager attached, nothing served.
func managedServer(t *testing.T) (*Server, *fakeManager) {
	t.Helper()

	server, err := New(nil, stubRunner{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	manager := &fakeManager{}
	server.SetManager(manager)

	return server, manager
}

func call(t *testing.T, server *Server, method, target, body string) (int, string) {
	t.Helper()

	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}

	var req *http.Request

	if reader != nil {
		req = httptest.NewRequestWithContext(t.Context(), method, target, reader)
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequestWithContext(t.Context(), method, target, nil)
	}

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	return rec.Code, rec.Body.String()
}

// TestAnEmptyDaemonSaysHowToFillIt: with nothing set there is nothing to redirect to, and the page saying what to type is the whole of an empty daemon's UI.
func TestAnEmptyDaemonSaysHowToFillIt(t *testing.T) {
	t.Parallel()

	server, _ := managedServer(t)

	code, body := call(t, server, http.MethodGet, "/", "")
	if code != http.StatusOK {
		t.Fatalf("the root of an empty daemon = %d, want 200", code)
	}

	if !strings.Contains(body, "steps pipeline set") {
		t.Errorf("an empty daemon does not say how to set a pipeline:\n%s", body)
	}
}

// TestSetRefusesANameThatBreaksARoute: the name is concatenated into /p/<name> and stored as an identity, so what breaks either is refused before anything is opened.
func TestSetRefusesANameThatBreaksARoute(t *testing.T) {
	t.Parallel()

	server, manager := managedServer(t)

	code, _ := call(t, server, http.MethodPut, "/api/pipelines/..", `{"source":"jobs: []"}`)
	if code != http.StatusBadRequest {
		t.Errorf("a traversal name answered %d, want 400", code)
	}

	if len(manager.set) != 0 {
		t.Errorf("the manager was asked to set %v", manager.set)
	}
}

// TestSetRefusalsCarryTheirMeaning: a sender acts differently on "it moved under you" and "it is wrong", so the two cannot share a status.
func TestSetRefusalsCarryTheirMeaning(t *testing.T) {
	t.Parallel()

	for _, probe := range []struct {
		err  error
		want int
	}{
		{ErrRevisionMoved, http.StatusConflict},
		{ErrRefused, http.StatusUnprocessableEntity},
	} {
		server, manager := managedServer(t)
		manager.setErr = probe.err

		code, body := call(t, server, http.MethodPut, "/api/pipelines/app", `{"source":"jobs: []"}`)
		if code != probe.want {
			t.Errorf("%v answered %d, want %d", probe.err, code, probe.want)
		}

		// JSON rather than a page: this answers a terminal, and HTML is a set that cannot say why it was refused.
		var wrapped struct {
			Message string `json:"message"`
		}

		if json.Unmarshal([]byte(body), &wrapped) != nil || wrapped.Message == "" {
			t.Errorf("the API answered a refusal as %q, want a JSON message", body)
		}
	}
}

// TestPipelineVerbsRefuseAPipelineTheDaemonDoesNotHold: these are all about one that exists, and any other answer makes a typo look like a working command.
func TestPipelineVerbsRefuseAPipelineTheDaemonDoesNotHold(t *testing.T) {
	t.Parallel()

	server, _ := managedServer(t)

	for _, probe := range []struct{ method, target, body string }{
		{http.MethodGet, "/api/pipelines/absent", ""},
		{http.MethodPost, "/api/pipelines/absent/pause", ""},
		{http.MethodPost, "/api/pipelines/absent/unpause", ""},
	} {
		code, _ := call(t, server, probe.method, probe.target, probe.body)
		if code != http.StatusNotFound {
			t.Errorf("%s %s answered %d, want 404", probe.method, probe.target, code)
		}
	}
}

// TestDestroyAndRenameOfAMissingPipelineAre404: the manager's own "not held" and the store's "no such row" are the same answer to the sender, whichever layer noticed.
func TestDestroyAndRenameOfAMissingPipelineAre404(t *testing.T) {
	t.Parallel()

	for _, missing := range []error{ErrNoSuchPipeline, fmt.Errorf("renaming: %w", store.ErrNoSuchPipeline)} {
		server, manager := managedServer(t)
		manager.otherErr = missing

		if code, _ := call(t, server, http.MethodDelete, "/api/pipelines/absent", ""); code != http.StatusNotFound {
			t.Errorf("destroy answered %v with %d, want 404", missing, code)
		}

		if code, _ := call(t, server, http.MethodPost, "/api/pipelines/absent/rename", `{"to":"other"}`); code != http.StatusNotFound {
			t.Errorf("rename answered %v with %d, want 404", missing, code)
		}
	}
}

// TestTheRegistryIsWhatARouteResolves: serving a pipeline the moment it is set, and not a moment after it is destroyed, is the whole difference from the fixed list this used to be.
func TestTheRegistryIsWhatARouteResolves(t *testing.T) {
	t.Parallel()

	server, _ := managedServer(t)

	if code, _ := call(t, server, http.MethodGet, "/p/demo", ""); code != http.StatusNotFound {
		t.Fatalf("/p/demo answered %d before anything was added", code)
	}

	_, target := testPipeline(t)

	err := server.Add(target)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	if code, _ := call(t, server, http.MethodGet, "/p/demo", ""); code != http.StatusOK {
		t.Errorf("/p/demo answered %d after it was added", code)
	}

	// Two pipelines under one name would share a route, a store scope and an agent pin scope, so the second is refused rather than shadowing.
	err = server.Add(NewPipeline("demo", "other.yml", &config.Config{}, nil, nil))
	if err == nil {
		t.Error("a second pipeline claimed a name this daemon already serves")
	}

	if server.Remove("demo") == nil {
		t.Fatal("Remove did not hand back the pipeline it was serving")
	}

	if code, _ := call(t, server, http.MethodGet, "/p/demo", ""); code != http.StatusNotFound {
		t.Errorf("/p/demo still answers after it was removed")
	}
}

// TestRemovingOnePipelineKeepsTheRest: destroying one pipeline must not take its neighbours off the overview, the switcher and `steps pipeline list`.
func TestRemovingOnePipelineKeepsTheRest(t *testing.T) {
	t.Parallel()

	server, _ := testPipelines(t, "app", "infra", "ops")

	server.Remove("infra")

	served := server.Served()

	slugs := make([]string, 0, len(served))
	for _, pipeline := range served {
		slugs = append(slugs, pipeline.Slug)
	}

	if strings.Join(slugs, ",") != "app,ops" {
		t.Errorf("served after removing infra = %v, want [app ops]", slugs)
	}
}

// TestAServerWithNoManagerRefusesTheVerbs: a server built with nothing to apply a set with says so, rather than panicking on a nil call.
func TestAServerWithNoManagerRefusesTheVerbs(t *testing.T) {
	t.Parallel()

	server, err := New(nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, probe := range []struct{ method, target string }{
		{http.MethodPut, "/api/pipelines/app"},
		{http.MethodDelete, "/api/pipelines/app"},
		{http.MethodPost, "/api/pipelines/app/pause"},
	} {
		code, _ := call(t, server, probe.method, probe.target, `{"source":"jobs: []"}`)
		if code != http.StatusForbidden {
			t.Errorf("%s %s answered %d with no manager, want 403", probe.method, probe.target, code)
		}
	}
}

// TestARebindingPageCannotSetAPipeline: after DNS rebinding the attacker's own name, now resolving here, arrives as both Host and Origin, so an origin check passes it — and a set is a remote shell. The CLI's identical request, with no Origin, must still land, or it was the Host that decided.
func TestARebindingPageCannotSetAPipeline(t *testing.T) {
	t.Parallel()

	for _, probe := range []struct {
		origin string
		want   int
		sets   int
	}{
		{"http://rebind.attacker.tld:8088", http.StatusForbidden, 0},
		{"", http.StatusOK, 1},
	} {
		server, manager := managedServer(t)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/pipelines/pwn", strings.NewReader(`{"source":"jobs: []"}`))
		req.Host = "rebind.attacker.tld:8088"
		req.Header.Set("Content-Type", "application/json")

		if probe.origin != "" {
			req.Header.Set("Origin", probe.origin)
		}

		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)

		if rec.Code != probe.want || len(manager.set) != probe.sets {
			t.Errorf("a set with Origin %q answered %d and reached the manager %d times, want %d and %d",
				probe.origin, rec.Code, len(manager.set), probe.want, probe.sets)
		}
	}
}

// TestTheAPIRefusesAPageButNotATypedURL: an /api URL pasted into the address bar arrives as "none" and is a person, not a page; every other value is a page asking.
func TestTheAPIRefusesAPageButNotATypedURL(t *testing.T) {
	t.Parallel()

	server, _ := managedServer(t)

	for site, want := range map[string]int{
		"same-origin": http.StatusForbidden,
		"same-site":   http.StatusForbidden,
		"cross-site":  http.StatusForbidden,
		"none":        http.StatusOK,
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/pipelines", nil)
		req.Header.Set("Sec-Fetch-Site", site)

		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)

		if rec.Code != want {
			t.Errorf("GET /api/pipelines with Sec-Fetch-Site %q answered %d, want %d", site, rec.Code, want)
		}
	}
}

// TestAnOversizedSetIsRefusedAsOversized: the body limit answers with a status sentinel that carries a code and nothing else — not the *HTTPError every hand-written refusal here is — so the error handler has to resolve it or a `steps pipeline set` is told the daemon broke rather than that its upload is too big.
func TestAnOversizedSetIsRefusedAsOversized(t *testing.T) {
	t.Parallel()

	server, manager := managedServer(t)

	oversized := `{"source":"` + strings.Repeat("j", int(maxUploadSize)) + `"}`

	code, body := call(t, server, http.MethodPut, "/api/pipelines/big", oversized)
	if code != http.StatusRequestEntityTooLarge {
		t.Errorf("a set of %d bytes answered %d, want 413: %s", len(oversized), code, body)
	}

	var decoded map[string]string

	err := json.Unmarshal([]byte(body), &decoded)
	if err != nil {
		t.Fatalf("the refusal is not the JSON a terminal reads: %v: %s", err, body)
	}

	if decoded["message"] == "" {
		t.Errorf("the refusal says nothing about why: %s", body)
	}

	if len(manager.set) != 0 {
		t.Errorf("the manager was asked to set %v", manager.set)
	}
}

// TestABrokenPipelineIsListedAndSaysWhy: a restart that could not serve a pipeline lists it with its reason rather than dropping it.
func TestABrokenPipelineIsListedAndSaysWhy(t *testing.T) {
	t.Parallel()

	server, _ := managedServer(t)
	server.MarkBroken(BrokenPipeline{Name: "gone", SHA: "sha-gone", From: "/src/gone.yml", Reason: "workspace: root is not writable"})

	_, body := call(t, server, http.MethodGet, "/api/pipelines", "")

	var rows []PipelineSummary

	err := json.Unmarshal([]byte(body), &rows)
	if err != nil {
		t.Fatalf("list: %v: %s", err, body)
	}

	if len(rows) != 1 || rows[0].Name != "gone" || rows[0].SHA != "sha-gone" || !strings.Contains(rows[0].Broken, "not writable") {
		t.Errorf("list = %+v, want the broken pipeline with its reason", rows)
	}
}

// TestAVerbOnABrokenPipelineSaysWhy: "no such pipeline" about a pipeline the daemon lists is a lie, and the get's body is what a set reads to call itself a repair.
func TestAVerbOnABrokenPipelineSaysWhy(t *testing.T) {
	t.Parallel()

	server, _ := managedServer(t)
	server.MarkBroken(BrokenPipeline{Name: "gone", Reason: "workspace: root is not writable"})

	code, body := call(t, server, http.MethodGet, "/api/pipelines/gone", "")

	var missing struct {
		Broken string `json:"broken"`
	}

	if code != http.StatusNotFound || json.Unmarshal([]byte(body), &missing) != nil || !strings.Contains(missing.Broken, "not writable") {
		t.Errorf("get = %d %s, want 404 carrying the reason", code, body)
	}

	code, body = call(t, server, http.MethodPost, "/api/pipelines/gone/pause", "")
	if code != http.StatusNotFound || !strings.Contains(body, "not writable") {
		t.Errorf("pause = %d %s, want 404 naming the reason", code, body)
	}
}

// A reason rides on every overview render and every list row, so one pathological error is capped rather than carried whole.
func TestABrokenReasonIsCapped(t *testing.T) {
	t.Parallel()

	server, _ := managedServer(t)
	server.MarkBroken(BrokenPipeline{Name: "gone", Reason: strings.Repeat("x", 3*brokenReasonLimit)})

	reason, _ := server.BrokenReason("gone")
	if len(reason) > brokenReasonLimit+len("…") || !strings.HasSuffix(reason, "…") {
		t.Errorf("reason is %d bytes, want it capped at %d and marked as cut", len(reason), brokenReasonLimit)
	}

	exact := strings.Repeat("y", brokenReasonLimit)
	server.MarkBroken(BrokenPipeline{Name: "full", Reason: exact})

	if reason, _ := server.BrokenReason("full"); reason != exact {
		t.Errorf("a reason of exactly the cap was cut: %d bytes, suffix %q", len(reason), reason[len(reason)-4:])
	}
}

// TestTheListNamesTheConfigurationEachPipelineServes: the sha is what `steps pipeline list` prints to tell two configurations apart, so a served pipeline must carry the one it runs.
func TestTheListNamesTheConfigurationEachPipelineServes(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	revision := pipeline.Config().Revision

	err := pipeline.Store.RecordRevision(t.Context(), revision.SHA, revision.Source, revision.Includes)
	if err != nil {
		t.Fatalf("RecordRevision: %v", err)
	}

	err = pipeline.Store.SetCurrentRevision(t.Context(), revision.SHA, pipeline.Path(), "")
	if err != nil {
		t.Fatalf("SetCurrentRevision: %v", err)
	}

	_, body := call(t, server, http.MethodGet, "/api/pipelines", "")

	var rows []PipelineSummary

	err = json.Unmarshal([]byte(body), &rows)
	if err != nil {
		t.Fatalf("list: %v: %s", err, body)
	}

	if len(rows) != 1 || revision.SHA == "" || rows[0].SHA != revision.SHA {
		t.Errorf("list = %+v, want demo serving %q", rows, revision.SHA)
	}
}
