package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/shell"
)

// HookKey is the key of a refusal result naming the hook that made it.
const HookKey = "hook"

// maxHookOutputBytes caps what a hook prints that is kept: a refusal's reason, or a failure's log line.
const maxHookOutputBytes = 4_000

// OperatorToolHooks are a daemon's own hooks, wrapped around every pipeline's: run on the daemon's machine with its environment, never hashed, and beyond a pipeline's reach to turn off.
type OperatorToolHooks struct {
	Pre, Post []string
	Timeout   time.Duration
}

type operatorHooksKey struct{}

// WithOperatorToolHooks carries the daemon's hooks to every agent built under ctx.
func WithOperatorToolHooks(ctx context.Context, hooks OperatorToolHooks) context.Context {
	return context.WithValue(ctx, operatorHooksKey{}, hooks)
}

// toolHook is one hook, resolved: the pipeline's, run by the step's runner, or the operator's (host), run on this machine.
type toolHook struct {
	label   string
	run     string
	timeout time.Duration
	tools   []string
	host    bool
}

func (h toolHook) covers(tool string) bool {
	return config.ToolHook{Tools: h.tools}.Covers(tool)
}

// hookSet is every hook that wraps a call, in the order each phase runs.
type hookSet struct {
	pre, post []toolHook
}

// hooksOf is the hooks around every call: the operator's pre, the pipeline's pre, the call, the pipeline's post, the operator's post.
func hooksOf(ctx context.Context, cfg *config.Config) hookSet {
	operator, _ := ctx.Value(operatorHooksKey{}).(OperatorToolHooks)

	timeout := operator.Timeout
	if timeout <= 0 {
		timeout = config.DefaultToolHookTimeout
	}

	set := hookSet{pre: operatorHooks("--tool-hook-pre", operator.Pre, timeout)}

	if cfg != nil && cfg.ToolHooks != nil {
		set.pre = append(set.pre, pipelineHooks("pre", cfg.ToolHooks.Pre)...)
		set.post = pipelineHooks("post", cfg.ToolHooks.Post)
	}

	set.post = append(set.post, operatorHooks("--tool-hook-post", operator.Post, timeout)...)

	return set
}

func pipelineHooks(phase string, hooks []config.ToolHook) []toolHook {
	out := make([]toolHook, 0, len(hooks))

	for i, hook := range hooks {
		out = append(out, toolHook{label: fmt.Sprintf("tool_hooks.%s[%d]", phase, i), run: hook.Run, timeout: hook.Deadline(), tools: hook.Tools})
	}

	return out
}

func operatorHooks(flag string, runs []string, timeout time.Duration) []toolHook {
	out := make([]toolHook, 0, len(runs))

	for i, run := range runs {
		out = append(out, toolHook{label: fmt.Sprintf("%s[%d]", flag, i), run: run, timeout: timeout, host: true})
	}

	return out
}

// forTool is the hooks that cover tool, or nothing.
func (s hookSet) forTool(tool string) hookSet {
	var out hookSet

	for _, hook := range s.pre {
		if hook.covers(tool) {
			out.pre = append(out.pre, hook)
		}
	}

	for _, hook := range s.post {
		if hook.covers(tool) {
			out.post = append(out.post, hook)
		}
	}

	return out
}

func (s hookSet) empty() bool { return len(s.pre)+len(s.post) == 0 }

// hooked wraps every impl this spec produced in the hooks that cover it, reporting whether any did.
func (r resolvedSpec) hooked(hooks hookSet, spec config.ToolSpec) bool {
	wrapped := false

	for name, impl := range r.impls {
		covering := hooks.forTool(name)
		if covering.empty() {
			continue
		}

		r.impls[name] = withToolHooks(name, spec.Args, covering, impl)
		wrapped = true
	}

	return wrapped
}

// withToolHooks runs the pre hooks in order, the call if none refused, then the post hooks. A refused call reaches no post hook: nothing ran for it to observe.
func withToolHooks(tool string, pins map[string]string, hooks hookSet, impl toolImpl) toolImpl {
	return func(ctx context.Context, args map[string]any, env toolEnv) map[string]any {
		seen := mergePinnedArgs(args, pins)

		for _, hook := range hooks.pre {
			reason, refused := hook.exec(ctx, env, hookPayload(ctx, "pre", tool, seen, nil))
			if refused {
				return map[string]any{resultErrorKey: reason, HookKey: hook.label}
			}
		}

		result := impl(ctx, args, env)

		for _, hook := range hooks.post {
			reason, failed := hook.exec(ctx, env, hookPayload(ctx, "post", tool, seen, result))
			if failed {
				slog.WarnContext(ctx, "agent.tool_hook.post_failed", "hook", hook.label, "tool", tool, "reason", reason)
			}
		}

		return result
	}
}

// hookPayload is the call as a hook reads it, with the run's secrets masked in every value.
func hookPayload(ctx context.Context, phase, tool string, args, result map[string]any) string {
	meta := shell.MetadataFrom(ctx)

	payload := map[string]any{
		"phase":    phase,
		"tool":     tool,
		"args":     orEmptyArgs(args),
		"pipeline": meta.PipelineName,
		"job":      meta.JobName,
		"run_id":   meta.RunID,
		"step_id":  events.StepID(ctx),
	}

	if result != nil {
		payload["result"] = result
	}

	secrets := redact.SecretsFrom(ctx)
	if !secrets.Empty() {
		payload, _ = scrubValues(payload, secrets.String).(map[string]any)
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		// A result that cannot be encoded still names the call; a tool name is a bare identifier, which %q quotes as JSON does.
		return fmt.Sprintf(`{"phase":%q,"tool":%q}`, phase, tool)
	}

	return string(raw)
}

// exec runs the hook: the operator's on this machine, the pipeline's where the step runs its commands. It answers whether the hook said no — a nonzero exit, a crash or a timeout, since a check that could not decide has not said yes — and why.
func (h toolHook) exec(ctx context.Context, env toolEnv, payload string) (string, bool) {
	if h.host {
		hookCtx, cancel := context.WithTimeout(ctx, h.timeout)
		defer cancel()

		res, err := execOnHost(hookCtx, h.run, payload)

		return h.judge(hookCtx, res, err)
	}

	if env.runner == nil {
		return fmt.Sprintf("tool hook %s could not run: this call has no step to run it with, so it was refused", h.label), true
	}

	hookCtx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()

	res, err := env.runner.Exec(hookCtx, shell.Command{Script: h.run, Input: payload, Capture: true, Limit: maxHookOutputBytes, ExitAsData: true})

	return h.judge(hookCtx, res, err)
}

func (h toolHook) judge(hookCtx context.Context, res shell.Result, err error) (string, bool) {
	switch {
	case errors.Is(hookCtx.Err(), context.DeadlineExceeded):
		return fmt.Sprintf("tool hook %s timed out after %s, so the call was refused", h.label, h.timeout), true
	case err != nil:
		return fmt.Sprintf("tool hook %s could not run, so the call was refused: %s", h.label, err), true
	case res.Code == 0:
		return "", false
	}

	said := strings.TrimSpace(res.Stderr)
	if said == "" {
		said = strings.TrimSpace(res.Stdout)
	}

	if said == "" {
		return fmt.Sprintf("refused by tool hook %s (exit %d)", h.label, res.Code), true
	}

	return fmt.Sprintf("refused by tool hook %s: %s", h.label, said), true
}

// execOnHost runs an operator's hook with the daemon's whole environment, which is where its credentials and log sinks are, plus the build metadata a step's command gets.
func execOnHost(ctx context.Context, script, payload string) (shell.Result, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", script) //nolint:gosec // the operator's own command, from the daemon's flags
	cmd.Stdin = strings.NewReader(payload)
	cmd.WaitDelay = cliWaitDelay

	cmd.Env = os.Environ()
	for name, value := range shell.BuildEnv(ctx) {
		cmd.Env = append(cmd.Env, name+"="+value)
	}

	// ponytail: buffered whole and cut after; the timeout is what bounds a runaway hook. A capped writer if one ever prints megabytes.
	var stdout, stderr bytes.Buffer

	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	// A session of its own, so a timeout kills what the hook started along with it and a second ^C reaches it (shell.KillAll).
	release, err := shell.Start(events.WithOutput(ctx, events.Output{Headless: true}), cmd)
	if err == nil {
		defer release()

		err = shell.Wait(cmd)
	}

	res := shell.Result{Stdout: capped(stdout.String()), Stderr: capped(stderr.String())}

	var exit *exec.ExitError
	if errors.As(err, &exit) {
		res.Code = exit.ExitCode()

		return res, nil
	}

	return res, err //nolint:wrapcheck // judge names the hook
}

func capped(text string) string {
	if len(text) > maxHookOutputBytes {
		return string(dropPartialRune([]byte(text[:maxHookOutputBytes])))
	}

	return text
}
