package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
)

// rotatingTokenServer is a token endpoint that rotates the refresh token on every use and refuses a spent one with invalid_grant, as a provider with refresh-token rotation does.
type rotatingTokenServer struct {
	mu        sync.Mutex
	current   string
	refreshes int
}

func newRotatingTokenServer(t *testing.T, initial string) (*httptest.Server, *rotatingTokenServer) {
	t.Helper()

	state := &rotatingTokenServer{current: initial}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()

		state.mu.Lock()

		if r.PostForm.Get("refresh_token") != state.current {
			state.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})

			return
		}

		state.refreshes++
		n := strconv.Itoa(state.refreshes)
		state.current = "refresh-" + n
		state.mu.Unlock()

		// Holds the answer back so every concurrent caller has read the token file before the rotation is persisted.
		time.Sleep(100 * time.Millisecond)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "access-" + n, "refresh_token": "refresh-" + n, "token_type": "Bearer", "expires_in": 3600,
		})
	}))
	t.Cleanup(ts.Close)

	return ts, state
}

func (s *rotatingTokenServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.refreshes
}

func saveExpiredLogin(t *testing.T, srv config.MCPServer, tokenURL string) string {
	t.Helper()

	path, err := TokenPath(testPipeline, srv.Name)
	if err != nil {
		t.Fatalf("TokenPath: %v", err)
	}

	tf := &TokenFile{
		Endpoint: srv.Endpoint, ClientID: "client-id", TokenURL: tokenURL,
		AccessToken: "stale", RefreshToken: "refresh-0", Expiry: time.Now().Add(-time.Hour),
	}

	err = tf.Save(path)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	return path
}

// TestOAuthConcurrentConnectsRefreshOnce: an agent step and a resource poll connecting at once must not both spend a rotating refresh token — the loser's invalid_grant reads as ErrNeedsLogin and forces a human to log in again.
func TestOAuthConcurrentConnectsRefreshOnce(t *testing.T) {
	// Not t.Parallel(): uses t.Setenv.
	useConfigDir(t)

	ts, state := newRotatingTokenServer(t, "refresh-0")
	srv := config.MCPServer{Name: "linear", Endpoint: "https://mcp.linear.app/mcp", Auth: config.MCPServerAuth{Type: "oauth"}}
	saveExpiredLogin(t, srv, ts.URL)

	const connects = 8

	var (
		wg     sync.WaitGroup
		start  = make(chan struct{})
		tokens = make([]string, connects)
		errs   = make([]error, connects)
	)

	for i := range connects {
		wg.Go(func() {
			<-start

			source, err := oauthTokenSource(context.Background(), testPipeline, srv)
			if err != nil {
				errs[i] = err

				return
			}

			tok, err := source.Token()
			if err != nil {
				errs[i] = err

				return
			}

			tokens[i] = tok.AccessToken
		})
	}

	close(start)
	wg.Wait()

	for i := range connects {
		if errs[i] != nil {
			t.Errorf("connect %d: %v", i, errs[i])
		} else if tokens[i] != "access-1" {
			t.Errorf("connect %d got access token %q, want the one refresh's access-1", i, tokens[i])
		}
	}

	if got := state.count(); got != 1 {
		t.Fatalf("token endpoint granted %d refreshes, want exactly 1", got)
	}
}

// TestOAuthTokenSourceAdoptsARefreshSavedElsewhere: another process sharing the login (a `steps run` beside the daemon) may rotate the token first; refreshing with the refresh token this process remembers would spend one that is already gone.
func TestOAuthTokenSourceAdoptsARefreshSavedElsewhere(t *testing.T) {
	// Not t.Parallel(): uses t.Setenv.
	useConfigDir(t)

	ts, state := newRotatingTokenServer(t, "refresh-0")
	srv := config.MCPServer{Name: "linear", Endpoint: "https://mcp.linear.app/mcp", Auth: config.MCPServerAuth{Type: "oauth"}}
	path := saveExpiredLogin(t, srv, ts.URL)

	source, err := oauthTokenSource(context.Background(), testPipeline, srv)
	if err != nil {
		t.Fatalf("oauthTokenSource: %v", err)
	}

	state.mu.Lock()
	state.current = "refresh-elsewhere"
	state.mu.Unlock()

	elsewhere := &TokenFile{
		Endpoint: srv.Endpoint, ClientID: "client-id", TokenURL: ts.URL,
		AccessToken: "access-elsewhere", RefreshToken: "refresh-elsewhere", Expiry: time.Now().Add(time.Hour),
	}

	err = elsewhere.Save(path)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	refreshAndCheck(t, source, "access-elsewhere")

	if got := state.count(); got != 0 {
		t.Fatalf("token endpoint granted %d refreshes, want the saved token used with none", got)
	}
}

// TestOAuthConnectPicksUpALoginDoneMeanwhile: with the token shared for the life of the process, a `steps mcp login` done while a daemon runs must still take effect on the next connect rather than when the old token expires.
func TestOAuthConnectPicksUpALoginDoneMeanwhile(t *testing.T) {
	// Not t.Parallel(): uses t.Setenv.
	useConfigDir(t)

	ts, _ := newRotatingTokenServer(t, "refresh-0")
	srv := config.MCPServer{Name: "linear", Endpoint: "https://mcp.linear.app/mcp", Auth: config.MCPServerAuth{Type: "oauth"}}
	path := saveExpiredLogin(t, srv, ts.URL)

	first, err := oauthTokenSource(context.Background(), testPipeline, srv)
	if err != nil {
		t.Fatalf("oauthTokenSource: %v", err)
	}

	refreshAndCheck(t, first, "access-1")

	relogin := &TokenFile{ //nolint:gosec // G101: fixture tokens a fake token endpoint issued
		Endpoint: srv.Endpoint, ClientID: "client-id", TokenURL: ts.URL,
		AccessToken: "access-relogin", RefreshToken: "refresh-relogin", Expiry: time.Now().Add(time.Hour),
	}

	err = relogin.Save(path)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	second, err := oauthTokenSource(context.Background(), testPipeline, srv)
	if err != nil {
		t.Fatalf("oauthTokenSource: %v", err)
	}

	refreshAndCheck(t, second, "access-relogin")
}

// TestOAuthSlowRefreshStallsOnlyItsOwnLogin: a refresh holds its login's lock for as long as the token endpoint takes (up to refreshBound), and a second connect to that login waits on it; a connect for a different login must not wait behind either.
func TestOAuthSlowRefreshStallsOnlyItsOwnLogin(t *testing.T) {
	// Not t.Parallel(): uses t.Setenv.
	useConfigDir(t)

	entered, release := make(chan struct{}), make(chan struct{})

	var enteredOnce sync.Once

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		enteredOnce.Do(func() { close(entered) })
		<-release

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access-a", "refresh_token": "refresh-a", "token_type": "Bearer", "expires_in": 3600})
	}))
	t.Cleanup(slow.Close)

	loginA := config.MCPServer{Name: "slow", Endpoint: "https://slow.example/mcp", Auth: config.MCPServerAuth{Type: "oauth"}}
	saveExpiredLogin(t, loginA, slow.URL)

	loginB := config.MCPServer{Name: "fast", Endpoint: "https://fast.example/mcp", Auth: config.MCPServerAuth{Type: "oauth"}}
	saveValidLogin(t, loginB)

	var (
		wg            sync.WaitGroup
		releaseOnce   sync.Once
		refreshErr    error
		secondConnErr error
	)

	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() { unblock(); wg.Wait() })

	wg.Go(func() {
		source, err := oauthTokenSource(context.Background(), testPipeline, loginA)
		if err == nil {
			_, err = source.Token()
		}

		refreshErr = err
	})

	<-entered

	wg.Go(func() {
		_, secondConnErr = oauthTokenSource(context.Background(), testPipeline, loginA)
	})

	for lockedInSharedTokenFor() != 1 {
		runtime.Gosched()
	}

	bDone := make(chan error, 1)

	wg.Go(func() {
		_, err := oauthTokenSource(context.Background(), testPipeline, loginB)
		bDone <- err
	})

	for {
		select {
		case err := <-bDone:
			if err != nil {
				t.Fatalf("connect for login B: %v", err)
			}
		default:
			if lockedInSharedTokenFor() >= 2 {
				t.Fatal("a connect for login B waited behind login A's refresh")
			}

			runtime.Gosched()

			continue
		}

		break
	}

	unblock()
	wg.Wait()

	if refreshErr != nil || secondConnErr != nil {
		t.Fatalf("login A: refresh %v, second connect %v", refreshErr, secondConnErr)
	}
}

// lockedInSharedTokenFor counts goroutines parked on a mutex inside sharedTokenFor; the stack is the only place "is waiting on a lock" can be observed without a sleep.
func lockedInSharedTokenFor() int {
	buf := make([]byte, 1<<20)
	n := 0

	for g := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(g, "SemacquireMutex") && strings.Contains(g, "mcp.sharedTokenFor(") {
			n++
		}
	}

	return n
}

func saveValidLogin(t *testing.T, srv config.MCPServer) {
	t.Helper()

	path, err := TokenPath(testPipeline, srv.Name)
	if err != nil {
		t.Fatalf("TokenPath: %v", err)
	}

	tf := &TokenFile{ //nolint:gosec // G101: fixture tokens
		Endpoint: srv.Endpoint, ClientID: "client-id", TokenURL: "http://127.0.0.1:0/unused",
		AccessToken: "access-b", RefreshToken: "refresh-b", Expiry: time.Now().Add(time.Hour),
	}

	err = tf.Save(path)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
}
