package cli

// The CLI's half of basic auth: credentials come out of the --target URL and never go back into anything a person or a log reads.

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/web"
)

func TestTheTargetsCredentialsTravelInTheHeaderAndNotTheURL(t *testing.T) {
	t.Parallel()

	var seen struct {
		user, pass string
		ok         bool
		path       string
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.user, seen.pass, seen.ok = r.BasicAuth()
		seen.path = r.URL.String()
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	withCreds := strings.Replace(server.URL, "http://", "http://ops:s3cret@", 1)

	client := mustDaemonClient(t, withCreds)

	_, err := client.get("demo")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	if !seen.ok || seen.user != "ops" || seen.pass != "s3cret" {
		t.Errorf("the daemon saw basic auth %q/%q (ok=%v), want ops/s3cret", seen.user, seen.pass, seen.ok)
	}

	if strings.Contains(seen.path, "ops") || strings.Contains(seen.path, "s3cret") {
		t.Errorf("the request URL carried the credentials: %q", seen.path)
	}

	// A redirect, a proxy log and every message below all read this field, so the userinfo must be off it.
	if strings.Contains(client.target, "ops") || strings.Contains(client.target, "s3cret") {
		t.Errorf("the client's target still carries the credentials: %q", client.target)
	}
}

// A target with no userinfo must send no Authorization at all: an empty credential pair offered to an open daemon is a 401 from a server configured to accept one.
func TestATargetWithoutCredentialsSendsNone(t *testing.T) {
	t.Parallel()

	offered := true

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _, offered = r.BasicAuth()

		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	_, err := mustDaemonClient(t, server.URL).get("demo")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	if offered {
		t.Error("a target with no userinfo still sent an Authorization header")
	}
}

// Every message this client writes names its target, and a password that reached one would reach a terminal, a CI log and whatever bug report quotes it.
func TestNoMessageCarriesThePasswordOutOfTheTarget(t *testing.T) {
	t.Parallel()

	const password = "p4ssw0rd-do-not-print"

	refuse := func(status int, body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	}

	for name, server := range map[string]*httptest.Server{
		"unauthorized": refuse(http.StatusUnauthorized, "Unauthorized"),
		"teapot":       refuse(http.StatusTeapot, `{"message":"no"}`),
	} {
		defer server.Close()

		target := strings.Replace(server.URL, "http://", "http://ops:"+password+"@", 1)

		_, err := mustDaemonClient(t, target).get("demo")
		if err == nil {
			t.Fatalf("%s: a refusal was read as an answer", name)
		}

		if strings.Contains(err.Error(), password) {
			t.Errorf("%s: the refusal printed the password: %v", name, err)
		}
	}

	// Unreachable is the other shape, and its message quotes the target twice. A closed server's address rather than a low port, which on a developer's machine may well be answered by something.
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()

	target := strings.Replace(dead.URL, "http://", "http://ops:"+password+"@", 1)

	_, err := mustDaemonClient(t, target).get("demo")
	if err == nil {
		t.Fatal("a closed port was read as an answer")
	}

	if strings.Contains(err.Error(), password) {
		t.Errorf("the unreachable message printed the password: %v", err)
	}
}

// A target that does not parse is the one shape the client cannot take the credentials off, so it is refused before anything quotes it: an unencoded / in the password is enough.
func TestAnUnparseableTargetIsRefusedWithoutRepeatingIt(t *testing.T) {
	t.Parallel()

	const password = "s3cret/w"

	for _, verb := range [][]string{{"pipeline", "list"}, {"pipeline", "get", "-p", "demo"}, {"runs", "abort", "RUN", "-p", "demo"}} {
		err := Run(append(verb, "--target", "http://ops:"+password+"@127.0.0.1:1"))
		if err == nil || !strings.Contains(err.Error(), "--target") {
			t.Errorf("steps %s = %v, want --target refused", strings.Join(verb, " "), err)

			continue
		}

		if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("steps %s repeated the password: %v", strings.Join(verb, " "), err)
		}
	}
}

func mustDaemonClient(t *testing.T, target string) *daemonClient {
	t.Helper()

	client, err := newDaemonClient(target)
	if err != nil {
		t.Fatal(err)
	}

	return client
}

// echo's own 401 body is "Unauthorized", which names neither what is missing nor where it goes.
func TestA401NamesTheFix(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `basic realm="steps"`)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Unauthorized"))
	}))
	defer server.Close()

	_, err := mustDaemonClient(t, server.URL).get("demo")
	if err == nil {
		t.Fatal("a 401 was read as an answer")
	}

	for _, want := range []string{"credentials", "STEPS_TARGET=http://user:password@host", "--target"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the 401 message does not mention %q: %v", want, err)
		}
	}
}

func TestSplitTargetCredentials(t *testing.T) {
	t.Parallel()

	for _, probe := range []struct {
		target, base, user, pass string
	}{
		{"http://127.0.0.1:8088", "http://127.0.0.1:8088", "", ""},
		{"http://127.0.0.1:8088/", "http://127.0.0.1:8088", "", ""},
		{"http://ops:s3cret@host:8088", "http://host:8088", "ops", "s3cret"},
		{"https://ops:s3cret@steps.example.com/", "https://steps.example.com", "ops", "s3cret"},
		// A username with no password is what a person who put the password elsewhere types, and it must not become a password.
		{"http://ops@host:8088", "http://host:8088", "ops", ""},
		// Percent-encoding is how a password holding a @ or a : reaches a URL at all.
		{"http://ops:p%40ss%3Aword@host", "http://host", "ops", "p@ss:word"},
	} {
		base, user, pass := splitTargetCredentials(probe.target)
		if base != probe.base || user != probe.user || pass != probe.pass {
			t.Errorf("splitTargetCredentials(%q) = %q %q %q, want %q %q %q",
				probe.target, base, user, pass, probe.base, probe.user, probe.pass)
		}
	}
}

func TestLoopbackOnly(t *testing.T) {
	t.Parallel()

	for listen, want := range map[string]bool{
		"127.0.0.1:8088": true,
		"127.0.0.2:8088": true,
		"[::1]:8088":     true,
		"localhost:8088": true,
		"0.0.0.0:8088":   false,
		"[::]:8088":      false,
		":8088":          false,
		"fly-local:8088": false,
		"10.0.0.5:8088":  false,
		"nonsense":       false,
	} {
		if got := loopbackOnly(listen); got != want {
			t.Errorf("loopbackOnly(%q) = %v, want %v", listen, got, want)
		}
	}
}

// A port NAME nothing resolves, so the listen fails after the banner and the warning without ever serving. A low port is not that: macOS lets an ordinary user bind port 1, which serves until the suite times out and takes the address other tests treat as dead.
func unservable(host string) string { return host + ":not-a-port" }

// Not t.Parallel(): captureLog swaps the process-wide default logger.
func TestAnUnauthenticatedPublicListenWarnsOnce(t *testing.T) {
	logs := captureLog(t)
	_ = (&WebCmd{Listen: unservable("0.0.0.0"), Interval: time.Second, SecretCache: time.Minute, ToolHookTimeout: time.Second, DB: DB(filepath.Join(t.TempDir(), "steps.db"))}).Run(std())
	out := logs()

	if strings.Count(out, "msg=web.no_auth") != 1 {
		t.Errorf("a public listen with no credentials did not warn exactly once:\n%s", out)
	}

	for _, flag := range []string{"--basic-auth-username", "--allowed-host"} {
		if !strings.Contains(out, flag) {
			t.Errorf("the warning does not name %s:\n%s", flag, out)
		}
	}
}

// A URL never equals a Host header, so accepting one would refuse every remote request with nothing saying why.
func TestAnAllowedHostThatIsAURLIsRefused(t *testing.T) {
	t.Parallel()

	err := (&WebCmd{Listen: unservable("127.0.0.1"), Interval: time.Second, SecretCache: time.Minute, ToolHookTimeout: time.Second, AllowedHost: []string{"https://steps.example"}, DB: DB(filepath.Join(t.TempDir(), "steps.db"))}).Run(std())
	if err == nil || !strings.Contains(err.Error(), "--allowed-host") {
		t.Errorf("a URL as --allowed-host = %v, want a refusal naming the flag", err)
	}
}

// Not t.Parallel(): captureLog swaps the process-wide default logger.
func TestAnUnauthenticatedLoopbackListenWarnsOfOtherAccounts(t *testing.T) {
	logs := captureLog(t)
	_ = (&WebCmd{Listen: unservable("127.0.0.1"), Interval: time.Second, SecretCache: time.Minute, ToolHookTimeout: time.Second, DB: DB(filepath.Join(t.TempDir(), "steps.db"))}).Run(std())

	if out := logs(); strings.Count(out, "msg=web.no_auth") != 1 || !strings.Contains(out, "every account on this machine") {
		t.Errorf("a loopback listen with no credentials did not say who else can reach it:\n%s", out)
	}
}

// Not t.Parallel(): captureLog swaps the process-wide default logger.
func TestAnAuthedListenIsQuiet(t *testing.T) {
	for _, cmd := range []*WebCmd{
		{Listen: unservable("127.0.0.1"), Interval: time.Second, SecretCache: time.Minute, ToolHookTimeout: time.Second, DB: DB(filepath.Join(t.TempDir(), "steps.db")), BasicAuthUsername: "ops", BasicAuthPassword: "s3cret"},
		{Listen: unservable("0.0.0.0"), Interval: time.Second, SecretCache: time.Minute, ToolHookTimeout: time.Second, DB: DB(filepath.Join(t.TempDir(), "steps.db")), BasicAuthUsername: "ops", BasicAuthPassword: "s3cret"},
	} {
		logs := captureLog(t)
		_ = cmd.Run(std())
		out := logs()

		if strings.Contains(out, "msg=web.no_auth") {
			t.Errorf("%s warned:\n%s", cmd.Listen, out)
		}

		if strings.Contains(out, "s3cret") {
			t.Errorf("%s printed the password:\n%s", cmd.Listen, out)
		}
	}
}

// Only a loopback listen implies its names: any other is reached through whatever the operator put in front of it, which forwards a name only the operator knows.
func TestOnlyALoopbackListenImpliesItsHosts(t *testing.T) {
	t.Parallel()

	for listen, want := range map[string]int{
		"127.0.0.1:8088": http.StatusForbidden,
		"localhost:8088": http.StatusForbidden,
		"0.0.0.0:8088":   http.StatusOK,
		":8088":          http.StatusOK,
		"10.0.0.5:8088":  http.StatusOK,
	} {
		server, err := web.New(nil, nil, (&WebCmd{Listen: listen}).hostOptions()...)
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/static/app.css", nil)
		req.Host = "evil.test"

		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)

		if rec.Code != want {
			t.Errorf("--listen %s answering evil.test = %d, want %d", listen, rec.Code, want)
		}
	}
}
