package web

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/sqlite"
)

// TestARefreshAfterTheSessionEndsIsAPlain401: a page polling itself is not a browser navigating, so it is neither sent to the sign-in form — which would be swapped into the page — nor challenged, which would have the browser prompt over it.
func TestARefreshAfterTheSessionEndsIsAPlain401(t *testing.T) {
	t.Parallel()

	_, pipeline := testPipeline(t)

	accounts, err := sqlite.OpenAccounts(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("OpenAccounts: %v", err)
	}

	t.Cleanup(func() { _ = accounts.Close() })

	server, err := New([]*Pipeline{pipeline}, nil, WithSessions(accounts), WithLocalUsers([]LocalUser{{Name: "alex", Hash: []byte(mustHash(t, "a"))}}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/p/demo", nil)
	req.Header.Set("Accept", "text/html")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "ended", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "" || rec.Header().Get("Location") != "" {
		t.Errorf("a refresh with an ended session = %d, challenge %q, location %q; want a bare 401", rec.Code, rec.Header().Get("WWW-Authenticate"), rec.Header().Get("Location"))
	}
}

// TestTheScriptSaysWhenTheSessionEnded: no JS runtime runs here, so the script is held to the pieces the behaviour needs; Firefox against a daemon is the behavioural check.
func TestTheScriptSaysWhenTheSessionEnded(t *testing.T) {
	t.Parallel()

	js, err := assets.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`'htmx:before:response'`, `ctx.response.status !== 401`, `e.preventDefault()`, `getElementById('attention')`, `word('signedout')`, `'/login?next='`} {
		if !strings.Contains(string(js), want) {
			t.Errorf("app.js does not carry %s", want)
		}
	}
}

// TestASessionEndsWithItsAccount: a session, or an agent's grant, outlives the flag that admitted its person only if nothing asks; removing the account and restarting must end both.
func TestASessionEndsWithItsAccount(t *testing.T) {
	t.Parallel()

	server, accounts := exportServer(t)

	err := accounts.CreateSession(t.Context(), sessionFor(server, "gone"))
	if err != nil {
		t.Fatal(err)
	}

	if rec := serve(t, server, http.MethodGet, "/p/ops", "", "gone"); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), loginPath) {
		t.Errorf("a session for an account the daemon no longer holds = %d to %q, want sent to sign in", rec.Code, rec.Header().Get("Location"))
	}

	target, export, found := server.exportNamed("ops", "support")
	if !found || !server.mayUse(t.Context(), actor.Local("alex"), target, export) {
		t.Fatal("alex should be allowed the export while her account is held")
	}

	delete(server.auth.users, "alex")

	if server.mayUse(t.Context(), actor.Local("alex"), target, export) {
		t.Error("an agent kept its export after its person's account was removed")
	}
}

// TestASignInStaysOnThisServer: every way a browser reads a path as another host is sent home instead — including the tab and newline it strips before reading.
func TestASignInStaysOnThisServer(t *testing.T) {
	t.Parallel()

	for next, want := range map[string]string{
		"/p/demo":           "/p/demo",
		"//evil.example":    "/",
		"/\\evil.example":   "/",
		"/\t/evil.example":  "/",
		"/\n/evil.example":  "/",
		"/\r/evil.example":  "/",
		"https://evil.test": "/",
	} {
		if got := safeNext(next); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", next, got, want)
		}
	}
}

// A session and an agent's tokens are good for the credential they were minted under: rotating the password ends them, them.
func TestRotatingAPasswordEndsWhatItSignedIn(t *testing.T) {
	t.Parallel()

	server, accounts := exportServer(t)

	rec := serve(t, server, http.MethodPost, loginPath, "username=alex&password=a", "")
	if rec.Code != http.StatusSeeOther || len(rec.Result().Cookies()) == 0 {
		t.Fatalf("signing in = %d", rec.Code)
	}

	cookie := rec.Result().Cookies()[0].Value
	access, refresh := readTokenFor(t, server, accounts, "alex")

	if rec := serve(t, server, http.MethodGet, "/p/ops", "", cookie); rec.Code != http.StatusOK {
		t.Fatalf("the signed-in page = %d", rec.Code)
	}

	if rec := readCall(t, server, access); rec.Code != http.StatusOK {
		t.Fatalf("alex's read = %d %s", rec.Code, rec.Body.String())
	}

	server.auth.users["alex"] = []byte(mustHash(t, "rotated"))

	if rec := serve(t, server, http.MethodGet, "/p/ops", "", cookie); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), loginPath) {
		t.Errorf("the old cookie after a rotation = %d, want sent to sign in", rec.Code)
	}

	if rec := readCall(t, server, access); rec.Code != http.StatusUnauthorized {
		t.Errorf("the old access token after a rotation = %d, want 401", rec.Code)
	}

	if rec := refreshWith(t, server, "alex", refresh); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_grant") {
		t.Errorf("the old refresh token after a rotation = %d %s, want invalid_grant", rec.Code, rec.Body.String())
	}
}

func TestRotatingAPasswordTurnsOffItsDisplays(t *testing.T) {
	t.Parallel()

	server, _ := exportServer(t)

	display := addDisplay(t, server, "office TV")
	if rec := onDisplay(t, server, wallPath, display, nil); rec.Code != http.StatusOK {
		t.Fatalf("alex's display = %d", rec.Code)
	}

	server.auth.users["alex"] = []byte(mustHash(t, "rotated"))

	if rec := onDisplay(t, server, wallPath, display, nil); rec.Code == http.StatusOK {
		t.Error("the old password's display still shows the wall after a rotation")
	}
}

// The one account given in the clear is bound the same way: its password is its credential.
func TestRotatingThePlainPasswordEndsItsSession(t *testing.T) {
	t.Parallel()

	_, pipeline := testPipeline(t)

	accounts, err := sqlite.OpenAccounts(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("OpenAccounts: %v", err)
	}

	t.Cleanup(func() { _ = accounts.Close() })

	server, err := New([]*Pipeline{pipeline}, nil, WithSessions(accounts), WithBasicAuth("ops", "pw"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rec := serve(t, server, http.MethodPost, loginPath, "username=ops&password=pw", "")
	if rec.Code != http.StatusSeeOther || len(rec.Result().Cookies()) == 0 {
		t.Fatalf("signing in = %d", rec.Code)
	}

	cookie := rec.Result().Cookies()[0].Value

	if rec := serve(t, server, http.MethodGet, "/p/demo", "", cookie); rec.Code != http.StatusOK {
		t.Fatalf("the signed-in page = %d", rec.Code)
	}

	server.auth.plain.password = "rotated"

	if rec := serve(t, server, http.MethodGet, "/p/demo", "", cookie); rec.Code != http.StatusSeeOther {
		t.Errorf("the old cookie after a rotation = %d, want sent to sign in", rec.Code)
	}
}

// A token is taken only in the shape mintToken gives its actor: a local account's names that account, and a provider's names none.
func TestATokenIsTakenOnlyInItsActorsShape(t *testing.T) {
	t.Parallel()

	alex, octo := actor.Local("alex"), actor.Parse("github:octo")

	for _, tc := range []struct {
		why   string
		token string
		who   actor.Actor
		want  bool
	}{
		{"a local account's own", mintToken(alex), alex, true},
		{"a provider's", mintToken(octo), octo, true},
		{"another local account's", mintToken(actor.Local("bob")), alex, false},
		{"a local account's with no name", randomToken(), alex, false},
		{"a provider's that names an account", mintToken(alex), octo, false},
	} {
		if got := mintedFor(tc.token, tc.who); got != tc.want {
			t.Errorf("%s: mintedFor = %v, want %v", tc.why, got, tc.want)
		}
	}
}

// A row from before tokens were bound to a credential names a local account and no password: taking it would leave the sessions a rotation was meant to end.
func TestALocalTokenBoundToNoCredentialIsNotTaken(t *testing.T) {
	t.Parallel()

	server, accounts := exportServer(t)

	_, _ = readTokenFor(t, server, accounts, "alex")

	err := accounts.CreateSession(t.Context(), store.Session{TokenHash: tokenDigest("unbound"), Actor: "local:alex", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	if rec := serve(t, server, http.MethodGet, "/p/ops", "", "unbound"); rec.Code != http.StatusSeeOther {
		t.Errorf("a local session bound to no credential = %d, want sent to sign in", rec.Code)
	}

	grant := store.Grant{Kind: store.GrantRead, ClientID: "client-alex", Actor: "local:alex"}

	for hash, kind := range map[string]store.TokenKind{tokenDigest("unbound-access"): store.TokenAccess, tokenDigest("unbound-refresh"): store.TokenRefresh} {
		err := accounts.IssueToken(t.Context(), store.OAuthToken{TokenHash: hash, Kind: kind, Grant: grant, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
	}

	if rec := readCall(t, server, "unbound-access"); rec.Code != http.StatusUnauthorized {
		t.Errorf("a local access token bound to no credential = %d, want 401", rec.Code)
	}

	if rec := refreshWith(t, server, "alex", "unbound-refresh"); rec.Code != http.StatusBadRequest {
		t.Errorf("a local refresh token bound to no credential = %d, want refused", rec.Code)
	}
}
