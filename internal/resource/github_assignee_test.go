package resource

import (
	"context"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// TestGitHubAssigneeOutVersionAndRequests: author comes from the input's pr.json with no request, @me from /user once, and the version records the resolved logins, a side left out when the put did not ask for it.
func TestGitHubAssigneeOutVersionAndRequests(t *testing.T) {
	for name, tc := range map[string]struct {
		params   map[string]any
		requests []string
		version  map[string]any
	}{
		"hand back": {
			params:   map[string]any{"add": []any{"author"}, "remove": []any{"@me", "carol"}},
			requests: []string{"GET /user ", `POST /repos/acme/app/issues/12/assignees {"assignees":["alice"]}`, `DELETE /repos/acme/app/issues/12/assignees {"assignees":["octocat","carol"]}`},
			version:  map[string]any{"number": "12", "add": "alice", "remove": "octocat, carol"},
		},
		"add only, by number": {
			params:   map[string]any{"add": []any{"bob"}, "number": "30"},
			requests: []string{`POST /repos/acme/app/issues/30/assignees {"assignees":["bob"]}`},
			version:  map[string]any{"number": "30", "add": "bob"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				mu   sync.Mutex
				seen []string
			)

			connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)

				mu.Lock()
				seen = append(seen, r.Method+" "+r.URL.EscapedPath()+" "+string(body))
				mu.Unlock()

				switch r.Method {
				case http.MethodGet:
					_, _ = w.Write([]byte(`{"login":"octocat"}`))
				case http.MethodPost:
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"assignees":[{"login":"alice"},{"login":"bob"}]}`))
				default:
					_, _ = w.Write([]byte(`{"assignees":[]}`))
				}
			})

			srcDir := t.TempDir()

			err := os.MkdirAll(filepath.Join(srcDir, "pr"), 0o750)
			if err != nil {
				t.Fatal(err)
			}

			err = os.WriteFile(filepath.Join(srcDir, "pr", prJSONFile), []byte(`{"user":{"login":"alice"}}`), 0o600)
			if err != nil {
				t.Fatal(err)
			}

			version, err := githubAssigneeOut(context.Background(),
				map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint},
				tc.params,
				PutInputs{Names: []string{"pr"}, Versions: map[string]map[string]any{"pr": {"number": "12"}}},
				srcDir)
			if err != nil {
				t.Fatal(err)
			}

			mu.Lock()
			defer mu.Unlock()

			if !slices.Equal(seen, tc.requests) {
				t.Errorf("requests = %q, want %q", seen, tc.requests)
			}

			if !maps.Equal(version, tc.version) {
				t.Errorf("version = %v, want %v", version, tc.version)
			}
		})
	}
}
