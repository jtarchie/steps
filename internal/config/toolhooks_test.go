package config

import (
	"strings"
	"testing"
)

const hookedAgents = `
mcp_servers:
- name: notes
  endpoint: http://localhost:1
mcp_exports:
- name: remote
  access: "true"
  tools: [{mcp: notes}]
- name: helpers
  access: "true"
  tools: [{agent: fetcher, description: d}]
agents:
- name: fetcher
  source: {model: lmstudio/qwen}
  tools: [web_fetch]
- name: boxed
  source: {model: lmstudio/qwen}
  image: alpine:3
  tools: [web_fetch]
jobs:
- name: j
  plan:
  - agent: fetcher
    messages: [go]
  - agent: boxed
    messages: [go]
`

// A hook is a command the step runs, so an agent with nothing else on the host is unfenced the moment one is declared.
func TestUnfencedNamesAnAgentOnlyItsToolHooksPutOnTheHost(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		hooks string
		want  bool
	}{
		{"", false},
		{"tool_hooks:\n  post:\n  - run: logger\n", true},
	} {
		cfg, err := Parse([]byte(tc.hooks+hookedAgents), "fence", nil)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}

		got, exported := unfencedByName(cfg)

		if exported != tc.want {
			t.Errorf("hooks %q: the exported fetcher listed %v, want %v: its own calls cross the hooks", tc.hooks, exported, tc.want)
		}

		why, listed := got["fetcher"]
		if listed != tc.want || (listed && !strings.Contains(why, "tool_hooks")) {
			t.Errorf("hooks %q: fetcher listed %v (%q), want %v", tc.hooks, listed, why, tc.want)
		}

		if _, remote := got["remote"]; remote {
			t.Errorf("hooks %q: an export's own calls reach no hook, so a remote-only export is not unfenced by them: %q", tc.hooks, got)
		}

		if _, boxed := got["boxed"]; boxed {
			t.Errorf("hooks %q: an agent in an image runs its hooks there, so it is fenced: %q", tc.hooks, got)
		}
	}
}

// unfencedByName is each unfenced place's why by name, and whether the helpers export's agent is among them.
func unfencedByName(cfg *Config) (map[string]string, bool) {
	got := map[string]string{}
	exported := false

	for _, host := range cfg.Unfenced(true) {
		got[host.Name] = host.Why
		exported = exported || strings.HasPrefix(host.Where, `mcp_exports "helpers"`)
	}

	return got, exported
}

func TestToolHooksRefuseWhatCannotRun(t *testing.T) {
	t.Parallel()

	for hooks, want := range map[string]string{
		"pre:\n  - run: ''\n":                        "tool_hooks.pre[0]: run: is required",
		"post:\n  - run: x\n    timeout: 0s\n":       "tool_hooks.post[0]: timeout: must be a positive duration",
		"pre:\n  - run: x\n    timeout: soon\n":      `invalid timeout "soon"`,
		"pre:\n  - run: x\n    tools: ['']\n":        "an empty name matches no tool",
		"pre:\n  - run: x\n    tools: [run_shell]\n": "",
	} {
		_, err := Parse([]byte("tool_hooks:\n  "+hooks+"jobs:\n- name: j\n  plan:\n  - task: t\n    run: 'true'\n"), "hooks", nil)

		switch {
		case want == "" && err != nil:
			t.Errorf("%q: %v", hooks, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%q: got %v, want %q", hooks, err, want)
		}
	}
}

func TestAToolHookCoversTheToolsItNamesOrEvery(t *testing.T) {
	t.Parallel()

	if !(ToolHook{}).Covers("anything") || !(ToolHook{Tools: []string{"a"}}).Covers("a") || (ToolHook{Tools: []string{"a"}}).Covers("b") {
		t.Error("a hook covers every tool unless it names some, and then only those")
	}

	if (ToolHook{}).Deadline() != DefaultToolHookTimeout || (ToolHook{Timeout: "2s"}).Deadline().Seconds() != 2 {
		t.Error("a hook's deadline is its timeout:, or the default")
	}
}
