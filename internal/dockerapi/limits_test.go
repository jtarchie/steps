package dockerapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"
)

// recordingDaemon answers every create and keeps the HostConfig each one carried.
func recordingDaemon(t *testing.T) (*Client, func() []container.HostConfig) {
	t.Helper()

	var (
		mu   sync.Mutex
		sent []container.HostConfig
	)

	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")

		if !strings.HasSuffix(r.URL.Path, "/containers/create") {
			_, _ = w.Write([]byte(`{}`))

			return
		}

		var body struct {
			HostConfig container.HostConfig `json:"HostConfig"`
		}

		err := json.NewDecoder(r.Body).Decode(&body)
		if err != nil {
			t.Errorf("decoding create: %v", err)
		}

		mu.Lock()
		sent = append(sent, body.HostConfig)
		mu.Unlock()

		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"made","Warnings":[]}`))
	}))
	t.Cleanup(daemon.Close)

	client, err := New("tcp://" + strings.TrimPrefix(daemon.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = client.Close() })

	return client, func() []container.HostConfig {
		mu.Lock()
		defer mu.Unlock()

		return append([]container.HostConfig(nil), sent...)
	}
}

func pids(hostConfig container.HostConfig) string {
	if hostConfig.PidsLimit == nil {
		return "unset"
	}

	return strconv.FormatInt(*hostConfig.PidsLimit, 10)
}

// The fork bomb that took a worker down had no pids limit to hit, and its memory limit had as much swap again behind it.
func TestEveryCreateCarriesAPidsLimitAndAMemoryLimitHasNoSwap(t *testing.T) {
	t.Parallel()

	client, sent := recordingDaemon(t)

	for _, spec := range []ContainerSpec{
		{Image: "alpine"},
		{Image: "alpine", PidsLimit: 512, MemoryBytes: 1 << 26},
		{Image: "alpine", PidsLimit: -1},
	} {
		_, err := client.CreateContainer(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
	}

	_, err := client.CreateHolder(t.Context(), "holder", "alpine", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	got := sent()
	if len(got) != 4 {
		t.Fatalf("creates = %d, want 4", len(got))
	}

	for i, want := range []string{"4096", "512", "-1", "4096"} {
		if pids(got[i]) != want {
			t.Errorf("create %d: PidsLimit = %s, want %s", i, pids(got[i]), want)
		}
	}

	if got[1].Memory != 1<<26 || got[1].MemorySwap != got[1].Memory {
		t.Errorf("Memory = %d, MemorySwap = %d; want them equal, so swap adds nothing", got[1].Memory, got[1].MemorySwap)
	}

	if got[0].MemorySwap != 0 {
		t.Errorf("MemorySwap = %d with no memory limit, want it left to the daemon", got[0].MemorySwap)
	}
}

// createContainer is where the default is applied, so a create that went around it would carry none.
func TestOnlyCreateContainerAsksTheEngineForAContainer(t *testing.T) {
	t.Parallel()

	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	calls := 0

	for _, source := range sources {
		if strings.HasSuffix(source, "_test.go") {
			continue
		}

		content, err := os.ReadFile(source) //nolint:gosec // a name from this package's own glob
		if err != nil {
			t.Fatal(err)
		}

		calls += strings.Count(string(content), ".ContainerCreate(")
	}

	if calls != 1 {
		t.Errorf("api ContainerCreate calls = %d, want exactly the one in createContainer", calls)
	}
}
