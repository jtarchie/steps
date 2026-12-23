package config

// CLI-backed agent sources: a source.model spelled "@claude/sonnet" runs a
// coding-agent CLI as a subprocess instead of reaching an OpenAI-compatible
// endpoint over HTTP.
//
// The distinction is delegation, not transport. An HTTP source hands
// internal/agent a model to drive a tool-calling loop against; a CLI source
// hands it a program that owns its own loop. What steps keeps either way is
// everything AROUND the conversation — workspace, merkle caching, timeout,
// store recording, verdict routing — which is why this is a new kind of
// source rather than a new kind of step.
//
// This file owns only what a LOAD needs to know: which "@name" prefixes exist,
// how a model string splits, and which agent-level settings have no meaning
// once the CLI is driving. The invocation details (which native tools a grant
// maps to, how the process is spawned) live in internal/agent, mirroring how
// agentProviders keeps its endpoint table here and its request behavior there.

import (
	"context"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
)

// CLISourcePrefix marks a model string as naming a CLI rather than a hosted
// provider. Chosen because no provider prefix can contain it, so the two
// namespaces cannot collide as either table grows.
const CLISourcePrefix = "@"

// CLISettingsProject is the only accepted value of Agent.Settings: the CLI
// subprocess loads the repo's checked-in project scope (.claude/ settings,
// CLAUDE.md, hooks). Absent, it loads no settings at all.
const CLISettingsProject = "project"

// cliProvider is a coding-agent CLI steps knows how to drive.
type cliProvider struct {
	// binary is the executable name looked up on PATH.
	binary string
}

// cliProviders is the set of recognized "@name" sources. Keyed without the
// prefix, so "@claude/sonnet" resolves through key "claude".
//
// Adding an entry here is deliberately not enough to make one work:
// internal/agent keeps the matching argument/tool mapping and a test asserts
// the two tables agree, so a half-added CLI fails the build rather than a run.
//
//nolint:gochecknoglobals // static, read-only lookup table
var cliProviders = map[string]cliProvider{
	"claude": {binary: "claude"},
}

// cliBinaryKey is the context key WithCLIBinary stores one CLI's executable under.
type cliBinaryKey struct{ cli string }

// WithCLIBinary has every invocation under ctx run cli as path rather than the name PATH resolves: the seam that lets a test hand its own invocation a fake while others run beside it, where editing PATH would hand it to the whole process.
func WithCLIBinary(ctx context.Context, cli, path string) context.Context {
	return context.WithValue(ctx, cliBinaryKey{cli}, path)
}

// CLIBinary reports the executable backing a CLI source, or "" for an unrecognized one; an override never makes an unrecognized source runnable.
func CLIBinary(ctx context.Context, cli string) string {
	binary := cliProviders[cli].binary
	if path, ok := ctx.Value(cliBinaryKey{cli}).(string); ok && binary != "" {
		return path
	}

	return binary
}

// CLIProviderNames lists every recognized CLI key; only this package's tests walk it.
func CLIProviderNames() []string {
	names := make([]string, 0, len(cliProviders))
	for name := range cliProviders {
		names = append(names, name)
	}

	return names
}

// IsCLISource reports whether a source names a CLI rather than a hosted
// provider. It answers the question by SPELLING, not by resolvability, so a
// misspelled "@cluade/sonnet" is still recognized as a CLI source and gets the
// CLI-specific error instead of the generic "no known provider prefix".
func IsCLISource(source AgentSource) bool {
	return strings.HasPrefix(source.Model, CLISourcePrefix)
}

// resolveCLITarget interprets a "@cli/model" source. The model half is passed
// through verbatim (the CLI names its own models — "sonnet", "opus"), which is
// also what makes it the value merkle hashes as `model`.
//
// endpoint: is rejected rather than ignored: there is no HTTP request to point
// anywhere, so accepting it would let a pipeline read as if it were configured
// while the setting did nothing.
func resolveCLITarget(source AgentSource) (agentTarget, error) {
	name, rest, hasSlash := strings.Cut(strings.TrimPrefix(source.Model, CLISourcePrefix), "/")

	if _, known := cliProviders[name]; !known {
		return agentTarget{}, fmt.Errorf("model %q names no known cli; supported: %s",
			source.Model, strings.Join(slices.Sorted(maps.Keys(cliProviders)), ", "))
	}

	if !hasSlash || rest == "" {
		return agentTarget{}, fmt.Errorf("model %q must name a model after the cli, e.g. %s%s/sonnet",
			source.Model, CLISourcePrefix, name)
	}

	if source.Endpoint != "" {
		return agentTarget{}, fmt.Errorf("model %q is a cli source and has no endpoint to configure; remove source.endpoint", source.Model)
	}

	// An api_key_env: on a CLI source is forwarded to the subprocess rather
	// than sent as a header. Leaving it unset is the common case — the CLI
	// authenticates from its own credential store — so a key is only required
	// when the pipeline explicitly names one, matching how an explicit
	// api_key_env: is treated on an endpoint-only HTTP source.
	return agentTarget{
		ModelName:   rest,
		APIKeyEnv:   source.APIKeyEnv,
		RequiresKey: source.APIKeyEnv != "",
		CLI:         name,
	}, nil
}

// validateCLIAgents rejects settings that have no meaning once a CLI owns the
// conversation. Every one of them would otherwise be silently ignored — the
// pipeline would read as if temperature: or a tool guard were in force while
// nothing enforced it, which is the failure this package exists to prevent.
//
// It checks an agent whose PRIMARY or any FALLBACK source is a CLI, since a
// setting that cannot survive failover is not configured either.
func (c *Config) validateCLIAgents() error {
	for i := range c.Agents {
		agent := c.Agents[i]
		if !agentUsesCLI(agent) {
			if agent.Settings != "" {
				return fmt.Errorf("agent %q: settings is only supported with a cli source (%s...); a hosted provider has no CLI configuration to load — remove it",
					agent.Name, CLISourcePrefix)
			}

			continue
		}

		if agent.Settings != "" && agent.Settings != CLISettingsProject {
			return fmt.Errorf("agent %q: settings %q is not supported; the only value is %q (load the repo's checked-in .claude/ scope) — absent loads none",
				agent.Name, agent.Settings, CLISettingsProject)
		}

		err := checkCLIAgentSettings(agent)
		if err != nil {
			return err
		}
	}

	err := c.checkHostedAgentBudgets()
	if err != nil {
		return err
	}

	return c.checkCLIAgentReferences()
}

// ProjectHooksOnHost warns rather than refuses (#241): the CLI is always host-side, so a settings: project repo's hooks escape image:/tags:, yet a trusted repo there is a legitimate pipeline.
func (c *Config) ProjectHooksOnHost() []string {
	var warnings []string

	for _, job := range c.Jobs {
		_ = job.VisitSteps(func(label string, step *Step) error {
			if step.Agent == "" {
				return nil
			}

			ri, err := c.ResolveAgentInvocation(*step)
			// tags: alone needs no check: checkPlacedAgent refuses a placed agent without image:.
			if err != nil || ri.CLISettings != CLISettingsProject || ri.Image == "" {
				return nil //nolint:nilerr // resolution failures are reported by the rule that owns them
			}

			warnings = append(warnings, fmt.Sprintf("%s (agent %q): settings: project loads the repo's .claude/ hooks, which run on this machine, not in the step's image: or tags: placement",
				label, step.Agent))

			return nil
		})
	}

	return warnings
}

// checkHostedAgentBudgets is the mirror of the budget.tokens rejection above:
// a dollar ceiling has no meaning for an agent this process drives, because
// there is no cost figure on the wire to compare it against. Rejecting it
// keeps budget: honest in both directions rather than letting one spelling
// sit there doing nothing.
func (c *Config) checkHostedAgentBudgets() error {
	for i := range c.Agents {
		agent := c.Agents[i]

		if budgetUSD(agent.Budget) > 0 && !agentUsesCLI(agent) {
			return fmt.Errorf("agent %q: budget.usd is only supported with a cli source (%s...); a hosted provider reports tokens, not dollars — use budget.tokens",
				agent.Name, CLISourcePrefix)
		}
	}

	for _, job := range c.Jobs {
		if budgetUSD(job.Budget) > 0 {
			return fmt.Errorf("job %q: budget.usd is not supported; a job budget is cumulative across mixed step kinds — use budget.tokens", job.Name)
		}
	}

	return nil
}

// agentUsesCLI reports whether any source this agent could run under is a CLI.
func agentUsesCLI(agent Agent) bool {
	if IsCLISource(agent.Source) {
		return true
	}

	for i := range agent.Fallback {
		if IsCLISource(agent.Fallback[i].Source) {
			return true
		}
	}

	return false
}

// checkCLIAgentSettings rejects the agent-level dials and knobs a CLI cannot
// honor. Grouped into one table so the reason each is unsupported is stated
// once, next to the setting.
func checkCLIAgentSettings(agent Agent) error {
	unsupported := []struct {
		set   bool
		field string
		why   string
	}{
		{agent.Temperature != nil, "temperature", "the cli chooses its own sampling"},
		{agent.TopP != nil, "top_p", "the cli chooses its own sampling"},
		{agent.MaxTokens > 0, "max_tokens", "the cli manages its own output limits"},
		{agent.Source.StringToolChoice != nil, "source.string_tool_choice", "there is no tool_choice on the wire to spell"},
		{agent.CompactAfterTokens != nil, "compact_after_tokens", "the cli compacts its own conversation"},
		{agent.ContextWindow > 0, "context_window", "the cli compacts its own conversation, against a window it resolves itself"},
		// Not budget itself: a CLI agent takes budget.usd, which the CLI
		// enforces mid-run. Only the token spelling is unenforceable here,
		// since nothing counts tokens until the subprocess has already exited.
		{budgetTokens(agent.Budget) > 0, "budget.tokens", "nothing counts tokens until the subprocess exits; use budget.usd, which the cli enforces mid-run"},
	}

	for _, u := range unsupported {
		if u.set {
			return fmt.Errorf("agent %q: %s is not supported with a cli source (%s...); %s — remove it or use a hosted provider",
				agent.Name, u.field, CLISourcePrefix, u.why)
		}
	}

	return nil
}

// checkCLIAgentReferences rejects the two places a CLI agent can be named by
// something that would have to drive its conversation directly: as another
// agent's sub-agent tool, and as a task's fix: agent. Both build their
// conversation on internal/agent's turn loop, which a CLI source replaces
// wholesale.
//
// The other direction — a CLI agent GRANTING a sub-agent — is not refused.
// It was, on the reasoning that a sub-agent nests inside the parent's turn
// loop; but since issue #100 a CLI agent's every tool call reaches the
// bridge, and a sub-agent tool is a toolImpl the bridge serves like any
// custom tool, running the child's hosted conversation in this process and
// handing its text back. Nothing about the parent being a subprocess enters
// into it.
func (c *Config) checkCLIAgentReferences() error {
	isCLI := func(name string) bool {
		agent, err := c.FindAgent(name)

		return err == nil && agentUsesCLI(*agent)
	}

	err := c.checkNoCLISubAgents(isCLI)
	if err != nil {
		return err
	}

	return c.checkNoCLIFixAgents(isCLI)
}

// checkNoCLISubAgents rejects a CLI agent named by any sub-agent grant: the
// child of a sub-agent call is driven by preparedSubAgent.run on the hosted
// turn loop, and a CLI agent would need the subprocess runner and a bridge of
// its own there instead.
func (c *Config) checkNoCLISubAgents(isCLI func(string) bool) error {
	for i := range c.Agents {
		for _, spec := range c.Agents[i].Tools {
			if spec.Agent != "" && isCLI(spec.Agent) {
				return fmt.Errorf("agent %q: tool %q delegates to agent %q, which has a cli source (%s...); a cli agent cannot run as a sub-agent",
					c.Agents[i].Name, ToolSpecName(spec), spec.Agent, CLISourcePrefix)
			}
		}
	}

	return nil
}

// checkNoCLIFixAgents rejects a CLI agent as a fix: agent, declared on a task
// or inline on a step. RunFix builds its conversation on the same turn loop a
// sub-agent does.
func (c *Config) checkNoCLIFixAgents(isCLI func(string) bool) error {
	for _, task := range c.Tasks {
		if task.Fix != nil && task.Fix.Agent != "" && isCLI(task.Fix.Agent) {
			return fmt.Errorf("task %q fix: names agent %q, which has a cli source (%s...); a cli agent cannot run as a fix agent",
				task.Name, task.Fix.Agent, CLISourcePrefix)
		}
	}

	for _, job := range c.Jobs {
		err := job.visitSteps(func(label string, step *Step) error {
			return checkCLIStepReferences(label, step, isCLI)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// checkCLIStepReferences rejects a step's own inline fix: agent being a CLI
// one.
func checkCLIStepReferences(label string, step *Step, isCLI func(string) bool) error {
	if step.Fix != nil && step.Fix.Agent != "" && isCLI(step.Fix.Agent) {
		return fmt.Errorf("%s: fix: names agent %q, which has a cli source (%s...); a cli agent cannot run as a fix agent",
			label, step.Fix.Agent, CLISourcePrefix)
	}

	return nil
}

// visitAgentSteps calls fn for every step that runs the named agent.
func (c *Config) visitAgentSteps(name string, fn func(label string, step *Step) error) error {
	for _, job := range c.Jobs {
		err := job.visitSteps(func(label string, step *Step) error {
			if step.Agent != name {
				return nil
			}

			return fn(label, step)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// StepsForAgent returns every step that runs the named agent.
//
// It exists because a step is what an agent's runtime is actually resolved
// AGAINST: image:, network: and the rest merge the agent's own settings with
// the step's overrides (see resolveAgentRuntime), so any question of the form
// "does this agent run in a container" has no answer at the agent alone. A
// caller with no step to hand — preflight for a sub-agent, which no step
// names — gets an empty slice and should fall back to a bare Step.
func (c *Config) StepsForAgent(name string) []Step {
	var steps []Step

	_ = c.visitAgentSteps(name, func(_ string, step *Step) error {
		steps = append(steps, *step)

		return nil
	})

	return steps
}

// checkCLIBinaries reports CLI agents whose executable is not on PATH — the
// same class of check as checkMCPCommands, answered before a run rather than
// at the step that needed it.
//
// No containerized exemption: image: now places only the step's TOOLS (see
// the issue #100 design note in internal/agent/cliexec.go), and the CLI
// process itself always runs as a subprocess of this one — so the binary is
// needed on the orchestrator whether or not a step names an image, and a
// machine relying on the old exemption (a CI runner with docker and no
// `claude` on PATH) now correctly fails here instead of at the step.
func (c *Config) checkCLIBinaries(ctx context.Context) []Problem {
	var problems []Problem

	seen := map[string]bool{}

	for _, name := range c.agentNamesInPlans() {
		agent, err := c.FindAgent(name)
		if err != nil || seen[name] || !IsCLISource(agent.Source) {
			continue
		}

		seen[name] = true

		target, err := resolveCLITarget(agent.Source)
		if err != nil {
			continue // already a load error (see validateAgentProviders)
		}

		binary := CLIBinary(ctx, target.CLI)

		_, err = exec.LookPath(binary)
		if err != nil {
			problems = append(problems, Problem{
				Target: fmt.Sprintf("agent %q", name),
				Detail: fmt.Sprintf("cli %q not found on PATH of the machine running steps (source.model %q); "+
					"an image: does not supply it — the cli always runs here, only its tools run in the container",
					binary, agent.Source.Model),
			})
		}
	}

	return problems
}
