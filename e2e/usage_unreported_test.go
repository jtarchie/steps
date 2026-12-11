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

// TestUnreportedUsageInAcrossCellWarns: a cell's ceiling is the job's or the across block's, reached through the block's scoped accumulator, and either is just as unenforced as a step's own when the provider reports nothing.
func TestUnreportedUsageInAcrossCellWarns(t *testing.T) {
	t.Parallel()

	const (
		jobBudget    = "  budget:\n    tokens: 100000\n"
		acrossBudget = "    budget:\n      tokens: 100000\n"
	)

	for _, tc := range []struct {
		name   string
		job    string
		across string
	}{
		{name: "job budget, across without one", job: jobBudget},
		{name: "job budget, across with its own", job: jobBudget, across: acrossBudget},
		{name: "no job budget, across with its own", across: acrossBudget},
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
%[2]s  plan:
  - across:
    - var: item
      values: [a]
%[3]s    agent: reviewer
    inputs: []
    messages:
      - "\"Review {{ .vars.item }}\""
`, fake.URL+"/v1/", tc.job, tc.across))

			logs := captureStderr(t)

			mustRun(t, path)

			if got := strings.Count(logs(), "agent.usage_unreported"); got != 1 {
				t.Errorf("agent.usage_unreported logged %d times, want 1:\n%s", got, logs())
			}
		})
	}
}
