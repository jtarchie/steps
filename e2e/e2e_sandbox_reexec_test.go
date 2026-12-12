package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// noReentryEnv, set, makes a TestMain that was re-executed as anything but the sandbox helper exit at once, so a broken dispatch fails this test instead of fork-bombing the machine.
const noReentryEnv = "STEPS_E2E_NO_REENTRY"

// The seam a linux fence crosses, runnable everywhere: this binary re-executed as the helper must serve it, never reach m.Run.
func TestThisBinaryServesTheSandboxHelper(t *testing.T) {
	t.Parallel()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, self, "__sandbox", "--", "true") //nolint:gosec // this test binary, by design
	cmd.Env = append(os.Environ(), noReentryEnv+"=1")

	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil || strings.Contains(string(out), "refusing to rerun the suite") {
		t.Fatalf("re-executed as the helper, this binary did not serve it: %v\n%s", err, out)
	}

	if runtime.GOOS == "darwin" && !strings.Contains(string(out), "the re-exec helper is linux's") {
		t.Errorf("want the helper's own answer on darwin, got %v\n%s", err, out)
	}
}

// The incident's shape: a block's when: guard has nowhere of its own to run, so it runs in the host sandbox by default, which on linux re-executes this test binary as the helper. The guard is true only when the fence refused its outside write, and the gated task counts how often it ran.
func TestADefaultFencedGuardRunsOnceInThisBinary(t *testing.T) {
	t.Setenv(noReentryEnv, "1")

	dir := t.TempDir()
	outside := outsideDir(t)
	counter := filepath.Join(outside, "counter")

	path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: build
  plan:
  - do:
    - task: gated
      run: echo ran >> %[1]s
    when: |
      if touch %[2]s/escaped 2>/dev/null; then exit 1; fi
`, counter, outside))

	err := stepsRun(t, []string{"run", path, "--job", "build"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	_, err = os.Stat(filepath.Join(outside, "escaped"))
	if err == nil && runtime.GOOS != "darwin" {
		t.Skip("the guard ran unfenced: no OS sandbox on this machine")
	}

	if err == nil {
		t.Fatal("the guard ran unfenced on darwin, which always has seatbelt")
	}

	got, err := os.ReadFile(counter) //nolint:gosec // a file in this test's own temp dir
	if err != nil {
		t.Fatalf("the gated task never ran, so the fenced guard did not answer: %v", err)
	}

	if runs := strings.Count(string(got), "ran"); runs != 1 {
		t.Errorf("the gated task ran %d times, want 1", runs)
	}
}
