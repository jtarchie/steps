package e2e

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
)

// What the operator sets in the daemon's config file stands in for a timeout the pipeline left out, for task, get and put alike, and a pipeline's own timeout: still wins.
func TestOperatorStepTimeoutsBindWhatThePipelineLeftOpen(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	config := filepath.Join(dir, "steps.yml")
	writeConfigFile(t, config, `
web:
  default-task-timeout: 1s
  default-get-timeout: 1s
  default-put-timeout: 1s
`)

	path := writePipeline(t, dir, `
resource_types:
- name: slow
  config:
    check: echo '[{"ref":"1"}]'
    in: sleep 3
    out: sleep 3; echo '{"ref":"2"}'
resources:
- name: r
  type: slow
  source: {}
jobs:
- name: task-silent
  plan:
  - task: t
    inputs: []
    run: sleep 3
- name: task-entry
  plan:
  - task: slow
- name: task-own
  plan:
  - task: t
    inputs: []
    timeout: 1m
    run: sleep 3
- name: get-silent
  plan:
  - get: r
- name: get-own
  plan:
  - get: r
    timeout: 1m
- name: put-silent
  plan:
  - put: r
- name: put-own
  plan:
  - put: r
    timeout: 1m
tasks:
- name: slow
  timeout: 1m
  run: sleep 3
`)
	name := cli.PipelineName(path)

	served := startWebFor(t, path, "--interval", "1h", "--config", config)
	defer served.stopIfRunning(t)

	jobs := []string{"task-silent", "task-entry", "task-own", "get-silent", "get-own", "put-silent", "put-own"}
	for _, job := range jobs {
		served.trigger(t, name, job)
	}

	want := "task-silent:failed task-entry:succeeded task-own:succeeded get-silent:failed get-own:succeeded put-silent:failed put-own:succeeded"
	if got := waitForQueueStatuses(t, served.state, name, want); got != want {
		t.Errorf("queue = %q\nwant    %q: a silent step must take the operator's timeout, and a pipeline's own (on the step or its tasks: entry) must beat it", got, want)
	}
}

// The operator's agent timeout replaces the 30-minute fallback for an agent step that names none, and a step's own timeout: still wins.
func TestOperatorAgentTimeoutReplacesTheBuiltInFallback(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	silent := newFakeLLM(t, callsTool("run_shell", map[string]any{"command": "sleep 3"}))
	own := newFakeLLM(t, callsTool("run_shell", map[string]any{"command": "sleep 3"}), says("done"))

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  preflight:
    disabled: true
agents:
- name: silent
  source: {endpoint: %s/v1/, model: test-model, api_key_env: STEPS_TEST_AGENT_API_KEY}
  tools: [run_shell]
- name: own
  source: {endpoint: %s/v1/, model: test-model, api_key_env: STEPS_TEST_AGENT_API_KEY}
  tools: [run_shell]
jobs:
- name: silent
  plan:
  - agent: silent
    inputs: []
    attempts: 1
    messages: [go]
- name: own
  plan:
  - agent: own
    inputs: []
    timeout: 1m
    messages: [go]
`, silent.URL, own.URL))
	name := cli.PipelineName(path)

	served := startWebFor(t, path, "--interval", "1h", "--default-agent-timeout", "1s")
	defer served.stopIfRunning(t)

	served.trigger(t, name, "silent")
	served.trigger(t, name, "own")

	want := "silent:failed own:succeeded"
	if got := waitForQueueStatuses(t, served.state, name, want); got != want {
		t.Errorf("queue = %q, want %q: an agent naming no timeout must take the operator's, and a step's own must beat it", got, want)
	}
}

// The operator's token ceiling caps an agent that names no budget and one that names a higher one, a lower one stands, and the transcript says when the operator's number is the one in force.
func TestOperatorAgentBudgetIsACeiling(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	spend := func() *fakeLLM {
		return newFakeLLM(t,
			callsTool("run_shell", map[string]any{"command": "true"}).spending(60),
			callsTool("run_shell", map[string]any{"command": "true"}).spending(60),
			says("done").spending(60),
		).mayStopEarly() // the budget is the subject: an uncapped agent would run the whole script
	}

	unset, higher, lower := spend(), spend(), spend()

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  preflight:
    disabled: true
agents:
- name: unset
  source: {endpoint: %s/v1/, model: test-model, api_key_env: STEPS_TEST_AGENT_API_KEY}
  tools: [run_shell]
- name: higher
  source: {endpoint: %s/v1/, model: test-model, api_key_env: STEPS_TEST_AGENT_API_KEY}
  tools: [run_shell]
  budget: {tokens: 100000}
- name: lower
  source: {endpoint: %s/v1/, model: test-model, api_key_env: STEPS_TEST_AGENT_API_KEY}
  tools: [run_shell]
  budget: {tokens: 50}
jobs:
- name: unset
  plan: [{agent: unset, inputs: [], messages: [go]}]
- name: higher
  plan: [{agent: higher, inputs: [], messages: [go]}]
- name: lower
  plan: [{agent: lower, inputs: [], messages: [go]}]
`, unset.URL, higher.URL, lower.URL))
	name := cli.PipelineName(path)

	served := startWebFor(t, path, "--interval", "1h", "--max-agent-tokens", "100")
	defer served.stopIfRunning(t)

	for _, job := range []string{"unset", "higher", "lower"} {
		served.trigger(t, name, job)
	}

	want := "unset:failed higher:failed lower:failed"
	if got := waitForQueueStatuses(t, served.state, name, want); got != want {
		t.Fatalf("queue = %q, want %q: every agent must stop at its budget", got, want)
	}

	// 60 a turn: the ceiling of 100 lets one turn through and stops the second; the pipeline's own 50 stops the first.
	for agent, want := range map[string]int{"unset": 2, "higher": 2, "lower": 1} {
		fake := map[string]*fakeLLM{"unset": unset, "higher": higher, "lower": lower}[agent]
		if got := fake.requestCount(); got != want {
			t.Errorf("%s: provider requests = %d, want %d", agent, got, want)
		}
	}

	for job, want := range map[string]string{"unset": "the pipeline set none", "higher": "the pipeline asked for 100000", "lower": ""} {
		note := operatorBudgetNote(t, served.state, name, job)
		if want == "" && note != "" {
			t.Errorf("%s: the pipeline's own lower budget stood, yet the transcript says %q", job, note)
		}

		if want != "" && !strings.Contains(note, want) {
			t.Errorf("%s: transcript note = %q, want it to name the operator's ceiling and say %q", job, note, want)
		}
	}
}

// operatorBudgetNote is the job's newest run's note about the operator's ceiling, or "".
func operatorBudgetNote(t *testing.T, state, name, job string) string {
	t.Helper()

	runs := listRuns(t, state, name, job)
	if len(runs) == 0 {
		t.Fatalf("%s: no run", job)
	}

	for _, event := range runEvents(t, state, name, runs[0].ID) {
		if strings.Contains(event.Text, "max-agent-tokens") {
			return event.Text
		}
	}

	return ""
}

// The daemon's default limits reach a task container field by field (a pipeline's own memory: stands beside the default pids and cpu) and an agent's container, read from inside each, where the kernel enforces them.
func TestOperatorDefaultLimitsReachTaskAndAgentContainers(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	requireDockerE2E(t)

	dir := t.TempDir()
	report := func(name string) string { return filepath.Join(dir, name+".txt") }
	read := "cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/pids.max /sys/fs/cgroup/cpu.weight"

	agent := newFakeLLM(t, callsTool("run_shell", map[string]any{"command": read}), says("done"))

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  preflight:
    disabled: true
agents:
- name: reader
  source: {endpoint: %s/v1/, model: test-model, api_key_env: STEPS_TEST_AGENT_API_KEY}
  image: %s
  tools: [run_shell]
jobs:
- name: build
  plan:
  - task: silent
    image: %[2]s
    outputs: [out]
    run: %[3]s > out/r.txt 2>&1 || echo v1 > out/r.txt
  - task: publish-silent
    inputs: [out]
    run: cp out/r.txt %[4]s
  - task: own
    image: %[2]s
    container_limits: {memory: 134217728}
    outputs: [out]
    run: %[3]s > out/r.txt 2>&1 || echo v1 > out/r.txt
  - task: publish-own
    inputs: [out]
    run: cp out/r.txt %[5]s
  - agent: reader
    inputs: []
    messages: [read]
`, agent.URL, dockerE2EImage, read, report("silent"), report("own")))
	name := cli.PipelineName(path)

	served := startWebFor(t, path, "--interval", "1h",
		"--default-task-memory-limit", "67108864", "--default-task-pids-limit", "300", "--default-task-cpu-limit", "512")
	defer served.stopIfRunning(t)

	served.trigger(t, name, "build")
	waitForQueueSuccess(t, served.state, name, 1)

	silent := strings.Fields(readFileString(t, report("silent")))
	if len(silent) > 0 && silent[0] == "v1" {
		t.Skip("the daemon's cgroups are v1, where these files are elsewhere")
	}

	// cpu.weight 100 is a container with docker's default 1024 shares; 512 maps below it.
	for label, got := range map[string][]string{"silent": silent, "own": strings.Fields(readFileString(t, report("own")))} {
		want := map[string]string{"silent": "67108864", "own": "134217728"}[label]
		if len(got) != 3 || got[0] != want || got[1] != "300" || got[2] == "100" {
			t.Errorf("%s: memory.max, pids.max, cpu.weight = %v, want [%s 300 <below 100>]", label, got, want)
		}
	}

	if raw := agent.request(2).Raw; !strings.Contains(raw, "67108864") || !strings.Contains(raw, "300") {
		t.Errorf("the agent's container did not take the default limits; its tool result read:\n%s", raw)
	}
}

// A ceiling the agent's budget: never asked for is not the author's word on what one cell costs, so an across: block does not reserve it per cell: reserving the daemon's 100000 against the block's 700 would run its cells one at a time.
func TestOperatorBudgetCeilingIsNotAnAcrossReservation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	var (
		mu                 sync.Mutex
		inFlight, overlaps int
		met                = make(chan struct{})
	)

	fake := newRoutedFakeLLM(t, func(capturedRequest) turn {
		mu.Lock()
		inFlight++
		if inFlight == 2 {
			overlaps++
			close(met)
		}
		mu.Unlock()

		select {
		case <-met:
		case <-time.After(5 * time.Second):
		}

		mu.Lock()
		inFlight--
		mu.Unlock()

		return says("reviewed").spending(10)
	})

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  preflight:
    disabled: true
agents:
- name: reviewer
  source: {endpoint: %s/v1/, model: test-model, api_key_env: STEPS_TEST_AGENT_API_KEY}
jobs:
- name: fan
  plan:
  - across:
    - var: item
      values: [a, b]
    max_in_flight: 2
    budget:
      tokens: 700
    agent: reviewer
    inputs: []
    messages: ["\"Review {{ .vars.item }}\""]
`, fake.URL))
	name := cli.PipelineName(path)

	served := startWebFor(t, path, "--interval", "1h", "--max-agent-tokens", "100000")
	defer served.stopIfRunning(t)

	served.trigger(t, name, "fan")
	waitForQueueSuccess(t, served.state, name, 1)

	mu.Lock()
	defer mu.Unlock()

	if overlaps != 1 {
		t.Error("the two cells never ran at once: the block reserved the daemon's ceiling per cell")
	}
}

// A host task has no container to cap, and a timeout is outside the cache key, so turning the operator's limits and timeouts on re-runs nothing a daemon without them already ran.
func TestOperatorDefaultsReRunNothingOnTheHost(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	log := filepath.Join(dir, "log")

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
  - task: stamp
    inputs: []
    run: echo ran >> `+log+`
`)
	name := cli.PipelineName(path)

	served := startWebFor(t, path, "--interval", "1h")
	state := served.state
	served.trigger(t, name, "build")
	waitForQueueSuccess(t, state, name, 1)
	served.stop(t)

	served = startWeb(t, "--db", state, "--interval", "1h", "--default-task-memory-limit", "67108864", "--default-task-timeout", "1h")
	defer served.stop(t)

	served.trigger(t, name, "build")
	waitForQueueSuccess(t, state, name, 2)

	if got := strings.Count(readFileString(t, log), "ran"); got != 1 {
		t.Errorf("the task ran %d times, want 1: turning the operator's defaults on re-ran a host task", got)
	}
}

// A negative default reads as a limit and is none, so the daemon refuses to start on one.
func TestOperatorDefaultsRefuseANegative(t *testing.T) {
	t.Parallel()

	err := stepsRun(t, []string{"web", "--db", filepath.Join(t.TempDir(), "d.db"), "--listen", "127.0.0.1:1", "--default-task-timeout=-1s"})
	if err == nil || !strings.Contains(err.Error(), "--default-task-timeout must not be negative") {
		t.Errorf("err = %v, want a refusal naming --default-task-timeout", err)
	}
}
