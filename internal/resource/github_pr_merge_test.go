package resource

import (
	"context"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
	"testing"
)

// TestGitHubPRMergeOutVersionAndRequests: the put reads the pull request, merges it with the input's sha and the method asked, and its version is the merge commit GitHub made.
func TestGitHubPRMergeOutVersionAndRequests(t *testing.T) {
	const head = "abc1234def5678abc1234def5678abc1234def56"

	var (
		mu   sync.Mutex
		seen []string
	)

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.EscapedPath()+" "+string(body))
		mu.Unlock()

		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"state":"open","merged":false,"html_url":"https://github.com/acme/app/pull/7","head":{"sha":"` + head + `"}}`))

			return
		}

		_, _ = w.Write([]byte(`{"sha":"feedfeedfeedfeedfeedfeedfeedfeedfeedfeed","merged":true}`))
	})

	version, err := githubPRMergeOut(context.Background(),
		map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint},
		map[string]any{"method": "rebase"},
		PutInputs{Names: []string{"pr"}, Versions: map[string]map[string]any{"pr": {"number": "7", "sha": head}}},
		t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()

	want := []string{"GET /repos/acme/app/pulls/7 ", `PUT /repos/acme/app/pulls/7/merge {"merge_method":"rebase","sha":"` + head + `"}`}
	if !slices.Equal(seen, want) {
		t.Errorf("requests = %q, want %q", seen, want)
	}

	if want := map[string]any{"number": "7", "sha": "feedfeedfeedfeedfeedfeedfeedfeedfeedfeed"}; !maps.Equal(version, want) {
		t.Errorf("version = %v, want %v", version, want)
	}
}
