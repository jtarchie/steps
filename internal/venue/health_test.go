package venue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/testsshd"
)

// stallRegistry is a daemon's registry with its probe's clock lowered and its ping answered by answers, one per ping, the last repeated.
func stallRegistry(t *testing.T, answers ...error) (*Registry, *atomic.Int64) {
	t.Helper()

	registry := NewRegistryWith(func(context.Context, Worker) (Worker, func(context.Context) error, error) {
		t.Fatal("a static worker was acquired")

		return Worker{}, nil, nil
	})
	registry.times = healthTimes{probeFirst: time.Millisecond, probeCap: 4 * time.Millisecond, pingWithin: time.Second, wait: time.Minute}

	pings := &atomic.Int64{}
	registry.ping = func(context.Context, Worker) error {
		n := int(pings.Add(1)) - 1

		return answers[min(n, len(answers)-1)]
	}

	t.Cleanup(func() { _ = registry.Close(context.Background()) })

	return registry, pings
}

func stall(leases *Leases) {
	for range stallAfter {
		leases.Unanswered("box", errors.New("dial tcp: connection refused"))
	}
}

// Three failures in a row stall a worker, an answer between them starts the count again, and a one-shot scope is refused at once rather than made to wait.
func TestAWorkerStallsAfterThreeFailuresInARow(t *testing.T) {
	t.Parallel()

	registry, _ := stallRegistry(t, errors.New("down"))
	leases := registry.Leases(boxWorker(t, "ssh://box"))

	leases.Unanswered("box", errors.New("refused"))
	leases.Unanswered("box", errors.New("refused"))
	leases.Reached("box")
	leases.Unanswered("box", errors.New("refused"))
	leases.Unanswered("box", errors.New("refused"))

	if _, stalled := registry.Stalled("box"); stalled {
		t.Fatal("stalled after two failures, an answer, and two more")
	}

	leases.Unanswered("box", errors.New("refused"))

	if _, stalled := registry.Stalled("box"); !stalled {
		t.Fatal("not stalled after three failures in a row")
	}

	checks := registry.CheckLeases(boxWorker(t, "ssh://box"))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	_, err := checks.Resolve(ctx, "box")
	if !errors.Is(err, ErrStalled) || !errors.Is(err, ErrUnreachable) {
		t.Errorf("a check's Resolve = %v, want ErrStalled at once, which is ErrUnreachable too", err)
	}
}

// A cloud machine that stops answering is the eviction path's, which re-places the step on a fresh one; a stall would hold back the template rather than the machine.
func TestACloudWorkerNeverStalls(t *testing.T) {
	t.Parallel()

	registry, _ := stallRegistry(t, errors.New("down"))
	leases := registry.Leases(boxWorker(t, "aws://launch/lt-0def4567?region=us-east-1"))

	stall(leases)

	if _, stalled := registry.Stalled("box"); stalled {
		t.Error("a launch-rung worker stalled")
	}
}

// The probe returns a worker only after backAfter good pings in a row, a failed one starting the count again, and a step waiting on it goes ahead then.
func TestAStalledWorkerReturnsAfterThreeGoodPingsInARow(t *testing.T) {
	t.Parallel()

	down := errors.New("down")
	registry, pings := stallRegistry(t, down, nil, nil, down, nil, nil, nil)
	leases := registry.Leases(boxWorker(t, "ssh://box"))

	stall(leases)

	_, err := leases.Resolve(context.Background(), "box")
	if err != nil {
		t.Fatalf("Resolve waited and then failed: %v", err)
	}

	if got := pings.Load(); got != 7 {
		t.Errorf("returned after %d pings, want 7: one failure, two good, a failure, then three good in a row", got)
	}

	if _, stalled := registry.Stalled("box"); stalled {
		t.Error("still stalled after it returned")
	}
}

// A step waits up to the registry's wait and then errors, naming the worker; a one-shot scope never waits at all.
func TestAStepWaitsForItsStalledWorkerThenErrors(t *testing.T) {
	t.Parallel()

	registry, _ := stallRegistry(t, errors.New("down"))
	registry.SetStalledWait(50 * time.Millisecond)

	leases := registry.Leases(boxWorker(t, "ssh://box"))
	stall(leases)

	started := time.Now()
	err := leases.Claim(context.Background(), "box")

	if !errors.Is(err, ErrStalled) {
		t.Fatalf("Claim = %v, want ErrStalled after the wait", err)
	}

	if took := time.Since(started); took < 50*time.Millisecond {
		t.Errorf("Claim answered after %s: it did not wait", took)
	}

	own := NewLeases(boxWorker(t, "ssh://box"))
	stall(own)

	_, err = own.Resolve(context.Background(), "box")
	if !errors.Is(err, ErrStalled) {
		t.Errorf("a one-shot Resolve = %v, want ErrStalled at once", err)
	}
}

// One stall is waited out once per run, and a worker that came back and stalled again gets a wait of its own.
func TestAScopeWaitsOutAStallOnce(t *testing.T) {
	t.Parallel()

	registry, _ := stallRegistry(t, errors.New("down"))
	registry.SetStalledWait(200 * time.Millisecond)

	leases := registry.Leases(boxWorker(t, "ssh://box"))
	stall(leases)

	claim := func(leases *Leases) (time.Duration, error) {
		started := time.Now()
		err := leases.Claim(context.Background(), "box")

		return time.Since(started), err
	}

	_, err := claim(leases)
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("the first Claim = %v, want ErrStalled", err)
	}

	took, err := claim(leases)
	if !errors.Is(err, ErrStalled) || took >= 200*time.Millisecond {
		t.Errorf("the second Claim = %v after %s, want ErrStalled at once", err, took)
	}

	took, _ = claim(registry.Leases(boxWorker(t, "ssh://box")))
	if took < 200*time.Millisecond {
		t.Errorf("another run's Claim answered after %s: it did not wait", took)
	}

	registry.mu.Lock()
	registry.health["box"].since = time.Now()
	registry.mu.Unlock()

	took, _ = claim(leases)
	if took < 200*time.Millisecond {
		t.Errorf("a Claim on a new stall answered after %s: it did not wait", took)
	}
}

// The ping's deadline cuts a machine that accepts the connection and never speaks, which is what an overloaded one does.
func TestThePingGivesUpOnAWorkerThatNeverSpeaks(t *testing.T) {
	t.Parallel()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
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

	server := testsshd.New(t)
	worker, err := ParseWorker("ssh://" + listener.Addr().String() + "/tmp?identity=" + server.Identity + "&known_hosts=" + server.KnownHosts + "&ssh_config=none")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	started := time.Now()

	err = ping(ctx, worker)
	if err == nil {
		t.Fatal("a silent machine answered the ping")
	}

	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("the ping took %s against a 100ms deadline", took)
	}

	live, err := ParseWorker(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	err = ping(context.Background(), live)
	if err != nil {
		t.Errorf("a live sshd failed the ping: %v", err)
	}
}

// Only failing to reach the worker is marked as it not answering: a session that finished its handshake says so before setup, and setup failing after that is not the worker going away.
func TestOnlyFailingToReachAWorkerIsUnanswered(t *testing.T) {
	t.Parallel()

	server := testsshd.New(t)

	run := func(raw string) (int, error) {
		worker, err := ParseWorker(raw)
		if err != nil {
			t.Fatal(err)
		}

		reached := 0

		runner, err := NewRunner(worker, shell.RunnerSpec{Cwd: t.TempDir(), WorkerTag: "box", Reached: func() { reached++ }})
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = runner.Close() }()

		_, err = runner.Exec(context.Background(), shell.Command{Script: "true"})

		return reached, err //nolint:wrapcheck // the test reads the venue's own error
	}

	reached, err := run(strings.Replace(server.URL, server.Root, "/dev/null/nope", 1))
	if err == nil || Unanswered(err) || reached != 1 {
		t.Errorf("a root it cannot make: %v, Unanswered %v, reached %d times; want a failure that is not unanswered, after one Reached", err, Unanswered(err), reached)
	}

	server.DropFor(time.Hour)

	reached, err = run(server.URL)
	if !Unanswered(err) || reached != 0 {
		t.Errorf("a dropped handshake: %v, Unanswered %v, reached %d times; want unanswered and never reached", err, Unanswered(err), reached)
	}
}

// A stall names what it failed on, and a probe logs a failed ping only when its error changes, so a broken mapping says why without a line every ping.
func TestAStallLogsItsCauseAndEachNewPingError(t *testing.T) {
	var logged bytes.Buffer

	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))

	t.Cleanup(func() { slog.SetDefault(previous) })

	down := errors.New("dial tcp: connection refused")
	registry, _ := stallRegistry(t, reset(58685), reset(58686), down, down, nil, nil, nil)
	leases := registry.Leases(boxWorker(t, "ssh://box"))

	stall(leases)

	_, err := leases.Resolve(context.Background(), "box")
	if err != nil {
		t.Fatalf("Resolve waited and then failed: %v", err)
	}

	_ = registry.Close(context.Background())

	out := logged.String()
	if !loggedWith(out, "msg=worker.stalled", `error="dial tcp: connection refused"`) {
		t.Errorf("the stall does not name its cause:\n%s", out)
	}

	if got := strings.Count(out, "msg=worker.ping"); got != 2 {
		t.Errorf("logged %d failed pings, want 2: one per distinct error over four failures:\n%s", got, out)
	}

	for _, cause := range []string{"connection reset by peer", "connection refused"} {
		if !loggedWith(out, "msg=worker.ping", cause) {
			t.Errorf("no failed ping names %q:\n%s", cause, out)
		}
	}
}

func loggedWith(out, msg, detail string) bool {
	for line := range strings.Lines(out) {
		if strings.Contains(line, msg) && strings.Contains(line, detail) {
			return true
		}
	}

	return false
}

// The waiting line names the wait the step will actually get: the job's timeout: when that ends first, not an hour of --worker-wait it will never see.
func TestTheWaitingLineNamesTheBoundedWait(t *testing.T) {
	t.Parallel()

	registry, _ := stallRegistry(t, errors.New("down"))
	registry.SetStalledWait(time.Hour)

	leases := registry.Leases(boxWorker(t, "ssh://box"))
	stall(leases)

	var said []string

	bus := events.New(nil)
	defer bus.Close()

	stop := bus.Observe(func(event events.Event) { said = append(said, event.Text) })
	defer stop()

	ctx := WithJobDeadline(events.WithBus(context.Background(), bus), time.Now().Add(50*time.Millisecond))

	err := leases.Claim(ctx, "box")
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("Claim = %v, want ErrStalled when the job's timeout ran out", err)
	}

	if len(said) != 1 || strings.Contains(said[0], "1h0m0s") || !strings.Contains(said[0], "waiting up to") {
		t.Errorf("the waiting line = %q, want one naming the job's timeout rather than the hour of --worker-wait", said)
	}
}

// Two pings that fail the same way from different source ports are one cause: an address in the dedupe key would log every ping of a handshake that stalls after TCP accepts.
func TestAPingErrorIsTheSameWhateverItsPorts(t *testing.T) {
	t.Parallel()

	first, second := pingCause(reset(58685)), pingCause(reset(58686))
	if first != second {
		t.Errorf("pingCause differs by source port: %q, %q", first, second)
	}

	if !strings.Contains(first, "connection reset by peer") || !strings.Contains(first, "handshake failed") {
		t.Errorf("pingCause = %q, want the cause kept", first)
	}

	if pingCause(errors.New("ssh: host key mismatch")) == first {
		t.Error("pingCause makes two different causes one")
	}
}

// reset is a handshake the worker dropped, read from source port port.
func reset(port int) error {
	return fmt.Errorf("ssh: handshake failed: %w", &net.OpError{
		Op: "read", Net: "tcp",
		Source: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port},
		Addr:   &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 22},
		Err:    errors.New("connection reset by peer"),
	})
}
