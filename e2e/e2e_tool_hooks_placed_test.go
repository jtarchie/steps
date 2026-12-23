package e2e

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// A placed agent's hook runs in its container on the worker, so what it writes into an output is held there with the agent's own files, and a step after it on the worker reads it.
func TestAPlacedAgentsToolHooksRunBesideItsHeldOutput(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	dir := t.TempDir()
	fake := newFakeLLM(t, writesPayload(), says("written"))

	path := writePipeline(t, dir, `
tool_hooks:
  pre:
  - run: test -d src
  post:
  - run: cat >> src/audit.jsonl && echo >> src/audit.jsonl
`+placedAgent(fake.URL)+fmt.Sprintf(`
jobs:
- name: build
  plan:
  - agent: hand
    tags: [box]
    outputs: [src]
    messages:
      - Write the payload.
  - task: consume
    tags: [box]
    image: %[1]s
    inputs: [src]
    outputs: [out]
    run: cp src/audit.jsonl out/audit
  - task: publish
    inputs: [out]
    run: cp out/audit %[2]s/audit
`, dockerE2EImage, dir))

	out, kept, err := runKept(t, path, []string{"--worker", "box=local:"})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	if audit := readFileString(t, filepath.Join(dir, "audit")); !strings.Contains(audit, `"tool":"run_shell"`) || !strings.Contains(audit, `"phase":"post"`) {
		t.Errorf("the worker's copy of the output holds %q, want the post hook's record of the run_shell call", audit)
	}
}
