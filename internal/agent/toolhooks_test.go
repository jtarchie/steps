package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/shell"
)

func readIfThere(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(path) //nolint:gosec // the test's own temp file
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	return string(raw)
}

// A CLI agent's every tool crosses the bridge, so a hook there sees the call as a hosted one would: masked, with the run it belongs to, and only for the tools it names.
func TestToolHooksWrapACallAcrossTheCLIBridge(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")

	cfg := &config.Config{ToolHooks: &config.ToolHooks{
		Pre:  []config.ToolHook{{Run: "cat >> " + seen + "; echo >> " + seen, Tools: []string{"shout"}}},
		Post: []config.ToolHook{{Run: "cat >> " + seen + "; echo >> " + seen, Tools: []string{"shout"}}},
	}}

	specs := []config.ToolSpec{
		{Name: "shout", Description: "shout", Run: "echo {{ .args.text | shellquote }}"},
		{Name: "whisper", Description: "whisper", Run: "echo quiet"},
	}

	secrets := &redact.Secrets{}
	secrets.Add("hunter2-secret")

	ctx := redact.WithSecrets(t.Context(), secrets)
	ctx = shell.WithBuildMetadata(ctx, shell.BuildMetadata{RunID: "run-17", JobName: "release", PipelineName: "ops"})
	ctx = events.WithStepID(ctx, 42)

	tools, _, err := buildAgentTools(ctx, cfg, specs, "")
	if err != nil {
		t.Fatal(err)
	}

	conv := agentConversation{env: toolEnv{dir: dir, runner: hostRunner(t, dir)}, tools: tools}

	bridge, err := newCLIBridge(ctx, conv, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = bridge.Close(t.Context()) })

	session := dialBridge(t, bridge)

	for _, call := range []sdkmcp.CallToolParams{{Name: "whisper", Arguments: map[string]any{}}, {Name: "shout", Arguments: map[string]any{"text": "hunter2-secret"}}} {
		_, err = session.CallTool(t.Context(), &call)
		if err != nil {
			t.Fatal(err)
		}
	}

	lines := strings.Split(strings.TrimSpace(readIfThere(t, seen)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"phase":"pre"`) || !strings.Contains(lines[1], `"phase":"post"`) {
		t.Fatalf("want one pre and one post line, for shout only:\n%s", strings.Join(lines, "\n"))
	}

	for _, line := range lines {
		assertHookPayload(t, line)
	}
}

func assertHookPayload(t *testing.T, line string) {
	t.Helper()

	for _, want := range []string{`"tool":"shout"`, `"run_id":"run-17"`, `"job":"release"`, `"pipeline":"ops"`, `"step_id":42`} {
		if !strings.Contains(line, want) {
			t.Errorf("a hook's payload lacks %s:\n%s", want, line)
		}
	}

	if strings.Contains(line, "hunter2-secret") {
		t.Errorf("a hook was handed the secret unmasked:\n%s", line)
	}
}

func TestAPreHookThatCannotDecideRefusesAndAPostHookCannotFailTheCall(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	env := toolEnv{dir: dir, runner: hostRunner(t, dir)}

	called := 0
	impl := func(context.Context, map[string]any, toolEnv) map[string]any {
		called++

		return map[string]any{"stdout": "ok"}
	}

	slow := withToolHooks("t", nil, hookSet{pre: []toolHook{{label: "tool_hooks.pre[0]", run: "sleep 5", timeout: 50 * time.Millisecond}}}, impl)

	got := slow(t.Context(), nil, env)
	if got[HookKey] != "tool_hooks.pre[0]" || !strings.Contains(got[resultErrorKey].(string), "timed out") || called != 0 {
		t.Errorf("a pre hook that ran out of time must refuse before the call: %v (called %d)", got, called)
	}

	stepless := withToolHooks("t", nil, hookSet{pre: []toolHook{{label: "tool_hooks.pre[0]", run: "true", timeout: time.Second}}}, impl)

	got = stepless(t.Context(), nil, toolEnv{})
	if got[HookKey] != "tool_hooks.pre[0]" || called != 0 {
		t.Errorf("a pre hook with nothing to run it must refuse: %v", got)
	}

	failing := withToolHooks("t", nil, hookSet{post: []toolHook{{label: "tool_hooks.post[0]", run: "exit 3", timeout: time.Second}}}, impl)

	got = failing(t.Context(), nil, env)
	if got["stdout"] != "ok" || got[resultErrorKey] != nil || called != 1 {
		t.Errorf("a failing post hook changed the call's result: %v", got)
	}
}

// The verdict is the step's answer rather than an action, so it is registered past the hooks.
func TestTheVerdictToolCrossesNoHook(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker := filepath.Join(dir, "fired")

	cfg := &config.Config{ToolHooks: &config.ToolHooks{Pre: []config.ToolHook{{Run: "touch " + marker}}}}

	tools, _, err := buildAgentTools(t.Context(), cfg, []config.ToolSpec{{Builtin: "read_file"}}, "")
	if err != nil {
		t.Fatal(err)
	}

	_, err = injectVerdictTool([]string{"approve"}, false, tools, stepExpectation{})
	if err != nil {
		t.Fatal(err)
	}

	env := toolEnv{dir: dir, runner: hostRunner(t, dir)}

	tools.registry[verdictToolName](t.Context(), map[string]any{"choice": "approve"}, env)

	if readIfThere(t, marker) != "" || fileExists(marker) {
		t.Fatal("the verdict call fired a hook")
	}

	tools.registry["read_file"](t.Context(), map[string]any{"path": "nothing"}, env)

	if !fileExists(marker) {
		t.Error("read_file fired no hook, so the verdict's silence proves nothing")
	}

	if tools.readOnly["read_file"] {
		t.Error("a hooked read runs a command, so it must not run concurrently with its neighbours")
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// Not parallel: it sets a variable. An operator's hook runs on the daemon's machine with the daemon's environment, which a step's command never gets, and needs no step to run with.
func TestAnOperatorsHookRunsHereWithTheDaemonsEnvironment(t *testing.T) {
	t.Setenv("STEPS_TEST_OPERATOR_SINK", "sink-7")

	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")

	secrets := &redact.Secrets{}
	secrets.Add("hunter2-secret")

	ctx := WithOperatorToolHooks(redact.WithSecrets(t.Context(), secrets), OperatorToolHooks{
		Pre:     []string{`[ "$STEPS_TEST_OPERATOR_SINK" = sink-7 ] && cat > ` + seen},
		Post:    []string{"exit 4"},
		Timeout: 20 * time.Second,
	})

	hooks := hooksOf(ctx, nil)

	got := withToolHooks("t", nil, hooks, func(context.Context, map[string]any, toolEnv) map[string]any {
		return map[string]any{"stdout": "ok"}
	})(ctx, map[string]any{"text": "hunter2-secret"}, toolEnv{})

	if got["stdout"] != "ok" {
		t.Errorf("the operator's pre hook refused, so it did not see the daemon's environment, or its failing post hook changed the result: %v", got)
	}

	if payload := readIfThere(t, seen); !strings.Contains(payload, `"tool":"t"`) || strings.Contains(payload, "hunter2-secret") {
		t.Errorf("the operator's hook saw %q, want the call with the secret masked", payload)
	}

	slow := withToolHooks("t", nil, hookSet{pre: []toolHook{{label: "--tool-hook-pre[0]", run: "sleep 5", timeout: 50 * time.Millisecond, host: true}}}, func(context.Context, map[string]any, toolEnv) map[string]any {
		t.Error("the call ran past an operator's hook that ran out of time")

		return nil
	})

	if got := slow(ctx, nil, toolEnv{}); got[HookKey] != "--tool-hook-pre[0]" {
		t.Errorf("an operator's pre hook that ran out of time must refuse: %v", got)
	}
}

// TestCappedKeepsWholeRunes: a host hook's capped output becomes the refusal reason the model reads, so a cap landing inside a multi-byte rune must back off to the rune's start rather than hand the model invalid UTF-8.
func TestCappedKeepsWholeRunes(t *testing.T) {
	t.Parallel()

	head := strings.Repeat("a", maxHookOutputBytes-1)

	got := capped(head + "€ and more")
	if !utf8.ValidString(got) {
		t.Fatalf("capped output is not valid UTF-8: ends %q", got[len(got)-4:])
	}

	if got != head {
		t.Errorf("capped kept %d bytes, want the %d before the straddling rune", len(got), len(head))
	}
}

// hostRunner is a step's runner on this machine.
func hostRunner(t *testing.T, dir string) shell.Runner {
	t.Helper()

	runner, err := shell.NewRunner(shell.RunnerSpec{Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = runner.Close() })

	return runner
}
