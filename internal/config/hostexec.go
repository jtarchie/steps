package config

// Where a pipeline would run a command on a host rather than in a container:
// what `steps validate --require-image` refuses.
//
// It answers "what runs outside an image:", not "what is safe": a sandbox:
// fences a host command and is still a host command, and a tagged step runs
// on its worker's host. The places it finds are every one a pipeline can name:
// a task's run:, an agent's tools (and those of every agent it hands work to:
// a sub-agent, a rule's judge, an ask_user responder), a shell resource type's check/in/out, a github-* get that
// clones with git, and a stdio MCP server's command. The rest of steps'
// built-ins (expr:, cron, webhook, the other github-* uses, a Concourse
// resource image) run inside this process or an image already.

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// HostCommand is one place a pipeline runs a command on a host.
type HostCommand struct {
	// Name is what an allowlist names to accept it: the task, the agent, the resource or the mcp server.
	Name string
	// Where is the place, as validation errors name it.
	Where string
	// Why is what runs there, and what would move it into a container.
	Why string
	// Sandboxed is a host command under sandbox: true, which a fence policy counts where the OS sandbox exists.
	Sandboxed bool
	// GuardDefault is a when: guard under the default fence (Step.GuardSandbox) rather than a sandbox: anyone wrote, so where the OS sandbox is missing it says why without telling the author to drop a key they never set.
	GuardDefault bool
	// Entity is what a daemon's allow-unfenced: names to accept it under fence: enforce, "<kind> <name>" (unfenced.go).
	Entity string
	// Reason is the pipeline's unfenced: on that entity, empty when it declares none.
	Reason string
}

// HostCommands lists every place this pipeline runs a command on a host: resources, then mcp servers, then each job's steps, hooks included, in plan order.
func (c *Config) HostCommands() []HostCommand {
	found := c.hostResources()

	for _, server := range c.MCPServers {
		if server.Command == "" || server.Image != "" {
			continue
		}

		why := "a stdio server: its command runs on the host; set image:"
		// steps cannot see what a container started by hand mounts or how privileged it is, so it is no fence of steps'.
		if filepath.Base(server.Command) == "docker" {
			why = "a stdio server that runs docker itself: steps cannot check what that container may reach; move its image into image:"
		}

		found = append(found, HostCommand{
			Name: server.Name, Where: fmt.Sprintf("mcp_servers %q", server.Name), Why: why,
			Entity: entity(EntityMCPServer, server.Name), Reason: reasonOf(server.Unfenced),
		})
	}

	for _, job := range c.Jobs {
		_ = job.visitSteps(func(label string, step *Step) error {
			found = append(found, c.hostStep(label, step)...)

			return nil
		})
	}

	return found
}

//nolint:cyclop // one arm per backend
func (c *Config) hostResources() []HostCommand {
	var found []HostCommand

	for _, resource := range c.Resources {
		resourceType, err := c.FindResourceType(resource.Type)
		if err != nil {
			continue
		}

		where := fmt.Sprintf("resource %q", resource.Name)

		switch resourceType.Config.Backend() {
		case BackendShell:
			if resourceType.Image == "" {
				found = append(found, HostCommand{
					Name: resource.Name, Where: where,
					Why:       fmt.Sprintf("type %q runs check/in/out on the host; give the type an image: (a built-in one, by a resource_types: entry of its name with only image:)", resource.Type) + sandboxed(resourceType.Sandbox),
					Sandboxed: resourceType.Sandbox,
					Entity:    entity(EntityResourceType, resource.Type), Reason: reasonOf(resourceType.Unfenced),
				})
			}
		case BackendGitHub:
			if resourceType.Image == "" && githubClonesWithGit(resourceType.Config.GitHub, resource.Source) {
				found = append(found, HostCommand{
					Name: resource.Name, Where: where, Why: fmt.Sprintf("checkout: git runs the git binary on the host; give type %q an image: (a resource_types: entry of its name with only image:)", resource.Type),
					Entity: entity(EntityResourceType, resource.Type), Reason: reasonOf(resourceType.Unfenced),
				})
			}
		case BackendS3:
			if resourceType.Image == "" {
				found = append(found, HostCommand{
					Name: resource.Name, Where: where, Why: fmt.Sprintf("a get or put runs curl on the host; give type %q an image: (a resource_types: entry of its name with only image:)", resource.Type),
					Entity: entity(EntityResourceType, resource.Type), Reason: reasonOf(resourceType.Unfenced),
				})
			}
		case BackendMCP, BackendExpr, BackendWebhook, BackendCron, BackendConcourse, BackendRegistry, BackendLinear:
		}
	}

	return found
}

// githubClonesWithGit reports whether a github-* get runs git: only checkout: git does, and only on the two types that lay a pull request down.
func githubClonesWithGit(kind string, source map[string]any) bool {
	switch kind {
	case GitHubPRsType:
		parsed, err := ParseGitHubPRsSource(source)

		return err == nil && parsed.Checkout == GitHubCheckoutGit
	case GitHubCommentsType:
		parsed, _, err := ParseGitHubCommentsSource(source)

		return err == nil && parsed.Checkout == GitHubCheckoutGit
	}

	return false
}

func (c *Config) hostStep(label string, step *Step) []HostCommand {
	switch kind, _ := step.Kind(); kind {
	case StepKindTask:
		return c.hostTask(label, step)
	case StepKindAgent:
		invocation, err := c.ResolveAgentInvocation(*step)
		if err != nil {
			return nil
		}

		return c.hostAgent(fmt.Sprintf("agent %q in %s", step.Agent, label), invocation, c.agentReason(*step, invocation.AgentName))
	case StepKindEnsemble:
		// As pipeline.runEnsembleJudge runs it: an agent step of its own, the entry alone.
		judge := step.Ensemble.JudgeAgent()

		invocation, err := c.ResolveAgentInvocation(Step{Agent: judge})
		if judge == "" || err != nil {
			return nil
		}

		return c.hostAgent(fmt.Sprintf("ensemble judge %q in %s", judge, label), invocation, c.agentReason(Step{}, judge))
	case StepKindGet, StepKindPut, StepKindTry, StepKindInParallel, StepKindRace, StepKindLoadVar, StepKindApproval, StepKindAsk, StepKindDo:
	}

	return nil
}

// hostTask is a task whose run: is on the host, or whose fix: agent hands work to an agent that is: the fix agent's own tools run where the task does, and a judge or responder of its does not.
func (c *Config) hostTask(label string, step *Step) []HostCommand {
	task, err := c.ResolveTask(*step)
	if err != nil {
		return nil
	}

	var (
		delegates []string
		loose     bool
	)

	if task.Fix != nil {
		// As agent.RunFix resolves it: the fix: agent's grant under the fix's own selection.
		invocation, err := c.ResolveAgentInvocation(Step{Agent: task.Fix.Agent, Tools: task.Fix.Tools})
		if err == nil {
			delegates, loose = c.hostDelegates(invocation.ToolSpecs, map[string]bool{task.Fix.Agent: true})
		}
	}

	host := HostCommand{Name: step.Task, Where: fmt.Sprintf("task %q in %s", step.Task, label), Entity: entity(EntityTask, step.Task), Reason: c.taskReason(*step)}

	if task.Image != "" {
		if len(delegates) == 0 {
			return nil
		}

		host.Why, host.Sandboxed = delegateWhy("its fix: agent", delegates, !loose), !loose

		return []HostCommand{host}
	}

	host.Why = "run: runs on the host; set image:"
	if task.Fix != nil {
		host.Why = "run: and its fix: agent's commands run on the host; set image:"
	}

	host.Sandboxed = task.Sandbox && !loose
	host.Why += sandboxed(host.Sandboxed)

	return []HostCommand{host}
}

// hostAgent is an agent whose tools touch the host's files or run a command there, named at where.
func (c *Config) hostAgent(where string, invocation ResolvedInvocation, reason string) []HostCommand {
	// A host delegate builds its own runner from its own entry, so this agent's image: or sandbox: does not reach it.
	delegates, loose := c.hostDelegates(invocation.ToolSpecs, map[string]bool{invocation.AgentName: true})

	host := HostCommand{Name: invocation.AgentName, Where: where, Entity: entity(EntityAgent, invocation.AgentName), Reason: reason}

	if invocation.Image != "" {
		if len(delegates) == 0 {
			return nil
		}

		host.Why, host.Sandboxed = delegateWhy("it", delegates, !loose), !loose

		return []HostCommand{host}
	}

	tools := c.hostTools(invocation.ToolSpecs, map[string]bool{invocation.AgentName: true})
	if len(tools) == 0 {
		return nil
	}

	host.Sandboxed = invocation.Sandbox && !loose
	host.Why = fmt.Sprintf("its tools run on the host (%s); set image: on the agent", strings.Join(tools, ", ")) + sandboxed(host.Sandboxed)

	return []HostCommand{host}
}

// delegateWhy is why a thing in a container is listed all the same: who hands work to agents that run on the host.
func delegateWhy(who string, delegates []string, fenced bool) string {
	return fmt.Sprintf("%s hands work to an agent whose tools run on the host (%s), outside this image:; set image: on that agent", who, strings.Join(delegates, ", ")) + sandboxed(fenced)
}

// hostTools names the tools in specs that touch the host's files or run a command there, following each agent a grant hands work to (delegates): one with an image: runs where its caller does. No grant is the default file tools.
func (c *Config) hostTools(specs []ToolSpec, seen map[string]bool) []string {
	if len(specs) == 0 {
		specs = DefaultAgentToolSpecs()
	}

	var tools []string

	for _, spec := range specs {
		for _, name := range c.delegates(spec) {
			sub, err := c.FindAgent(name)
			if seen[name] || err != nil {
				continue
			}

			seen[name] = true

			if len(c.hostTools(sub.Tools, seen)) > 0 {
				tools = append(tools, delegateRole(spec, name)+" "+name)
			}
		}

		if runsOnHost(spec) {
			tools = append(tools, ToolSpecName(spec))
		}
	}

	// A hook runs where the agent's commands do, whatever the agent was granted.
	if c.ToolHooks.Any() {
		tools = append(tools, "tool_hooks")
	}

	return slices.Compact(tools)
}

// runsOnHost is a grant that is itself a host tool: a custom run:, or a builtin that reaches the tree.
func runsOnHost(spec ToolSpec) bool {
	return spec.Agent == "" && (spec.Run != "" || (spec.Builtin != "" && ReachesTree([]ToolSpec{spec})))
}

// delegateRole is what name is to the grant that reaches it.
func delegateRole(spec ToolSpec, name string) string {
	switch name {
	case spec.Agent:
		return "sub-agent"
	case spec.AnsweredBy:
		return "responder"
	}

	return "judge"
}

// hostDelegates names every agent reachable from specs (delegates) that has no image: and runs host tools, so it builds a host runner of its own (agent.preparedSubAgent.run); loose is whether one of them has no sandbox: either.
func (c *Config) hostDelegates(specs []ToolSpec, seen map[string]bool) (names []string, loose bool) {
	for _, spec := range specs {
		for _, name := range c.delegates(spec) {
			if seen[name] {
				continue
			}

			seen[name] = true

			sub, err := c.FindAgent(name)
			if err != nil {
				continue
			}

			if sub.Image == "" && len(c.hostTools(sub.Tools, map[string]bool{name: true})) > 0 {
				names = append(names, delegateRole(spec, name)+" "+name)
				loose = loose || !sub.Sandbox
			}

			below, belowLoose := c.hostDelegates(sub.Tools, seen)
			names, loose = append(names, below...), loose || belowLoose
		}
	}

	return names, loose
}

// sandboxed says so of a fenced host command, which is fenced and still on the host.
func sandboxed(on bool) string {
	if on {
		return " (sandbox: fences it, and it is still the host)"
	}

	return ""
}
