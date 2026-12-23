package e2e

// `steps web` as the daemon, end to end through the CLI.
//
// The UI's own pages are covered by e2e_web_test.go; this file is about the
// half that has nothing to do with HTML — whether the served process CHECKS
// trigger: true resources, and how it behaves when something else already is.
//
// The command blocks, so every test starts it in the background, waits until
// it actually answers, and stops it with the SIGINT a person would press —
// which is also the only thing that exercises its shutdown path.

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/sqlite"
)

// webProcess is a backgrounded `steps web` and the address it serves on.
type webProcess struct {
	addr string
	// state is the database this daemon holds its pipelines in, so a test can
	// read back what it recorded without deriving a path from a file.
	state string
	done  chan error
	// cancel is the daemon's own ^C: it ends this invocation's context and no other's, so daemons under test can run side by side.
	cancel context.CancelFunc
	// login is "user:pass@" for a daemon started with an account, and empty otherwise: target and the request helpers put it in the URL.
	login string
	// stopped guards the second stop, which a deferred cleanup after an explicit stop would be.
	stopped bool
}

// startWeb launches the command on a free loopback port and returns once it
// answers, so a test never signals a process that has not installed its
// signal handler yet.
func startWeb(t *testing.T, args ...string) *webProcess {
	t.Helper()

	return startWebIn(t, askNoRegistry, args...)
}

// startWebIn is startWeb with the daemon's context passed through wrap first, for a test that hands it a seam.
func startWebIn(t *testing.T, wrap func(context.Context) context.Context, args ...string) *webProcess {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	served := &webProcess{addr: freeAddr(t), done: make(chan error, 1), cancel: cancel}
	argv := append([]string{"web", "--listen", served.addr}, args...)
	streams := streamsFor(t)

	go func() { served.done <- cli.RunContext(withFakeClaude(wrap(ctx), t), streams, argv) }()

	// 30s, not 10: a --db postgres:// server opens a container's database first, and under the full suite's docker load that alone passed 10s three runs in six.
	deadline := time.Now().Add(30 * time.Second)

	for time.Now().Before(deadline) {
		// Any answer proves the listener is up; which status it is belongs to
		// the page tests, not this one. The timeout matters: a handler that
		// accepts and then hangs would otherwise park this loop past its own
		// deadline and fail as a suite timeout instead of a message.
		resp, err := probe(t, served.addr)
		if err == nil {
			_ = resp.Body.Close()

			return served
		}

		select {
		case exited := <-served.done:
			t.Fatalf("web exited before it served: %v", exited)
		default:
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("web never answered on %s", served.addr)

	return nil
}

// probe is one bounded GET against the served address.
//
// Keep-alives off, and that is not tidiness: a pooled connection is one
// http.Server.Shutdown waits the full grace period for, so every daemon a test
// stops would cost five seconds — which is most of what the end-to-end suite's
// wall clock became once a poll was a daemon rather than an invocation.
func probe(t *testing.T, addr string) (*http.Response, error) {
	t.Helper()

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/", nil)
	if err != nil {
		t.Fatal(err)
	}

	return client.Do(req) //nolint:wrapcheck // the caller only asks whether it answered
}

// stop ends the daemon the way its first ^C does, through its own context.
//
// interrupt is the same with the real signal, for the test whose subject is the signal: it reaches every invocation in the process, so that test is serial.
// stopIfRunning is stop for a deferred cleanup that may run after an explicit stop.
func (w *webProcess) stopIfRunning(t *testing.T) {
	t.Helper()

	if w.stopped {
		return
	}

	w.stop(t)
}

func (w *webProcess) stop(t *testing.T) {
	t.Helper()

	select {
	case exited := <-w.done:
		t.Fatalf("web exited on its own before it was stopped: %v", exited)
	default:
	}

	w.stopped = true
	w.cancel()
	w.awaitExit(t)
}

func (w *webProcess) interrupt(t *testing.T) {
	t.Helper()

	// Signal delivery is untrapped once a command finishes (withSignalCancel stops it on the way out), so signalling a dead command kills the test binary outright.
	select {
	case exited := <-w.done:
		t.Fatalf("web exited on its own before it was stopped: %v", exited)
	default:
	}

	w.stopped = true

	err := syscall.Kill(syscall.Getpid(), syscall.SIGINT)
	if err != nil {
		t.Fatalf("could not signal the web process: %v", err)
	}

	w.awaitExit(t)
}

func (w *webProcess) awaitExit(t *testing.T) {
	t.Helper()

	select {
	case exited := <-w.done:
		if exited != nil {
			t.Errorf("web exited with %v, want a clean shutdown", exited)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("web did not shut down after it was stopped")
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()

	var config net.ListenConfig

	listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := listener.Addr().String()
	_ = listener.Close()

	return addr
}

// startWebFor is the ordinary shape of an end-to-end test now: a daemon on its own state database, with one pipeline set into it.
func startWebFor(t *testing.T, path string, args ...string) *webProcess {
	t.Helper()

	return startWebForIn(t, askNoRegistry, path, args...)
}

// startWebForIn is startWebFor with the daemon's context passed through wrap first.
func startWebForIn(t *testing.T, wrap func(context.Context) context.Context, path string, args ...string) *webProcess {
	t.Helper()

	skip := false

	kept := make([]string, 0, len(args))

	for _, arg := range args {
		// --skip-set starts the daemon without setting anything, for a test whose subject is the set itself.
		if arg == "--skip-set" {
			skip = true

			continue
		}

		kept = append(kept, arg)
	}

	state := filepath.Join(filepath.Dir(path), "daemon.db")

	served := startWebIn(t, wrap, append([]string{"--db", state}, kept...)...)
	served.state = state

	if !skip {
		served.set(t, cli.PipelineName(path), path)
	}

	return served
}

// settlePolls is how many whole polls must land after settle starts before an
// idle queue counts. A poll counts once EVERY resource has been checked since
// the last one counted: the poller runs one poll at a time, checking each
// resource and then enqueueing, so a full set of newer checks means every
// earlier poll has finished enqueueing. Three: the first may be a poll already
// under way that read what was there BEFORE the test wrote, the second is the
// one that saw the write, and only the one after it proves that enqueue landed.
// It was two while check times were whole seconds, which hid the first case: two
// polls could not count inside one second, so the wait outlasted the enqueue.
const settlePolls = 3

// settle is what `steps web --once` returning used to mean: one whole
// poll-and-drain cycle, finished.
//
// Both halves are load-bearing. Waiting only for an idle queue answers
// immediately — before the poll that would fill it has run — so it waits for
// checks to LAND after this call started, which is what proves the daemon has
// seen whatever the test just wrote. Then it waits for the drain behind them.
//
// Counted per whole poll, never per check or per tick: a poll records its
// checks BEFORE it enqueues, so a queue read between the two is empty, and
// counting ticks let a loaded machine stretch that gap past the quiet window —
// the cold-start build then landed after the test had cleared its output.
//
// ONE handle for the whole wait, deliberately: opening a sqlite database is
// the expensive part of a probe, and at two opens per 60ms tick this put the
// end-to-end suite past its own timeout under -race.
func settle(t *testing.T, state, name string, resources ...string) {
	t.Helper()

	st := waitForStore(t, state, name)
	defer func() { _ = st.Close() }()

	seen := lastCheck(t, st, resources)
	deadline := time.Now().Add(60 * time.Second)
	polls := 0

	for time.Now().Before(deadline) {
		if oldestCheck(t, st, resources).After(seen) {
			polls++
			seen = lastCheck(t, st, resources)
		}

		if polls >= settlePolls && queueIsIdle(t, st) {
			return
		}

		time.Sleep(60 * time.Millisecond)
	}

	t.Fatalf("the daemon never completed a poll-and-drain cycle for %s", name)
}

// waitForStore opens the daemon's database once the pipeline set into it is
// actually there, which a set has to land before.
func waitForStore(t *testing.T, state, name string) store.Store {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)

	for time.Now().Before(deadline) {
		st, err := sqlite.OpenExisting(state, name)
		if err == nil {
			return st
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("the daemon never recorded a pipeline called %s in %s", name, state)

	return nil
}

// lastCheck is the newest moment any of these resources was checked, zero
// until the daemon has checked one.
func lastCheck(t *testing.T, st store.Store, resources []string) time.Time {
	t.Helper()

	var newest time.Time

	for _, resource := range resources {
		checked, found, err := st.LastChecked(t.Context(), resource)
		if err != nil {
			t.Fatalf("LastChecked(%s): %v", resource, err)
		}

		if found && checked.CheckedAt.After(newest) {
			newest = checked.CheckedAt
		}
	}

	return newest
}

// oldestCheck is when the least recently checked of resources was last checked; zero while any never has been.
func oldestCheck(t *testing.T, st store.Store, resources []string) time.Time {
	t.Helper()

	var oldest time.Time

	for i, resource := range resources {
		checked, found, err := st.LastChecked(t.Context(), resource)
		if err != nil {
			t.Fatalf("LastChecked(%s): %v", resource, err)
		}

		if !found {
			return time.Time{}
		}

		if i == 0 || checked.CheckedAt.Before(oldest) {
			oldest = checked.CheckedAt
		}
	}

	return oldest
}

// queueIsIdle reports a pipeline with nothing pending and nothing running.
func queueIsIdle(t *testing.T, st store.Store) bool {
	t.Helper()

	rows, err := st.ListTriggerQueue(t.Context(), 50)
	if err != nil {
		t.Fatalf("ListTriggerQueue: %v", err)
	}

	for _, row := range rows {
		if row.Status == "pending" || row.Status == "running" {
			return false
		}
	}

	return true
}

// queueHasFailure reports a pipeline any of whose queued jobs failed, which is where a daemon records what an exit code used to say.
func queueHasFailure(t *testing.T, state, name string) bool {
	t.Helper()

	st, err := sqlite.OpenExisting(state, name)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}

	defer func() { _ = st.Close() }()

	rows, err := st.ListTriggerQueue(t.Context(), 50)
	if err != nil {
		t.Fatalf("ListTriggerQueue: %v", err)
	}

	for _, row := range rows {
		if row.Status == "failed" {
			return true
		}
	}

	return false
}

// enqueueDirectly puts a row on a pipeline's queue without going through the
// daemon, which is how a test arranges work that was queued before a pause.
func enqueueDirectly(t *testing.T, state, name, job string) {
	t.Helper()

	st, err := sqlite.OpenExisting(state, name)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}

	defer func() { _ = st.Close() }()

	err = st.EnqueueJob(t.Context(), job, "test", "")
	if err != nil {
		t.Fatalf("EnqueueJob: %v", err)
	}
}

// queueHasPending reports a row still waiting to be claimed.
func queueHasPending(t *testing.T, state, name string) bool {
	t.Helper()

	st, err := sqlite.OpenExisting(state, name)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}

	defer func() { _ = st.Close() }()

	rows, err := st.ListTriggerQueue(t.Context(), 50)
	if err != nil {
		t.Fatalf("ListTriggerQueue: %v", err)
	}

	for _, row := range rows {
		if row.Status == "pending" {
			return true
		}
	}

	return false
}

// waitForDid blocks until the job has processed exactly these versions.
func waitForDid(t *testing.T, fixture *watchFixture, want ...string) {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)
	wanted := strings.Join(want, " ")

	for time.Now().Before(deadline) {
		if strings.Join(fixture.did(t), " ") == wanted {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("job processed %v, want %v", fixture.did(t), want)
}

// TestWebPollsTriggerResourcesByDefault is the whole point of the flag's
// default: one command both notices a new version and builds it, because
// "serving the UI" and "nothing is watching" was the surprise worth removing.
func TestWebPollsTriggerResourcesByDefault(t *testing.T) {
	t.Parallel()

	fixture := newWatchFixture(t, cursorFeed)
	fixture.items(t, 1)

	served := startWebFor(t, fixture.pipeline, "--interval", "200ms")
	defer served.stop(t)

	// The first poll is a cold start, which builds the newest version it
	// finds — so this alone proves the served process polled.
	waitForDid(t, fixture, "1")

	// And it keeps polling: a later arrival builds too.
	fixture.items(t, 2)
	waitForDid(t, fixture, "1", "2")
}

// SIGINT mid-deploy: a build of a job that did not say interruptible: true finishes rather than being cut off and re-run by the next start — and the daemon's half of that, handing the runner the signal's context, is a seam no package test reaches.
func TestWebShutdownWaitsForANonInterruptibleBuild(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	finished := filepath.Join(dir, "finished")

	path := writePipeline(t, dir, `
jobs:
- name: deploy
  plan:
  - task: apply
    inputs: []
    run: |
      touch `+started+`
      sleep 2
      touch `+finished+`
`)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)

	served.trigger(t, name, "deploy")
	waitForFile(t, started)

	served.interrupt(t)

	if !fileExists(finished) {
		t.Error("the deploy was cut off by the shutdown: a job that did not opt into interruptible: must be allowed to finish")
	}

	if got := queueStatuses(t, served.state, name); got != "deploy:succeeded" {
		t.Errorf("queue = %s, want the build finished and recorded: left running, the next start re-runs a deploy that already happened", got)
	}
}

// newWatchFixtureIn writes a fixture into a directory that may already hold
// another one, which is how pipelines actually sit next to each other — one
// daemon serving several is one repo folder, not three.
func newWatchFixtureIn(t *testing.T, dir, name string) *watchFixture {
	t.Helper()

	fixture := &watchFixture{
		dir:       dir,
		pipeline:  filepath.Join(dir, name+".yml"),
		feed:      filepath.Join(dir, name+"-feed.txt"),
		processed: filepath.Join(dir, name+"-processed.txt"),
		db:        filepath.Join(dir, "daemon.db"),
		name:      name,
		resources: []string{"items"},
	}

	body := strings.NewReplacer("FEED", fixture.feed, "PROCESSED", fixture.processed).Replace(cursorFeed)

	err := os.WriteFile(fixture.pipeline, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return fixture
}

// TestStatePathIsPerPipelineFile pins the DEFAULT the file-driven commands
// rest on. Keyed by directory, two pipelines in one folder would share a
// database by accident of layout rather than because anyone asked.
func TestStatePathIsPerPipelineFile(t *testing.T) {
	t.Parallel()

	first := string(cli.StatePath("/srv/pipelines/app.yml", ""))
	second := string(cli.StatePath("/srv/pipelines/infra.yml", ""))

	if first == second {
		t.Fatalf("app.yml and infra.yml share %q", first)
	}

	if filepath.Dir(first) != "/srv/pipelines/.steps" {
		t.Errorf("state moved out from under .steps/: %q", first)
	}

	// --db overrides both, which is the whole feature.
	if got := string(cli.StatePath("/srv/pipelines/app.yml", "/var/lib/steps.db")); got != "/var/lib/steps.db" {
		t.Errorf("--db was ignored: %q", got)
	}
}

// TestDaemonStatePathHasNoFileToDeriveFrom: a daemon is handed pipelines by
// name, so its database cannot be named after a YAML — and the read commands
// have to look in the same place or they answer about nothing.
func TestDaemonStatePathHasNoFileToDeriveFrom(t *testing.T) {
	t.Parallel()

	if got := string(cli.DaemonStatePath("")); got != cli.DefaultDaemonState {
		t.Errorf("the daemon's default state is %q, want %q", got, cli.DefaultDaemonState)
	}

	if got := string(cli.DaemonStatePath("/var/lib/steps.db")); got != "/var/lib/steps.db" {
		t.Errorf("--db was ignored: %q", got)
	}
}

// TestWebPollsEveryPipelineItServes is the multi-pipeline case the routing
// already implies, in the layout people actually use: both pipelines in ONE
// directory. Each gets its own state.db, its own poller, its own watch lock
// and its own store handle — so one pipeline's version change builds that
// pipeline's job, and not the other's.
func TestWebPollsEveryPipelineItServes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	first := newWatchFixtureIn(t, dir, "app")
	second := newWatchFixtureIn(t, dir, "infra")

	first.items(t, 1)
	second.items(t, 1)

	served := startWeb(t, "--db", filepath.Join(dir, "daemon.db"), "--interval", "200ms")
	defer served.stop(t)

	served.set(t, "app", first.pipeline)
	served.set(t, "infra", second.pipeline)

	waitForDid(t, first, "1")
	waitForDid(t, second, "1")

	first.items(t, 2)
	second.items(t, 2)

	waitForDid(t, first, "1", "2")
	waitForDid(t, second, "1", "2")
}

// TestWebRejectsANonPositiveInterval: a value that means "poll never" while
// the process reports itself as serving normally is a daemon that looks alive
// and notices nothing — the exact confusion this command polls by default to
// remove.
func TestWebRejectsANonPositiveInterval(t *testing.T) {
	t.Parallel()

	// Port 1 is unbindable as an ordinary user, so a regression fails in a
	// second instead of serving forever. Mutation testing is what made this
	// non-optional: with the guard weakened, --interval 0 was ACCEPTED and
	// this test blocked until the run's own timeout — one mutant stalled a
	// seven-hour run for an hour and forty minutes.
	err := stepsRun(t, []string{"web", "--listen", "127.0.0.1:1", "--interval", "0"})
	if err == nil {
		t.Fatal("--interval 0 was accepted; it silently disables polling")
	}

	if !strings.Contains(err.Error(), "--interval") {
		t.Errorf("error %q does not name the flag that is wrong", err)
	}
}

// TestWebRejectsDeliver: a daemon receives deliveries over HTTP, and a --deliver it parsed and never recorded would read as a delivery made.
func TestWebRejectsDeliver(t *testing.T) {
	t.Parallel()

	err := stepsRun(t, []string{"web", "--listen", "127.0.0.1:1", "--deliver", "push=push.http"})
	if err == nil || !strings.Contains(err.Error(), "--deliver") {
		t.Fatalf("err = %v, want --deliver refused", err)
	}
}

// readArgs names the pipeline a file-driven `steps run` recorded, for the read
// commands — which take a name and a database, because a pipeline set into a
// daemon has no file here to derive either from.
func readArgs(path string) []string {
	return []string{"-p", cli.PipelineName(path), "--db", string(cli.StatePath(path, ""))}
}

// contextLogKeys are the attributes events.LogHandler stamps from the context.
var contextLogKeys = []string{"pipeline", "revision", "run", "job", "step", "resource", "index", "kind"}

// TestDaemonLogLinesNameTheirPipeline: a daemon serving two pipelines logs
// each line with the pipeline, revision, and job/resource/run it concerns.
// Two pipelines are what make the attribution provable rather than
// coincidental — with one, every line naming it would be a guess that
// happened to be right.
func TestDaemonLogLinesNameTheirPipeline(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fixtures := []*watchFixture{newWatchFixtureIn(t, dir, "app"), newWatchFixtureIn(t, dir, "infra")}

	logs := captureStderr(t)
	state := filepath.Join(dir, "daemon.db")
	served := startWeb(t, "--db", state, "--interval", "200ms")
	served.state = state

	defer served.stopIfRunning(t)

	for _, fixture := range fixtures {
		fixture.items(t, 1)
		served.set(t, fixture.name, fixture.pipeline)
	}

	shas := map[string]string{}

	for _, fixture := range fixtures {
		waitForDid(t, fixture, "1")

		st := waitForStore(t, state, fixture.name)

		revision, found, err := st.CurrentRevision(t.Context())
		_ = st.Close()

		if err != nil || !found || revision.SHA == "" {
			t.Fatalf("%s: current revision %q found=%v err=%v", fixture.name, revision.SHA, found, err)
		}

		shas[fixture.name] = revision.SHA
	}

	for name := range shas {
		// The drain logs web.job.done after the task that wrote processed.txt returns.
		waitForLogLine(t, logs, "web.job.done", "pipeline", name)
	}

	served.stop(t)

	out := logs()

	for name, sha := range shas {
		assertDaemonLines(t, out, name, sha)
	}

	assertNoDuplicateKeys(t, out)
}

// The daemon's terminal is slog and nothing else: a step's bytes, its lifecycle lines and the daemon's own announcements are read from the store or the browser, never echoed. Asked for repeatedly and regressed repeatedly, hence the test.
func TestDaemonTerminalIsOnlySlog(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
  - task: speak
    inputs: []
    run: |
      echo stdout-marker
      echo stderr-marker >&2
`)
	name := cli.PipelineName(path)
	logs := captureStderr(t)

	stdout := captureStdout(t, func() {
		served := startWebFor(t, path, "--interval", "1h")
		defer served.stopIfRunning(t)

		served.trigger(t, name, "build")
		waitForLogLine(t, logs, "web.job.done", "pipeline", name)
		served.stop(t)
	})

	// The set client shares this process's stdout; its lines are the only ones allowed.
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		if line != "" && !strings.HasPrefix(line, "created: ") {
			t.Errorf("daemon wrote to stdout: %q", line)
		}
	}

	// Started on an empty database, the terminal is the only place the daemon can say how to give it work.
	if !strings.Contains(logs(), " web.no_pipelines ") {
		t.Errorf("an empty daemon did not say how to set a pipeline:\n%s", logs())
	}

	for line := range strings.SplitSeq(strings.TrimSpace(logs()), "\n") {
		if !slogLine.MatchString(line) {
			t.Errorf("daemon wrote a non-slog line to stderr: %q", line)
		}

		// A set, a green build and a stop by SIGINT, which is the one warning it earns: an operator reads any other WRN or ERR here as something to act on.
		if (strings.Contains(line, " WRN ") || strings.Contains(line, " ERR ")) && !strings.Contains(line, " signal.received ") {
			t.Errorf("a clean daemon life logged a problem: %q", line)
		}
	}
}

// The --db password warning is said while the flag is parsed, before any logger exists, and is the one daemon line that used to be bare stderr. --interval 0 stops the daemon before it dials, so no server is needed.
func TestDaemonPasswordWarningIsSlog(t *testing.T) {
	logs := captureStderr(t)

	// A fresh process's default logger, which an earlier test in this one has long since replaced.
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	err := stepsRun(t, []string{"web", "--interval", "0", "--db", "postgres://ops:s3cret@127.0.0.1:1/steps"})
	if err == nil || !strings.Contains(err.Error(), "--interval") {
		t.Fatalf("web = %v, want the --interval refusal", err)
	}

	if !strings.Contains(logs(), "--db carries a password") {
		t.Errorf("no warning about the password in --db:\n%s", logs())
	}

	for line := range strings.SplitSeq(strings.TrimSpace(logs()), "\n") {
		if !slogLine.MatchString(line) {
			t.Errorf("daemon wrote a non-slog line to stderr: %q", line)
		}

		if strings.Contains(line, "s3cret") {
			t.Errorf("the warning repeated the password: %q", line)
		}
	}
}

// slogLine is tint's uncolored layout: time, level, then the record.
var slogLine = regexp.MustCompile(`^[A-Z][a-z]{2} [ \d]\d \d\d:\d\d:\d\d\.\d{3} (DBG|INF|WRN|ERR) `)

// assertNoDuplicateKeys: a key the call site passed beats the context's, so
// no line says the same thing twice.
func assertNoDuplicateKeys(t *testing.T, out string) {
	t.Helper()

	for line := range strings.SplitSeq(out, "\n") {
		for _, key := range contextLogKeys {
			if strings.Count(" "+line, " "+key+"=") > 1 {
				t.Errorf("%s= appears twice: %s", key, line)
			}
		}
	}
}

// assertDaemonLines checks one pipeline's poll and build lines name it, its
// revision, and the resource/job/run they concern.
func assertDaemonLines(t *testing.T, out, name, sha string) {
	t.Helper()

	// A check with no run= is the poll's, not a get inside a build — which gets its pipeline from RunJob instead.
	checked := findLogLineWith(t, out, "resource.checked", func(line string) bool {
		return logField(line, "pipeline") == name && logField(line, "run") == ""
	})
	if logField(checked, "resource") != "items" || logField(checked, "revision") != sha {
		t.Errorf("%s: poll's resource.checked lacks resource=items revision=%s: %s", name, sha, checked)
	}

	done := findLogLineWith(t, out, "job.done", func(line string) bool { return logField(line, "pipeline") == name })
	if logField(done, "job") != "build" || logField(done, "run") == "" || logField(done, "revision") != sha {
		t.Errorf("%s: job.done lacks job=build, run= or revision=%s: %s", name, sha, done)
	}

	webDone := findLogLineWith(t, out, "web.job.done", func(line string) bool { return logField(line, "pipeline") == name })
	if logField(webDone, "revision") != sha {
		t.Errorf("%s: web.job.done lacks revision=%s: %s", name, sha, webDone)
	}

	// Identity first, ahead of what the call site said.
	run := findLogLineWith(t, out, "job.run", func(line string) bool { return logField(line, "pipeline") == name })
	if strings.Index(run, "pipeline=") > strings.Index(run, "steps=") {
		t.Errorf("%s: job.run puts its own attributes before pipeline=: %s", name, run)
	}
}

// findLogLineWith is findLogLine for the first line with this message that
// also satisfies match.
func findLogLineWith(t *testing.T, out, msg string, match func(string) bool) string {
	t.Helper()

	for line := range strings.SplitSeq(out, "\n") {
		if slices.Contains(strings.Fields(line), msg) && match(line) {
			return line
		}
	}

	t.Fatalf("no %q log line matched in: %s", msg, out)

	return ""
}

// waitForLogLine blocks until a line with this message carries key=value.
func waitForLogLine(t *testing.T, logs func() string, msg, key, value string) {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)

	for time.Now().Before(deadline) {
		for line := range strings.SplitSeq(logs(), "\n") {
			if slices.Contains(strings.Fields(line), msg) && logField(line, key) == value {
				return
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("no %s line with %s=%s: %s", msg, key, value, logs())
}

// A daemon launched as a background group on a terminal froze whole (state T) the first time anything in its group read that tty; both halves of the guard are checked through a real task.
func TestDaemonChildrenCannotStopIt(t *testing.T) {
	t.Parallel()

	signal.Reset(syscall.SIGTTIN, syscall.SIGTTOU)

	dir := t.TempDir()
	marker := filepath.Join(dir, "pgid")
	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
  - task: group
    inputs: []
    run: ps -o pgid= -p $$ > `+marker+`.tmp && mv `+marker+`.tmp `+marker+`
`)
	name := cli.PipelineName(path)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	if !signal.Ignored(syscall.SIGTTIN) || !signal.Ignored(syscall.SIGTTOU) {
		t.Error("steps web left SIGTTIN/SIGTTOU at their default, which stops it on a tty read or write from the background")
	}

	served.trigger(t, name, "build")
	waitForFile(t, marker)

	raw, err := os.ReadFile(marker) //nolint:gosec // a path this test made
	if err != nil {
		t.Fatal(err)
	}

	if pgid := strings.TrimSpace(string(raw)); pgid == "" || pgid == strconv.Itoa(syscall.Getpgrp()) {
		t.Errorf("a daemon task ran in group %q, the daemon's own: its tty read would stop the daemon", pgid)
	}
}

// The CLI agent is the daemon's other long-lived host child, and the one the work laptop runs for an hour at a time.
func TestDaemonCLIAgentCannotStopIt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker := filepath.Join(dir, "pgid")
	writeFakeClaude(t, "ps -o pgid= -p $$ > "+marker+".tmp && mv "+marker+".tmp "+marker+"\necho '"+cliInitEvent()+"'\necho '"+cliResultEvent("done", 1)+"'")
	path := writePipeline(t, dir, `
defaults:
  preflight:
    disabled: true

agents:
- name: responder
  source:
    model: "@claude/sonnet"

jobs:
- name: build
  plan:
  - agent: responder
    inputs: []
    messages: [Say done.]
`)
	name := cli.PipelineName(path)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	served.trigger(t, name, "build")
	waitForFile(t, marker)

	raw, err := os.ReadFile(marker) //nolint:gosec // a path this test made
	if err != nil {
		t.Fatal(err)
	}

	if pgid := strings.TrimSpace(string(raw)); pgid == "" || pgid == strconv.Itoa(syscall.Getpgrp()) {
		t.Errorf("a daemon's CLI agent ran in group %q, the daemon's own: its tty read would stop the daemon", pgid)
	}
}
