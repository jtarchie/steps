package e2e

import (
	"path/filepath"
	"strings"
	"testing"
)

// The value is split in the script so the only whole copy a run could store is one it failed to mask.
const hiddenVarEverywhere = `
resource_types:
- name: echo
  config:
    expr:
      out: '{ref: params.ref}'
resources:
- {name: feed, type: echo, source: {}}
jobs:
- name: build
  plan:
  - task: write
    outputs: [meta]
    run: |
      printf 's3cr3t-%s' value > meta/token.txt
      printf '["s3cr3t-%s"]' value > meta/cells.json
  - load_var: token
    inputs: [meta]
    file: meta/token.txt
  - across:
    - {var: v, from_file: meta/cells.json}
    inputs: [meta]
    task: cell
    run: "true"
  - put: feed
    params: {ref: "((.:token))"}
  - ask: which
    question: Ship ((.:token))?
    default: "no"
    timeout: 1ms
  - approval:
      message: Really ship ((.:token))?
      timeout: 1ms
`

// A hidden load_var: masked in a step's output is masked in every row a page reads: a cell's label, a put's version, a question, an approval.
func TestEndToEndAHiddenVarIsMaskedInEveryStoredRow(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	state := filepath.Join(dir, "state.db")

	var err error

	out := captureStdout(t, func() {
		err = stepsRun(t, []string{"run", writePipeline(t, dir, hiddenVarEverywhere), "--db", state, "--progress", "plain"})
	})
	if err == nil || !strings.Contains(err.Error(), "expired unanswered") {
		t.Fatalf("err = %v, want the run to reach the approval and expire there\n%s", err, out)
	}

	for _, want := range []string{"cell [v=***]", `{"ref":"***"}`, "Ship ***?", "Really ship ***?"} {
		if !inDatabase(t, state, want) {
			t.Errorf("the state database does not hold %q", want)
		}
	}

	assertNotInDatabase(t, state, "s3cr3t-value")

	if strings.Contains(out, "s3cr3t-value") {
		t.Errorf("the run printed the hidden value:\n%s", out)
	}
}
