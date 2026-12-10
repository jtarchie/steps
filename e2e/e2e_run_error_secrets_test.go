package e2e

import (
	"path/filepath"
	"strings"
	"testing"

	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/jtarchie/steps/internal/cli"
)

// A failed command's error quotes it, and these carry the captured secret: tattle's is recorded on the step its hook failed, leak's on itself, and both on the in_parallel around them.
const leakyTaskPipeline = `
jobs:
- name: build
  plan:
  - task: fetch
    secrets:
      TOKEN: ((ci:gh_token))
    outputs: [creds]
    run: printf '%s' "$TOKEN" > creds/token
  - load_var: token
    inputs: [creds]
    file: creds/token
  - in_parallel:
    - task: use
      run: "true"
      on_success:
        task: tattle
        run: test "((.:token))" = nope
    - task: leak
      run: test "((.:token))" = no
`

// The queue row and the daemon's log record a failed run's error, so both must hold it masked as the transcript does.
func TestAFailedRunsErrorIsScrubbedFromTheQueueAndTheLog(t *testing.T) {
	t.Parallel()

	logs := captureStderr(t)

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	name := cli.PipelineName(path)

	writePipelineFile(t, path, leakyTaskPipeline)

	served := secretDaemon(t, dir, map[string]string{name + "/gh_token": e2eSecretValue})
	defer served.stopIfRunning(t)

	err := stepsRun(t, []string{"pipeline", "set", "-p", name, "-c", path, "-n", "--target", authTarget(served.addr, "ops", "pw")})
	if err != nil {
		t.Fatalf("pipeline set: %v", err)
	}

	enqueueDirectly(t, served.state, name, "build")
	waitForRunStatus(t, served.state, name, newestRun(t, served.state, name, "build").ID, "failed")

	served.stop(t)

	if !inDatabase(t, served.state, `***`) {
		t.Error("the failed task's masked command was not recorded")
	}

	assertNotInDatabase(t, served.state, e2eSecretValue)

	if strings.Contains(logs(), e2eSecretValue) {
		t.Error("the daemon log carries the secret from a failed run")
	}
}

// The run's span closes with the run's error as its status, and that goes off the machine to whatever collector OTLP names.
func TestAFailedRunsSpanStatusIsScrubbed(t *testing.T) {
	collector := newOTLPCollector(t)

	dir, path, config, _ := cliSecretsFixture(t, nil)
	writeVault(t, filepath.Join(dir, "vault"), map[string]string{cli.PipelineName(path) + "/gh_token": e2eSecretValue})
	writePipelineFile(t, path, leakyTaskPipeline)

	err := stepsRun(t, []string{"run", "--config", config, path})
	if err == nil {
		t.Fatal("steps run succeeded, want the use task to fail")
	}

	spans, _ := collector.snapshot()
	run := findSpan(t, spans, tracepb.Span_SPAN_KIND_SERVER, "RUN build")

	if msg := run.GetStatus().GetMessage(); !strings.Contains(msg, "***") {
		t.Errorf("the run's span status = %q, want the failed command, masked", msg)
	}

	for _, span := range spans {
		if raw := span.String(); strings.Contains(raw, e2eSecretValue) {
			t.Errorf("span %q exports the secret:\n%s", span.GetName(), raw)
		}
	}

	if strings.Contains(err.Error(), e2eSecretValue) {
		t.Errorf("steps run's error carries the secret: %v", err)
	}
}
