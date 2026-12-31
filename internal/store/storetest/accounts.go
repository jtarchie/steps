package storetest

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// AccountsOpenFunc opens the daemon-level accounts handle on a fresh database, and an opener of pipeline handles on that same database: a grant names a pipeline, so a test must be able to create, rename and destroy one beside it.
type AccountsOpenFunc func(t *testing.T) (store.Accounts, OpenFunc)

// CorruptRedirectsFunc overwrites one registered client's redirect_uris column with text that is not JSON, reaching past the interface into the driver's raw database, which is the only way to model a column damaged outside this code.
type CorruptRedirectsFunc func(t *testing.T, accounts store.Accounts, clientID string)

// accountsSuite is the conformance suite for store.Accounts, found by reflection for the reason suite is.
type accountsSuite struct {
	openBoth func(t *testing.T) (store.Accounts, func(pipeline string) store.Store)
	corrupt  CorruptRedirectsFunc
}

func (s accountsSuite) open(t *testing.T, pipelines ...string) store.Accounts {
	t.Helper()

	accounts, pipeline := s.openBoth(t)
	for _, name := range pipelines {
		pipeline(name)
	}

	return accounts
}

// RunAccounts runs the accounts conformance suite against one driver.
func RunAccounts(t *testing.T, open AccountsOpenFunc, corrupt CorruptRedirectsFunc) {
	t.Helper()

	closing := func(t *testing.T) (store.Accounts, func(string) store.Store) {
		t.Helper()

		accounts, pipelines := open(t)
		t.Cleanup(func() { _ = accounts.Close() })

		return accounts, func(name string) store.Store {
			st := pipelines(t, name)
			t.Cleanup(func() { _ = st.Close() })

			return st
		}
	}

	value := reflect.ValueOf(&accountsSuite{openBoth: closing, corrupt: corrupt})
	typ := value.Type()

	for index := range typ.NumMethod() {
		method := typ.Method(index)
		if !strings.HasPrefix(method.Name, "Test") {
			t.Fatalf("%s is exported but is not a Test, so nobody would run it", method.Name)
		}

		test, ok := value.Method(index).Interface().(func(*testing.T))
		if !ok {
			t.Fatalf("%s is %s, want func(*testing.T)", method.Name, method.Type)
		}

		t.Run(method.Name, test)
	}
}

// TestASessionIsFoundUntilRevoked: signing out ends a session at once, for every request after it.
func (s accountsSuite) TestASessionIsFoundUntilRevoked(t *testing.T) {
	t.Parallel()

	accounts := s.open(t)
	created := time.Now().UTC().Truncate(time.Second)

	err := accounts.CreateSession(ctxFor(t), store.Session{TokenHash: "digest", Actor: "local:alex", CreatedAt: created, ExpiresAt: created.Add(time.Hour)})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	found, ok, err := accounts.FindSession(ctxFor(t), "digest")
	if err != nil || !ok || found.Actor != "local:alex" || !found.ExpiresAt.Equal(created.Add(time.Hour)) {
		t.Fatalf("FindSession = %+v, %v, %v; want alex's session", found, ok, err)
	}

	err = accounts.RevokeSession(ctxFor(t), "digest")
	if err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}

	_, ok, err = accounts.FindSession(ctxFor(t), "digest")
	if err != nil || ok {
		t.Fatalf("FindSession after revoke = %v, %v; want gone", ok, err)
	}
}

// TestAnExpiredSessionIsNotFound: a session lasts as long as it said it would, and no longer.
func (s accountsSuite) TestAnExpiredSessionIsNotFound(t *testing.T) {
	t.Parallel()

	accounts := s.open(t)
	past := time.Now().UTC().Add(-2 * time.Hour)

	err := accounts.CreateSession(ctxFor(t), store.Session{TokenHash: "old", Actor: "local:alex", CreatedAt: past, ExpiresAt: past.Add(time.Hour)})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	for _, digest := range []string{"old", "never"} {
		_, ok, err := accounts.FindSession(ctxFor(t), digest)
		if err != nil || ok {
			t.Fatalf("FindSession(%s) = %v, %v; want not found", digest, ok, err)
		}
	}
}

// TestAUserIsReplacedAtEachSignIn: what a provider says now replaces what it said before, so leaving a team takes effect at the next sign-in.
func (s accountsSuite) TestAUserIsReplacedAtEachSignIn(t *testing.T) {
	t.Parallel()

	accounts := s.open(t)

	err := accounts.SaveUser(ctxFor(t), store.User{Actor: "github:alex", AccountID: "7", Email: "alex@acme.dev", Organizations: []string{"acme"}, Groups: []string{"acme/eng", "acme/oncall"}, RefreshedAt: time.Now()})
	if err != nil {
		t.Fatalf("SaveUser: %v", err)
	}

	err = accounts.SaveUser(ctxFor(t), store.User{Actor: "github:alex", AccountID: "7", Email: "alex@acme.dev", Organizations: []string{"acme"}, Groups: []string{"acme/eng"}, RefreshedAt: time.Now()})
	if err != nil {
		t.Fatalf("SaveUser again: %v", err)
	}

	user, found, err := accounts.FindUser(ctxFor(t), "github:alex")
	if err != nil || !found {
		t.Fatalf("FindUser = %v, %v", found, err)
	}

	if got := user.AccountID + " " + user.Email + " " + strings.Join(user.Organizations, ",") + " " + strings.Join(user.Groups, ","); got != "7 alex@acme.dev acme acme/eng" {
		t.Fatalf("FindUser = %q; want the second sign-in's account, email, organizations and groups only", got)
	}

	_, found, err = accounts.FindUser(ctxFor(t), "github:nobody")
	if err != nil || found {
		t.Fatalf("FindUser(nobody) = %v, %v; want not found", found, err)
	}
}

// TestClientRegistrationIsBounded: registration answers anybody, so past the limit it makes room rather than growing, and refuses only when every client is in use.
func (s accountsSuite) TestClientRegistrationIsBounded(t *testing.T) {
	t.Parallel()

	accounts := s.open(t)

	err := accounts.RegisterClient(ctxFor(t), store.OAuthClient{ID: "one", Name: "Claude", RedirectURIs: []string{"https://claude.ai/cb"}, CreatedAt: time.Now()}, 1)
	if err != nil {
		t.Fatalf("RegisterClient: %v", err)
	}

	err = accounts.IssueToken(ctxFor(t), store.OAuthToken{TokenHash: "one", Kind: store.TokenAccess, Grant: store.Grant{Kind: store.GrantRead, ClientID: "one", Actor: "a"}, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}

	err = accounts.RegisterClient(ctxFor(t), store.OAuthClient{ID: "two", Name: "More", RedirectURIs: []string{"https://x/cb"}, CreatedAt: time.Now()}, 1)
	if !errors.Is(err, store.ErrTooManyClients) {
		t.Fatalf("RegisterClient past the limit = %v, want ErrTooManyClients", err)
	}

	client, found, err := accounts.FindClient(ctxFor(t), "one")
	if err != nil || !found || client.Name != "Claude" || strings.Join(client.RedirectURIs, ",") != "https://claude.ai/cb" {
		t.Fatalf("FindClient = %+v, %v, %v", client, found, err)
	}
}

// TestAFullTableOfUnusedClientsStillRegisters: nothing else ever deletes a client, so unauthenticated registration used to fill the table for good and lock every agent out. Unused clients past the TTL make room; a client holding a token never does, and a fresh unused one only when nothing else can: refusing instead let a flood younger than the TTL shut every new agent out.
func (s accountsSuite) TestAFullTableOfUnusedClientsStillRegisters(t *testing.T) {
	t.Parallel()

	accounts := s.open(t, "p")
	now := time.Now()
	stale := now.Add(-2 * store.UnusedClientTTL)

	for _, id := range []string{"spam1", "spam2", "used"} {
		err := accounts.RegisterClient(ctxFor(t), store.OAuthClient{ID: id, Name: id, RedirectURIs: []string{"https://x/cb"}, CreatedAt: stale}, 0)
		if err != nil {
			t.Fatalf("RegisterClient(%s): %v", id, err)
		}
	}

	err := accounts.IssueToken(ctxFor(t), store.OAuthToken{TokenHash: "t", Kind: store.TokenAccess, Grant: store.Grant{Kind: store.GrantExport, ClientID: "used", Actor: "a", Pipeline: "p", Export: "e"}, CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}

	err = accounts.RegisterClient(ctxFor(t), store.OAuthClient{ID: "fresh", Name: "fresh", RedirectURIs: []string{"https://x/cb"}, CreatedAt: now}, 3)
	if err != nil {
		t.Fatalf("RegisterClient into a full table of unused clients = %v, want room made", err)
	}

	assertClients(t, accounts, map[string]bool{"spam1": false, "spam2": false, "used": true, "fresh": true})
	assertTokensLive(t, accounts, map[string]bool{"t": true})

	err = accounts.RegisterClient(ctxFor(t), store.OAuthClient{ID: "over", Name: "over", RedirectURIs: []string{"https://x/cb"}, CreatedAt: now}, 2)
	if err != nil {
		t.Errorf("a table of in-use and fresh clients = %v, want the unused one evicted", err)
	}
}

// TestAGrantCanBeRevokedWhole: disconnecting a client ends every token it holds for that export, and only those.
func (s accountsSuite) TestAGrantCanBeRevokedWhole(t *testing.T) {
	t.Parallel()

	accounts := s.open(t, "ops")
	registerClient(t, accounts, "c")

	grant := store.Grant{Kind: store.GrantExport, ClientID: "c", Actor: "github:alex", Pipeline: "ops", Export: "support"}
	other := store.Grant{Kind: store.GrantExport, ClientID: "c", Actor: "github:alex", Pipeline: "ops", Export: "support-write"}
	later := time.Now().Add(time.Hour)

	for hash, g := range map[string]store.Grant{"access": grant, "refresh": grant, "elsewhere": other} {
		err := accounts.IssueToken(ctxFor(t), store.OAuthToken{TokenHash: hash, Kind: store.TokenAccess, Grant: g, CreatedAt: time.Now(), ExpiresAt: later})
		if err != nil {
			t.Fatalf("IssueToken: %v", err)
		}
	}

	token, found, err := accounts.FindToken(ctxFor(t), "access")
	if err != nil || !found || token.Grant != grant || token.Kind != store.TokenAccess {
		t.Fatalf("FindToken = %+v, %v, %v", token, found, err)
	}

	err = accounts.RevokeGrant(ctxFor(t), grant)
	if err != nil {
		t.Fatalf("RevokeGrant: %v", err)
	}

	assertTokensLive(t, accounts, map[string]bool{"access": false, "refresh": false, "elsewhere": true})

	revokesOnce(t, accounts, "elsewhere")
}

// TestAGrantSaysItsKind: a read grant and an export grant from one person to one client are two grants — found, listed and revoked apart — and a token under a grant that names neither kind is refused, so no empty field can come to mean "everything".
func (s accountsSuite) TestAGrantSaysItsKind(t *testing.T) {
	t.Parallel()

	accounts := s.open(t, "ops")
	registerClient(t, accounts, "claude")

	read := store.Grant{Kind: store.GrantRead, ClientID: "claude", Actor: "github:alex"}
	export := store.Grant{Kind: store.GrantExport, ClientID: "claude", Actor: "github:alex", Pipeline: "ops", Export: "support"}
	later := time.Now().Add(time.Hour)

	for hash, g := range map[string]store.Grant{"read": read, "export": export} {
		err := accounts.IssueToken(ctxFor(t), store.OAuthToken{TokenHash: hash, Kind: store.TokenAccess, Grant: g, CreatedAt: time.Now(), ExpiresAt: later})
		if err != nil {
			t.Fatalf("IssueToken(%s): %v", hash, err)
		}
	}

	token, found, err := accounts.FindToken(ctxFor(t), "read")
	if err != nil || !found || token.Grant != read {
		t.Fatalf("FindToken(read) = %+v, %v, %v; want the read grant back", token, found, err)
	}

	assertConnectionKinds(t, accounts, store.Grant{Kind: store.GrantRead}, read)
	assertConnectionKinds(t, accounts, store.Grant{}, read, export)

	err = accounts.RevokeGrant(ctxFor(t), read)
	if err != nil {
		t.Fatalf("RevokeGrant: %v", err)
	}

	assertTokensLive(t, accounts, map[string]bool{"read": false, "export": true})

	err = accounts.IssueToken(ctxFor(t), store.OAuthToken{TokenHash: "kindless", Kind: store.TokenAccess, Grant: store.Grant{ClientID: "claude", Actor: "github:alex"}, CreatedAt: time.Now(), ExpiresAt: later})
	if !errors.Is(err, store.ErrUnknownGrantKind) {
		t.Errorf("a token under a grant with no kind = %v, want ErrUnknownGrantKind", err)
	}
}

func assertConnectionKinds(t *testing.T, accounts store.Accounts, filter store.Grant, want ...store.Grant) {
	t.Helper()

	got, err := accounts.Grants(ctxFor(t), filter)
	if err != nil || len(got) != len(want) {
		t.Fatalf("Grants(%+v) = %+v, %v; want %+v", filter, got, err, want)
	}

	for _, conn := range got {
		if !slices.Contains(want, conn.Grant) {
			t.Errorf("Grants(%+v) returned %+v, which is not one of %+v", filter, conn.Grant, want)
		}
	}
}

// revokesOnce: a token ends once, and the second revoke says it ended nothing, so a second refresh racing the first cannot mint.
func revokesOnce(t *testing.T, accounts store.Accounts, hash string) {
	t.Helper()

	revoked, err := accounts.RevokeToken(ctxFor(t), hash)
	if err != nil || !revoked {
		t.Fatalf("RevokeToken = %v, %v; want it to end a live token", revoked, err)
	}

	assertTokensLive(t, accounts, map[string]bool{hash: false})

	again, err := accounts.RevokeToken(ctxFor(t), hash)
	if err != nil || again {
		t.Errorf("RevokeToken of an ended token = %v, %v; want false", again, err)
	}
}

func assertTokensLive(t *testing.T, accounts store.Accounts, want map[string]bool) {
	t.Helper()

	for hash, live := range want {
		_, found, err := accounts.FindToken(ctxFor(t), hash)
		if err != nil || found != live {
			t.Errorf("FindToken(%s) = %v, %v; want %v", hash, found, err, live)
		}
	}
}

// TestAnExpiredTokenIsNotFound: a token lasts as long as it said and no longer.
func (s accountsSuite) TestAnExpiredTokenIsNotFound(t *testing.T) {
	t.Parallel()

	accounts := s.open(t, "p")
	registerClient(t, accounts, "c")

	err := accounts.IssueToken(ctxFor(t), store.OAuthToken{TokenHash: "old", Kind: store.TokenAccess, Grant: store.Grant{Kind: store.GrantExport, ClientID: "c", Actor: "a", Pipeline: "p", Export: "e"}, CreatedAt: time.Now().Add(-2 * time.Hour), ExpiresAt: time.Now().Add(-time.Hour)})
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}

	_, found, err := accounts.FindToken(ctxFor(t), "old")
	if err != nil || found {
		t.Errorf("FindToken(expired) = %v, %v; want not found", found, err)
	}
}

func assertClients(t *testing.T, accounts store.Accounts, want map[string]bool) {
	t.Helper()

	for id, wantFound := range want {
		_, found, err := accounts.FindClient(ctxFor(t), id)
		if err != nil || found != wantFound {
			t.Errorf("FindClient(%s) = %v, %v; want found=%v", id, found, err, wantFound)
		}
	}
}

// TestAGrantBelongsToThePipelineNotItsName: a renamed pipeline keeps the agents it let in, and a pipeline destroyed and set again under the same name starts with none — a name is not who granted what.
func (s accountsSuite) TestAGrantBelongsToThePipelineNotItsName(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	accounts, pipeline := s.openBoth(t)
	registerClient(t, accounts, "claude")

	ops := pipeline("ops")
	grant := store.Grant{Kind: store.GrantExport, ClientID: "claude", Actor: "github:alex", Pipeline: "ops", Export: "support"}

	err := accounts.IssueToken(ctx, store.OAuthToken{TokenHash: "t", Kind: store.TokenAccess, Grant: grant, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}

	err = ops.Rename(ctx, "renamed")
	if err != nil {
		t.Fatalf("Rename: %v", err)
	}

	renamed := grant
	renamed.Pipeline = "renamed"

	token, found, err := accounts.FindToken(ctx, "t")
	if err != nil || !found || token.Grant != renamed {
		t.Errorf("FindToken after a rename = %+v, %v, %v; want the grant on the renamed pipeline", token, found, err)
	}

	assertConnections(t, accounts, store.Grant{Pipeline: "renamed"}, renamed)
	assertConnections(t, accounts, store.Grant{Pipeline: "ops"})

	err = pipeline("renamed").Delete(ctx)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}

	pipeline("renamed")

	assertTokensLive(t, accounts, map[string]bool{"t": false})
	assertConnections(t, accounts, store.Grant{})

	err = accounts.IssueToken(ctx, store.OAuthToken{TokenHash: "nowhere", Kind: store.TokenAccess, Grant: store.Grant{Kind: store.GrantExport, ClientID: "claude", Actor: "github:alex", Pipeline: "missing", Export: "support"}, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
	if !errors.Is(err, store.ErrNoSuchPipeline) {
		t.Errorf("a token for a pipeline that does not exist = %v, want ErrNoSuchPipeline", err)
	}
}

func registerClient(t *testing.T, accounts store.Accounts, id string) {
	t.Helper()

	err := accounts.RegisterClient(ctxFor(t), store.OAuthClient{ID: id, Name: id, RedirectURIs: []string{"https://x/cb"}, CreatedAt: time.Now()}, 0)
	if err != nil {
		t.Fatalf("RegisterClient(%s): %v", id, err)
	}
}

// TestConnectionsAreTheLiveGrants: a grant with a good token is a connection, once, however many tokens it holds; revoked, it is gone.
func (s accountsSuite) TestConnectionsAreTheLiveGrants(t *testing.T) {
	t.Parallel()

	accounts := s.open(t, "ops")
	registerClient(t, accounts, "claude")

	alex := store.Grant{Kind: store.GrantExport, ClientID: "claude", Actor: "github:alex", Pipeline: "ops", Export: "support"}
	sam := store.Grant{Kind: store.GrantExport, ClientID: "claude", Actor: "github:sam", Pipeline: "ops", Export: "support"}
	later := time.Now().Add(time.Hour)

	for hash, g := range map[string]store.Grant{"a1": alex, "a2": alex, "s1": sam} {
		err := accounts.IssueToken(ctxFor(t), store.OAuthToken{TokenHash: hash, Kind: store.TokenAccess, Grant: g, CreatedAt: time.Now(), ExpiresAt: later})
		if err != nil {
			t.Fatal(err)
		}
	}

	assertConnections(t, accounts, store.Grant{Pipeline: "ops"}, alex, sam)
	assertConnections(t, accounts, store.Grant{Actor: "github:alex"}, alex)

	err := accounts.RevokeGrant(ctxFor(t), alex)
	if err != nil {
		t.Fatal(err)
	}

	assertConnections(t, accounts, store.Grant{}, sam)
}

// assertConnections holds Grants(filter) to exactly want, in any order, each named by its client and dated.
func assertConnections(t *testing.T, accounts store.Accounts, filter store.Grant, want ...store.Grant) {
	t.Helper()

	got, err := accounts.Grants(ctxFor(t), filter)
	if err != nil || len(got) != len(want) {
		t.Fatalf("Grants(%+v) = %+v, %v; want %d", filter, got, err, len(want))
	}

	for _, conn := range got {
		if !slices.Contains(want, conn.Grant) || conn.Client != "claude" || conn.AuthorizedAt.IsZero() {
			t.Errorf("Grants(%+v) returned %+v, which is not one of %+v", filter, conn, want)
		}
	}
}

// TestACorruptRedirectColumnIsAnErrorNotAnEmptyList: a damaged redirect_uris must surface, because an empty list reads as "no redirect registered" and hides the corruption from the operator.
func (s accountsSuite) TestACorruptRedirectColumnIsAnErrorNotAnEmptyList(t *testing.T) {
	t.Parallel()

	accounts := s.open(t, "ops")
	registerClient(t, accounts, "claude")

	grant := store.Grant{Kind: store.GrantExport, ClientID: "claude", Actor: "github:alex", Pipeline: "ops", Export: "support"}

	err := accounts.IssueToken(ctxFor(t), store.OAuthToken{TokenHash: "a1", Kind: store.TokenAccess, Grant: grant, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	s.corrupt(t, accounts, "claude")

	client, found, err := accounts.FindClient(ctxFor(t), "claude")
	if err == nil {
		t.Errorf("FindClient over corrupt redirect_uris = %+v, found %v, nil error; want an error", client, found)
	}

	connections, err := accounts.Grants(ctxFor(t), store.Grant{})
	if err == nil {
		t.Errorf("Grants over corrupt redirect_uris = %+v, nil error; want an error", connections)
	}
}

// TestADisplayTokenLastsUntilRevoked: a wall display holds one token for as long as the screen hangs there, so it is issued a century out, found by its kind, and ended by revoking its grant like any connection.
func (s accountsSuite) TestADisplayTokenLastsUntilRevoked(t *testing.T) {
	t.Parallel()

	accounts := s.open(t)
	registerClient(t, accounts, "office-tv")

	grant := store.Grant{Kind: store.GrantRead, ClientID: "office-tv", Actor: "local:alex"}
	now := time.Now()

	err := accounts.IssueToken(ctxFor(t), store.OAuthToken{TokenHash: "display", Kind: store.TokenDisplay, Grant: grant, CreatedAt: now, ExpiresAt: now.AddDate(100, 0, 0)})
	if err != nil {
		t.Fatalf("IssueToken(display): %v", err)
	}

	token, found, err := accounts.FindToken(ctxFor(t), "display")
	if err != nil || !found || token.Kind != store.TokenDisplay || token.Grant != grant {
		t.Fatalf("FindToken(display) = %+v, %v, %v; want the display token back", token, found, err)
	}

	err = accounts.RevokeGrant(ctxFor(t), grant)
	if err != nil {
		t.Fatal(err)
	}

	_, found, err = accounts.FindToken(ctxFor(t), "display")
	if err != nil || found {
		t.Errorf("FindToken after revoke = %v, %v; want gone", found, err)
	}
}
