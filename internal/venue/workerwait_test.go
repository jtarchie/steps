package venue

// An agent's worker dropping at the two moments it has nothing in flight (steps#369): before its conversation and after its answer.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jtarchie/steps/internal/dockerapi"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/testsshd"
)

// countDials makes the session's dials countable and its waits short, through the real ssh dial.
func countDials(t *testing.T, runner shell.Runner) (*plusSession, *atomic.Int64) {
	t.Helper()

	plus, ok := runner.(plusRunner)
	if !ok {
		t.Fatalf("runner is %T, want a docker+ runner", runner)
	}

	var dials atomic.Int64

	reach := plus.s.reach
	plus.s.reach = func(ctx context.Context, worker Worker) (*ssh.Client, error) {
		dials.Add(1)

		return reach(ctx, worker)
	}
	plus.s.workerWait = 10 * time.Millisecond

	return plus.s, &dials
}

// dropBeforeStart runs a first command on a worker whose sshd resets every connection for 300ms, behind which no daemon listens.
func dropBeforeStart(t *testing.T, marked bool) (dials int64, failure, notes string) {
	t.Helper()

	var shown lockedBuffer

	ctx := events.WithOutput(t.Context(), events.Output{Stdout: &shown})
	if marked {
		ctx = shell.WaitForWorker(ctx, time.Minute)
	}

	server := testsshd.New(t)
	missing := filepath.Join(t.TempDir(), "no-daemon.sock")
	runner := plusRunnerFor(t, dockerPlusURL(server, missing), t.TempDir())
	_, counted := countDials(t, runner)

	server.DropFor(300 * time.Millisecond)

	err := shell.Run(ctx, runner, "true")
	if err == nil {
		t.Fatal("a worker with no daemon ran the command")
	}

	return counted.Load(), err.Error(), shown.String()
}

func TestAnAgentWaitsForAWorkerThatDroppedBeforeItStarted(t *testing.T) {
	t.Parallel()

	dials, err, notes := dropBeforeStart(t, true)

	// Through the outage, the dial reaches sshd, and the daemon's own answer (no socket there) still fails the step at once.
	if !strings.Contains(err, "did not answer") || dials < 2 {
		t.Errorf("after %d dials got %v, want the outage waited out and the missing daemon named", dials, err)
	}

	if got := strings.Count(notes, "waiting for it"); got != 1 {
		t.Errorf("the run said it was waiting for its worker %d times, want once:\n%s", got, notes)
	}
}

// Unmarked, as a task's first command or an agent's mid-conversation one: one dial, failing on the reset handshake.
func TestAnUnmarkedFirstDialDoesNotWait(t *testing.T) {
	t.Parallel()

	dials, err, notes := dropBeforeStart(t, false)
	if !strings.Contains(err, "handshake") || dials != 1 || strings.Contains(notes, "waiting for it") {
		t.Errorf("after %d dials got %v, notes %q, want one dial failing on the reset handshake", dials, err, notes)
	}
}

// A host key that does not match is sshd answering: waiting for it to change would spend the step's timeout on a mistake.
func TestAWaitingAgentStillFailsAtOnceOnAWrongHostKey(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)
	worker := "docker+ssh://" + server.Addr() + "?" + url.Values{
		"identity":    {server.Identity},
		"known_hosts": {testsshd.New(t).KnownHosts},
		"ssh_config":  {"none"},
	}.Encode()
	runner := plusRunnerFor(t, worker, t.TempDir())
	_, dials := countDials(t, runner)

	err := shell.Run(shell.WaitForWorker(t.Context(), time.Minute), runner, "true")
	if err == nil || dials.Load() != 1 {
		t.Fatalf("after %d dials got %v, want one dial refused on its host key", dials.Load(), err)
	}
}

// Never forever: the wait ends with the budget it was given, naming what the last dial said.
func TestAWaitForAWorkerEndsWithItsBudget(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)
	worker := strings.Replace(dockerPlusURL(server, "/var/run/docker.sock"), server.Addr(), deadAddress(t), 1)
	runner := plusRunnerFor(t, worker, t.TempDir())
	_, dials := countDials(t, runner)

	started := time.Now()

	err := shell.Run(shell.WaitForWorker(t.Context(), 200*time.Millisecond), runner, "true")

	// Not asserting the refusal: the last dial may be the one the budget cut short.
	if err == nil || !strings.Contains(err.Error(), "still unreachable") {
		t.Fatalf("want the wait's end, got %v", err)
	}

	if took := time.Since(started); took > 10*time.Second {
		t.Errorf("the wait took %s on a 200ms budget", took)
	}

	if dials.Load() < 2 {
		t.Errorf("dialled %d times, want the refused worker tried again", dials.Load())
	}
}

// The moment after an answer: the outputs are on the worker, the connection that would bring them home has dropped, and the worker is back a moment later.
func TestAnAnsweredAgentWaitsOutADropToFetchItsOutputs(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)
	runner := plusRunnerFor(t, dockerPlusURL(server, fakeDaemon(t)), t.TempDir(), "out")
	s, dials := countDials(t, runner)

	dial, err := s.daemonDialer(t.Context())
	if err != nil {
		t.Fatalf("dialling the worker: %v", err)
	}

	s.docker, err = dockerapi.NewDialer(s.daemonName(), dial)
	if err != nil {
		t.Fatalf("NewDialer: %v", err)
	}

	s.holder = "holder"
	s.stale.Store(true)

	sync, _ := runner.(shell.Syncer)

	dropAndWait(t, &s.conn)

	// Unmarked, as mid-conversation: the dropped connection fails the fetch, which is what proves the drop is real.
	err = sync.Sync(t.Context())
	if err == nil {
		t.Fatal("a fetch over a dropped connection succeeded, so this test drops nothing")
	}

	server.DropFor(300 * time.Millisecond)

	before := dials.Load()

	err = sync.Sync(shell.WaitForWorker(t.Context(), time.Minute))
	if err != nil {
		t.Fatalf("an answered agent lost its outputs to a drop of 300ms: %v", err)
	}

	if dials.Load()-before < 2 {
		t.Errorf("dialled %d times, want the outage's reset handshake dialled again", dials.Load()-before)
	}
}

// fakeDaemon is a unix socket answering every engine API request 404, which a fetch reads as an output the step never produced.
func fakeDaemon(t *testing.T) string {
	t.Helper()

	// Short, under macOS's 104-byte limit on a socket path.
	dir, err := os.MkdirTemp("", "ww")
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

	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.NotFoundHandler()}

	go func() { _ = server.Serve(listener) }()

	t.Cleanup(func() { _ = server.Close() })

	return socket
}

// fineRunner answers every command, standing in for the step's container on a daemon that kept it through the drop.
type fineRunner struct{ shell.Runner }

func (fineRunner) Exec(context.Context, shell.Command) (shell.Result, error) {
	return shell.Result{}, nil
}

func (f fineRunner) WithLabel(string) shell.Runner { return f }

func (fineRunner) Close() error { return nil }

// dropBetweenCommands is a session already up whose connection dropped, with the worker refusing connections for outage, and the next command allowed to wait for wait (zero: unmarked, as a task's).
func dropBetweenCommands(t *testing.T, wait, outage time.Duration) (int64, error) {
	t.Helper()

	ctx := t.Context()
	if wait > 0 {
		ctx = shell.WaitForWorker(ctx, wait)
	}

	server := testsshd.New(t)
	runner := plusRunnerFor(t, dockerPlusURL(server, "/var/run/docker.sock"), "")
	s, dials := countDials(t, runner)

	s.conn.adopt(server.Dial(t))
	s.attempted, s.inner = true, fineRunner{}

	dropAndWait(t, &s.conn)
	server.DropFor(outage)

	err := shell.Run(ctx, runner, "true")

	return dials.Load(), err
}

// A tool call between turns: nothing was in flight when the worker dropped, so a short outage is waited out and the call runs.
func TestAToolCallWaitsOutADropBetweenCommands(t *testing.T) {
	t.Parallel()

	dials, err := dropBetweenCommands(t, time.Minute, 300*time.Millisecond)
	if err != nil || dials < 2 {
		t.Fatalf("after %d dials got %v, want the outage waited out and the command run", dials, err)
	}
}

// An outage longer than the wait fails as before, with the error a single failed redial gives.
func TestAToolCallFailsWhenTheOutageOutlastsItsWait(t *testing.T) {
	t.Parallel()

	dials, err := dropBetweenCommands(t, 200*time.Millisecond, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "dialling again after the connection dropped") || dials < 2 {
		t.Fatalf("after %d dials got %v, want the redial's failure once the wait ran out", dials, err)
	}
}

// A task's command is never marked, so its redial is the one dial it always was.
func TestAnUnmarkedCommandRedialsOnce(t *testing.T) {
	t.Parallel()

	dials, err := dropBetweenCommands(t, 0, 300*time.Millisecond)
	if err == nil || dials != 1 {
		t.Fatalf("after %d dials got %v, want one failed redial", dials, err)
	}
}

func TestUnreachableIsOnlyFailingToReachTheWorker(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"refused":        {&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, true},
		"reset":          {fmt.Errorf("connecting: ssh: handshake failed: %w", &net.OpError{Op: "read", Err: syscall.ECONNRESET}), true},
		"timed out":      {&net.DNSError{Err: "i/o timeout", IsTimeout: true}, true},
		"closed":         {fmt.Errorf("connecting: ssh: handshake failed: %w", io.EOF), true},
		"no such host":   {fmt.Errorf("dialing: %w", &net.DNSError{Err: "no such host", Name: "typo", IsNotFound: true}), false},
		"refused key":    {errors.New("connecting: ssh: handshake failed: ssh: unable to authenticate"), false},
		"wrong host key": {errors.New("connecting: ssh: handshake failed: knownhosts: key mismatch"), false},
	} {
		if got := unreachable(tc.err); got != tc.want {
			t.Errorf("%s: unreachable = %v, want %v", name, got, tc.want)
		}
	}
}
