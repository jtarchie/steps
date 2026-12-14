package venue

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/dockerapi"
)

// orphanEngine lists two session volumes long past orphanAge and hands every volume DELETE to onDelete.
func orphanEngine(t *testing.T, onDelete func(w http.ResponseWriter, r *http.Request)) *plusSession {
	t.Helper()

	created := time.Now().Add(-2 * orphanAge).UTC().Format(time.RFC3339)

	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("Api-Version", "1.44")
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []map[string]any{
				{"Name": "steps-work-a", "CreatedAt": created, "Labels": map[string]string{"steps.owner": "steps"}},
				{"Name": "steps-work-b", "CreatedAt": created, "Labels": map[string]string{"steps.owner": "steps"}},
			}})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/volumes/"):
			onDelete(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(engine.Close)

	client, err := dockerapi.New("tcp://" + engine.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = client.Close() })

	return &plusSession{worker: Worker{URL: "docker+ssh://fake"}, docker: client}
}

// The incident's shape: the caller's context ends while eviction is removing, as a shutdown does; what was listed still reaches the engine.
func TestEvictKeepsRemovingAfterTheCallerIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu      sync.Mutex
		removed []string
	)

	s := orphanEngine(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		removed = append(removed, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		mu.Unlock()

		cancel()
		w.WriteHeader(http.StatusNoContent)
	})

	s.evict(ctx)

	mu.Lock()
	defer mu.Unlock()

	if len(removed) != 2 {
		t.Errorf("removed %v after the caller was cancelled mid-eviction, want both orphans", removed)
	}
}

// Detached is not unbounded: ensure holds the session's lock across eviction and close takes the same lock, so an engine that never answers must not wedge either.
func TestEvictIsBoundedWhenTheEngineNeverAnswers(t *testing.T) {
	previous := closeTimeout
	closeTimeout = 200 * time.Millisecond

	t.Cleanup(func() { closeTimeout = previous })

	release := make(chan struct{})

	s := orphanEngine(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	// Before the engine's Close, which waits on every request in flight.
	t.Cleanup(func() { close(release) })

	start := time.Now()
	done := make(chan struct{})

	go func() {
		defer close(done)

		s.evict(context.Background())
	}()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("evict never returned against an engine that does not answer a removal")
	}

	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("evict took %v, want it held to closeTimeout", elapsed)
	}
}
