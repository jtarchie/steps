package e2e

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/store/sqlite"
)

// A pipeline that names neither a model nor where Slack is runs on a daemon whose config file does, is judged the same by validate --config, and is refused by one without.
func TestOperatorModelAndTypeDefaultsCompleteAPipeline(t *testing.T) {
	t.Parallel()

	server, workspace := fakeSlack(t)
	llm := newFakeLLM(t, says("done"), says("done"))
	dir := t.TempDir()

	defaults := filepath.Join(dir, "types.yml")
	writeConfigFile(t, defaults, "slack-reply:\n  base_url: "+server.URL+"\n  channel: C1\n")

	config := filepath.Join(dir, "steps.yml")
	writeConfigFile(t, config, "web:\n  default-model: test-model\n  base-resource-type-defaults: "+defaults+"\n")

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  preflight: {disabled: true}
agents:
- name: worker
  source: {endpoint: %s/v1/, api_key_env: STEPS_TEST_AGENT_API_KEY}
resources:
- name: say
  type: slack-reply
  source: {}
- name: elsewhere
  type: slack-reply
  source: {channel: C2}
jobs:
- name: post
  plan:
  - agent: worker
    inputs: []
    messages: [go]
  - put: say
    params: {text: hello}
  - put: elsewhere
    params: {text: hello}
`, llm.URL))

	if os.Getenv("STEPS_MODEL") == "" {
		err := stepsRun(t, []string{"validate", "--syntax-only", path})
		if err == nil || !strings.Contains(err.Error(), "has no model") {
			t.Errorf("validate without the daemon's file = %v, want the missing model named", err)
		}
	}

	err := stepsRun(t, []string{"validate", "--syntax-only", "--config", config, path})
	if err != nil {
		t.Errorf("validate --config refused what the daemon completes: %v", err)
	}

	served := startWebFor(t, path, "--interval", "1h", "--config", config)
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)
	served.trigger(t, name, "post")

	if got := waitForQueueStatuses(t, served.state, name, "post:succeeded"); got != "post:succeeded" {
		t.Fatalf("queue = %q, want post:succeeded", got)
	}

	posted := workspace.postedMessages()
	if len(posted) != 2 || posted[0]["channel"] != "C1" || posted[1]["channel"] != "C2" {
		t.Errorf("posted %v, want the daemon's channel, then the resource's own", posted)
	}

	err = stepsRun(t, []string{"run", path, "--job", "post", "--target", served.target()})
	if err != nil {
		t.Errorf("run --target refused what the daemon completes: %v", err)
	}
}

// Nobody answers: the operator's waits end a silent approval, ask step and ask_user question.
func TestOperatorWaitsEndASilentParkedStep(t *testing.T) {
	t.Parallel()

	llm := newRoutedFakeLLM(t, func(capturedRequest) turn {
		return callsTool("ask_user", map[string]any{"question": "major or minor?"})
	})

	path := writePipeline(t, t.TempDir(), fmt.Sprintf(`
defaults:
  preflight: {disabled: true}
agents:
- name: asker
  source: {model: test-model, endpoint: %s/v1/, api_key_env: STEPS_TEST_AGENT_API_KEY}
  tools: [ask_user]
jobs:
- name: gate
  plan:
  - approval: {message: go?}
- name: question
  plan:
  - ask: which
    question: which one?
- name: agent
  plan:
  - agent: asker
    inputs: []
    messages: [go]
`, llm.URL))
	name := cli.PipelineName(path)

	served := startWebFor(t, path, "--interval", "1h", "--default-approval-timeout", "1s", "--default-ask-user-wait", "2s")
	defer served.stopIfRunning(t)

	for _, job := range []string{"gate", "question", "agent"} {
		served.trigger(t, name, job)
	}

	want := "gate:failed question:failed agent:failed"
	if got := waitForQueueStatuses(t, served.state, name, want); got != want {
		t.Fatalf("queue = %q, want %q", got, want)
	}

	st, err := sqlite.OpenStore(served.state, name)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = st.Close() }()

	rows, err := st.ListTriggerQueue(t.Context(), 20)
	if err != nil {
		t.Fatal(err)
	}

	waited := map[string]string{"gate": "1s", "question": "1s", "agent": "2s"}
	for _, row := range rows {
		if !strings.Contains(row.Error, "expired unanswered after "+waited[row.JobName]) {
			t.Errorf("%s failed with %q, want it expired after %s", row.JobName, row.Error, waited[row.JobName])
		}
	}
}

// Serial: the secret is an env var.
func TestOperatorWebhookBodyIsACeiling(t *testing.T) {
	t.Setenv("STEPS_TEST_GITHUB_SECRET", githubSecret)

	dir := t.TempDir()
	path := writePipeline(t, dir, strings.Replace(deliveryPipeline(filepath.Join(dir, "out")), "    provider: github\n", "    provider: github\n    max_body: 4096\n", 1))

	served := startWebFor(t, path, "--interval", "1h", "--max-webhook-body", "1024")
	defer served.stopIfRunning(t)

	url := fmt.Sprintf("http://%s/p/%s/hooks/push", served.addr, cli.PipelineName(path))

	for size, want := range map[int]int{512: http.StatusOK, 2048: http.StatusRequestEntityTooLarge} {
		body := []byte(`{"pad":"` + string(bytes.Repeat([]byte("a"), size)) + `"}`)

		status := postDelivery(t, url, githubDelivery(githubSecret, "push", fmt.Sprintf("id-%d", size), body), body)
		if status != want {
			t.Errorf("a body of about %d bytes answered %d, want %d", size, status, want)
		}
	}
}

// A slip in the operator's own settings stops the daemon rather than refusing every pipeline.
func TestOperatorDefaultsRefuseASlipAtStart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	defaults := filepath.Join(dir, "types.yml")
	writeConfigFile(t, defaults, "github-prs: {endpont: x}\n")

	for want, args := range map[string][]string{
		"unknown key \"endpont\"":     {"--base-resource-type-defaults", defaults},
		"failover pin lifetime":       {"--preflight-cache-duration", "16m"},
		"--max-webhook-body must not": {"--max-webhook-body=-1"},
	} {
		err := stepsRun(t, append([]string{"web", "--db", filepath.Join(dir, "d.db"), "--listen", "127.0.0.1:1"}, args...))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("web %v = %v, want %q", args, err, want)
		}
	}
}
