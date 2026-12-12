package e2e

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A step's container is capped on processes whether or not it asks, and a memory limit is not stretched by swap: read from inside each container, where the kernel enforces it.
func TestContainersCarryAPidsLimitAndNoSwapBeyondMemory(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	requireDockerE2E(t)

	dir := t.TempDir()
	report := func(name string) string { return filepath.Join(dir, name+".txt") }

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
  - task: default
    image: `+dockerE2EImage+`
    outputs: [out]
    run: cat /sys/fs/cgroup/pids.max > out/r.txt 2>&1 || echo v1 > out/r.txt
  - task: publish-default
    inputs: [out]
    run: cp out/r.txt `+report("default")+`

  - task: capped
    image: `+dockerE2EImage+`
    container_limits: {pids: 512, memory: 67108864}
    outputs: [out]
    run: |
      cat /sys/fs/cgroup/pids.max > out/r.txt 2>&1 || echo v1 > out/r.txt
      cat /sys/fs/cgroup/memory.swap.max >> out/r.txt 2>&1 || echo v1 >> out/r.txt
  - task: publish-capped
    inputs: [out]
    run: cp out/r.txt `+report("capped")+`

  - task: unlimited
    image: `+dockerE2EImage+`
    container_limits: {pids: -1}
    outputs: [out]
    run: cat /sys/fs/cgroup/pids.max > out/r.txt 2>&1 || echo v1 > out/r.txt
  - task: publish-unlimited
    inputs: [out]
    run: cp out/r.txt `+report("unlimited")+`
`)

	mustRun(t, path)

	got := map[string]string{}
	for _, name := range []string{"default", "capped", "unlimited"} {
		got[name] = strings.Fields(readFileString(t, report(name)))[0]
	}

	if got["default"] == "v1" {
		t.Skip("the daemon's cgroups are v1, where these files are elsewhere")
	}

	for name, want := range map[string]string{"default": "4096", "capped": "512"} {
		if got[name] != want {
			t.Errorf("%s: pids.max = %q, want %q", name, got[name], want)
		}
	}

	// -1 removes steps' cap, not the host's: under systemd an unlimited container still reads the daemon's own ceiling (DefaultTasksMax, 13660 on the box this was measured on), so "max" is only one of the right answers.
	ceiling, err := strconv.Atoi(got["unlimited"])
	if got["unlimited"] != "max" && (err != nil || ceiling <= 4096) {
		t.Errorf("unlimited: pids.max = %q, want max or the host's own ceiling above the 4096 default", got["unlimited"])
	}

	if swap := strings.Fields(readFileString(t, report("capped"))); len(swap) < 2 || swap[1] != "0" {
		t.Errorf("capped: memory.swap.max = %v, want 0 — a memory limit must not be stretched by swap", swap)
	}
}
