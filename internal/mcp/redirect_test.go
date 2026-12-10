package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jtarchie/steps/internal/config"
)

const redirectTestToken = "s3cr3t"

// authedServer configures srv's auth so every request to endpoint carries "Bearer s3cr3t", through the static-bearer or the OAuth path.
func authedServer(t *testing.T, authType, endpoint string) config.MCPServer {
	t.Helper()

	srv := config.MCPServer{Name: "echo", Endpoint: endpoint}

	switch authType {
	case config.MCPAuthBearer:
		t.Setenv("TEST_MCP_TOKEN", redirectTestToken)
		srv.Auth = config.MCPServerAuth{Type: config.MCPAuthBearer, APIKeyEnv: "TEST_MCP_TOKEN"} //nolint:gosec // env-var *name*, not a credential value
	case config.MCPAuthOAuth:
		useConfigDir(t)
		srv.Auth = config.MCPServerAuth{Type: config.MCPAuthOAuth}

		path, err := TokenPath(testPipeline, srv.Name)
		if err != nil {
			t.Fatalf("TokenPath: %v", err)
		}

		tf := &TokenFile{ //nolint:gosec // test fixture literals, not real credentials
			Endpoint: endpoint, ClientID: "client-id", TokenURL: "https://example.invalid/oauth/token",
			AccessToken: redirectTestToken, Expiry: time.Now().Add(time.Hour),
		}

		err = tf.Save(path)
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
	default:
		t.Fatalf("unknown auth type %q", authType)
	}

	return srv
}

// TestConnectRefusesACrossHostRedirect: oauth2.Transport sets Authorization on every hop, undoing net/http's cross-host strip, so a 307 from the MCP host to another host would hand the token to that host.
func TestConnectRefusesACrossHostRedirect(t *testing.T) {
	for _, authType := range []string{config.MCPAuthBearer, config.MCPAuthOAuth} {
		t.Run(authType, func(t *testing.T) {
			// Not t.Parallel(): uses t.Setenv.
			var leaked, reached atomic.Int32

			handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return echoServer() }, nil)
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached.Add(1)

				if r.Header.Get("Authorization") != "" {
					leaked.Add(1)
				}

				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(other.Close)

			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, other.URL+"/", http.StatusTemporaryRedirect)
			}))
			t.Cleanup(origin.Close)

			client, err := Connect(context.Background(), testPipeline, authedServer(t, authType, origin.URL))
			if err == nil {
				_ = client.Close()
				t.Fatal("Connect: expected the cross-host redirect to be refused")
			}

			if !strings.Contains(err.Error(), "refusing redirect") || !strings.Contains(err.Error(), other.Listener.Addr().String()) {
				t.Fatalf("Connect error = %v, want it to name the refused redirect to %s", err, other.Listener.Addr())
			}

			if leaked.Load() != 0 || reached.Load() != 0 {
				t.Fatalf("redirect target got %d requests, %d with Authorization; want none", reached.Load(), leaked.Load())
			}
		})
	}
}

// TestAuthorizedClientRefusesARedirectOnItsOwn: go-sdk applies its own origin check only while the client sets no CheckRedirect and MCPGODEBUG=followallredirects=1 is unset, so the credentialed client must refuse without it.
func TestAuthorizedClientRefusesARedirectOnItsOwn(t *testing.T) {
	for _, authType := range []string{config.MCPAuthBearer, config.MCPAuthOAuth} {
		t.Run(authType, func(t *testing.T) {
			// Not t.Parallel(): uses t.Setenv.
			var reached atomic.Int32

			other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
			t.Cleanup(other.Close)

			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/away":
					http.Redirect(w, r, other.URL+"/", http.StatusTemporaryRedirect)
				case "/see-other":
					http.Redirect(w, r, "/landed", http.StatusSeeOther)
				default:
					reached.Add(1)
				}
			}))
			t.Cleanup(origin.Close)

			client, err := authorizedHTTPClient(context.Background(), testPipeline, authedServer(t, authType, origin.URL))
			if err != nil {
				t.Fatalf("authorizedHTTPClient: %v", err)
			}

			requireRefused(t, client, origin.URL+"/away", "refusing redirect from")
			requireRefused(t, client, origin.URL+"/see-other", "changes the method")

			if reached.Load() != 0 {
				t.Fatalf("a redirect target got %d requests, want none", reached.Load())
			}
		})
	}
}

func requireRefused(t *testing.T, client *http.Client, url, want string) {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("POST %s: expected the redirect to be refused", url)
	}

	if !strings.Contains(err.Error(), want) {
		t.Fatalf("POST %s error = %v, want %q", url, err, want)
	}
}

func TestConnectFollowsASameHostRedirectWithItsToken(t *testing.T) {
	for _, authType := range []string{config.MCPAuthBearer, config.MCPAuthOAuth} {
		t.Run(authType, func(t *testing.T) {
			// Not t.Parallel(): uses t.Setenv.
			mux := http.NewServeMux()
			mux.Handle("/mcp", requireBearer(redirectTestToken, func() string { return "Bearer" },
				sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return echoServer() }, nil)))
			mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/mcp", http.StatusTemporaryRedirect)
			})

			ts := httptest.NewServer(mux)
			t.Cleanup(ts.Close)

			client, err := Connect(context.Background(), testPipeline, authedServer(t, authType, ts.URL+"/old"))
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })

			_, err = client.ListTools(context.Background())
			if err != nil {
				t.Fatalf("ListTools: %v", err)
			}
		})
	}
}
