package web

// Signing in from a browser: a form instead of the Basic prompt, and a session
// the daemon keeps (store.Accounts) instead of a password the browser resends
// on every request — which is what makes signing out possible at all.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/store"
)

const (
	loginPath     = "/login"
	logoutPath    = "/logout"
	sessionCookie = "steps_session"
	// sessionTTL is how long a sign-in lasts. A week, because the daemon is a tool people keep a tab open on; signing out, or the operator removing the account and restarting, ends it sooner.
	sessionTTL = 7 * 24 * time.Hour
)

// WithSessions lets browsers sign in through a form, keeping their sessions in accounts.
func WithSessions(accounts store.Accounts) Option {
	return func(s *Server) { s.sessions = accounts }
}

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))

	return hex.EncodeToString(sum[:])
}

// mintToken is a new session or grant token for who. A local account's names the account after the dot, which is how digest knows whose credential to fold in.
func mintToken(who actor.Actor) string {
	if who.IsLocal() {
		return randomToken() + "." + base64.RawURLEncoding.EncodeToString([]byte(who.ID))
	}

	return randomToken()
}

// tokenAccount is the local account a token says it was minted for.
func tokenAccount(token string) (string, bool) {
	_, suffix, found := strings.Cut(token, ".")
	name, err := base64.RawURLEncoding.DecodeString(suffix)

	return string(name), found && err == nil
}

// digest is what a token is stored under. A local account's folds in the credential the daemon holds for it NOW, so a token minted under a password since rotated finds nothing: a session row keeps no credential to compare, and knowing the name was all that was ever asked.
func (s *Server) digest(token string) string {
	if name, local := tokenAccount(token); local {
		return tokenDigest(token + "\x00" + string(s.auth.credential(name)))
	}

	return tokenDigest(token)
}

// mintedFor is whether token has the shape mintToken gives who. A local account's must name it, or a row stored before tokens were bound to a credential would still sign it in.
func mintedFor(token string, who actor.Actor) bool {
	name, local := tokenAccount(token)

	return who.IsLocal() == local && (!local || name == who.ID)
}

// sessionActor is who the request's session cookie signs in as, if it names a live session.
func (s *Server) sessionActor(c *echo.Context) (actor.Actor, bool) {
	if s.sessions == nil {
		return actor.Actor{}, false
	}

	cookie, err := c.Request().Cookie(sessionCookie)
	if err != nil || cookie.Value == "" {
		return actor.Actor{}, false
	}

	session, found, err := s.sessions.FindSession(c.Request().Context(), s.digest(cookie.Value))
	if err != nil {
		slog.ErrorContext(c.Request().Context(), "web.session_unreadable", "error", err)

		return actor.Actor{}, false
	}

	who := actor.Parse(session.Actor)
	if !found || !mintedFor(cookie.Value, who) || !s.signsIn(who) {
		return actor.Actor{}, false
	}

	return who, true
}

// signsIn is whether who is still somebody this daemon lets in: a local account it still holds, or a provider it still offers. A session or a grant outlives the flag that admitted it otherwise, and removing the account and restarting would end nothing.
func (s *Server) signsIn(who actor.Actor) bool {
	if who.IsLocal() {
		return s.auth.knows(who.ID)
	}

	_, offered := s.providerNamed(who.Kind)

	return offered
}

// safeNext is where a sign-in may send the browser on: a path on this server and nothing else. "//" and "/\\" are hosts to a browser, which is how a sign-in page becomes a way off the site — and a browser strips tabs and newlines from a URL before reading it, so "/\t/evil" is "//evil" by the time it is followed.
func safeNext(next string) string {
	if isLocalPath(next) {
		return next
	}

	return "/"
}

// isLocalPath is whether a browser would read s as a path on this server rather than a host.
func isLocalPath(s string) bool {
	return strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") && !strings.ContainsAny(s, "\\\t\r\n")
}

func (s *Server) handleLoginPage(c *echo.Context) error {
	return s.renderLogin(c, http.StatusOK, "", "")
}

// renderLogin draws the form with an empty nav: whoever is reading has not signed in, so the pipeline names the header usually lists are not theirs to see.
func (s *Server) renderLogin(c *echo.Context, status int, username, problem string) error {
	//nolint:wrapcheck // render errors surface through the shared error handler
	return c.Render(status, "login", map[string]any{
		"Nav":       navData{URL: c.Request().URL.RequestURI()},
		"Title":     s.renderer.localeOf(c).text("login.title"),
		"Next":      safeNext(c.QueryParam("next")),
		"Username":  username,
		"Problem":   problem,
		"Providers": s.providers,
		"Local":     s.auth.hasAccounts(),
	})
}

func (s *Server) handleLogin(c *echo.Context) error {
	username, password := c.FormValue("username"), c.FormValue("password")

	// One sentence for every failure: which half was wrong is what somebody guessing names wants to know.
	if !s.auth.matches(username, password) {
		return s.renderLogin(c, http.StatusUnauthorized, username, s.say(c, "login.failed"))
	}

	err := s.startSession(c, actor.Local(username))
	if err != nil {
		return echoError(err)
	}

	slog.InfoContext(c.Request().Context(), "web.signed_in", "actor", actor.Local(username).String())

	//nolint:wrapcheck // echo's redirect error is returned verbatim by every handler here
	return c.Redirect(http.StatusSeeOther, safeNext(c.FormValue("next")))
}

// startSession signs the browser in as who, whichever way they proved it.
func (s *Server) startSession(c *echo.Context, who actor.Actor) error {
	token, now := mintToken(who), time.Now()

	err := s.sessions.CreateSession(c.Request().Context(), store.Session{
		TokenHash: s.digest(token),
		Actor:     who.String(),
		CreatedAt: now,
		ExpiresAt: now.Add(sessionTTL),
	})
	if err != nil {
		return err //nolint:wrapcheck // the store names what it was recording
	}

	// Secure exactly when the browser came over https: a daemon on plain-HTTP loopback, the default, would have a Secure cookie dropped and never sign anybody in.
	setCookie(c, sessionCookie, token, "/", int(sessionTTL.Seconds()))

	return nil
}

// handleLogout ends the session on the daemon, not only in this browser: a copied cookie stops working too.
func (s *Server) handleLogout(c *echo.Context) error {
	cookie, err := c.Request().Cookie(sessionCookie)
	if err == nil && cookie.Value != "" {
		err = s.sessions.RevokeSession(context.WithoutCancel(c.Request().Context()), s.digest(cookie.Value))
		if err != nil {
			return echoError(err)
		}
	}

	slog.InfoContext(c.Request().Context(), "web.signed_out", "actor", actor.From(c.Request().Context()).String())

	setCookie(c, sessionCookie, "", "/", -1)

	//nolint:wrapcheck // as above
	return c.Redirect(http.StatusSeeOther, loginPath)
}

// servedOverTLS is whether the browser reached this daemon over https, directly or through a proxy that terminated it — the one case a cookie can be marked Secure without being dropped.
func servedOverTLS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// setCookie writes one of this package's cookies; a negative maxAge clears it. Secure exactly when the browser came over https, see servedOverTLS.
func setCookie(c *echo.Context, name, value, path string, maxAge int) {
	c.SetCookie(&http.Cookie{ //nolint:gosec // Secure is servedOverTLS
		Name:     name,
		Value:    value,
		Path:     path,
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   servedOverTLS(c.Request()),
	})
}

// sessionKey marks a request authenticate let in by its session, so the page can offer to end it without reading the session twice.
const sessionKey = "steps.session"

// hasSession reports whether the request signed in through the form, which is what can be signed out of.
func (s *Server) hasSession(c *echo.Context) bool {
	signedIn, _ := c.Get(sessionKey).(bool)

	return signedIn
}
