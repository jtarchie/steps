package e2e

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// An agent step that spends its timeout inside one tool call fails on the model request it makes next, and that error blamed the model (#431). It names the tool and how long it ran.
func TestEndToEndATimedOutAgentSaysWhatItWaitedOn(t *testing.T) {
	t.Parallel()

	fake := newFakeLLM(t,
		callsTool("probe", map[string]any{}),
		says("unreached"),
	)
	fake.mayStopEarly()

	path := writePipeline(t, t.TempDir(), fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

agents:
- name: auditor
  source:
    endpoint: %s/v1/
    model: test-model
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools:
  - name: probe
    description: Probe the app.
    run: sleep 30

jobs:
- name: audit
  plan:
  - agent: auditor
    timeout: 2s
    messages:
      - Audit the app.
`, fake.URL))

	err := stepsRun(t, []string{"run", path})
	if err == nil {
		t.Fatal("a step that outran its timeout passed")
	}

	if !strings.Contains(err.Error(), "probe ran ") || !strings.Contains(err.Error(), "of the step's 2s timeout") {
		t.Errorf("the error does not say what the step waited on: %v", err)
	}
}

// The claude CLI drops a bridged tool call that is quiet for five minutes unless told otherwise, so the child is told the step's own timeout (#440). The value has to reach the child: neither variable is on the host environment allowlist.
func TestE2ECLIAgentsIdleLimitIsTheStepsTimeout(t *testing.T) {
	t.Parallel()

	seen := filepath.Join(t.TempDir(), "idle")

	writeFakeClaude(t, strings.Join([]string{
		"printf %s \"$CLAUDE_CODE_MCP_TOOL_IDLE_TIMEOUT\" > " + seen,
		"echo '" + cliInitEvent("mcp__steps__list_dir", "mcp__steps__read_file", "mcp__steps__search_files") + "'",
		"echo '" + cliResultEvent("done", 1) + "'",
	}, "\n"))

	path := writePipeline(t, t.TempDir(), `
defaults:
  preflight:
    disabled: true

agents:
- name: builder
  source:
    model: "@claude/sonnet"

jobs:
- name: build
  plan:
  - agent: builder
    timeout: 40m
    inputs: []
    messages:
      - Run the checks.
`)

	mustRun(t, path)

	got, err := strconv.ParseInt(readFileString(t, seen), 10, 64)
	if err != nil || time.Duration(got)*time.Millisecond < 40*time.Minute {
		t.Errorf("the child's idle limit = %q (%v), want at least the step's 40m in milliseconds", readFileString(t, seen), err)
	}
}
