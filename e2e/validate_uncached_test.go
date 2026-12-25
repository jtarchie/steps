package e2e

import (
	"strings"
	"testing"
)

// TestValidateWarnsADirectAnthropicSourceRunsUncached: Anthropic's OpenAI-compatible endpoint, the one request shape steps sends, has no prompt caching (#415), so the author who picks anthropic/ is told before the bill, and told which spelling of the same model caches; a source that does cache is not warned about.
func TestValidateWarnsADirectAnthropicSourceRunsUncached(t *testing.T) {
	t.Parallel()

	stderr := captureStderr(t)
	path := writePipeline(t, t.TempDir(), `
agents:
- name: direct
  source: {model: anthropic/claude-sonnet-4-5}
- name: routed
  source: {model: openrouter/anthropic/claude-sonnet-4.5}

jobs:
- name: review
  plan:
  - agent: direct
    messages: ["review"]
  - agent: routed
    messages: ["review"]
`)

	err := stepsRun(t, []string{"validate", path, "--syntax-only"})
	if err != nil {
		t.Fatalf("a warning failed validate: %v", err)
	}

	var warned []string

	for line := range strings.Lines(stderr()) {
		if strings.HasPrefix(line, "warning: ") && strings.Contains(line, "no prompt caching") {
			warned = append(warned, line)
		}
	}

	if len(warned) != 1 || !strings.Contains(warned[0], `(agent "direct")`) || !strings.Contains(warned[0], "openrouter/anthropic/claude-sonnet-4-5") {
		t.Errorf("warnings about caching = %q, want one, for the direct agent, naming the routed spelling", warned)
	}
}
