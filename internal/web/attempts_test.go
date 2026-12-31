package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// basicFrom is one request for a page with a Basic pair, from an address of its own.
func basicFrom(t *testing.T, server *Server, addr, username, password string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/p/ops", nil)
	req.RemoteAddr = addr + ":1234"
	req.SetBasicAuth(username, password)

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	return rec
}

// TestGuessingAPasswordIsSlowed: bcrypt only prices a guess. Past the free ones a source waits, by the form and by Basic alike, whether or not the name exists, and nobody else does.
func TestGuessingAPasswordIsSlowed(t *testing.T) {
	t.Parallel()

	const guesser, stranger = "192.0.2.1", "198.51.100.7"

	server, _ := exportServer(t)

	// Held still, or a slow machine waits out the first second between two requests.
	at := time.Now()
	server.auth.failures.now = func() time.Time { return at }

	if rec := basicFrom(t, server, guesser, "bob", "b"); rec.Code != http.StatusOK {
		t.Fatalf("bob's own pair = %d", rec.Code)
	}

	for _, name := range []string{"alex", "bob", "nobody"} {
		guessUntilSlowed(t, server, guesser, name)
	}

	// serve's requests come from guesser's address.
	if rec := serve(t, server, http.MethodPost, loginPath, "username=alex&password=a", ""); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("the form after the same guesses = %d, want 429 there too", rec.Code)
	}

	if rec := basicFrom(t, server, stranger, "alex", "a"); rec.Code != http.StatusOK {
		t.Errorf("alex from another address = %d, want let in", rec.Code)
	}

	if rec := basicFrom(t, server, guesser, "bob", "b"); rec.Code != http.StatusOK {
		t.Errorf("a pair already verified = %d, want let past the wait", rec.Code)
	}
}

func guessUntilSlowed(t *testing.T, server *Server, from, name string) {
	t.Helper()

	for range freeAttempts {
		if rec := basicFrom(t, server, from, name, "guess"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("a guess at %s = %d, want 401", name, rec.Code)
		}
	}

	rec := basicFrom(t, server, from, name, "guess")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("one guess too many at %s = %d, Retry-After %q; want 429 and when to retry", name, rec.Code, rec.Header().Get("Retry-After"))
	}
}

func TestTheWaitDoublesToItsBoundAndEnds(t *testing.T) {
	t.Parallel()

	var failures attempts

	now := time.Unix(1_700_000_000, 0)
	keys := []string{"alex/here", "alex"}

	for i := range freeAttempts {
		if wait := failures.start(now, keys); wait != 0 {
			t.Fatalf("attempt %d waits %v, want it free", i, wait)
		}
	}

	for _, want := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60} {
		if wait := failures.start(now, keys); wait != want*time.Second {
			t.Fatalf("wait = %v, want %v", wait, want*time.Second)
		}

		now = now.Add(want * time.Second)

		if wait := failures.start(now, keys); wait != 0 {
			t.Fatalf("after waiting it out = %v, want an attempt", wait)
		}
	}

	failures.forgive(keys)

	if wait := failures.start(now, keys); wait != 0 {
		t.Errorf("after a sign-in that worked = %v, want forgiven", wait)
	}

	for i := range freeAttemptsAnywhere {
		if wait := failures.start(now, []string{string(rune('a' + i)), "bob"}); wait != 0 {
			t.Fatalf("source %d waits %v", i, wait)
		}
	}

	if wait := failures.start(now, []string{"one more", "bob"}); wait == 0 {
		t.Error("guesses at one account from many addresses never wait")
	}
}
