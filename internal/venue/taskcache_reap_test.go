package venue

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/dockerapi"
	"github.com/jtarchie/steps/internal/shell"
)

// cacheEngine lists volumes for the pipeline label and hands every volume DELETE to onDelete; listed answers the list, or blocks it when nil.
func cacheEngine(t *testing.T, listed []map[string]any, release <-chan struct{}, onDelete func(name string)) *plusSession {
	t.Helper()

	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("Api-Version", "1.44")
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes"):
			answerList(w, r, listed, release)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/volumes/"):
			onDelete(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			w.WriteHeader(http.StatusNoContent)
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

	return &plusSession{worker: Worker{URL: "local:", Scheme: SchemeLocal}, docker: client}
}

// answerList answers a volume list with listed, or never, until release, when listed is nil.
func answerList(w http.ResponseWriter, r *http.Request, listed []map[string]any, release <-chan struct{}) {
	if listed == nil {
		select {
		case <-r.Context().Done():
		case <-release:
		}

		return
	}

	w.Header().Set("Content-Type", "application/json")

	err := json.NewEncoder(w).Encode(map[string]any{"Volumes": listed})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func cacheVolume(name, key string) map[string]any {
	return map[string]any{"Name": name, "Labels": map[string]string{taskCacheLabel: key, taskCachePipelineLabel: "p"}}
}

// TestReapRemovesOnlyTheVolumesStepsNamed: a label is only a claim; the name must be the one steps gives that key in this namespace, so a volume merely labelled as the pipeline's cache, or another local: worker's, is never removed, and a cache the config still names stays.
func TestReapRemovesOnlyTheVolumesStepsNamed(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		removed []string
	)

	s := cacheEngine(t, []map[string]any{
		cacheVolume(taskCacheVolume("", "gone"), "gone"),
		cacheVolume(taskCacheVolume("", "live"), "live"),
		cacheVolume("steps-tc-spoofed", "spoofed"),
		cacheVolume(taskCacheVolume("other-", "theirs"), "theirs"),
	}, nil, func(name string) {
		mu.Lock()
		defer mu.Unlock()

		removed = append(removed, name)
	})

	err := s.reapVolumes(t.Context(), liveCaches{pipeline: "p", keys: []string{"live"}})
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(removed) != 1 || removed[0] != taskCacheVolume("", "gone") {
		t.Errorf("removed %v, want only %s: a live key, a spoofed name and another namespace's volume all stay", removed, taskCacheVolume("", "gone"))
	}
}

// TestReapIsBoundedWhenTheEngineNeverAnswers: a destroy's reap runs after the verb has answered, but a docker that never answers must still not keep the daemon's shutdown waiting on it.
func TestReapIsBoundedWhenTheEngineNeverAnswers(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	s := cacheEngine(t, nil, release, func(string) {})
	// Before the engine's Close, which waits on every request in flight.
	t.Cleanup(func() { close(release) })

	s.reapBound = 100 * time.Millisecond

	done := make(chan error, 1)

	go func() { done <- s.reapVolumes(t.Context(), liveCaches{pipeline: "p"}) }()

	select {
	case err := <-done:
		if err == nil {
			t.Error("a list the engine never answered reaped nothing and reported no error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the reap never returned against an engine that does not answer")
	}
}

// TestACacheMountCarriesItsLabels: the mount, not only the CreateVolume before it, names the cache's labels, so a volume docker has to make at the mount is one a reap can find.
func TestACacheMountCarriesItsLabels(t *testing.T) {
	t.Parallel()

	s := &plusSession{namespace: "ns-"}
	ctx := shell.WithBuildMetadata(t.Context(), shell.BuildMetadata{PipelineName: "p"})

	mount := s.taskCacheMount(ctx, "k", "/w/.c")

	if mount.Source != taskCacheVolume("ns-", "k") || mount.Labels[taskCacheLabel] != "k" || mount.Labels[taskCachePipelineLabel] != "p" {
		t.Errorf("cache mount = %+v, want %s labelled with key k and pipeline p", mount, taskCacheVolume("ns-", "k"))
	}
}
