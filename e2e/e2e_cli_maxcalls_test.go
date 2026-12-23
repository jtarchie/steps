package e2e

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestE2ECLIAgentCallBudgetSpansTheConversation holds a CLI agent's max_calls: to the conversation, not to one child process: every message (and retry, and nudge) is a fresh child resuming the same session, and a bridge per child once handed each a fresh budget. The tool is also required:, so the second message must not demand a call its budget already forbids — the hosted path's carriedSatisfaction, on the CLI path.
func TestE2ECLIAgentCallBudgetSpansTheConversation(t *testing.T) {
	t.Parallel()

	requireCurl(t)

	dir := t.TempDir()
	marks := filepath.Join(dir, "marks.log")
	captured := filepath.Join(t.TempDir(), "mark.json")

	claude := writeFakeClaude(t, strings.Join([]string{
		"echo '" + cliInitEvent("mcp__steps__mark") + "'",
		captureBridgeScript(captured, "mark", `{}`),
		"echo '" + cliResultEvent("marked", 1) + "'",
	}, "\n"))

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

agents:
- name: marker
  source:
    model: "@claude/sonnet"
  tools:
  - name: mark
    description: Leave a mark.
    run: echo mark >> %s
    max_calls: 1
    required: true

jobs:
- name: mark
  plan:
  - agent: marker
    inputs: []
    messages:
      - Mark once.
      - Mark again.
`, marks))

	mustRun(t, path)

	if got := claude.invocations(t); got != 2 {
		t.Fatalf("the fake claude ran %d times, want 2 — one per message", got)
	}

	if got := strings.Count(readFileString(t, marks), "mark\n"); got != 1 {
		t.Errorf("mark ran %d times under max_calls: 1 across two messages, want 1", got)
	}

	if got := readFileString(t, captured); !strings.Contains(got, "call budget (1) exhausted") {
		t.Errorf("the second message's call was not refused by the budget:\n%s", got)
	}
}
