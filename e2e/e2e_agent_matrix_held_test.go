package e2e

import (
	"strings"
	"testing"
)

// TestAnAgentMatrixKeepsEveryCellsOutput: each agent cell's held output is filed under its coordinates, so the last cell does not replace the others'.
func TestAnAgentMatrixKeepsEveryCellsOutput(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	write := func(word string) turn {
		return callsTool("run_shell", map[string]any{"command": "echo " + word + " > findings/word"})
	}
	fake := newFakeLLM(t, write("first"), says("done"), write("second"), says("done"))

	path := writePipeline(t, t.TempDir(), placedAgent(fake.URL)+`
jobs:
- name: build
  plan:
  - across:
    - var: lens
      values: [alpha, beta]
    try:
      agent: hand
      tags: [box]
      outputs: [findings]
      messages:
        - Look at {{ .vars.lens }}.
  - task: read
    tags: [box]
    image: `+dockerE2EImage+`
    inputs: [findings]
    run: echo "[$(cd findings && echo *)] $(cat findings/alpha/word) $(cat findings/beta/word)"
`)

	out, kept, err := runKept(t, path, []string{"--worker", "box=local:"})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	if !strings.Contains(out, "[alpha beta] first second") {
		t.Errorf("the consumer did not read every cell's output:\n%s", out)
	}
}
