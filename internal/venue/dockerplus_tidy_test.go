package venue

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/dockerapi"
)

// A resource poll is a session outside any run, and each one evicting meant each one asking again for volumes docker had just refused: 566k refused deletes in 14 days on one worker (#409). A run's session still evicts every time, since a step is what fills the cache.
func TestAPollTidiesAWorkerOncePerInterval(t *testing.T) {
	t.Parallel()

	var listed atomic.Int64

	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("Api-Version", "1.44")
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes"):
			listed.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []map[string]any{}})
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

	poll := &plusSession{worker: Worker{URL: "docker+ssh://" + t.Name()}, docker: client}

	for range 3 {
		poll.tidy(t.Context())
	}

	if got := listed.Load(); got != 1 {
		t.Errorf("three polls listed the worker's volumes %d times, want 1", got)
	}

	step := &plusSession{worker: poll.worker, docker: client, runID: "RUN"}

	for range 2 {
		step.tidy(t.Context())
	}

	if got := listed.Load(); got != 3 {
		t.Errorf("two steps after the polls made %d listings in all, want 3: a run's session evicts every time", got)
	}
}

func TestAPollIsDueAgainOnceTheIntervalHasPassed(t *testing.T) {
	t.Parallel()

	now := time.Now()

	if !evictDue(t.Name(), now) {
		t.Fatal("a worker's first poll is not due")
	}

	if evictDue(t.Name(), now.Add(evictEvery-time.Second)) {
		t.Error("a poll inside the interval is due again")
	}

	if !evictDue(t.Name(), now.Add(evictEvery+time.Second)) {
		t.Error("a poll past the interval is not due")
	}
}
