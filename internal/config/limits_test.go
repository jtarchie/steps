package config

import (
	"strconv"
	"testing"
)

// pids: alone is a limit block that does something — raising or removing the default cap — so it loads.
func TestPidsAloneIsALimit(t *testing.T) {
	t.Parallel()

	for _, pids := range []int64{-1, 8192} {
		cfg := loadOK(t, `
tasks:
  - name: work
    image: alpine:3
    container_limits: {pids: `+strconv.FormatInt(pids, 10)+`}
    run: "true"
jobs:
  - name: build
    plan:
      - task: work
`)

		if got := cfg.Tasks[0].Limits.PidsLimit(); got != pids {
			t.Errorf("PidsLimit = %d, want %d", got, pids)
		}
	}
}

// An operator's default reaches an agent no step names (a sub-agent, a judge) through its entry, and only one that runs in an image: a host agent has no container to cap, and an entry's own field stands.
func TestDefaultContainerLimitsFillAgentEntriesWithAContainer(t *testing.T) {
	t.Parallel()

	cfg := loadOK(t, `
agents:
  - name: boxed
    source: {model: openrouter/x/y}
    image: alpine:3
    container_limits: {memory: 1024}
  - name: host
    source: {model: openrouter/x/y}
jobs:
  - name: build
    plan:
      - task: t
        run: "true"
`)

	cfg.DefaultContainerLimits(ContainerLimits{CPU: 512, Memory: 4096})

	boxed, _ := cfg.FindAgent("boxed")
	if got := boxed.Limits; got == nil || got.CPU != 512 || got.Memory != 1024 {
		t.Errorf("boxed agent limits = %+v, want cpu 512 from the default and its own memory 1024", got)
	}

	host, _ := cfg.FindAgent("host")
	if host.Limits != nil {
		t.Errorf("host agent limits = %+v, want none: it has no container", host.Limits)
	}
}
