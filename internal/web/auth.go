package web

// The server's own file comment says there is nothing to authenticate against, and that is still true of the loopback default it describes. This file is for the deployment that is not that: a daemon on a public address, where `steps pipeline set` is a remote shell and every page is somebody else's build history. HTTP Basic, against one or more local users — the operator and the CLI are both clients that already carry a URL's userinfo — and each request carries the user it was made by (internal/actor), so what they do is recorded under their name.

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/jtarchie/steps/internal/actor"
)

// authRealm is what a browser's prompt names.
const authRealm = "steps"

// LocalUser is one of the daemon's own accounts: a name and the bcrypt hash of its password, so the daemon never holds the password itself.
type LocalUser struct {
	Name string
	Hash []byte
}

// ErrPlainPassword is a local user given in the clear rather than hashed.
var ErrPlainPassword = errors.New("a local user's password must be a bcrypt hash — make one with `htpasswd -nbB <name> <password>`")

// ParseLocalUser reads one "name:hash" entry, the format htpasswd -B writes. The error never repeats the entry: a plain-text password is exactly what it refuses.
func ParseLocalUser(entry string) (LocalUser, error) {
	name, hash, found := strings.Cut(strings.TrimSpace(entry), ":")
	if !found || name == "" {
		return LocalUser{}, errors.New("a local user is name:hash")
	}

	_, err := bcrypt.Cost([]byte(hash))
	if err != nil {
		return LocalUser{}, fmt.Errorf("local user %q: %w", name, ErrPlainPassword)
	}

	return LocalUser{Name: name, Hash: []byte(hash)}, nil
}

// ParseLocalUsers reads an htpasswd file: one entry a line, blank lines and # comments skipped.
func ParseLocalUsers(r io.Reader) ([]LocalUser, error) {
	var users []LocalUser

	scanner := bufio.NewScanner(r)

	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}

		user, err := ParseLocalUser(text)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}

		users = append(users, user)
	}

	err := scanner.Err()
	if err != nil {
		return nil, fmt.Errorf("read local users: %w", err)
	}

	return users, nil
}

// basicAuth is the credentials this server accepts, never logged and never rendered.
type basicAuth struct {
	// plain is the pair --basic-auth-username/--basic-auth-password gave, kept as given because that is how it arrives.
	plain *plainUser
	users map[string][]byte
	seen  verifiedCache
	// failures slows guessing (attempts).
	failures attempts
}

type plainUser struct{ name, password string }

// Option configures a server at construction, which is where the middleware table is built: an auth setting applied afterwards would be a server that answered without it first.
type Option func(*Server)

// WithBasicAuth adds one account given in the clear. Both halves are the caller's to validate — see cli's WebCmd, where half a pair refuses to start.
func WithBasicAuth(username, password string) Option {
	return func(s *Server) { s.authFor().plain = &plainUser{name: username, password: password} }
}

// WithLocalUsers adds hashed accounts; a name given twice is the caller's to refuse.
func WithLocalUsers(users []LocalUser) Option {
	return func(s *Server) {
		auth := s.authFor()
		for _, user := range users {
			auth.users[user.Name] = user.Hash
		}
	}
}

// hasAccounts is whether there is any account kept here to sign in with, which is what draws the password form.
func (a *basicAuth) hasAccounts() bool {
	return a != nil && (a.plain != nil || len(a.users) > 0)
}

func (a *basicAuth) knows(name string) bool {
	if a == nil {
		return false
	}

	if a.plain != nil && a.plain.name == name {
		return true
	}

	_, known := a.users[name]

	return known
}

// credential is what name signs in with, as the daemon holds it: the secret a token minted for the account is bound to (Server.digest). Nil for a name it does not hold.
func (a *basicAuth) credential(name string) []byte {
	if a == nil {
		return nil
	}

	if a.plain != nil && a.plain.name == name {
		return []byte(a.plain.password)
	}

	return a.users[name]
}

func (s *Server) authFor() *basicAuth {
	if s.auth == nil {
		s.auth = &basicAuth{users: map[string][]byte{}}
	}

	return s.auth
}

// timingHash is compared against when a name is unknown, so a miss costs what a wrong password does and the time taken does not say which names exist. A literal, not generated: hashing at package init cost every steps invocation, `--help` included, ~90ms.
var timingHash = []byte("$2a$10$ah46yEBqIh8ksDNb5jc/W.JaYOmgjrYFiDTz.mD4VOyD8ek7tHUEe")

// timingHashAt is timingHash read at another cost, which is all a compare takes its time from.
func timingHashAt(cost int) []byte {
	return fmt.Appendf(nil, "$2a$%02d%s", cost, timingHash[len("$2a$10"):])
}

// costs is what name's hash costs to check, and the most any account's does. An operator's htpasswd picks the cost (-B is 5 unless told), so the names that answer sooner than an unknown one would be the ones that exist.
func (a *basicAuth) costs(name string) (own, most int) {
	for user, hash := range a.users {
		cost, _ := bcrypt.Cost(hash)
		most = max(most, cost)

		if user == name {
			own = cost
		}
	}

	if most == 0 {
		most = bcrypt.DefaultCost
	}

	return own, most
}

// admits is matches behind the limit on guessing: wait is how long this source must hold off naming this account, and the pair was not looked at. A pair verified a moment ago is let past, so somebody else's guesses do not lock out who is already working.
func (a *basicAuth) admits(r *http.Request, username, password string) (ok bool, wait time.Duration) {
	if a.seen.has(username, password) {
		return true, 0
	}

	keys := []string{username + "\x00" + registrationSource(r.RemoteAddr), username}

	// Counted before the check and forgiven after, or guesses sent at once would all be let in on the count before any of them failed.
	wait = a.failures.start(a.failures.clock(), keys)
	if wait > 0 {
		return false, wait
	}

	ok = a.matches(username, password)
	if ok {
		a.failures.forgive(keys)
	}

	return ok, 0
}

// matches checks a pair. bcrypt is deliberately slow — 50-100ms a check — and the browser and the CLI send credentials on every request, so a success is remembered briefly (verifiedCache).
func (a *basicAuth) matches(username, password string) bool {
	if a.seen.has(username, password) {
		return true
	}

	if a.plain != nil && a.plainMatches(username, password) {
		a.seen.add(username, password)

		return true
	}

	hash, known := a.users[username]
	own, most := a.costs(username)

	if !known {
		_ = bcrypt.CompareHashAndPassword(timingHashAt(most), []byte(password))

		return false
	}

	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil {
		// Each cost doubles the last, so its own and every one up to the most add up to the most, what an unknown name takes.
		for cost := own; cost < most; cost++ {
			_ = bcrypt.CompareHashAndPassword(timingHashAt(cost), []byte(password))
		}

		return false
	}

	a.seen.add(username, password)

	return true
}

// ConstantTimeCompare on BOTH halves, and neither short-circuited by the other: `==` on the username leaks which name exists, and `&&` on a correct username leaks the password a byte at a time.
func (a *basicAuth) plainMatches(username, password string) bool {
	user := subtle.ConstantTimeCompare([]byte(username), []byte(a.plain.name))
	pass := subtle.ConstantTimeCompare([]byte(password), []byte(a.plain.password))

	return user&pass == 1
}

// verifiedTTL is how long a verified pair skips bcrypt. Short, because nothing else revokes it: a password changed in the file reaches a running daemon only on restart anyway, so this bounds nothing new.
const verifiedTTL = time.Minute

// verifiedCacheCap bounds the cache; a full one is simply emptied, which costs one bcrypt per active user.
const verifiedCacheCap = 1024

// verifiedCache remembers pairs bcrypt accepted, keyed by a digest of the pair so neither half is held in memory as given.
type verifiedCache struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]time.Time
	// now is time.Now outside a test that moves the clock past verifiedTTL.
	now func() time.Time
}

func (c *verifiedCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}

	return time.Now()
}

func verifiedKey(username, password string) [sha256.Size]byte {
	return sha256.Sum256([]byte(username + "\x00" + password))
}

func (c *verifiedCache) has(username, password string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	expires, found := c.entries[verifiedKey(username, password)]

	return found && c.clock().Before(expires)
}

func (c *verifiedCache) add(username, password string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil || len(c.entries) >= verifiedCacheCap {
		c.entries = map[[sha256.Size]byte]time.Time{}
	}

	c.entries[verifiedKey(username, password)] = c.clock().Add(verifiedTTL)
}

// authenticate decides who a request is from, in order: a signed-in browser's session, then HTTP Basic — which is what the CLI carries in its --target URL. Neither, and a browser is sent to sign in where the daemon has sessions; anything else gets the Basic challenge, which is what makes a bare browser prompt where it does not.
func (s *Server) authenticate(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if s.skipsAuth(c) {
			return next(c)
		}

		if entered, err := s.enterDisplay(c); entered {
			return err
		}

		if who, session, found := s.credentialed(c); found {
			if session {
				c.Set(sessionKey, true)
			}

			c.SetRequest(actingAs(c.Request(), who))

			return next(c)
		}

		return s.challenge(c)
	}
}

// challenge refuses a request nobody is named by, in the form whoever sent it can act on.
func (s *Server) challenge(c *echo.Context) error {
	if wait, _ := c.Get(retryAfterKey).(time.Duration); wait > 0 {
		return tooManyAttempts(c, wait)
	}

	_, _, sent := c.Request().BasicAuth()

	if !sent && s.sessions != nil && wantsPage(c.Request()) {
		return c.Redirect(http.StatusSeeOther, loginPath+"?next="+url.QueryEscape(c.Request().URL.RequestURI())) //nolint:wrapcheck // echo's redirect error is returned verbatim
	}

	// A page's own refresh, on a daemon browsers sign in to, is a session that ended: say so plainly and let the page tell its reader. A challenge here would have the browser pop its password dialog over the page.
	if s.sessions != nil && c.Request().Header.Get("HX-Request") != "" {
		return echo.ErrUnauthorized
	}

	c.Response().Header().Set(echo.HeaderWWWAuthenticate, `basic realm="`+authRealm+`"`)

	return echo.ErrUnauthorized
}

// credentialed is who a request's credential names: its session, else a wall display's key on /wall, else a Basic pair that matches. session says which, since only a session is a browser that signed in.
func (s *Server) credentialed(c *echo.Context) (who actor.Actor, session, found bool) {
	if who, found := s.sessionActor(c); found {
		return who, true, true
	}

	if who, found := s.displayCredential(c); found {
		return who, false, true
	}

	username, password, sent := c.Request().BasicAuth()
	if !sent {
		return actor.Actor{}, false, false
	}

	ok, wait := s.auth.admits(c.Request(), username, password)
	if ok {
		return actor.Local(username), false, true
	}

	c.Set(retryAfterKey, wait)

	return actor.Actor{}, false, false
}

// wantsPage is a browser navigating, as opposed to the CLI or a page's own poll: a poll redirected to a sign-in form would swap that form into the page it is refreshing.
func wantsPage(r *http.Request) bool {
	return r.Header.Get("HX-Request") == "" && strings.Contains(r.Header.Get("Accept"), "text/html")
}

// actingAs is r carrying who made it, for everything the handler calls.
//
// @contextcheck(req_has_ctx)
func actingAs(r *http.Request, a actor.Actor) *http.Request {
	return r.WithContext(actor.With(r.Context(), a))
}

// MCPCallbackPath is where an authorization server redirects the browser to finish a login this daemon started; the CLI builds the redirect URI from it, so it is one constant.
const MCPCallbackPath = "/mcp/callback"

// HealthPath answers ok to anything that can reach the listener; a platform's health check sends no credentials, and liveness is all it can learn.
const HealthPath = "/healthz"

// Two routes carry their own credential instead of this server's: a webhook sender authenticates with its signature — exempt for exactly the reason it is exempt from the same-origin check and from --read-only — and an oauth redirect with the state its login minted (handleMCPCallback). Neither CAN send a password: one is a machine that was never given it, the other a bare navigation a third party caused. HealthPath is the third exemption, and says nothing.
func skipAuth(c *echo.Context) bool {
	return isHookRoute(c) || c.Path() == MCPCallbackPath || c.Path() == HealthPath
}

// skipsAuth is skipAuth plus, where browsers sign in through a form, that form and the stylesheet and scripts it is drawn with: nobody can sign in through a page that needs them signed in first. The assets are this binary's own and carry nothing about any pipeline.
func (s *Server) skipsAuth(c *echo.Context) bool {
	if skipAuth(c) {
		return true
	}

	if s.sessions == nil {
		return false
	}

	switch c.Path() {
	case langPath, loginPath, signInStartPath, signInCallbackPath,
		// What an agent asks before anybody has signed in, and the endpoints it authenticates to with its own credentials: a registration, a code, a token.
		authServerMetadataPath, resourceMetadataPath, registerPath, tokenPath, exportPath, readPath, readResourceMetaPath:
		return true
	default:
		return strings.HasPrefix(c.Path(), "/static/")
	}
}

// isHookRoute is a webhook delivery, the one route under /p/ whose sender never passed this server's credentials.
func isHookRoute(c *echo.Context) bool {
	return strings.HasSuffix(c.Path(), "/hooks/:resource")
}
