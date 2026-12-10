package e2e

import (
	"fmt"
	"strings"
	"testing"
)

// TestUnreportedSummaryUsageWarns: the conversation's own turns are metered, so only the compaction summary leaves the budget blind, and the operator still hears about it once.
func TestUnreportedSummaryUsageWarns(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	fake := newFakeLLM(t,
		callsTool("read_file", map[string]any{"path": "prep/NOTES.txt"}).spending(10),
		says("SUMMARY-MARKER: read NOTES.txt, all x."),
		says("Done.").spending(100),
	)

	path := compactedReviewPipeline(t, dir, fake.URL, "  budget:\n    tokens: 100000")

	logs := captureStderr(t)

	err := stepsRun(t, []string{"run", path, "--job", "review"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	if !strings.Contains(fake.request(2).systemMessage(), "You are summarizing") {
		t.Fatalf("request 2 is not the summary request: %q", fake.request(2).systemMessage())
	}

	if got := strings.Count(logs(), "agent.usage_unreported"); got != 1 {
		t.Errorf("agent.usage_unreported logged %d times, want 1:\n%s", got, logs())
	}
}

// TestUnreportedUsageInAcrossCellWarnsUnderAJobBudget: a cell's only ceiling is the job's, reached through the across block's scoped accumulator, and it is just as unenforced as a step's own when the provider reports nothing.
func TestUnreportedUsageInAcrossCellWarnsUnderAJobBudget(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		across string
	}{
		{name: "across without a budget"},
		{name: "across with its own budget", across: "    budget:\n      tokens: 100000\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			fake := newRepeatingFakeLLM(t, says("reviewed"))

			path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

agents:
- name: reviewer
  source: { model: openai/test-model, endpoint: %[1]s, api_key_env: STEPS_TEST_AGENT_API_KEY }

jobs:
- name: fan
  budget:
    tokens: 100000
  plan:
  - across:
    - var: item
      values: [a]
%[2]s    agent: reviewer
    inputs: []
    messages:
      - "\"Review {{ .vars.item }}\""
`, fake.URL+"/v1/", tc.across))

			logs := captureStderr(t)

			mustRun(t, path)

			if got := strings.Count(logs(), "agent.usage_unreported"); got != 1 {
				t.Errorf("agent.usage_unreported logged %d times, want 1:\n%s", got, logs())
			}
		})
	}
}
