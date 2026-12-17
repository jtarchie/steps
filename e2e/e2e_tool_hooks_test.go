package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
)

// deployRouter calls deploy for production, and for staging once a refusal saying production needs a person comes back.
func deployRouter(req capturedRequest) turn {
	switch {
	case req.toolResultContains("deployed b2 to staging"):
		return says("Deployed b2 to staging.")
	case req.toolResultContains("production needs a person"):
		return callsTool("deploy", map[string]any{"build": "b2", "env": "staging"})
	default:
		return callsTool("deploy", map[string]any{"build": "b2", "env": "production"})
	}
}

// The spine of tool_hooks: a pre hook reads the call on stdin and refuses it, the model reads the refusal as data and tries again, and a post hook sees the call that went through with what it returned.
func TestToolHooksRefuseBeforeAndObserveAfter(t *testing.T) {
	t.Parallel()

	fake := newRoutedFakeLLM(t, deployRouter)

	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	path := pipelinePath(t, dir)

	pipeline := fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

tool_hooks:
  pre:
  - run: if grep -q '"env":"production"'; then echo production needs a person >&2; exit 1; fi
  post:
  - run: cat >> %s && echo >> %s

agents:
- name: deployer
  source:
    endpoint: %s/v1/
    model: test-model
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools:
  - name: deploy
    description: Deploy a build to an environment.
    run: echo deployed {{ .args.build | shellquote }} to {{ .args.env | shellquote }}

jobs:
- name: release
  plan:
  - agent: deployer
    messages: [deploy b2]
`, audit, audit, fake.URL)

	err := os.WriteFile(path, []byte(pipeline), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	mustRun(t, path)

	if refusal := refusalSent(fake, "production needs a person"); refusal["hook"] != "tool_hooks.pre[0]" {
		t.Errorf("the model was not handed a refusal naming the hook: %v", refusal)
	}

	lines := strings.Split(strings.TrimSpace(readFileString(t, audit)), "\n")
	if len(lines) != 1 {
		t.Fatalf("the post hook saw %d calls, want only the one that went out:\n%s", len(lines), strings.Join(lines, "\n"))
	}

	assertStagingDeployObserved(t, lines[0])
}

// refusalSent is the tool result the model was sent that says text, decoded.
func refusalSent(fake *fakeLLM, text string) map[string]any {
	var refusal map[string]any

	for _, request := range fake.allRequests() {
		for _, result := range request.toolResults() {
			if strings.Contains(result, text) {
				_ = json.Unmarshal([]byte(result), &refusal)
			}
		}
	}

	return refusal
}

func assertStagingDeployObserved(t *testing.T, line string) {
	t.Helper()

	var seen struct {
		Tool   string         `json:"tool"`
		Args   map[string]any `json:"args"`
		Result map[string]any `json:"result"`
		Job    string         `json:"job"`
		RunID  string         `json:"run_id"`
	}

	err := json.Unmarshal([]byte(line), &seen)
	if err != nil {
		t.Fatalf("the post hook's stdin is not JSON: %v\n%s", err, line)
	}

	if seen.Tool != "deploy" || seen.Args["env"] != "staging" || seen.Job != "release" || seen.RunID == "" {
		t.Errorf("the post hook saw %+v, want the staging deploy with its job and run", seen)
	}

	if stdout, _ := seen.Result["stdout"].(string); !strings.Contains(stdout, "deployed b2 to staging") {
		t.Errorf("the post hook saw result %v, want what the call returned", seen.Result)
	}
}

// A sub-agent is an agent of the pipeline too: its own calls cross the same hooks as the call that delegated to it.
func TestToolHooksSeeASubAgentsOwnCalls(t *testing.T) {
	t.Parallel()

	fake := newRoutedFakeLLM(t, func(req capturedRequest) turn {
		if slices.Contains(req.toolNames(), "probe") {
			if len(req.toolResults()) > 0 {
				return says("probed")
			}

			return callsTool("probe", map[string]any{})
		}

		if len(req.toolResults()) > 0 {
			return says("done")
		}

		return callsTool("helper", map[string]any{"request": "probe it"})
	})

	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.log")
	path := pipelinePath(t, dir)

	pipeline := fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

tool_hooks:
  post:
  - run: grep -o '"tool":"[a-z]*"' >> %s

agents:
- name: helper
  source: {endpoint: %s/v1/, model: test-model, api_key_env: STEPS_TEST_AGENT_API_KEY}
  description: Probes things.
  tools:
  - name: probe
    description: Probe.
    run: echo probed
- name: lead
  source: {endpoint: %s/v1/, model: test-model, api_key_env: STEPS_TEST_AGENT_API_KEY}
  tools:
  - agent: helper

jobs:
- name: delegate
  plan:
  - agent: lead
    messages: [delegate]
`, audit, fake.URL, fake.URL)

	err := os.WriteFile(path, []byte(pipeline), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	mustRun(t, path)

	if got := strings.Fields(readFileString(t, audit)); !slices.Equal(got, []string{`"tool":"probe"`, `"tool":"helper"`}) {
		t.Errorf("the post hook saw %v, want the sub-agent's probe and then the delegation that made it", got)
	}
}

// An export's caller is no step, so there is nothing to run a pipeline's hook with; its own rules: and the daemon's activity log are what guard it.
func TestToolHooksDoNotGuardAnExportsOwnCalls(t *testing.T) {
	t.Parallel()

	served := serveOps(t, `
tool_hooks:
  pre:
  - run: exit 1
mcp_exports:
- name: support
  access: "true"
  tools:
  - name: hello
    description: Says hello.
    run: echo hello
`)

	got := callTool(t, served.connect(t, "support"), "hello", nil)
	if got.IsError || !strings.Contains(textOf(got), "hello") {
		t.Errorf("an export's call was refused by a pipeline tool hook: %s", textOf(got))
	}
}

// An operator's hooks wrap a pipeline's around every call a daemon runs, from a flag or from the --config file's list, and the operator's pre hook refuses before the pipeline's is asked.
func TestOperatorToolHooksWrapThePipelinesOwn(t *testing.T) {
	t.Parallel()

	fake := newRoutedFakeLLM(t, deployRouter)

	dir := t.TempDir()
	order := filepath.Join(dir, "order")
	step := func(word string) string { return "echo " + word + " >> " + order }

	conf := filepath.Join(dir, "steps.yml")
	writePipelineFile(t, conf, "web:\n  tool-hook-post: ['"+step("op-post")+"']\n")

	path := writePipeline(t, dir, `
defaults:
  preflight:
    disabled: true

tool_hooks:
  pre:
  - run: `+step("pl-pre")+`
  post:
  - run: `+step("pl-post")+`

agents:
- name: deployer
  source: {endpoint: `+fake.URL+`/v1/, model: test-model, api_key_env: STEPS_TEST_AGENT_API_KEY}
  tools:
  - name: deploy
    description: Deploy a build to an environment.
    run: echo call >> `+order+` && echo deployed {{ .args.build | shellquote }} to {{ .args.env | shellquote }}

jobs:
- name: release
  plan:
  - agent: deployer
    messages: [deploy b2]
`)

	refuse := `: commas, kept; if grep -q '"env":"production"'; then echo production needs a person >&2; exit 1; fi; ` + step("op-pre")

	served := startWebFor(t, path, "--interval", "1h", "--config", conf, "--tool-hook-pre", refuse, "--tool-hook-timeout", "20s")
	defer served.stop(t)

	name := cli.PipelineName(path)
	served.trigger(t, name, "release")
	waitForQueueSuccess(t, filepath.Join(dir, "daemon.db"), name, 1)

	if got := strings.Fields(readFileString(t, order)); !slices.Equal(got, []string{"op-pre", "pl-pre", "call", "pl-post", "op-post"}) {
		t.Errorf("the hooks ran %v, want the operator's around the pipeline's, and nothing past the operator's refusal", got)
	}

	if refusal := refusalSent(fake, "production needs a person"); refusal["hook"] != "--tool-hook-pre[0]" {
		t.Errorf("the model was not handed a refusal naming the operator's hook: %v", refusal)
	}
}

// Zero would refuse every call: a pre hook given no time cannot say yes.
func TestOperatorToolHookTimeoutMustBePositive(t *testing.T) {
	t.Parallel()

	// Bounded, so a daemon that wrongly starts ends the test red rather than hanging it.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	err := cli.RunContext(askNoRegistry(ctx), streamsFor(t), []string{"web", "--listen", freeAddr(t), "--db", filepath.Join(t.TempDir(), "daemon.db"), "--tool-hook-timeout", "0s"})
	if err == nil || !strings.Contains(err.Error(), "--tool-hook-timeout must be positive") {
		t.Fatalf("web with a zero --tool-hook-timeout = %v, want it refused", err)
	}
}
