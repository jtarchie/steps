package venue

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/dockerapi"
	"github.com/jtarchie/steps/internal/events"
)

// measuringTracer keeps what a step's span is told, and is asked for nothing else.
type measuringTracer struct {
	events.Tracer

	told map[string]int64
}

func (m *measuringTracer) Measure(_ context.Context, _ string, _ int64, measures ...events.Measure) {
	for _, measure := range measures {
		m.told[measure.Key] += measure.Int
	}
}

// TestWhatFreesATaskCacheIsOnTheSpan: 165 GB of caches once sat on a worker with nothing in telemetry to say whether a reap had ever run (#422). Serial: the tracer is the process's.
func TestWhatFreesATaskCacheIsOnTheSpan(t *testing.T) { //nolint:paralleltest // installs the process's tracer
	tracer := &measuringTracer{told: map[string]int64{}}
	previous := events.SetTracer(tracer)

	t.Cleanup(func() { events.SetTracer(previous) })

	bounded := &boundEngine{volumes: []map[string]any{sizedCache("", "big", 40), sizedCache("", "small", 10)}, busy: []string{taskCacheVolume("", "small")}}
	boundSession(t, bounded, "bounded", 15).boundTaskCaches(t.Context())

	session := agingSession(t)
	session.expireCache(t.Context(), "k", taskCacheVolume("", "k"), time.Hour)

	err := session.reapVolumes(t.Context(), liveCaches{pipeline: "p"})
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]int64{
		"steps.task_cache.bytes": 10, "steps.task_cache.evicted": 1, "steps.task_cache.evicted_bytes": 40,
		"steps.task_cache.expired": 1, "steps.task_cache.reaped": 1,
	}
	if !maps.Equal(tracer.told, want) {
		t.Errorf("the span was told %v, want %v", tracer.told, want)
	}
}

// agingSession is a session on a daemon whose one cache was last used a day ago.
func agingSession(t *testing.T) *plusSession {
	t.Helper()

	cache := map[string]any{"Name": taskCacheVolume("", "k"), "Labels": map[string]string{taskCacheLabel: "k"}}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		var answer any

		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("Api-Version", "1.44")
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)

			return
		case r.Method == http.MethodPost:
			answer = map[string]any{"Name": "stamp", "CreatedAt": time.Now().Format(time.RFC3339)}
		case path.Base(r.URL.Path) == "volumes":
			answer = map[string]any{"Volumes": []any{cache}}
		default:
			answer = map[string]any{"Name": "stamp", "CreatedAt": time.Now().Add(-24 * time.Hour).Format(time.RFC3339)}
		}

		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(server.Close)

	client, err := dockerapi.New("tcp://" + server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = client.Close() })

	return &plusSession{worker: Worker{URL: "docker+ssh://" + t.Name()}, docker: client, runID: "RUN"}
}
