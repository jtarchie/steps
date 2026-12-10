package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// DefaultToolHookTimeout bounds a hook that sets no timeout:.
const DefaultToolHookTimeout = 30 * time.Second

// ToolHooks are commands run around every tool call an agent in this pipeline makes: each pre hook may refuse the call, each post hook only observes it. Neither changes a call's arguments or its result.
type ToolHooks struct {
	// Pre hooks run in order after a tool's rules: when:/judged_by: and before the call; a nonzero exit, a crash or a timeout refuses it.
	Pre []ToolHook `yaml:"pre,omitempty"`
	// Post hooks run in order after the call, with its result; a failure is logged and the call's result stands. Never hashed: observes only.
	Post []ToolHook `yaml:"post,omitempty"`
}

// ToolHook is one command, given the call as JSON on stdin and run where the step runs its commands.
type ToolHook struct {
	Run string `yaml:"run"`
	// Timeout bounds one run of the hook, DefaultToolHookTimeout when unset. Never hashed: a deadline, as a tool's own timeout: is not.
	Timeout string `yaml:"timeout,omitempty"`
	// Tools narrows the hook to the calls of these tool names; empty is every tool.
	Tools []string `yaml:"tools,omitempty"`
}

// Any is whether a hook is declared at all.
func (h *ToolHooks) Any() bool {
	return h != nil && len(h.Pre)+len(h.Post) > 0
}

// Covers is whether the hook runs for a call to tool.
func (h ToolHook) Covers(tool string) bool {
	return len(h.Tools) == 0 || slices.Contains(h.Tools, tool)
}

// Deadline is the hook's timeout:, or the default.
func (h ToolHook) Deadline() time.Duration {
	d, err := ParseTimeout(h.Timeout)
	if err != nil || d <= 0 {
		return DefaultToolHookTimeout
	}

	return d
}

func (c *Config) validateToolHooks() error {
	if c.ToolHooks == nil {
		return nil
	}

	for i, hook := range c.ToolHooks.Pre {
		err := validateToolHook(hook)
		if err != nil {
			return fmt.Errorf("tool_hooks.pre[%d]: %w", i, err)
		}
	}

	for i, hook := range c.ToolHooks.Post {
		err := validateToolHook(hook)
		if err != nil {
			return fmt.Errorf("tool_hooks.post[%d]: %w", i, err)
		}
	}

	return nil
}

func validateToolHook(hook ToolHook) error {
	if strings.TrimSpace(hook.Run) == "" {
		return errors.New("run: is required")
	}

	if hook.Timeout != "" {
		d, err := ParseTimeout(hook.Timeout)
		if err != nil {
			return err
		}

		if d <= 0 {
			return errors.New("timeout: must be a positive duration (omit it for the default)")
		}
	}

	if slices.Contains(hook.Tools, "") {
		return errors.New("tools: an empty name matches no tool")
	}

	return nil
}
