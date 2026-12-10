package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

// toolHook is one hook, resolved: the pipeline's, run by the step's runner.
type toolHook struct {
	label   string
	run     string
	timeout time.Duration
	tools   []string
}

func (h toolHook) covers(tool string) bool {
	return config.ToolHook{Tools: h.tools}.Covers(tool)
}

// hookSet is every hook that wraps a call, in the order each phase runs.
type hookSet struct {
	pre, post []toolHook
}

func hooksOf(cfg *config.Config) hookSet {
	if cfg == nil || !cfg.ToolHooks.Any() {
		return hookSet{}
	}

	resolve := func(phase string, hooks []config.ToolHook) []toolHook {
		out := make([]toolHook, 0, len(hooks))

		for i, hook := range hooks {
			out = append(out, toolHook{label: fmt.Sprintf("tool_hooks.%s[%d]", phase, i), run: hook.Run, timeout: hook.Deadline(), tools: hook.Tools})
		}

		return out
	}

	return hookSet{pre: resolve("pre", cfg.ToolHooks.Pre), post: resolve("post", cfg.ToolHooks.Post)}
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

// exec runs the hook where the step runs its commands. It answers whether the hook said no — a nonzero exit, a crash or a timeout, since a check that could not decide has not said yes — and why.
func (h toolHook) exec(ctx context.Context, env toolEnv, payload string) (string, bool) {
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
