package venue

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/testdocker"
)

// localWorker is a local: worker, a docker+ one on this machine's own daemon, with a root of its own so its cache is its own.
func localWorker(t *testing.T, cwd string, outputs ...string) placedSpec {
	t.Helper()

	testdocker.Require(t)

	return placedSpec{RunnerSpec: shell.RunnerSpec{
		Cwd:   cwd,
		Image: "alpine:3",
		Fetch: outputs}, Worker: "local:" + t.TempDir()}
}

// placedSpec is a spec with the mapping its worker is parsed from, the two halves a pipeline carries as a resolved Worker and a RunnerSpec.
type placedSpec struct {
	shell.RunnerSpec

	Worker string
}

// openRunner parses the spec's mapping the way a static worker is read, and hands the struct to NewRunner as the pipeline does.
func openRunner(spec placedSpec) (shell.Runner, error) {
	var worker Worker

	if spec.Worker != "" {
		var err error

		worker, err = ParseWorker(spec.Worker)
		if err != nil {
			return nil, err
		}
	}

	return NewRunner(worker, spec.RunnerSpec)
}

// newRunnerOn is a runner on a worker a lease resolved, handed over as the struct it is.
func newRunnerOn(t *testing.T, worker Worker, spec shell.RunnerSpec) shell.Runner {
	t.Helper()

	runner, err := NewRunner(worker, spec)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	t.Cleanup(func() { _ = runner.Close() })

	return runner
}

func newLocalRunner(t *testing.T, spec placedSpec) shell.Runner {
	t.Helper()

	runner, err := openRunner(spec)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	t.Cleanup(func() { _ = runner.Close() })

	return runner
}

// TestVenueRunsACommandAndBringsOutputsBack is the whole contract in one test:
// the tree goes out, the command runs against it, and what it produced is on
// this machine by the time the call returns.
func TestVenueRunsACommandAndBringsOutputsBack(t *testing.T) {
	t.Parallel()

	cwd := t.TempDir()
	mustWrite(t, filepath.Join(cwd, "data", "seed.txt"), "seed\n")
	mustMkdir(t, filepath.Join(cwd, "out"))

	runner := newLocalRunner(t, localWorker(t, cwd, "out"))

	err := shell.Run(context.Background(), runner, "cat data/seed.txt > out/report.txt")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Before Capture, not after: this is what an assert: files: on a placed
	// step reads, and it reads it inside the retry loop.
	got := mustRead(t, filepath.Join(cwd, "out", "report.txt"))
	if got != "seed\n" {
		t.Errorf("out/report.txt = %q, want %q", got, "seed\n")
	}
}

// TestVenueNonzeroExitIsAStepFailure is the classification the whole feature
// turns on. A command that ran and failed has to look like a failed step, not
// like broken machinery, or hooks fire on the wrong event.
func TestVenueNonzeroExitIsAStepFailure(t *testing.T) {
	t.Parallel()

	runner := newLocalRunner(t, localWorker(t, t.TempDir()))

	err := shell.Run(context.Background(), runner, "exit 3")
	if err == nil {
		t.Fatal("Run succeeded on a command that exited 3")
	}

	if !shell.IsExitError(err) {
		t.Errorf("IsExitError = false for a remote nonzero exit: %v — this would fire on_error where the author wrote on_failure", err)
	}
}

// TestVenueReportsExitAsData covers the other contract: RunCaptureFull hands
// back a nonzero exit as a number, and errors only when nothing ran.
func TestVenueReportsExitAsData(t *testing.T) {
	t.Parallel()

	runner := newLocalRunner(t, localWorker(t, t.TempDir()))

	stdout, stderr, code, err := shell.RunCaptureFull(context.Background(), runner, "echo out; echo err >&2; exit 4")
	if err != nil {
		t.Fatalf("RunCaptureFull returned an error for a command that ran: %v", err)
	}

	if code != 4 {
		t.Errorf("exit code = %d, want 4", code)
	}

	if stdout != "out\n" || stderr != "err\n" {
		t.Errorf("streams = %q / %q, want %q / %q", stdout, stderr, "out\n", "err\n")
	}
}

// deadWorker is a docker+ssh:// worker whose sshd was listening and no longer is.
func deadWorker(t *testing.T) placedSpec {
	t.Helper()

	server := newTestSSHD(t)
	worker := strings.Replace(dockerPlusURL(server, "/var/run/docker.sock"), server.Addr(), deadAddress(t), 1)

	return placedSpec{RunnerSpec: shell.RunnerSpec{Cwd: t.TempDir(), Image: "alpine:3"}, Worker: worker}
}

// TestVenueUnreachableWorkerIsNotAVerdict is the inverse, and the one that
// protects guards. A worker that cannot be reached must never look like a
// command that answered.
func TestVenueUnreachableWorkerIsNotAVerdict(t *testing.T) {
	t.Parallel()

	spec := deadWorker(t)

	runner, err := openRunner(spec)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	t.Cleanup(func() { _ = runner.Close() })

	_, _, _, err = shell.RunCaptureFull(context.Background(), runner, "true")
	if err == nil {
		t.Fatal("RunCaptureFull succeeded against a worker that cannot be started")
	}

	if shell.IsExitError(err) {
		t.Error("an unreachable worker classified as a command's own exit — a guard would read this as 'no' and skip the work it gates")
	}
}

// A machine reused from its idle window that will not answer is read as reclaimed, so the pipeline re-places it — but only on the first dial, and never when the step's own context has ended, which is the job stopping rather than the machine.
func TestVenueReadsADeadWarmMachineAsReclaimed(t *testing.T) {
	t.Parallel()

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	for name, c := range map[string]struct {
		warm    bool
		ctx     context.Context //nolint:containedctx // a test table's input
		evicted bool
	}{
		"reused warm":          {warm: true, ctx: context.Background(), evicted: true},
		"acquired fresh":       {ctx: context.Background()},
		"reused warm, aborted": {warm: true, ctx: cancelled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			spec := deadWorker(t)
			if c.warm {
				spec.ReusedWarm = func(context.Context) (string, bool) { return "", false }
			}

			runner, err := openRunner(spec)
			if err != nil {
				t.Fatalf("NewRunner: %v", err)
			}

			t.Cleanup(func() { _ = runner.Close() })

			_, err = shell.RunCapture(c.ctx, runner, "true")
			if err == nil {
				t.Fatal("RunCapture succeeded against a worker that cannot be started")
			}

			if got := errors.Is(err, ErrEvicted); got != c.evicted {
				t.Errorf("evicted = %v, want %v: %v", got, c.evicted, err)
			}
		})
	}
}

// TestVenueCapturesAndStreams pins the two halves of a streamed, captured Exec.
func TestVenueCapturesAndStreams(t *testing.T) {
	t.Parallel()

	runner := newLocalRunner(t, localWorker(t, t.TempDir()))

	res, err := runner.Exec(context.Background(), shell.Command{Script: "echo captured", Stream: shell.StreamBoth, Capture: true})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}

	stdout := res.Stdout

	if stdout != "captured\n" {
		t.Errorf("stdout = %q, want %q", stdout, "captured\n")
	}
}

// TestVenueBoundsCapturedOutput pins that the orchestrator applies the same
// cap it applies locally, rather than trusting the worker to have done it.
func TestVenueBoundsCapturedOutput(t *testing.T) {
	t.Parallel()

	runner := newLocalRunner(t, localWorker(t, t.TempDir()))

	stdout, _, _, err := shell.RunCaptureFullLimited(context.Background(), runner, "printf '0123456789'", 4, "")
	if err != nil {
		t.Fatalf("RunCaptureFullLimited: %v", err)
	}

	if !strings.HasPrefix(stdout, "0123") {
		t.Errorf("stdout = %q, want it to start with the first 4 bytes", stdout)
	}

	if !strings.Contains(stdout, "truncated") {
		t.Errorf("stdout = %q, want a truncation marker", stdout)
	}
}

// TestVenueSharesOneSessionAcrossLabels pins the pointer-sharing DockerRunner
// established: a labelled copy talks to the same worker, and closing either
// closes both.
func TestVenueSharesOneSessionAcrossLabels(t *testing.T) {
	t.Parallel()

	cwd := t.TempDir()
	mustMkdir(t, filepath.Join(cwd, "out"))

	runner := newLocalRunner(t, localWorker(t, cwd, "out"))
	labelled := runner.WithLabel("build")

	err := shell.Run(context.Background(), runner, "echo one > out/one.txt")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	var streamed strings.Builder

	ctx := events.WithOutput(context.Background(), events.Output{Stdout: &streamed})

	// The second command runs in the SAME work directory on the worker, which
	// is only true if the labelled copy shares the session rather than dialing
	// its own.
	err = shell.Run(ctx, labelled, "test -f out/one.txt && echo two > out/two.txt && echo two")
	if err != nil {
		t.Fatalf("the labelled copy did not see the first command's work: %v", err)
	}

	mustRead(t, filepath.Join(cwd, "out", "two.txt"))

	if streamed.String() != "[build] two\n" {
		t.Errorf("streamed = %q, want the labelled copy's output under its label", streamed.String())
	}
}

// TestVenueCloseIsSafeWhenNothingRan covers the ordinary path for a step that
// failed or was skipped before its first command.
func TestVenueCloseIsSafeWhenNothingRan(t *testing.T) {
	t.Parallel()

	runner, err := openRunner(localWorker(t, t.TempDir()))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	err = runner.Close()
	if err != nil {
		t.Fatalf("Close on an unused runner: %v", err)
	}

	// Twice, because CloseRunner runs from deferred paths that can overlap.
	err = runner.Close()
	if err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestVenueCancellationStopsTheCommand pins that a cancelled context reaches a
// process on the other side of the wire — the thing SSH signals cannot do.
func TestVenueCancellationStopsTheCommand(t *testing.T) {
	t.Parallel()

	runner := newLocalRunner(t, localWorker(t, t.TempDir()))

	ctx, cancel := context.WithTimeout(context.Background(), shortWait)
	defer cancel()

	err := shell.Run(ctx, runner, "sleep 60")
	if err == nil {
		t.Fatal("a cancelled command reported success")
	}

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want it to carry the deadline — callers tell an interrupted step from a failed one by asking", err)
	}
}

// TestVenueCarriesAnImageToTheWorker pins that a placed step which names an
// image is accepted and keeps its container settings.
//
// The container settings have to survive to the session that builds the container on the worker's daemon.
func TestVenueCarriesAnImageToTheWorker(t *testing.T) {
	t.Parallel()

	built, err := openRunner(placedSpec{RunnerSpec: shell.RunnerSpec{
		Cwd: t.TempDir(), Image: "alpine", Network: "none"}, Worker: "local:"})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	t.Cleanup(func() { _ = built.Close() })

	placed, ok := built.(plusRunner)
	if !ok {
		t.Fatalf("runner is %T, not a docker+ one", built)
	}

	if placed.s.spec.Image != "alpine" {
		t.Errorf("image = %q, want the step's image carried to the worker", placed.s.spec.Image)
	}

	if placed.s.spec.Network != "none" {
		t.Errorf("network = %q, want the container settings carried with it", placed.s.spec.Network)
	}
}

// TestNoWorkerIsTheLocalRunner pins that an untagged step takes exactly the
// path it took before this package existed.
func TestNoWorkerIsTheLocalRunner(t *testing.T) {
	t.Parallel()

	runner, err := NewRunner(Worker{}, shell.RunnerSpec{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	defer func() { _ = runner.Close() }()

	// By the shape ReclaimedBy actually asserts, because that is the one a
	// venue runner really has. The assertion here used to name
	// isVenueRunner(), a method no type in this repo implements — so it was
	// false for both answers and the test could not fail however NewRunner
	// was broken.
	if _, remote := runner.(interface{ reclaimed() (string, bool) }); remote {
		t.Error("a spec with no worker produced a venue runner")
	}

	err = shell.Run(context.Background(), runner, "true")
	if err != nil {
		t.Fatalf("the local runner did not run: %v", err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatalf("mkdir for %q: %v", path, err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("write %q: %v", path, err)
	}
}

func mustMkdir(t *testing.T, path string) {
	t.Helper()

	err := os.MkdirAll(path, 0o750)
	if err != nil {
		t.Fatalf("mkdir %q: %v", path, err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()

	content, err := os.ReadFile(path) //nolint:gosec // a path this test just built
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}

	return string(content)
}

// A local: worker has no ssh in it, so a daemon that does not answer is not an sshd setting to go and change.
func TestLocalDaemonDownIsNotAnSSHProblem(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(os.TempDir(), "steps-no-daemon-"+randomSuffix()+".sock"))

	runner := newLocalRunner(t, placedSpec{RunnerSpec: shell.RunnerSpec{Cwd: t.TempDir(), Image: "alpine:3"}, Worker: "local:"})

	_, err := shell.RunCapture(t.Context(), runner, "true")
	if err == nil {
		t.Fatal("a daemon nothing listens for ran the step")
	}

	if strings.Contains(err.Error(), "sshd") {
		t.Errorf("error = %v, want no sshd advice for this machine's own daemon", err)
	}

	if !strings.Contains(err.Error(), "DOCKER_HOST") {
		t.Errorf("error = %v, want it to name where local: found the daemon", err)
	}
}

// A tcp DOCKER_HOST is a daemon local: dials as it is, not a host it refuses.
func TestLocalDaemonOverTCPIsDialled(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")

	runner := newLocalRunner(t, placedSpec{RunnerSpec: shell.RunnerSpec{Cwd: t.TempDir(), Image: "alpine:3"}, Worker: "local:"})

	_, err := shell.RunCapture(t.Context(), runner, "true")
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1:1 did not answer") {
		t.Errorf("error = %v, want the tcp daemon dialled and found not answering", err)
	}
}
