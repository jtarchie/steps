package shell

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/jtarchie/steps/internal/dockerapi"
)

type sentResources struct {
	Memory     int64  `json:"Memory"`
	MemorySwap int64  `json:"MemorySwap"`
	PidsLimit  *int64 `json:"PidsLimit"`
}

// recordingEngine answers a session's and a command's create, start and lookup, keeping each create's resources.
func recordingEngine(t *testing.T) (*dockerapi.Client, func() []sentResources) {
	t.Helper()

	var (
		mu   sync.Mutex
		sent []sentResources
	)

	client := fakeEngine(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			var body struct {
				HostConfig sentResources `json:"HostConfig"`
			}

			err := json.NewDecoder(r.Body).Decode(&body)
			if err != nil {
				t.Errorf("decoding create: %v", err)
			}

			mu.Lock()
			sent = append(sent, body.HostConfig)
			mu.Unlock()

			writeJSONResponse(t, w, http.StatusCreated, map[string]string{"Id": "made"})
		case r.Method == http.MethodGet:
			writeJSONResponse(t, w, http.StatusNotFound, map[string]string{"message": "No such container"})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})

	return client, func() []sentResources {
		mu.Lock()
		defer mu.Unlock()

		return append([]sentResources(nil), sent...)
	}
}

// A RunnerSpec's limits reach the create a session container and a command container each send.
func TestRunnerSpecLimitsReachEveryContainerCreate(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		pids, memory int64
		want         int64
	}{
		{name: "default", want: 4096},
		{name: "override", pids: 512, memory: 1 << 26, want: 512},
		{name: "unlimited", pids: -1, want: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, sentCreates := recordingEngine(t)

			runner, err := NewRunner(RunnerSpec{Image: "steps-test/fake:1", PidsLimit: tc.pids, MemoryBytes: tc.memory})
			if err != nil {
				t.Fatal(err)
			}

			docker := runner.(DockerRunner) //nolint:forcetypeassert // an image always makes a DockerRunner
			docker.session.client = client

			_, err = docker.session.start(t.Context(), "steps-test-session")
			if err != nil {
				t.Fatalf("session start: %v", err)
			}

			_, _, err = docker.createCommand(t.Context(), client, Command{Script: "true"}, "steps-test-command")
			if err != nil {
				t.Fatalf("command create: %v", err)
			}

			sent := sentCreates()
			if len(sent) != 2 {
				t.Fatalf("creates = %d, want the session's and the command's", len(sent))
			}

			for i, got := range sent {
				assertSentLimits(t, i, got, tc.want, tc.memory)
			}
		})
	}
}

func assertSentLimits(t *testing.T, i int, got sentResources, pids, memory int64) {
	t.Helper()

	if got.PidsLimit == nil || *got.PidsLimit != pids {
		t.Errorf("create %d: PidsLimit = %v, want %d", i, got.PidsLimit, pids)
	}

	if got.Memory != memory || got.MemorySwap != memory {
		t.Errorf("create %d: Memory %d MemorySwap %d, want both %d", i, got.Memory, got.MemorySwap, memory)
	}
}
