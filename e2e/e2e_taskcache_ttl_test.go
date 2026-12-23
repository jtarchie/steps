package e2e

// caches: ttl: a cache unused for longer than its ttl starts the next step cold, as Concourse v8.3's does.

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/testsshd"
)

// pastShortTTL outlasts the 1s ttl with margin for a loaded machine, whose clock (the worker's or docker's) judges it to the second.
const pastShortTTL = 2500 * time.Millisecond

// ttlPipeline counts runs in two caches, one expiring after a second and one after an hour, and reports "<short> <long>" per run.
func ttlPipeline(t *testing.T, dir, report, placement string) string {
	t.Helper()

	return writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: build
  plan:
  - task: compile
    %[2]s
    volatile: true
    caches:
    - path: .short
      ttl: 1s
    - path: .long
      ttl: 1h
    outputs: [out]
    run: |
      for c in .short .long; do
        n=$(cat $c/runs 2>/dev/null || echo 0)
        echo $((n + 1)) > $c/runs
      done
      echo "$(cat .short/runs) $(cat .long/runs)" > out/runs
  - task: publish
    volatile: true
    inputs: [out]
    run: cat out/runs >> %[1]s
`, report, placement))
}

func runTwiceAcrossTheTTL(t *testing.T, path string, args ...string) {
	t.Helper()

	run := append([]string{"run", path, "--workspace-root", wsRoot(path), "--force"}, args...)

	mustRun(t, run...)
	time.Sleep(pastShortTTL)
	mustRun(t, run...)
}

const wantExpiredShortWarmLong = "1 1\n1 2\n"

// TestEndToEndTaskCacheExpiresPastItsTTL: under the workspace root, the cache unused past its ttl starts cold and the one within it stays warm.
func TestEndToEndTaskCacheExpiresPastItsTTL(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	report := filepath.Join(dir, "runs.txt")
	path := ttlPipeline(t, dir, report, "")

	runTwiceAcrossTheTTL(t, path)

	if got := readFileString(t, report); got != wantExpiredShortWarmLong {
		t.Errorf("runs reported %q, want the 1s cache cold and the 1h cache warm on the second run (%q)", got, wantExpiredShortWarmLong)
	}
}

// TestEndToEndSSHWorkerTaskCacheExpiresPastItsTTL: an ssh:// worker keeps the last use beside the cache and judges it there.
func TestEndToEndSSHWorkerTaskCacheExpiresPastItsTTL(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	report := filepath.Join(dir, "runs.txt")
	worker := testsshd.New(t).URL
	path := ttlPipeline(t, dir, report, "tags: [box]")

	runTwiceAcrossTheTTL(t, path, "--worker", "box="+worker)

	if got := readFileString(t, report); got != wantExpiredShortWarmLong {
		t.Errorf("runs reported %q, want the 1s cache cold and the 1h cache warm on the second run (%q)", got, wantExpiredShortWarmLong)
	}
}

// TestEndToEndPlacedTaskCacheExpiresPastItsTTL: a docker worker's cache volume is emptied when its last use is past the ttl.
func TestEndToEndPlacedTaskCacheExpiresPastItsTTL(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)
	t.Cleanup(func() { removeTaskCacheVolumes(t) })

	dir := t.TempDir()
	report := filepath.Join(dir, "runs.txt")
	path := ttlPipeline(t, dir, report, "tags: [box]\n    image: "+dockerE2EImage)

	runTwiceAcrossTheTTL(t, path, "--worker", "box=local:")

	if got := readFileString(t, report); got != wantExpiredShortWarmLong {
		t.Errorf("runs reported %q, want the 1s cache cold and the 1h cache warm on the second run (%q)", got, wantExpiredShortWarmLong)
	}
}

// TestEndToEndAgentCacheExpiresPastItsTTL crosses the agent's own seam: it builds its runner and attaches its caches itself, so it must carry the ttl too.
func TestEndToEndAgentCacheExpiresPastItsTTL(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	report := filepath.Join(dir, "runs.txt")
	count := `for c in .short .long; do n=$(cat $c/runs 2>/dev/null || echo 0); echo $((n + 1)) > $c/runs; done; echo "$(cat .short/runs) $(cat .long/runs)" >> ` + report

	run := []turn{callsTool("run_shell", map[string]any{"command": count}), says("done")}
	fake := newFakeLLM(t, append(run, run...)...)

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

agents:
- name: builder
  source:
    endpoint: %[1]s/v1/
    model: test-model
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools: [run_shell]
  caches:
  - path: .short
    ttl: 1s
  - path: .long
    ttl: 1h

jobs:
- name: build
  plan:
  - agent: builder
    volatile: true
    messages:
      - Build it.
`, fake.URL))

	runTwiceAcrossTheTTL(t, path)

	if got := readFileString(t, report); got != wantExpiredShortWarmLong {
		t.Errorf("runs reported %q, want the 1s cache cold and the 1h cache warm on the second run (%q)", got, wantExpiredShortWarmLong)
	}
}

// TestEndToEndPlacedAgentCacheExpiresPastItsTTL: a placed agent builds its own runner spec, which must carry the ttl to the worker's docker.
func TestEndToEndPlacedAgentCacheExpiresPastItsTTL(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)
	t.Cleanup(func() { removeTaskCacheVolumes(t) })

	dir := t.TempDir()
	report := filepath.Join(dir, "runs.txt")
	count := `for c in .short .long; do n=$(cat $c/runs 2>/dev/null || echo 0); echo $((n + 1)) > $c/runs; done; echo "$(cat .short/runs) $(cat .long/runs)" > out/runs`
	run := []turn{callsTool("run_shell", map[string]any{"command": count}), says("done")}
	fake := newFakeLLM(t, append(run, run...)...)

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

agents:
- name: builder
  image: %[2]s
  source:
    endpoint: %[1]s/v1/
    model: test-model
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools: [run_shell]
  caches:
  - path: .short
    ttl: 1s
  - path: .long
    ttl: 1h

jobs:
- name: build
  plan:
  - agent: builder
    tags: [box]
    volatile: true
    outputs: [out]
    messages:
      - Build it.
  - task: publish
    volatile: true
    inputs: [out]
    run: cat out/runs >> %[3]s
`, fake.URL, dockerE2EImage, report))

	runTwiceAcrossTheTTL(t, path, "--worker", "box=local:")

	if got := readFileString(t, report); got != wantExpiredShortWarmLong {
		t.Errorf("runs reported %q, want the 1s cache cold and the 1h cache warm on the second run (%q)", got, wantExpiredShortWarmLong)
	}
}
