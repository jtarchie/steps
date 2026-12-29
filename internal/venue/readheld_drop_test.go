package venue

import (
	"context"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/testsshd"
)

// TestAHeldFileIsReadAgainWhenTheTunnelDrops: the connection dies as the daemon is asked for the file, and the read answers from a fresh one instead of failing a load_var:, which has no copy here to fall back on.
func TestAHeldFileIsReadAgainWhenTheTunnelDrops(t *testing.T) {
	socket := hostDockerSocket(t)
	server := testsshd.New(t)
	digest, _ := holdAs(t.Context(), t, dockerPlusURL(server, socket), "echo 1.2.3 > out/version")

	var asked atomic.Int32

	proxy := dockerProxy(t, socket, func(r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/archive") && asked.Add(1) == 1 {
			server.DropAll()
		}
	})

	body, err := ReadHeld(t.Context(), dockerPlusURL(server, proxy), digest, "version", 1024)
	if err != nil || string(body) != "1.2.3\n" {
		t.Fatalf("ReadHeld = %q, %v; want the file, read over a fresh connection", body, err)
	}

	if got := asked.Load(); got != 2 {
		t.Errorf("the file was asked for %d times, want twice", got)
	}
}

// dockerProxy is a socket in front of the docker daemon's that shows before every request.
func dockerProxy(t *testing.T, socket string, before func(*http.Request)) string {
	t.Helper()

	// Not t.TempDir(): a unix socket's path is bounded near 104 bytes.
	dir, err := os.MkdirTemp("", "dp")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	front := filepath.Join(dir, "d.sock")

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "unix", front)
	if err != nil {
		t.Fatal(err)
	}

	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer

		return dialer.DialContext(ctx, "unix", socket)
	}}

	forward := &httputil.ReverseProxy{Transport: transport, Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host = "http", "docker"
	}}

	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		before(r)
		forward.ServeHTTP(w, r)
	})}

	done := make(chan struct{})

	go func() { defer close(done); _ = server.Serve(listener) }()

	t.Cleanup(func() { _ = server.Close(); <-done; transport.CloseIdleConnections() })

	return front
}
