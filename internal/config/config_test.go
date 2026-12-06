package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// writeConfig writes pipeline to a temp pipeline.yml and returns its path.
func writeConfig(t *testing.T, pipeline string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "pipeline.yml")

	err := os.WriteFile(path, []byte(pipeline), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

// wantLoadError loads path and fails unless it errors with a message
// containing want.
func wantLoadError(t *testing.T, path, want string) {
	t.Helper()

	_, err := LoadConfig(path)
	if err == nil {
		t.Fatalf("LoadConfig(%q): expected an error containing %q, got nil", path, want)
	}

	if got := err.Error(); !strings.Contains(got, want) {
		t.Errorf("LoadConfig(%q) error = %q, want it to contain %q", path, got, want)
	}
}

// TestConfigArtifactDeclsWithoutWorkspaceLoad confirms inputs:/outputs: are a
// validated contract that loads WITHOUT a workspace: block (they used to be a
// load-time error there). Without isolation they don't change what a step
// physically sees, but they still document and gate the plan's data flow — an
// undeclared-producer mistake is caught by ValidateArtifactFlow at run time.
func TestConfigArtifactDeclsWithoutWorkspaceLoad(t *testing.T) {
	t.Parallel()

	t.Run("step inputs without a workspace: block loads", func(t *testing.T) {
		t.Parallel()

		path := writeConfig(t, `
jobs:
- name: build
  plan:
  - task: build
    run: echo hi
    inputs: [repo]
`)
		_, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
	})

	t.Run("top-level task outputs without a workspace: block load", func(t *testing.T) {
		t.Parallel()

		path := writeConfig(t, `
tasks:
- name: build
  run: echo hi
  outputs: [built]

jobs:
- name: build
  plan:
  - task: build
    inputs: []
`)
		_, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
	})
}

func TestConfigValidateArtifactDeclsStepKindRestrictions(t *testing.T) {
	t.Parallel()

	t.Run("inputs on a get step errors", func(t *testing.T) {
		t.Parallel()

		path := writeConfig(t, `
resource_types:
- name: dummy
  config:
    check: echo '[{"ref":"v1"}]'
    in: "true"

resources:
- name: thing
  type: dummy
  source: {}

jobs:
- name: build
  plan:
  - get: thing
    inputs: [repo]
`)
		wantLoadError(t, path, "inputs/outputs are not valid on get steps")
	})

	t.Run("outputs on a put step errors", func(t *testing.T) {
		t.Parallel()

		path := writeConfig(t, `
resource_types:
- name: dummy
  config:
    check: echo '[{"ref":"v1"}]'
    out: "true"

resources:
- name: thing
  type: dummy
  source: {}

jobs:
- name: build
  plan:
  - put: thing
    outputs: [built]
`)
		wantLoadError(t, path, "outputs are not valid on put steps")
	})
}

func TestConfigValidateArtifactNames(t *testing.T) {
	t.Parallel()

	t.Run("invalid name rejected", func(t *testing.T) {
		t.Parallel()

		path := writeConfig(t, `
jobs:
- name: build
  plan:
  - task: build
    run: echo hi
    inputs: ["../evil"]
`)
		wantLoadError(t, path, "invalid artifact name")
	})

	t.Run("duplicate input name rejected", func(t *testing.T) {
		t.Parallel()

		path := writeConfig(t, `
jobs:
- name: build
  plan:
  - task: build
    run: echo hi
    inputs: [repo, repo]
`)
		wantLoadError(t, path, `duplicate input "repo"`)
	})

	t.Run("name in both inputs and outputs is read-modify-write", func(t *testing.T) {
		t.Parallel()

		path := writeConfig(t, `
jobs:
- name: build
  plan:
  - task: seed
    run: echo hi
    outputs: [repo]
  - task: build
    run: echo hi
    inputs: [repo]
    outputs: [repo]
`)

		_, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("a read-modify-write declaration (same name as input and output) must load: %v", err)
		}
	})
}

// assertResolvedIO fails the test unless rt's inputs/outputs exactly equal
// wantInputs/wantOutputs.
func assertResolvedIO(t *testing.T, rt ResolvedTask, wantInputs, wantOutputs []string) {
	t.Helper()

	if !slicesEqual(rt.Inputs, wantInputs) {
		t.Errorf("inputs = %v, want %v", rt.Inputs, wantInputs)
	}

	if !slicesEqual(rt.Outputs, wantOutputs) {
		t.Errorf("outputs = %v, want %v", rt.Outputs, wantOutputs)
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i] != b[i] { //nolint:gosec // len(a) == len(b) is checked above, so i is always in range for b too
			return false
		}
	}

	return true
}

// TestExampleWorkspaceLoadsCleanly guards testdata/workspace.yml against
// silently drifting out of sync with the isolation rules it demonstrates.
func TestExampleWorkspaceLoadsCleanly(t *testing.T) {
	t.Parallel()

	_, err := LoadConfig(filepath.Join("testdata", "workspace.yml"))
	if err != nil {
		t.Fatalf("LoadConfig(testdata/workspace.yml): %v", err)
	}
}

// TestResolveTaskInputsOutputsOverride mirrors
// TestRunJobTaskReferenceStepFixOverridesTaskFix (tasks_test.go): a step's
// own inputs:/outputs:, when set (including an explicit empty list),
// override the referenced task's for that step only.
func TestResolveTaskInputsOutputsOverride(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Tasks: []Task{
			{Name: "build", Run: "echo hi", Inputs: Inputs("repo"), Outputs: []string{"built"}},
		},
	}

	t.Run("step with no inputs/outputs of its own inherits the task's", func(t *testing.T) {
		t.Parallel()

		rt, err := cfg.ResolveTask(Step{Task: "build"})
		if err != nil {
			t.Fatal(err)
		}

		assertResolvedIO(t, rt, []string{"repo"}, []string{"built"})
	})

	t.Run("step's own explicit empty inputs overrides the task's", func(t *testing.T) {
		t.Parallel()

		rt, err := cfg.ResolveTask(Step{Task: "build", Inputs: Inputs()})
		if err != nil {
			t.Fatal(err)
		}

		assertResolvedIO(t, rt, []string{}, []string{"built"})
	})

	t.Run("step's own outputs overrides the task's", func(t *testing.T) {
		t.Parallel()

		rt, err := cfg.ResolveTask(Step{Task: "build", Outputs: []string{"artifact"}})
		if err != nil {
			t.Fatal(err)
		}

		assertResolvedIO(t, rt, []string{"repo"}, []string{"artifact"})
	})
}

func TestFindAgent(t *testing.T) {
	t.Parallel()

	cfg := &Config{Agents: []Agent{{Name: "reviewer", Source: AgentSource{Model: "openai/gpt-4o"}}}}

	_, err := cfg.FindAgent("reviewer")
	if err != nil {
		t.Errorf("FindAgent(reviewer): %v", err)
	}

	_, err = cfg.FindAgent("nope")
	if err == nil {
		t.Error("expected an error for a missing agent")
	}
}

func TestResolveAgentTarget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                     string
		source                   AgentSource
		wantBaseURL              string
		wantModel                string
		wantAPIKeyEnv            string
		wantRequiresKey          bool
		wantStringOnlyToolChoice bool
		wantErr                  bool
	}{
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "openrouter prefix with slashed model id",
			source:          AgentSource{Model: "openrouter/anthropic/claude-3.5-sonnet"},
			wantBaseURL:     "https://openrouter.ai/api/v1/",
			wantModel:       "anthropic/claude-3.5-sonnet",
			wantAPIKeyEnv:   "OPENROUTER_API_KEY",
			wantRequiresKey: true,
			// cloud provider: default to the precise named tool_choice.
			wantStringOnlyToolChoice: false,
		},
		{
			name:                     "vercel prefix with slashed model id",
			source:                   AgentSource{Model: "vercel/anthropic/claude-sonnet-5"},
			wantBaseURL:              "https://ai-gateway.vercel.sh/v1/",
			wantModel:                "anthropic/claude-sonnet-5",
			wantAPIKeyEnv:            "AI_GATEWAY_API_KEY",
			wantRequiresKey:          true,
			wantStringOnlyToolChoice: false,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "requesty prefix with slashed model id",
			source:          AgentSource{Model: "requesty/anthropic/claude-sonnet-5"},
			wantBaseURL:     "https://router.requesty.ai/v1/",
			wantModel:       "anthropic/claude-sonnet-5",
			wantAPIKeyEnv:   "REQUESTY_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "helicone prefix with a bare model id",
			source:          AgentSource{Model: "helicone/claude-sonnet-4"},
			wantBaseURL:     "https://ai-gateway.helicone.ai/v1/",
			wantModel:       "claude-sonnet-4",
			wantAPIKeyEnv:   "HELICONE_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "gemini prefix",
			source:          AgentSource{Model: "gemini/gemini-3-pro"},
			wantBaseURL:     "https://generativelanguage.googleapis.com/v1beta/openai/",
			wantModel:       "gemini-3-pro",
			wantAPIKeyEnv:   "GEMINI_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "mistral prefix",
			source:          AgentSource{Model: "mistral/mistral-large-latest"},
			wantBaseURL:     "https://api.mistral.ai/v1/",
			wantModel:       "mistral-large-latest",
			wantAPIKeyEnv:   "MISTRAL_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "deepseek prefix",
			source:          AgentSource{Model: "deepseek/deepseek-chat"},
			wantBaseURL:     "https://api.deepseek.com/v1/",
			wantModel:       "deepseek-chat",
			wantAPIKeyEnv:   "DEEPSEEK_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "xai prefix",
			source:          AgentSource{Model: "xai/grok-4"},
			wantBaseURL:     "https://api.x.ai/v1/",
			wantModel:       "grok-4",
			wantAPIKeyEnv:   "XAI_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "cerebras prefix",
			source:          AgentSource{Model: "cerebras/gpt-oss-120b"},
			wantBaseURL:     "https://api.cerebras.ai/v1/",
			wantModel:       "gpt-oss-120b",
			wantAPIKeyEnv:   "CEREBRAS_API_KEY",
			wantRequiresKey: true,
		},
		{
			name:            "fireworks prefix",
			source:          AgentSource{Model: "fireworks/accounts/fireworks/models/kimi-k2-instruct"},
			wantBaseURL:     "https://api.fireworks.ai/inference/v1/",
			wantModel:       "accounts/fireworks/models/kimi-k2-instruct",
			wantAPIKeyEnv:   "FIREWORKS_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "sambanova prefix",
			source:          AgentSource{Model: "sambanova/Meta-Llama-3.3-70B-Instruct"},
			wantBaseURL:     "https://api.sambanova.ai/v1/",
			wantModel:       "Meta-Llama-3.3-70B-Instruct",
			wantAPIKeyEnv:   "SAMBANOVA_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "nebius prefix",
			source:          AgentSource{Model: "nebius/Qwen/Qwen3-235B-A22B"},
			wantBaseURL:     "https://api.tokenfactory.nebius.com/v1/",
			wantModel:       "Qwen/Qwen3-235B-A22B",
			wantAPIKeyEnv:   "NEBIUS_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "ovhcloud prefix",
			source:          AgentSource{Model: "ovhcloud/Mistral-Small-3.2-24B-Instruct-2506"},
			wantBaseURL:     "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1/",
			wantModel:       "Mistral-Small-3.2-24B-Instruct-2506",
			wantAPIKeyEnv:   "OVH_AI_ENDPOINTS_ACCESS_TOKEN",
			wantRequiresKey: true,
		},
		{
			name:            "huggingface prefix",
			source:          AgentSource{Model: "huggingface/openai/gpt-oss-120b:fastest"},
			wantBaseURL:     "https://router.huggingface.co/v1/",
			wantModel:       "openai/gpt-oss-120b:fastest",
			wantAPIKeyEnv:   "HF_TOKEN",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "moonshot prefix",
			source:          AgentSource{Model: "moonshot/kimi-k2-0905-preview"},
			wantBaseURL:     "https://api.moonshot.ai/v1/",
			wantModel:       "kimi-k2-0905-preview",
			wantAPIKeyEnv:   "MOONSHOT_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "zai prefix",
			source:          AgentSource{Model: "zai/glm-4.6"},
			wantBaseURL:     "https://api.z.ai/api/paas/v4/",
			wantModel:       "glm-4.6",
			wantAPIKeyEnv:   "ZAI_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "crusoe prefix",
			source:          AgentSource{Model: "crusoe/meta-llama/Llama-3.3-70B-Instruct"},
			wantBaseURL:     "https://api.inference.crusoecloud.com/v1/",
			wantModel:       "meta-llama/Llama-3.3-70B-Instruct",
			wantAPIKeyEnv:   "CRUSOE_API_KEY",
			wantRequiresKey: true,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:            "cohere prefix",
			source:          AgentSource{Model: "cohere/command-a-03-2025"},
			wantBaseURL:     "https://api.cohere.ai/compatibility/v1/",
			wantModel:       "command-a-03-2025",
			wantAPIKeyEnv:   "CO_API_KEY",
			wantRequiresKey: true,
		},
		{
			name:            "lmstudio prefix requires no key",
			source:          AgentSource{Model: "lmstudio/qwen2.5-coder"},
			wantBaseURL:     "http://localhost:1234/v1/",
			wantModel:       "qwen2.5-coder",
			wantAPIKeyEnv:   "",
			wantRequiresKey: false,
			// local/no-auth provider: default to the string-only fallback.
			wantStringOnlyToolChoice: true,
		},
		{
			name:                     "ollama prefix requires no key",
			source:                   AgentSource{Model: "ollama/llama3.1"},
			wantBaseURL:              "http://localhost:11434/v1/",
			wantModel:                "llama3.1",
			wantAPIKeyEnv:            "",
			wantRequiresKey:          false,
			wantStringOnlyToolChoice: true,
		},
		{
			name:    "bare model with no endpoint errors",
			source:  AgentSource{Model: "gpt-4o"},
			wantErr: true,
		},
		{
			name:                     "explicit endpoint and api_key_env override derived values",
			source:                   AgentSource{Model: "openrouter/anthropic/claude-3.5-sonnet", Endpoint: "https://gateway.internal/v1", APIKeyEnv: "CUSTOM_KEY"},
			wantBaseURL:              "https://gateway.internal/v1/",
			wantModel:                "anthropic/claude-3.5-sonnet",
			wantAPIKeyEnv:            "CUSTOM_KEY",
			wantRequiresKey:          true,
			wantStringOnlyToolChoice: false,
		},
		{
			name:                     "unrecognized prefix requires explicit endpoint",
			source:                   AgentSource{Model: "foo/bar", Endpoint: "https://foo.example/v1/"},
			wantBaseURL:              "https://foo.example/v1/",
			wantModel:                "foo/bar",
			wantAPIKeyEnv:            "",
			wantRequiresKey:          false,
			wantStringOnlyToolChoice: false,
		},
		{ //nolint:gosec // wantAPIKeyEnv values are env-var *names*, not credential values
			name:                     "explicit string_tool_choice true overrides cloud default",
			source:                   AgentSource{Model: "openrouter/anthropic/claude-3.5-sonnet", StringToolChoice: boolPtr(true)},
			wantBaseURL:              "https://openrouter.ai/api/v1/",
			wantModel:                "anthropic/claude-3.5-sonnet",
			wantAPIKeyEnv:            "OPENROUTER_API_KEY",
			wantRequiresKey:          true,
			wantStringOnlyToolChoice: true,
		},
		{
			name:                     "explicit string_tool_choice false overrides local default",
			source:                   AgentSource{Model: "lmstudio/qwen2.5-coder", StringToolChoice: boolPtr(false)},
			wantBaseURL:              "http://localhost:1234/v1/",
			wantModel:                "qwen2.5-coder",
			wantAPIKeyEnv:            "",
			wantRequiresKey:          false,
			wantStringOnlyToolChoice: false,
		},
		{
			name:                     "explicit string_tool_choice true on an unrecognized prefix",
			source:                   AgentSource{Model: "foo/bar", Endpoint: "https://foo.example/v1/", StringToolChoice: boolPtr(true)},
			wantBaseURL:              "https://foo.example/v1/",
			wantModel:                "foo/bar",
			wantAPIKeyEnv:            "",
			wantRequiresKey:          false,
			wantStringOnlyToolChoice: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			target, err := resolveAgentTarget(tt.source)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}

				return
			}

			if err != nil {
				t.Fatalf("resolveAgentTarget: %v", err)
			}

			if target.BaseURL != tt.wantBaseURL {
				t.Errorf("baseURL = %q, want %q", target.BaseURL, tt.wantBaseURL)
			}

			if target.ModelName != tt.wantModel {
				t.Errorf("modelName = %q, want %q", target.ModelName, tt.wantModel)
			}

			if target.APIKeyEnv != tt.wantAPIKeyEnv {
				t.Errorf("apiKeyEnv = %q, want %q", target.APIKeyEnv, tt.wantAPIKeyEnv)
			}

			if target.RequiresKey != tt.wantRequiresKey {
				t.Errorf("requiresKey = %v, want %v", target.RequiresKey, tt.wantRequiresKey)
			}

			if target.StringOnlyToolChoice != tt.wantStringOnlyToolChoice {
				t.Errorf("stringOnlyToolChoice = %v, want %v", target.StringOnlyToolChoice, tt.wantStringOnlyToolChoice)
			}
		})
	}
}

// boolPtr returns a pointer to b, for AgentSource.StringToolChoice test
// fixtures that need to distinguish "unset" from an explicit false.
func boolPtr(b bool) *bool { return &b }

//nolint:gochecknoglobals // shared read-only fixture for the effective-tools tests
var effectiveToolsAgentGrant = []ToolSpec{
	{Builtin: "read_file"},
	{Builtin: "list_dir"},
	{Name: "post_review", Run: "gh pr review {{ .args.action }}"},
}

func TestResolveEffectiveToolsSelection(t *testing.T) {
	t.Parallel()

	t.Run("empty step selection inherits all agent tools", func(t *testing.T) {
		t.Parallel()

		got, err := resolveEffectiveTools(effectiveToolsAgentGrant, nil)
		if err != nil {
			t.Fatal(err)
		}

		if len(got) != 3 {
			t.Errorf("got %d tools, want 3", len(got))
		}
	})

	t.Run("step selects a granted subset by name", func(t *testing.T) {
		t.Parallel()

		got, err := resolveEffectiveTools(effectiveToolsAgentGrant, []ToolSpec{{Builtin: "read_file"}, {Builtin: "post_review"}})
		if err != nil {
			t.Fatal(err)
		}

		if len(got) != 2 {
			t.Fatalf("got %d tools, want 2", len(got))
		}

		if got[1].Name != "post_review" || got[1].Run == "" {
			t.Errorf("expected the agent's post_review definition, got %+v", got[1])
		}
	})

	t.Run("empty agent grant treats the read-only built-ins as granted", func(t *testing.T) {
		t.Parallel()

		got, err := resolveEffectiveTools(nil, []ToolSpec{{Builtin: "search_files"}})
		if err != nil {
			t.Fatalf("a step should be able to select a read-only built-in when the agent grants none explicitly: %v", err)
		}

		if len(got) != 1 || got[0].Builtin != "search_files" {
			t.Errorf("got %+v, want [search_files]", got)
		}
	})
}

// Split from TestResolveEffectiveToolsSelection to stay under the linter's
// per-function complexity budget.
func TestResolveEffectiveToolsDefaultWithholdsRunShell(t *testing.T) {
	t.Parallel()

	_, err := resolveEffectiveTools(nil, []ToolSpec{{Builtin: "run_shell"}})
	if err == nil {
		t.Fatal("run_shell is not in the read-only default grant — a step must not be able to select it without the agent granting it")
	}
}

func TestResolveEffectiveToolsBoundary(t *testing.T) {
	t.Parallel()

	t.Run("step cannot select a tool the agent did not grant", func(t *testing.T) {
		t.Parallel()

		// agent grants no run_shell; a read-only step must not be able to add it
		_, err := resolveEffectiveTools([]ToolSpec{{Builtin: "read_file"}}, []ToolSpec{{Builtin: "run_shell"}})
		if err == nil {
			t.Error("expected an error selecting a tool outside the agent's grant")
		}
	})

	t.Run("step may add an inline custom tool even under a restricted agent", func(t *testing.T) {
		t.Parallel()

		got, err := resolveEffectiveTools(
			[]ToolSpec{{Builtin: "read_file"}},
			[]ToolSpec{{Builtin: "read_file"}, {Name: "notify", Run: "echo {{ .args.msg }}"}},
		)
		if err != nil {
			t.Fatal(err)
		}

		if len(got) != 2 || got[1].Name != "notify" {
			t.Errorf("expected an inline notify tool to be allowed, got %+v", got)
		}
	})
}

// TestResolveDefaultTurnsDependsOnTheSource pins the one dial whose default
// is not a single number, and why.
//
// A hosted turn is one request/tool-execute round driven by this process; a
// CLI's is whatever the child reports as num_turns, one per tool ROUND, pooled
// across every message: in the step. Those are different quantities, so one
// default cannot serve both — 30 was measured running out during a CLI step's
// FIRST message, killing it mid-task with four messages unasked.
func TestResolveDefaultTurnsDependsOnTheSource(t *testing.T) {
	t.Parallel()

	baseCfg := func(agent Agent) *Config {
		return &Config{Agents: []Agent{agent}}
	}

	t.Run("a cli agent takes no turn cap by default", func(t *testing.T) {
		t.Parallel()

		cfg := baseCfg(Agent{Name: "a", Source: AgentSource{Model: "@claude/sonnet"}})

		ri, err := cfg.ResolveAgentInvocation(Step{Agent: "a"})
		if err != nil {
			t.Fatalf("ResolveAgentInvocation: %v", err)
		}

		if ri.MaxTurns != 0 {
			t.Errorf("maxTurns = %d, want 0 (a cli source takes no default cap)", ri.MaxTurns)
		}
	})

	t.Run("a cli agent still honours a cap it asks for", func(t *testing.T) {
		t.Parallel()

		cfg := baseCfg(Agent{Name: "a", Source: AgentSource{Model: "@claude/sonnet"}, MaxTurns: intPtr(50)})

		ri, err := cfg.ResolveAgentInvocation(Step{Agent: "a"})
		if err != nil {
			t.Fatalf("ResolveAgentInvocation: %v", err)
		}

		if ri.MaxTurns != 50 {
			t.Errorf("maxTurns = %d, want the 50 the agent asked for", ri.MaxTurns)
		}
	})

	t.Run("a hosted agent keeps the package default", func(t *testing.T) {
		t.Parallel()

		cfg := baseCfg(Agent{Name: "a", Source: AgentSource{Model: "openai/gpt-4o"}})

		ri, err := cfg.ResolveAgentInvocation(Step{Agent: "a"})
		if err != nil {
			t.Fatalf("ResolveAgentInvocation: %v", err)
		}

		if ri.MaxTurns != defaultMaxAgentTurns {
			t.Errorf("maxTurns = %d, want the package default %d", ri.MaxTurns, defaultMaxAgentTurns)
		}
	})
}

func TestResolveAgentInvocation(t *testing.T) {
	t.Parallel()

	baseCfg := func(agent Agent) *Config {
		return &Config{Agents: []Agent{agent}}
	}

	t.Run("step sets its own attempts; agent max_turns applies", func(t *testing.T) {
		t.Parallel()

		cfg := baseCfg(Agent{Name: "a", Source: AgentSource{Model: "openai/gpt-4o"}, MaxTurns: intPtr(20)})

		ri, err := cfg.ResolveAgentInvocation(Step{Agent: "a", Attempts: intPtr(2)})
		if err != nil {
			t.Fatal(err)
		}

		if ri.Attempts != 2 {
			t.Errorf("attempts = %d, want 2 (step value)", ri.Attempts)
		}

		if ri.MaxTurns != 20 {
			t.Errorf("maxTurns = %d, want 20 (agent value)", ri.MaxTurns)
		}
	})

	t.Run("defaults apply when unset", func(t *testing.T) {
		t.Parallel()

		cfg := baseCfg(Agent{Name: "a", Source: AgentSource{Model: "openai/gpt-4o"}})

		ri, err := cfg.ResolveAgentInvocation(Step{Agent: "a"})
		if err != nil {
			t.Fatal(err)
		}

		if ri.Attempts != defaultAgentAttempts {
			t.Errorf("attempts = %d, want the default of %d", ri.Attempts, defaultAgentAttempts)
		}

		if ri.MaxTurns != defaultMaxAgentTurns {
			t.Errorf("maxTurns = %d, want %d", ri.MaxTurns, defaultMaxAgentTurns)
		}
	})

	t.Run("invalid reasoning_effort errors", func(t *testing.T) {
		t.Parallel()

		cfg := baseCfg(Agent{Name: "a", Source: AgentSource{Model: "openai/gpt-4o"}, ReasoningEffort: "turbo"})

		_, err := cfg.ResolveAgentInvocation(Step{Agent: "a"})
		if err == nil {
			t.Error("expected an error for an invalid reasoning_effort")
		}
	})
}

// TestResolveAgentInvocationContextPaths covers ContextPaths' resolution —
// split out from TestResolveAgentInvocation (mirroring how
// TestResolveAgentInvocationCompaction is its own function) to keep each
// under the linter's complexity budget.
func TestResolveAgentInvocationContextPaths(t *testing.T) {
	t.Parallel()

	cfg := &Config{Agents: []Agent{{
		Name:   "a",
		Source: AgentSource{Model: "openai/gpt-4o"},
	}}}

	ri, err := cfg.ResolveAgentInvocation(Step{
		Agent:        "a",
		ContextPaths: []string{"repo/CLAUDE.md"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(ri.ContextPaths) != 1 || ri.ContextPaths[0] != "repo/CLAUDE.md" {
		t.Errorf("contextPaths = %v, want [repo/CLAUDE.md]", ri.ContextPaths)
	}
}

// TestStepContextPathsValidation ensures context_paths is rejected on non-agent steps.
func TestStepContextPathsValidation(t *testing.T) {
	t.Parallel()

	t.Run("rejected on non-agent steps", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{
			Jobs: []Job{{
				Name: "test",
				Plan: []Step{{Task: "build", ContextPaths: []string{"repo/CLAUDE.md"}}},
			}},
		}

		err := cfg.validateStepContextPaths()
		if err == nil || !strings.Contains(err.Error(), "context_paths is only valid on agent steps") {
			t.Fatalf("expected an error about agent steps, got %v", err)
		}
	})

	t.Run("allowed on agent steps", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{
			Agents: []Agent{{Name: "a", Source: AgentSource{Model: "openai/gpt-4o"}}},
			Jobs: []Job{{
				Name: "test",
				Plan: []Step{{Agent: "a", ContextPaths: []string{"repo/CLAUDE.md"}}},
			}},
		}

		err := cfg.validateStepContextPaths()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

// TestStepContextPathsConfinedToDir refuses at load the context_paths: entry
// the run would refuse at preparation, after the steps before it had already
// run. dir: is the confinement root when set: `../ask/comment.json` beside
// `dir: repo` is the real case that only failed mid-build.
func TestStepContextPathsConfinedToDir(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		dir   string
		paths []string
		want  []string // substrings of the error; nil means the step loads
	}{
		{name: "escape with dir", dir: "repo", paths: []string{"../ask/comment.json", "CLAUDE.md"},
			want: []string{`agent "worker"`, `"../ask/comment.json"`, `dir: "repo"`, "drop dir:", `"ask/comment.json"`}},
		{name: "escape without dir", paths: []string{"../outside.md"},
			want: []string{`"../outside.md"`, "step root"}},
		{name: "absolute", paths: []string{"/etc/passwd"},
			want: []string{`"/etc/passwd"`, "absolute"}},
		{name: "absolute with dir", dir: "repo", paths: []string{"/etc/passwd"},
			want: []string{`"/etc/passwd"`, "absolute", `dir: "repo"`}},
		{name: "subpath with dir", dir: "repo", paths: []string{"CLAUDE.md", "docs/CONVENTIONS.md"}},
		{name: "dot-dot that stays inside dir", dir: "repo", paths: []string{"a/../b"}},
		{name: "dot-dot that stays inside the root", paths: []string{"repo/a/../b"}},
		// The run joins and cleans before it compares, so climbing out of dir:
		// and straight back in is inside; refusing it here would be a
		// load/run disagreement in the other direction.
		{name: "out of dir and back in", dir: "repo/cmd", paths: []string{"../cmd/main.go"}},
		// dir: is the root, not the artifact it names: the run refuses this too.
		{name: "deeper dir, climbing to its own artifact", dir: "repo/cmd", paths: []string{"../CLAUDE.md"},
			want: []string{`"../CLAUDE.md"`, `dir: "repo/cmd"`, `"repo/CLAUDE.md"`}},
		// What these render to is decided per cell or per run, so the load
		// check leaves them to the run rather than guess.
		{name: "templated path", dir: "repo", paths: []string{"../{{ .vars.dim }}/f.go"}},
		{name: "dir from a var", dir: "((where))", paths: []string{"../ask/comment.json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := &Config{
				Agents: []Agent{{Name: "worker", Source: AgentSource{Model: "openai/gpt-4o"}}},
				Jobs: []Job{{
					Name: "test",
					Plan: []Step{{Agent: "worker", Dir: tc.dir, ContextPaths: tc.paths}},
				}},
			}

			err := cfg.validateStepContextPaths()
			if tc.want == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				return
			}

			if err == nil {
				t.Fatalf("context_paths %v with dir %q loaded; want an error", tc.paths, tc.dir)
			}

			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

// TestResolveAgentInvocationCompaction covers CompactAfterTokens' resolution
// specifically — split out from TestResolveAgentInvocation (mirroring how
// TestResolveAgentInvocationImageOverride is its own function) to keep each
// under the linter's complexity budget.
func TestResolveAgentInvocationCompaction(t *testing.T) {
	t.Parallel()

	baseCfg := func(agent Agent) *Config {
		return &Config{Agents: []Agent{agent}}
	}

	t.Run("defaults to defaultCompactAfterTokens when unset", func(t *testing.T) {
		t.Parallel()

		cfg := baseCfg(Agent{Name: "a", Source: AgentSource{Model: "openai/gpt-4o"}})

		ri, err := cfg.ResolveAgentInvocation(Step{Agent: "a"})
		if err != nil {
			t.Fatal(err)
		}

		if ri.CompactAfterTokens != defaultCompactAfterTokens {
			t.Errorf("compactAfterTokens = %d, want %d (the default)", ri.CompactAfterTokens, defaultCompactAfterTokens)
		}
	})

	t.Run("explicit 0 stays 0, not re-defaulted", func(t *testing.T) {
		t.Parallel()

		zero := 0
		cfg := baseCfg(Agent{Name: "a", Source: AgentSource{Model: "openai/gpt-4o"}, CompactAfterTokens: &zero})

		ri, err := cfg.ResolveAgentInvocation(Step{Agent: "a"})
		if err != nil {
			t.Fatal(err)
		}

		if ri.CompactAfterTokens != 0 {
			t.Errorf("compactAfterTokens = %d, want 0 (explicitly disabled, not defaulted)", ri.CompactAfterTokens)
		}
	})

	t.Run("explicit non-zero value resolves through", func(t *testing.T) {
		t.Parallel()

		n := 5000
		cfg := baseCfg(Agent{Name: "a", Source: AgentSource{Model: "openai/gpt-4o"}, CompactAfterTokens: &n})

		ri, err := cfg.ResolveAgentInvocation(Step{Agent: "a"})
		if err != nil {
			t.Fatal(err)
		}

		if ri.CompactAfterTokens != 5000 {
			t.Errorf("compactAfterTokens = %d, want 5000", ri.CompactAfterTokens)
		}
	})
}

func TestValidateAgentCompactionRejectsNegative(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   *int
		wantErr bool
	}{
		{"unset is valid", nil, false},
		{"zero is valid", intPtr(0), false},
		{"a positive value is valid", intPtr(102_400), false},
		{"negative is rejected", intPtr(-1), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &Config{Agents: []Agent{
				{Name: "a", Source: AgentSource{Model: "openai/gpt-4o"}, CompactAfterTokens: tt.value},
			}}

			err := cfg.validateAgentCompaction()
			if (err != nil) != tt.wantErr {
				t.Errorf("validateAgentCompaction() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func intPtr(n int) *int { return &n }

func TestToolSpecUnmarshalYAML(t *testing.T) {
	t.Parallel()

	const doc = `
tools:
- read_file
- name: post_review
  description: post a review
  run: gh pr review {{ .args.action }}
`

	var v struct {
		Tools []ToolSpec `yaml:"tools"`
	}

	err := yaml.Unmarshal([]byte(doc), &v) //nolint:musttag // ToolSpec decodes itself (UnmarshalYAML); musttag knows only yaml.v3's Unmarshaler
	if err != nil {
		t.Fatal(err)
	}

	if len(v.Tools) != 2 {
		t.Fatalf("got %d tools, want 2", len(v.Tools))
	}

	if v.Tools[0].Builtin != "read_file" {
		t.Errorf("Tools[0].Builtin = %q, want %q", v.Tools[0].Builtin, "read_file")
	}

	if v.Tools[1].Name != "post_review" || v.Tools[1].Run != "gh pr review {{ .args.action }}" {
		t.Errorf("Tools[1] = %+v, want a custom post_review tool", v.Tools[1])
	}
}

func TestToolSpecUnmarshalYAMLInvalid(t *testing.T) {
	t.Parallel()

	const doc = `
tools:
- [not, a, valid, entry]
`

	var v struct {
		Tools []ToolSpec `yaml:"tools"`
	}

	err := yaml.Unmarshal([]byte(doc), &v) //nolint:musttag // ToolSpec decodes itself (UnmarshalYAML); musttag knows only yaml.v3's Unmarshaler
	if err == nil {
		t.Error("expected an error for a sequence-node tool entry")
	}
}

func TestFixSpecUnmarshalScalar(t *testing.T) {
	t.Parallel()

	var v struct {
		Fix *FixSpec `yaml:"fix"`
	}

	err := yaml.Unmarshal([]byte("fix: fixer\n"), &v) //nolint:musttag // FixSpec decodes itself (UnmarshalYAML); musttag knows only yaml.v3's Unmarshaler
	if err != nil {
		t.Fatal(err)
	}

	if v.Fix == nil || v.Fix.Agent != "fixer" {
		t.Fatalf("Fix = %+v, want agent=fixer", v.Fix)
	}
}

func TestFixSpecUnmarshalMapping(t *testing.T) {
	t.Parallel()

	const doc = `
fix:
  agent: fixer
  messages:
    - only touch parser.go
  dir: repo
  attempts: 2
  tools: [read_file, run_shell]
`

	var v struct {
		Fix *FixSpec `yaml:"fix"`
	}

	err := yaml.Unmarshal([]byte(doc), &v) //nolint:musttag // FixSpec decodes itself (UnmarshalYAML); musttag knows only yaml.v3's Unmarshaler
	if err != nil {
		t.Fatal(err)
	}

	got := v.Fix
	if got == nil {
		t.Fatal("Fix is nil")
	}

	if got.Agent != "fixer" || got.Dir != "repo" {
		t.Errorf("Fix = %+v, want the mapping's values", got)
	}

	if want := []string{"only touch parser.go"}; !slices.Equal(got.Messages, want) {
		t.Errorf("Fix.Messages = %q, want %q", got.Messages, want)
	}

	if got.Attempts == nil || *got.Attempts != 2 {
		t.Errorf("Fix.Attempts = %v, want 2", got.Attempts)
	}

	granted := make([]string, 0, len(got.Tools))
	for _, tool := range got.Tools {
		granted = append(granted, tool.Builtin)
	}

	if strings.Join(granted, ",") != "read_file,run_shell" {
		t.Errorf("Fix.Tools = %+v, want [read_file run_shell]", got.Tools)
	}
}

func TestFixSpecUnmarshalSequenceErrors(t *testing.T) {
	t.Parallel()

	var v struct {
		Fix *FixSpec `yaml:"fix"`
	}

	err := yaml.Unmarshal([]byte("fix: [a, b]\n"), &v) //nolint:musttag // FixSpec decodes itself (UnmarshalYAML); musttag knows only yaml.v3's Unmarshaler
	if err == nil {
		t.Error("expected an error for a sequence-node fix entry")
	}
}

func TestStableStrings(t *testing.T) {
	t.Parallel()

	got := StableStrings(nil)
	if got == nil || len(got) != 0 {
		t.Errorf("StableStrings(nil) = %#v, want a non-nil empty slice", got)
	}

	in := []string{"a", "b"}
	out := StableStrings(in)
	out[0] = "mutated"

	if in[0] != "a" {
		t.Error("StableStrings did not return an independent copy")
	}
}

func TestValidateArtifactName(t *testing.T) {
	t.Parallel()

	valid := []string{"repo", "built-output", "a.b_c", "R2D2"}
	for _, name := range valid {
		err := ValidateArtifactName(name)
		if err != nil {
			t.Errorf("ValidateArtifactName(%q) = %v, want nil", name, err)
		}
	}

	invalid := []string{"", "..", "../evil", "a/b", ".hidden", "-leading-dash", "with space"}
	for _, name := range invalid {
		err := ValidateArtifactName(name)
		if err == nil {
			t.Errorf("ValidateArtifactName(%q) = nil, want an error", name)
		}
	}
}

func TestLoadConfigAndLookups(t *testing.T) {
	t.Parallel()

	const pipeline = `
resource_types:
- name: pull-request
  config:
    check: gh pr list
resources:
- name: prs
  type: pull-request
  source:
    repo: jtarchie/ci
jobs:
- name: review
  plan:
  - get: prs
  - task: review
    inputs: []
    run: echo hi
`

	path := filepath.Join(t.TempDir(), "pipeline.yml")

	err := os.WriteFile(path, []byte(pipeline), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}

	if got := cfg.JobNames(); !slicesEqual(got, []string{"review"}) {
		t.Errorf("JobNames() = %v, want [review]", got)
	}

	_, err = cfg.FindResource("prs")
	if err != nil {
		t.Errorf("FindResource(prs): %v", err)
	}

	_, err = cfg.FindResourceType("pull-request")
	if err != nil {
		t.Errorf("FindResourceType(pull-request): %v", err)
	}

	_, err = cfg.FindJob("review")
	if err != nil {
		t.Errorf("FindJob(review): %v", err)
	}

	missingLookups := []func() error{
		func() error { _, err := cfg.FindResource("nope"); return err },
		func() error { _, err := cfg.FindResourceType("nope"); return err },
		func() error { _, err := cfg.FindJob("nope"); return err },
	}
	for _, lookup := range missingLookups {
		err := lookup()
		if err == nil {
			t.Error("expected error looking up a missing name")
		}
	}
}

func TestLoadConfigAgentToolRequired(t *testing.T) {
	t.Parallel()

	const pipeline = `
agents:
- name: reviewer
  source:
    model: lmstudio/qwen2.5-coder
  tools:
  - name: post_review
    description: Post a review.
    run: gh pr review --{{ .args.action }}
    required: true
  - name: notify
    description: Not required.
    run: echo hi
jobs:
- name: review
  plan:
  - agent: reviewer
    inputs: []
    messages:
      - go
`

	path := filepath.Join(t.TempDir(), "pipeline.yml")

	err := os.WriteFile(path, []byte(pipeline), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}

	agent, err := cfg.FindAgent("reviewer")
	if err != nil {
		t.Fatal(err)
	}

	required := make(map[string]bool, len(agent.Tools))
	for _, tool := range agent.Tools {
		required[tool.Name] = tool.Required
	}

	if !required["post_review"] {
		t.Error("post_review.Required = false, want true")
	}

	if required["notify"] {
		t.Error("notify.Required = true, want false")
	}
}

func TestLoadConfigErrors(t *testing.T) {
	t.Parallel()

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()

		_, err := LoadConfig(filepath.Join(t.TempDir(), "absent.yml"))
		if err == nil {
			t.Error("expected error for missing file")
		}
	})

	t.Run("invalid yaml", func(t *testing.T) {
		t.Parallel()

		path := filepath.Join(t.TempDir(), "bad.yml")

		err := os.WriteFile(path, []byte("jobs: [oops"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		_, err = LoadConfig(path)
		if err == nil {
			t.Error("expected error for invalid YAML")
		}
	})
}

func TestResolveTaskImageOverride(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Tasks: []Task{{Name: "build", Run: "echo hi", Image: "golang:1.26"}},
	}

	t.Run("inline step (its own run:) uses its own image, never consulting tasks:", func(t *testing.T) {
		t.Parallel()

		rt, err := cfg.ResolveTask(Step{Task: "build", Run: "echo inline", Image: "alpine"})
		if err != nil {
			t.Fatal(err)
		}

		if rt.Image != "alpine" {
			t.Errorf("image = %q, want %q", rt.Image, "alpine")
		}
	})

	t.Run("referenced step with no image of its own inherits the task's", func(t *testing.T) {
		t.Parallel()

		rt, err := cfg.ResolveTask(Step{Task: "build"})
		if err != nil {
			t.Fatal(err)
		}

		if rt.Image != "golang:1.26" {
			t.Errorf("image = %q, want %q (inherited from the task)", rt.Image, "golang:1.26")
		}
	})

	t.Run("referenced step's own image overrides the task's", func(t *testing.T) {
		t.Parallel()

		rt, err := cfg.ResolveTask(Step{Task: "build", Image: "alpine"})
		if err != nil {
			t.Fatal(err)
		}

		if rt.Image != "alpine" {
			t.Errorf("image = %q, want %q (step override)", rt.Image, "alpine")
		}
	})

	t.Run("no image anywhere resolves to empty (host execution)", func(t *testing.T) {
		t.Parallel()

		noImageCfg := &Config{Tasks: []Task{{Name: "plain", Run: "echo hi"}}}

		rt, err := noImageCfg.ResolveTask(Step{Task: "plain"})
		if err != nil {
			t.Fatal(err)
		}

		if rt.Image != "" {
			t.Errorf("image = %q, want empty", rt.Image)
		}
	})
}

func TestResolveAgentInvocationImageOverride(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Agents: []Agent{{Name: "reviewer", Source: AgentSource{Model: "openai/gpt-4o"}, Image: "python:3.12"}},
	}

	t.Run("step with no image of its own inherits the agent's", func(t *testing.T) {
		t.Parallel()

		ri, err := cfg.ResolveAgentInvocation(Step{Agent: "reviewer"})
		if err != nil {
			t.Fatal(err)
		}

		if ri.Image != "python:3.12" {
			t.Errorf("image = %q, want %q (inherited from the agent)", ri.Image, "python:3.12")
		}
	})

	t.Run("step's own image overrides the agent's", func(t *testing.T) {
		t.Parallel()

		ri, err := cfg.ResolveAgentInvocation(Step{Agent: "reviewer", Image: "node:22"})
		if err != nil {
			t.Fatal(err)
		}

		if ri.Image != "node:22" {
			t.Errorf("image = %q, want %q (step override)", ri.Image, "node:22")
		}
	})

	t.Run("no image anywhere resolves to empty (host execution)", func(t *testing.T) {
		t.Parallel()

		noImageCfg := &Config{Agents: []Agent{{Name: "a", Source: AgentSource{Model: "openai/gpt-4o"}}}}

		ri, err := noImageCfg.ResolveAgentInvocation(Step{Agent: "a"})
		if err != nil {
			t.Fatal(err)
		}

		if ri.Image != "" {
			t.Errorf("image = %q, want empty", ri.Image)
		}
	})
}

func TestUsesImages(t *testing.T) {
	t.Parallel()

	t.Run("no image anywhere", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{
			ResourceTypes: []ResourceType{{Name: "git"}},
			Tasks:         []Task{{Name: "build", Run: "echo hi"}},
			Jobs:          []Job{{Name: "main", Plan: []Step{{Task: "build"}}}},
		}

		if cfg.UsesImages() {
			t.Error("UsesImages() = true, want false")
		}
	})

	t.Run("resource_type image", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{ResourceTypes: []ResourceType{{Name: "git", Image: "alpine/git"}}}

		if !cfg.UsesImages() {
			t.Error("UsesImages() = false, want true (resource_type sets image)")
		}
	})

	t.Run("agent image", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Agents: []Agent{{Name: "a", Image: "python:3.12"}}}

		if !cfg.UsesImages() {
			t.Error("UsesImages() = false, want true (agent sets image)")
		}
	})

	t.Run("top-level task image", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Tasks: []Task{{Name: "build", Image: "golang:1.26"}}}

		if !cfg.UsesImages() {
			t.Error("UsesImages() = false, want true (task sets image)")
		}
	})

	t.Run("step-level image only", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Jobs: []Job{{Name: "main", Plan: []Step{{Task: "t", Run: "echo hi", Image: "alpine"}}}}}

		if !cfg.UsesImages() {
			t.Error("UsesImages() = false, want true (step sets image)")
		}
	})
}

func TestValidateImagesRejectsGetAndPutSteps(t *testing.T) {
	t.Parallel()

	t.Run("image on a get step is rejected", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Jobs: []Job{{Name: "main", Plan: []Step{{Get: "repo", Image: "alpine"}}}}}

		err := cfg.validateImages()
		if err == nil {
			t.Error("expected an error for image: on a get step")
		}
	})

	t.Run("image on a put step is rejected", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Jobs: []Job{{Name: "main", Plan: []Step{{Put: "repo", Image: "alpine"}}}}}

		err := cfg.validateImages()
		if err == nil {
			t.Error("expected an error for image: on a put step")
		}
	})

	t.Run("image on a task step is fine", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Jobs: []Job{{Name: "main", Plan: []Step{{Task: "t", Run: "echo hi", Image: "alpine"}}}}}

		err := cfg.validateImages()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("image on an agent step is fine", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Jobs: []Job{{Name: "main", Plan: []Step{{Agent: "a", Image: "alpine"}}}}}

		err := cfg.validateImages()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

// TestValidateImageValuesRejectsLeadingDash guards against an image: value
// that docker's argument parser would read as a flag rather than an image
// reference (e.g. "--privileged"), which could grant container-escape
// primitives (privileged mode, an arbitrary bind mount, host networking) if
// it reached `docker run` unrejected. Covers every place image: can be set.
func TestValidateImageValuesRejectsLeadingDash(t *testing.T) {
	t.Parallel()

	t.Run("resource_type image", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{ResourceTypes: []ResourceType{{Name: "git", Image: "--privileged"}}}

		err := cfg.validateImageValues()
		if err == nil {
			t.Error("expected an error for a resource_type image starting with '-'")
		}
	})

	t.Run("agent image", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Agents: []Agent{{Name: "a", Image: "-v /:/host"}}}

		err := cfg.validateImageValues()
		if err == nil {
			t.Error("expected an error for an agent image starting with '-'")
		}
	})

	t.Run("top-level task image", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Tasks: []Task{{Name: "build", Image: "--network=host"}}}

		err := cfg.validateImageValues()
		if err == nil {
			t.Error("expected an error for a task image starting with '-'")
		}
	})

	t.Run("step image", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Jobs: []Job{{Name: "main", Plan: []Step{{Task: "t", Run: "echo hi", Image: "--entrypoint=sh"}}}}}

		err := cfg.validateImageValues()
		if err == nil {
			t.Error("expected an error for a step image starting with '-'")
		}
	})

	t.Run("ordinary image is fine", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{ResourceTypes: []ResourceType{{Name: "git", Image: "alpine/git"}}}

		err := cfg.validateImageValues()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

// TestValidateAgentEndpointsRejectsUserinfo guards the security finding that
// an agent's source.endpoint: with an embedded credential (e.g.
// "https://user:token@proxy/") was hashed verbatim into every agent step's
// merkle content and persisted through store.RecordNode, cleartext, in
// .steps/state.db -- despite this codebase's own documented claim that
// hashed content excludes anything "secret-adjacent". That exclusion only
// ever covered api_key_env's name/value; a credential living directly in
// endpoint was never scrubbed.
func TestValidateAgentEndpointsRejectsUserinfo(t *testing.T) {
	t.Parallel()

	t.Run("endpoint with userinfo is rejected", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Agents: []Agent{{Name: "a", Source: AgentSource{Model: "x", Endpoint: "https://user:token@proxy.internal/v1/"}}}} //nolint:gosec // test fixture: the literal this validator must reject, not a real credential

		err := cfg.validateAgentEndpoints()
		if err == nil {
			t.Error("expected an error for an endpoint embedding userinfo")
		}
	})

	t.Run("ordinary endpoint is fine", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Agents: []Agent{{Name: "a", Source: AgentSource{Model: "x", Endpoint: "https://proxy.internal/v1/"}}}}

		err := cfg.validateAgentEndpoints()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("no endpoint set is fine", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Agents: []Agent{{Name: "a", Source: AgentSource{Model: "openai/gpt-4"}}}}

		err := cfg.validateAgentEndpoints()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

func TestValidateFixAgentImages(t *testing.T) {
	t.Parallel()

	t.Run("a fix agent with its own image is rejected, from a top-level task", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{
			Agents: []Agent{{Name: "fixer", Image: "python:3.12"}},
			Tasks:  []Task{{Name: "build", Run: "echo hi", Fix: &FixSpec{Agent: "fixer"}}},
		}

		err := cfg.validateFixAgentImages()
		if err == nil {
			t.Error("expected an error for a fix agent with its own image:")
		}
	})

	t.Run("a fix agent with its own image is rejected, from a step-level fix override", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{
			Agents: []Agent{{Name: "fixer", Image: "python:3.12"}},
			Jobs: []Job{{Name: "main", Plan: []Step{
				{Task: "t", Run: "echo hi", Fix: &FixSpec{Agent: "fixer"}},
			}}},
		}

		err := cfg.validateFixAgentImages()
		if err == nil {
			t.Error("expected an error for a fix agent with its own image:")
		}
	})

	t.Run("a fix agent with no image of its own is fine", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{
			Agents: []Agent{{Name: "fixer"}},
			Tasks:  []Task{{Name: "build", Run: "echo hi", Fix: &FixSpec{Agent: "fixer"}}},
		}

		err := cfg.validateFixAgentImages()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("no fix: anywhere is fine", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Tasks: []Task{{Name: "build", Run: "echo hi"}}}

		err := cfg.validateFixAgentImages()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("a fix: agent name that doesn't resolve is left for run-time FindAgent, not rejected here", func(t *testing.T) {
		t.Parallel()

		cfg := &Config{Tasks: []Task{{Name: "build", Run: "echo hi", Fix: &FixSpec{Agent: "nonexistent"}}}}

		err := cfg.validateFixAgentImages()
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

// TestParseTimeout verifies that timeout strings parse correctly into durations.
func TestParseTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		wantErr bool
		want    string // string representation to verify
	}{
		{"empty string is zero", "", false, "0s"},
		{"1 second", "1s", false, "1s"},
		{"30 seconds", "30s", false, "30s"},
		{"2 minutes", "2m", false, "2m0s"},
		{"1 hour", "1h", false, "1h0m0s"},
		{"combined", "1h30m45s", false, "1h30m45s"},
		{"milliseconds", "100ms", false, "100ms"},
		{"invalid format", "invalid", true, ""},
		{"missing unit", "123", true, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			d, err := ParseTimeout(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseTimeout(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}

			if !tt.wantErr && d.String() != tt.want {
				t.Errorf("ParseTimeout(%q) = %v, want %v", tt.input, d.String(), tt.want)
			}
		})
	}
}

// TestResolveAgentInvocationDerivesCompactionBudget covers the defect that
// compaction, on by default at 80% of an *assumed* 128K window, compacted a
// 1M-context model at roughly a tenth of capacity — silently, forever, paying
// for a summarization call each time that bought nothing.
func TestResolveAgentInvocationDerivesCompactionBudget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		model          string
		explicitWindow int
		explicit       *int
		wantBudget     int
		wantWindow     int
	}{
		{
			name:       "a 1M model compacts against a 1M window",
			model:      "openrouter/google/gemini-2.5-pro",
			wantBudget: 970_000,
			wantWindow: 1_000_000,
		},
		{
			// The family entry, which is now the MINORITY case for claude-*:
			// only opus-4-5, haiku-4-5, opus-4-1 and 3-5-haiku are still 200K.
			name:       "a 200K model compacts against a 200K window",
			model:      "anthropic/claude-opus-4-5",
			wantBudget: 194_000,
			wantWindow: 200_000,
		},
		{
			// The regression the enumerated Anthropic entries exist for: every
			// current Claude is natively 1M, and the family entry's 200K
			// compacted them at a fifth of capacity.
			name:       "a 1M claude beats the 200K family entry",
			model:      "anthropic/claude-sonnet-4-5",
			wantBudget: 970_000,
			wantWindow: 1_000_000,
		},
		{
			// The same model as the case above, spelled the way OpenRouter
			// spells it. Without normalizeModelName the dotted form misses
			// every table entry and silently takes the 128K assumption.
			name:       "a dotted model id resolves like its dashed spelling",
			model:      "openrouter/anthropic/claude-sonnet-4.5",
			wantBudget: 970_000,
			wantWindow: 1_000_000,
		},
		{
			// examples/pr-review.yml's own model, which was compacting at
			// 102,400 — a tenth of capacity — against a 1M window.
			name:       "an opencode zen model resolves",
			model:      "opencode/glm-5.2",
			wantBudget: 970_000,
			wantWindow: 1_000_000,
		},
		{
			// The family entry catches the rest of the same family low: glm-5
			// and glm-5.1 are ~200K, not glm-5.2's 1M.
			name:       "a family entry catches its smaller siblings",
			model:      "opencode/glm-5.1",
			wantBudget: 194_000,
			wantWindow: 200_000,
		},
		{
			// gpt-5.4 went to ~1M but its own mini/nano stayed at 400K, so the
			// specific entries must be consulted before the family one.
			name:       "a family split resolves most-specific-first",
			model:      "openai/gpt-5.4-mini",
			wantBudget: 388_000,
			wantWindow: 400_000,
		},
		{
			name:       "a suffixed 1M variant beats its own family entry",
			model:      "anthropic/claude-opus-5[1m]",
			wantBudget: 970_000,
			wantWindow: 1_000_000,
		},
		{
			// The escape hatch for everything the table cannot know: a local
			// build, a release newer than the table, or a host serving a known
			// model with a smaller window than it has natively.
			name:           "an explicit context_window is used as the window",
			model:          "lmstudio/some-local-build-nobody-has-heard-of",
			explicitWindow: 64_000,
			wantBudget:     62_080,
			wantWindow:     64_000,
		},
		{
			// context_window: says what the model IS; compact_after_tokens:
			// overrides the budget outright, so it still wins over the former.
			name:           "compact_after_tokens outranks context_window",
			model:          "opencode/glm-5.2",
			explicitWindow: 64_000,
			explicit:       ptrTo(1000),
			wantBudget:     1000,
			wantWindow:     64_000,
		},
		{
			// The safe direction to be wrong in, and the no-behavior-change
			// case: everything this table has never heard of is unaffected.
			name:       "an unknown model keeps the conservative default",
			model:      "lmstudio/some-local-build-nobody-has-heard-of",
			wantBudget: defaultCompactAfterTokens,
			wantWindow: 0,
		},
		{
			name:       "an explicit budget outranks the derived one",
			model:      "anthropic/claude-opus-4-5",
			explicit:   ptrTo(1234),
			wantBudget: 1234,
			wantWindow: 200_000,
		},
		{
			name:       "an explicit 0 still disables compaction on a known model",
			model:      "anthropic/claude-opus-4-5",
			explicit:   ptrTo(0),
			wantBudget: 0,
			wantWindow: 200_000,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg := &Config{Agents: []Agent{{
				Name:               "a",
				Source:             AgentSource{Model: test.model},
				ContextWindow:      test.explicitWindow,
				CompactAfterTokens: test.explicit,
			}}}

			ri, err := cfg.ResolveAgentInvocation(Step{Agent: "a"})
			if err != nil {
				t.Fatal(err)
			}

			if ri.CompactAfterTokens != test.wantBudget {
				t.Errorf("compact_after_tokens = %d, want %d", ri.CompactAfterTokens, test.wantBudget)
			}

			// The window is carried so a run can say what the budget was
			// derived from; 0 means "we do not know this model".
			if ri.ContextWindow != test.wantWindow {
				t.Errorf("context_window = %d, want %d", ri.ContextWindow, test.wantWindow)
			}
		})
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestValidateJoinsCredentialErrors(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		Agents:     []Agent{{Name: "a", Source: AgentSource{Model: "x", Endpoint: "https://user:token@proxy.internal/v1/"}}}, //nolint:gosec // test fixture: the literal this validator must reject, not a real credential
		MCPServers: []MCPServer{{Endpoint: "https://srv.internal/"}},
	}

	err := cfg.validate()
	if err == nil {
		t.Fatal("expected errors")
	}

	for _, want := range []string{"must not embed credentials", "mcp_servers[0]: name is required"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("joined error missing %q: %v", want, err)
		}
	}
}
