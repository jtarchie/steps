package testdocker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The marker is the seam to tools/stamp: a process whose docker tests skip for want of a daemon must leave it, or the stamp vouches for a docker tier that never ran without a word. A child process, because the probe is memoized once per process.
func TestASkippingProcessLeavesTheMarker(t *testing.T) {
	if os.Getenv("TESTDOCKER_CHILD") == "1" {
		Require(t)

		return
	}

	t.Parallel()

	marker := filepath.Join(t.TempDir(), "marker")

	//nolint:gosec // this test binary, re-run on one of its own tests
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestASkippingProcessLeavesTheMarker$", "-test.v")
	child.Env = append(os.Environ(), "TESTDOCKER_CHILD=1", "DOCKER_HOST=unix:///nonexistent.sock", remoteDaemonEnv+"=", unreachableMarkerEnv+"="+marker)

	out, err := child.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- SKIP") {
		t.Fatalf("the child should skip for want of a daemon: %v\n%s", err, out)
	}

	reason, err := os.ReadFile(marker) //nolint:gosec // a path under this test's own temp dir
	if err != nil || strings.TrimSpace(string(reason)) == "" {
		t.Fatalf("a process that skipped its docker tests left no marker saying why: %q, %v", reason, err)
	}
}

// TestARemoteDaemonOutOfReachFailsTheTest: with STEPS_TEST_DOCKER_SSH set, a daemon that does not answer is a dead tunnel, and every docker test skipping would pass the run. A child process, because the probe is memoized once per process.
func TestARemoteDaemonOutOfReachFailsTheTest(t *testing.T) {
	if os.Getenv("TESTDOCKER_CHILD") == "1" {
		Require(t)

		return
	}

	t.Parallel()

	//nolint:gosec // this test binary, re-run on one of its own tests
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestARemoteDaemonOutOfReachFailsTheTest$", "-test.v")
	child.Env = append(os.Environ(), "TESTDOCKER_CHILD=1", "DOCKER_HOST=unix:///nonexistent.sock", remoteDaemonEnv+"=remote.test", unreachableMarkerEnv+"=")

	out, err := child.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "--- FAIL") || !strings.Contains(string(out), remoteDaemonEnv) {
		t.Fatalf("the child should fail, naming %s, for want of the remote daemon: %v\n%s", remoteDaemonEnv, err, out)
	}
}

// Every skip in this package goes through skipOrFail, so none is silent and none passes a run that must exercise docker; the pull sites cannot be reached here without a daemon, so their routing is held by source.
func TestEverySkipGoesThroughSkipOrFail(t *testing.T) {
	t.Parallel()

	allowed := map[string]int{"testdocker.go": 1, "loopback.go": 1}
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 4 {
		t.Fatalf("globbed %v, %v: the scan has stopped seeing the package", files, err)
	}

	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}

		src, err := os.ReadFile(file) //nolint:gosec // this package's own source
		if err != nil {
			t.Fatal(err)
		}

		if got := strings.Count(string(src), "t.Skip"); got != allowed[file] {
			t.Errorf("%s calls t.Skip %d times, want %d: route a skip through skipOrFail, which leaves the marker and fails under %s", file, got, allowed[file], remoteDaemonEnv)
		}
	}
}

// An image a reachable daemon cannot pull skips the test exactly as no daemon does, so it must leave the same trace: the marker always, and a failure where STEPS_TEST_DOCKER_SSH says the docker tier has to run. A child process, because a skip or a fatal ends the test that takes it.
func TestAPullThatFailsIsNotASilentSkip(t *testing.T) {
	if os.Getenv("TESTDOCKER_CHILD") == "1" {
		skipOrFail(t, "cannot pull example.test/image: refused")

		return
	}

	t.Parallel()

	for _, tc := range []struct {
		remote, want string
		fails        bool
	}{
		{remote: "", want: "--- SKIP", fails: false},
		{remote: "remote.test", want: "--- FAIL", fails: true},
	} {
		marker := filepath.Join(t.TempDir(), "marker")

		//nolint:gosec // this test binary, re-run on one of its own tests
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAPullThatFailsIsNotASilentSkip$", "-test.v")
		child.Env = append(os.Environ(), "TESTDOCKER_CHILD=1", remoteDaemonEnv+"="+tc.remote, unreachableMarkerEnv+"="+marker)

		out, err := child.CombinedOutput()
		if (err != nil) != tc.fails || !strings.Contains(string(out), tc.want) {
			t.Errorf("with %s=%q the child should print %s: %v\n%s", remoteDaemonEnv, tc.remote, tc.want, err, out)
		}

		reason, err := os.ReadFile(marker) //nolint:gosec // a path under this test's own temp dir
		if err != nil || !strings.Contains(string(reason), "cannot pull example.test/image") {
			t.Errorf("with %s=%q a failed pull left no marker naming it: %q, %v", remoteDaemonEnv, tc.remote, reason, err)
		}
	}
}
