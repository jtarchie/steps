package venue

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/testsshd"
)

// connectSessions opens n sessions on worker under the registry's shared ssh, each reaching the daemon's socket through it, and closes them.
func connectSessions(t *testing.T, registry *Registry, worker string, n int) {
	t.Helper()

	ctx := registry.ShareSSH(t.Context())
	runners := make([]plusRunner, n)

	for i := range runners {
		runner, ok := plusRunnerFor(t, worker, t.TempDir()).(plusRunner)
		if !ok {
			t.Fatal("not a docker+ runner")
		}

		runners[i] = runner
	}

	var wg sync.WaitGroup

	errs := make([]error, n)

	for i, runner := range runners {
		wg.Go(func() {
			dial, err := runner.s.daemonDialer(ctx)
			if err == nil {
				conn, dialErr := dial(ctx)
				if dialErr == nil {
					_ = conn.Close()
				}

				err = dialErr
			}

			errs[i] = err

			_ = runner.Close() //nolint:contextcheck // Close runs under its own bound by design: a step's context has usually ended by then
		})
	}

	wg.Wait()

	for _, err := range errs {
		if err != nil {
			t.Fatalf("a session could not reach the daemon's socket: %v", err)
		}
	}
}

// Sessions on one docker+ssh worker share one ssh connection (#409), concurrently too; one that died is dialled again once, however many sessions find it dead; and the registry's Close hangs it up.
func TestSessionsOnADockerWorkerShareOneConnection(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)
	worker := dockerPlusURL(server, fakeDaemon(t))
	registry := NewRegistryWith(nil)

	// After the sshd's own cleanup is registered, so it runs first: a failure before the Close below would otherwise leave the sshd waiting on the connection forever.
	t.Cleanup(func() { _ = registry.Close(context.Background()) })

	connectSessions(t, registry, worker, 5)
	connectSessions(t, registry, worker, 5)

	if got := server.Handshakes.Load(); got != 1 {
		t.Fatalf("ten sessions made %d handshakes, want the one connection they share", got)
	}

	shared := registry.ssh.conn(mustParse(t, worker))
	dropAndWait(t, shared)

	connectSessions(t, registry, worker, 5)

	if got := server.Handshakes.Load(); got != 2 {
		t.Fatalf("after the connection dropped, %d handshakes in all, want exactly one redial", got)
	}

	client := shared.current()

	err := registry.Close(t.Context())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}

	ended := make(chan struct{})

	go func() {
		_ = client.Wait()

		close(ended)
	}()

	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the shared connection outlived its registry")

		_ = client.Close()
	}
}

// Without a registry to share it, a session's connection is its own, and its close hangs it up.
func TestASessionWithNoShareClosesItsOwnConnection(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)
	runner, _ := plusRunnerFor(t, dockerPlusURL(server, fakeDaemon(t)), t.TempDir()).(plusRunner)

	_, err := runner.s.daemonDialer(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	client := runner.s.conn.current()
	_ = runner.s.close()

	_, _, err = client.SendRequest("keepalive@openssh.com", true, nil)
	if err == nil {
		t.Error("a session's own connection outlived its close")
	}
}

// A shared connection can die without saying so for three keepalive misses; the session that finds it up and cannot ping through it dials once, rather than calling the worker silent.
func TestASessionRedialsASharedConnectionThatCarriesNothing(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)
	worker := dockerPlusURL(server, pingDaemon(t))
	registry := NewRegistryWith(nil)

	t.Cleanup(func() { _ = registry.Close(context.Background()) })

	dead := server.Dial(t)
	_ = dead.Close()

	shared := registry.ssh.conn(mustParse(t, worker))
	shared.mu.Lock()
	shared.client, shared.ended = dead, make(chan struct{})
	shared.mu.Unlock()

	runner, _ := plusRunnerFor(t, worker, t.TempDir()).(plusRunner)

	_, err := runner.s.dialDaemon(registry.ShareSSH(t.Context()))
	if err != nil && strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("the worker was blamed for a dead shared connection: %v", err)
	}

	if got := server.Handshakes.Load(); got != 2 {
		t.Errorf("%d handshakes, want the dead connection's and one redial", got)
	}
}

// A daemon that does not answer is the daemon's failure, not the connection's: checks against it keep riding the one connection rather than dialling, and cutting, a new one each.
func TestASilentDaemonKeepsTheSharedConnection(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)
	worker := dockerPlusURL(server, filepath.Join(t.TempDir(), "no-daemon.sock"))
	registry := NewRegistryWith(nil)

	t.Cleanup(func() { _ = registry.Close(context.Background()) })

	ctx := registry.ShareSSH(t.Context())

	for range 3 {
		runner, _ := plusRunnerFor(t, worker, t.TempDir()).(plusRunner)

		_, err := runner.s.dialDaemon(ctx)
		if err == nil {
			t.Fatal("a daemon nothing listens for answered")
		}
	}

	if got := server.Handshakes.Load(); got != 1 {
		t.Errorf("three checks against a silent daemon made %d handshakes, want the one connection they share", got)
	}
}

// pingDaemon answers the engine API's ping and nothing else.
func pingDaemon(t *testing.T) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "pd")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	socket := filepath.Join(dir, "d.sock")

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/_ping") {
			http.NotFound(w, r)

			return
		}

		_, _ = w.Write([]byte("OK"))
	})}

	go func() { _ = server.Serve(listener) }()

	t.Cleanup(func() { _ = server.Close() })

	return socket
}
