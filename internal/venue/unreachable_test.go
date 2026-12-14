package venue

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/testsshd"
)

// sshd refusing the socket forward is the one evidence the sshd hint fits, and the error says so.
func TestARefusedSocketForwardKeepsTheSSHDHint(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "no-daemon.sock")

	err := shell.Run(t.Context(), plusRunnerFor(t, dockerPlusURL(testsshd.New(t), missing), t.TempDir()), "true")
	if !errors.Is(err, ErrUnreachable) || errors.Is(err, ErrWorker) {
		t.Fatalf("want an unreachable worker, not an invalid one, got %v", err)
	}

	if !strings.Contains(err.Error(), "AllowTcpForwarding") {
		t.Errorf("a refused forward lost the sshd hint: %v", err)
	}
}

// A daemon socket that hangs up is a machine too loaded to answer, as popos was; sending its operator to sshd_config is the wrong fix.
func TestADaemonThatHangsUpIsNotBlamedOnSSHD(t *testing.T) {
	t.Parallel()

	// Not t.TempDir: the test's name pushes the path past the 104 bytes a unix socket's may be.
	dir, err := os.MkdirTemp("", "hup")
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

	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			_ = conn.Close()
		}
	}()

	err = shell.Run(t.Context(), plusRunnerFor(t, dockerPlusURL(testsshd.New(t), socket), t.TempDir()), "true")
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("want an unreachable worker, got %v", err)
	}

	if strings.Contains(err.Error(), "AllowTcpForwarding") || !strings.Contains(err.Error(), "overloaded") {
		t.Errorf("a hang-up was blamed on sshd, or not on load: %v", err)
	}
}

// The text lands on a span, so it names the machine by address and never the mapping's credentials.
func TestAnUnreachableWorkerIsNamedWithoutItsCredentials(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)
	worker := strings.Replace(server.URLWithHostKeyPin(t), server.Addr(), deadAddress(t), 1)

	err := shell.Run(t.Context(), bareRunnerFor(t, worker), "true")
	if !errors.Is(err, ErrUnreachable) || errors.Is(err, ErrWorker) {
		t.Fatalf("want an unreachable worker, got %v", err)
	}

	if strings.Contains(err.Error(), "identity=") || strings.Contains(err.Error(), "hostkey=") {
		t.Errorf("the error carries the mapping's credentials: %v", err)
	}
}

// A host key that does not match is the mapping's fault, found only by dialling: it stays invalid.
func TestAMismatchedHostKeyIsStillAnInvalidWorker(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)

	err := shell.Run(t.Context(), bareRunnerFor(t, server.URLWithPin(t, "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")), "true")
	if !errors.Is(err, ErrWorker) || errors.Is(err, ErrUnreachable) {
		t.Fatalf("want an invalid worker, got %v", err)
	}
}

// A host known_hosts does not list is the mapping's fault too.
func TestAnUnknownHostIsStillAnInvalidWorker(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)
	empty := filepath.Join(t.TempDir(), "known_hosts")

	err := os.WriteFile(empty, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = shell.Run(t.Context(), bareRunnerFor(t, strings.Replace(server.URL, server.KnownHosts, empty, 1)), "true")
	if !errors.Is(err, ErrWorker) || errors.Is(err, ErrUnreachable) {
		t.Fatalf("want an invalid worker, got %v", err)
	}
}

// A key that cannot be read is a mapping to fix, not a machine to wait for.
func TestAnUnreadableIdentityIsStillAnInvalidWorker(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)
	missing := filepath.Join(t.TempDir(), "no_key")

	err := shell.Run(t.Context(), bareRunnerFor(t, strings.Replace(server.URL, server.Identity, missing, 1)), "true")
	if !errors.Is(err, ErrWorker) || errors.Is(err, ErrUnreachable) {
		t.Fatalf("want an invalid worker, got %v", err)
	}
}

// A handshake the deadline cut off reports the deadline, not only the closed connection it left behind.
func TestAHandshakeCutOffByItsDeadlineSaysSo(t *testing.T) {
	t.Parallel()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			t.Cleanup(func() { _ = conn.Close() })
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	_, err = sshDial(ctx, listener.Addr().String(), &ssh.ClientConfig{User: "steps", HostKeyCallback: ssh.InsecureIgnoreHostKey()}) //nolint:gosec // nothing answers, so no key is ever offered
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a silent sshd cut off by the deadline gave %v, want it to name the deadline", err)
	}
}

func bareRunnerFor(t *testing.T, worker string) shell.Runner {
	t.Helper()

	runner, err := openRunner(placedSpec{RunnerSpec: shell.RunnerSpec{Cwd: t.TempDir(), WorkerTag: "box"}, Worker: worker})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	t.Cleanup(func() { _ = runner.Close() })

	return runner
}
