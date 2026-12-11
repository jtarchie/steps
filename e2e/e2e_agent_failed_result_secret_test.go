package e2e

import (
	"path/filepath"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
)

// A failed agent step's node keeps its response for whoever reconstructs the failure, and a model can echo a secret the run resolved: that row is masked like every other.
func TestAFailedAgentStepsRecordedResponseIsMasked(t *testing.T) {
	t.Parallel()

	fake := newRepeatingFakeLLM(t, says("the token is "+e2eSecretValue))

	dir, path, config, _ := cliSecretsFixture(t, nil)
	writeVault(t, filepath.Join(dir, "vault"), map[string]string{cli.PipelineName(path) + "/gh_token": e2eSecretValue})
	writePipelineFile(t, path, `
defaults:
  preflight:
    disabled: true

agents:
- name: reviewer
  source:
    endpoint: `+fake.URL+`/v1/
    model: test-model
    api_key_env: STEPS_TEST_AGENT_API_KEY

jobs:
- name: build
  plan:
  - task: fetch
    secrets:
      TOKEN: ((ci:gh_token))
    run: "true"
  - agent: reviewer
    outputs: [note]
    messages: [write the note]
    assert:
      files: [note/review.md]
`)

	err := stepsRun(t, []string{"run", "--config", config, path})
	if err == nil {
		t.Fatal("steps run succeeded, want the agent's assert.files to fail it")
	}

	if fake.requestCount() == 0 {
		t.Fatal("the model was never reached, so nothing it said was recorded")
	}

	state := string(cli.StatePath(path, ""))

	if !inDatabase(t, state, "the token is ***") {
		t.Error("the failed agent step's response was not recorded masked")
	}

	assertNotInDatabase(t, state, e2eSecretValue)
}
