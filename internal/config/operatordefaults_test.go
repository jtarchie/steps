package config

import (
	"strings"
	"testing"
	"time"
)

const operatorPipeline = `
agents:
- name: asker
  source: {model: lmstudio/pinned}
  tools: [ask_user]
- name: patient
  source: {model: lmstudio/pinned}
  tools: [{builtin: ask_user, timeout: 5m}]
jobs:
- name: j
  plan:
  - approval: {message: go?}
  - approval: {message: go?, timeout: 2h}
  - ask: which
    question: which?
  - agent: asker
    messages: [hi]
  - agent: patient
    tools: [ask_user]
    messages: [hi]
`

// What the operator sets fills what the pipeline left out and nothing else.
func TestOperatorWaitsFillOnlyWhatIsUnset(t *testing.T) {
	t.Parallel()

	cfg, err := LoadConfig(writeConfig(t, operatorPipeline))
	if err != nil {
		t.Fatal(err)
	}

	cfg.DefaultApprovalTimeout(time.Hour)
	cfg.DefaultAskUserWait(time.Minute)

	plan := cfg.Jobs[0].Plan
	if plan[0].Approval.Timeout != "1h0m0s" || plan[1].Approval.Timeout != "2h" || plan[2].Timeout != "1h0m0s" {
		t.Errorf("approval %q, its own %q, ask %q; want 1h0m0s, 2h and 1h0m0s", plan[0].Approval.Timeout, plan[1].Approval.Timeout, plan[2].Timeout)
	}

	for step, want := range map[int]string{3: "1m0s", 4: "5m"} {
		invocation, err := cfg.ResolveAgentInvocation(plan[step])
		if err != nil {
			t.Fatal(err)
		}

		if got := invocation.ToolSpecs[0].Timeout; got != want {
			t.Errorf("agent %s waits %q, want %q", plan[step].Agent, got, want)
		}
	}
}

func TestOperatorMemoryAndPreflightFillOnlyWhatIsUnset(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		defaults       string
		entries        int
		timeout, cache time.Duration
	}{
		"silent":  {"", 7, 9 * time.Second, 11 * time.Minute},
		"its own": {"defaults: {memory_entries: 0, preflight: {timeout: 2s}}\n", 0, 2 * time.Second, 11 * time.Minute},
	} {
		cfg, err := LoadConfig(writeConfig(t, tc.defaults+operatorPipeline))
		if err != nil {
			t.Fatal(err)
		}

		cfg.DefaultMemoryEntriesTo(7)
		cfg.DefaultPreflight(9*time.Second, 11*time.Minute)

		settings := cfg.PreflightSettings()
		if cfg.MemoryEntriesLimit() != tc.entries || settings.ProbeTimeout() != tc.timeout || settings.CacheWindow() != tc.cache {
			t.Errorf("%s: entries %d, preflight %s/%s; want %d, %s/%s", name, cfg.MemoryEntriesLimit(), settings.ProbeTimeout(), settings.CacheWindow(), tc.entries, tc.timeout, tc.cache)
		}
	}
}

// $STEPS_MODEL is set to nothing, so not parallel.
func TestTheDaemonsModelIsTheLastResort(t *testing.T) {
	t.Setenv(stepsModelEnv, "")

	pipeline := "agents:\n- name: a\n  source: {}\njobs:\n- name: j\n  plan:\n  - agent: a\n    messages: [hi]\n"

	for defaults, want := range map[string]string{"": "lmstudio/daemon", "defaults: {model: lmstudio/pipeline}\n": "lmstudio/pipeline"} {
		cfg, err := Load(writeConfig(t, defaults+pipeline), "p", nil, WithDefaultModel("lmstudio/daemon"))
		if err != nil {
			t.Fatal(err)
		}

		if got := cfg.Agents[0].Source.Model; got != want {
			t.Errorf("model = %q, want %q", got, want)
		}
	}
}

func TestTypeDefaultsLieUnderAResourcesSource(t *testing.T) {
	t.Parallel()

	defaults := TypeDefaults{
		GitHubIssuesType:  {"endpoint": "https://ghe.example/api/v3", "token_env": "GHE_TOKEN"},
		RegistryImageType: {"ca_certs": []any{"PEM"}, "username": "robot", "password_env": "REGISTRY_TOKEN"},
		gitType:           {"token_env": "GHE_TOKEN"},
	}

	err := defaults.Validate()
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(writeConfig(t, `
resource_types:
- name: git
  config: {check: "true"}
resources:
- name: issues
  type: github-issues
  source: {repo: a/b, token_env: MINE}
- name: own-git
  type: git
  source: {}
jobs:
- name: j
  plan:
  - get: issues
  - get: own-git
  - task: t
    image: alpine:3
    run: "true"
`), "p", nil, WithTypeDefaults(defaults))
	if err != nil {
		t.Fatal(err)
	}

	issues := cfg.Resources[0].Source
	if issues["endpoint"] != "https://ghe.example/api/v3" || issues["token_env"] != "MINE" {
		t.Errorf("source = %v, want the daemon's endpoint and the resource's own token_env", issues)
	}

	if own := cfg.Resources[1].Source; len(own) != 0 {
		t.Errorf("a type the pipeline declared took the built-in's defaults: %v", own)
	}

	image := cfg.imageResources[0].Source
	if image["ca_certs"] == nil || image["username"] != nil || image["password_env"] != nil {
		t.Errorf("image: lookup source = %v, want the CA and no login: one registry's credential would go to every other", image)
	}
}

// Every type steps ships takes defaults, and a slip is named.
func TestTypeDefaultsRefuseWhatNoSourceHas(t *testing.T) {
	t.Parallel()

	for _, name := range nativeTypes() {
		err := TypeDefaults{name: {}}.Validate()
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for want, defaults := range map[string]TypeDefaults{
		"\"github-issue5\" is not a resource type steps ships": {"github-issue5": {}},
		"github-issues: source: unknown key \"endpont\"":       {GitHubIssuesType: {"endpont": "x"}},
	} {
		err := defaults.Validate()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate = %v, want %q", err, want)
		}
	}
}
