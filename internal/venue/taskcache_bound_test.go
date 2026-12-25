package venue

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/dockerapi"
)

// boundEngine is a docker daemon holding volumes, recording what is measured and removed; busy names are refused as a mounted volume is.
type boundEngine struct {
	mu       sync.Mutex
	volumes  []map[string]any
	busy     []string
	measured int
	removed  []string
}

func (e *boundEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()

	switch {
	case strings.HasSuffix(r.URL.Path, "/_ping"):
		w.Header().Set("Api-Version", "1.44")
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/system/df"):
		e.measured++

		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(map[string]any{"Volumes": e.volumes})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/volumes/"):
		name := path.Base(r.URL.Path)
		if slices.Contains(e.busy, name) {
			http.Error(w, `{"message":"volume is in use"}`, http.StatusConflict)

			return
		}

		e.removed = append(e.removed, name)

		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func sizedCache(namespace, key string, bytes int64) map[string]any {
	return map[string]any{
		"Name": taskCacheVolume(namespace, key), "Labels": map[string]string{taskCacheLabel: key, taskCachePipelineLabel: "p"},
		"UsageData": map[string]any{"Size": bytes, "RefCount": 0},
	}
}

func usedAt(key string, at time.Time) map[string]any {
	return map[string]any{
		"Name": taskCacheStamp("", key), "Labels": map[string]string{taskCacheLabel: key},
		"CreatedAt": at.Format(time.RFC3339), "UsageData": map[string]any{"Size": 0, "RefCount": 0},
	}
}

// boundSession is a step's session on a worker of its own name, so one test's sizing does not use up another's interval.
func boundSession(t *testing.T, engine *boundEngine, name string, bound int64) *plusSession {
	t.Helper()

	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)

	client, err := dockerapi.New("tcp://" + server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = client.Close() })

	return &plusSession{worker: Worker{URL: "docker+ssh://" + t.Name() + "/" + name, TaskCacheMax: bound}, docker: client, runID: "RUN"}
}

func (e *boundEngine) removedCaches() []string {
	e.mu.Lock()
	defer e.mu.Unlock()

	return slices.DeleteFunc(slices.Clone(e.removed), func(name string) bool { return strings.HasPrefix(name, "steps-tc-used-") })
}

// TestABoundedWorkerEvictsItsLeastRecentlyUsedCaches: past ?task_cache_max= the caches go oldest mount first, one nothing stamped before any, until the rest fit (#422). Another namespace's cache and a volume only labelled like one are neither counted nor removed, and a mounted cache is skipped for the next oldest.
func TestABoundedWorkerEvictsItsLeastRecentlyUsedCaches(t *testing.T) {
	t.Parallel()

	now := time.Now()
	spoofed := sizedCache("", "spoofed", 1000)
	spoofed["Name"] = "steps-tc-spoofed"

	volumes := []map[string]any{
		sizedCache("", "new", 10), usedAt("new", now),
		sizedCache("", "old", 10), usedAt("old", now.Add(-time.Hour)),
		sizedCache("", "unstamped", 10),
		sizedCache("other-", "theirs", 1000),
		spoofed,
	}

	engine := &boundEngine{volumes: volumes}
	boundSession(t, engine, "free", 15).boundTaskCaches(t.Context())

	if got, want := engine.removedCaches(), []string{taskCacheVolume("", "unstamped"), taskCacheVolume("", "old")}; !slices.Equal(got, want) {
		t.Errorf("evicted %v, want the unstamped cache then the older one %v: 30 bytes under a bound of 15 fits once two are gone", got, want)
	}

	if !slices.Contains(engine.removed, taskCacheStamp("", "old")) {
		t.Error("the evicted cache's stamp was left behind")
	}

	held := &boundEngine{volumes: volumes, busy: []string{taskCacheVolume("", "unstamped")}}
	boundSession(t, held, "held", 25).boundTaskCaches(t.Context())

	if got, want := held.removedCaches(), []string{taskCacheVolume("", "old")}; !slices.Equal(got, want) {
		t.Errorf("with the oldest cache mounted, evicted %v, want the next oldest %v", got, want)
	}
}

// TestTheBoundIsMeasuredRarelyAndOnlyWhereAsked: sizing walks every volume on the worker, so it is paid once per interval, by a step and never a poll, and not at all on a worker with no bound.
func TestTheBoundIsMeasuredRarelyAndOnlyWhereAsked(t *testing.T) {
	t.Parallel()

	engine := &boundEngine{}
	boundSession(t, engine, "unbounded", 0).boundTaskCaches(t.Context())

	poll := boundSession(t, engine, "polled", 1<<30)
	poll.runID = ""
	poll.boundTaskCaches(t.Context())

	step := boundSession(t, engine, "stepped", 1<<30)

	if engine.measured != 0 {
		t.Fatalf("an unbounded worker and a poll measured the volumes %d times, want none", engine.measured)
	}

	for range 3 {
		step.boundTaskCaches(t.Context())
	}

	if engine.measured != 1 {
		t.Errorf("three steps inside one interval measured the volumes %d times, want 1", engine.measured)
	}
}

// TestAConnectingStepBoundsItsWorkersCaches carries a bounded worker's step through the housekeeping connect runs, past the tidy and the reap before it: a bound nothing calls evicts nothing.
func TestAConnectingStepBoundsItsWorkersCaches(t *testing.T) {
	t.Parallel()

	engine := &boundEngine{volumes: []map[string]any{sizedCache("", "big", 100)}}
	boundSession(t, engine, "connecting", 10).keepHouse(t.Context())

	if got, want := engine.removedCaches(), []string{taskCacheVolume("", "big")}; !slices.Equal(got, want) {
		t.Errorf("a connecting step evicted %v, want %v", got, want)
	}
}

func TestTaskCacheMaxIsASizeOnADockerWorker(t *testing.T) {
	t.Parallel()

	worker, err := ParseWorker("docker+ssh://ci@build.example?task_cache_max=100GB")
	if err != nil || worker.TaskCacheMax != 100<<30 {
		t.Errorf("task_cache_max=100GB = %d, %v, want %d", worker.TaskCacheMax, err, int64(100)<<30)
	}

	for _, bad := range []string{"docker+ssh://ci@build.example?task_cache_max=100", "docker+ssh://ci@build.example?task_cache_max=0GB", "ssh://ci@build.example?task_cache_max=1GB"} {
		_, err := ParseWorker(bad)
		if err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}
