package config

// The settings that describe HOW a command executes rather than what it does —
// image:, env:, user:, network: — and the one walk their load-time checks share.

import "fmt"

// containerSettings is the execution-shape group as it appears on any entity
// that can carry it: a resource_type, a task, an agent, or a step overriding
// one of those. Collecting them into a value lets every rule about them be
// written once against a single walk, rather than each rule repeating the
// four loops over ResourceTypes/Agents/Tasks/steps.
type containerSettings struct {
	Image      string
	Env        []string
	User       string
	Network    string
	ExtraHosts ExtraHosts
	Privileged bool
	Limits     *ContainerLimits
	Sandbox    bool
	// Tags rides along so a rule about a step's placement reads the RESOLVED
	// image, which is the only place a step inheriting one from the tasks:
	// entry it references can be seen.
	Tags []string
	// Entry identifies a NAMED entry these settings came from — the kind and
	// the name — and is zero for a step's own.
	//
	// Carried rather than parsed back out of the context string: three
	// collections put their names into one label format, so a resource_type
	// called "build" reads there as the task called "build", and a rule that
	// keys on the name alone silently answers about the wrong entry.
	Entry entryRef
	// Artifact marks a step image: that names a get's artifact rather than
	// an image (see ResolveArtifactImage).
	Artifact bool
}

// entryRef names one tasks:, agents: or resource_types: entry. The kind is
// half the identity: the three are separate name spaces.
type entryRef struct {
	Kind string
	Name string
}

func (rt ResourceType) containerSettings() containerSettings {
	return containerSettings{Image: rt.Image, Env: rt.Env, User: rt.User, Network: rt.Network, ExtraHosts: rt.ExtraHosts, Privileged: rt.Privileged, Limits: rt.Limits, Sandbox: rt.Sandbox}
}

func (a Agent) containerSettings() containerSettings {
	return containerSettings{Image: a.Image, Env: a.Env, User: a.User, Network: a.Network, ExtraHosts: a.ExtraHosts, Privileged: a.Privileged, Limits: a.Limits, Sandbox: a.Sandbox}
}

func (t Task) containerSettings() containerSettings {
	return containerSettings{Image: t.Image, Env: t.Env, User: t.User, Network: t.Network, ExtraHosts: t.ExtraHosts, Privileged: t.Privileged, Limits: t.Limits, Sandbox: t.Sandbox}
}

// from labels settings with the named entry they were read from.
func (c containerSettings) from(kind, name string) containerSettings {
	c.Entry = entryRef{Kind: kind, Name: name}

	return c
}

func (s Step) containerSettings() containerSettings {
	return containerSettings{Image: s.Image, Env: s.Env, User: s.User, Network: s.Network, Privileged: s.Privileged, Limits: s.Limits, Tags: s.Tags}
}

// visitContainerSettings calls fn for every entity that can carry execution
// settings, with a context string naming it for error messages. Steps come
// last and are reached through visitSteps, so nested steps (hooks, branches of
// a concurrent block, a try: body) are covered exactly as they are everywhere
// else.
func (c *Config) visitContainerSettings(fn func(context string, settings containerSettings) error) error {
	err := c.visitTypeAndExportSettings(fn)
	if err != nil {
		return err
	}

	for i := range c.Agents {
		agent := c.Agents[i]

		err := fn(fmt.Sprintf("agent %q", agent.Name), agent.containerSettings().from("agent", agent.Name))
		if err != nil {
			return err
		}
	}

	for i := range c.Tasks {
		task := c.Tasks[i]

		err := fn(fmt.Sprintf("task %q", task.Name), task.containerSettings().from("task", task.Name))
		if err != nil {
			return err
		}
	}

	for _, job := range c.Jobs {
		isArtifact := c.lazyImageArtifacts(job)

		err := job.visitSteps(func(label string, step *Step) error {
			settings := step.containerSettings()
			settings.Artifact = isArtifact(step.Image)
			// A step's own image: is usually empty even when it runs
			// containerized, because the image comes from the tasks:/agents:
			// entry it references. Resolving it here means every rule reads
			// the image the step will actually run under, rather than each
			// rule that cares having to remember to resolve it.
			settings.Image = c.resolvedStepImage(*step)
			settings.Sandbox = c.resolvedStepSandbox(*step)

			return fn(label, settings)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

func (c *Config) visitTypeAndExportSettings(fn func(context string, settings containerSettings) error) error {
	for i := range c.ResourceTypes {
		rt := c.ResourceTypes[i]

		err := fn(fmt.Sprintf("resource_type %q", rt.Name), rt.containerSettings().from("resource_type", rt.Name))
		if err != nil {
			return err
		}
	}

	for i := range c.MCPExports {
		export := c.MCPExports[i]

		err := fn(fmt.Sprintf("mcp_exports %q", export.Name), export.containerSettings().from("mcp_export", export.Name))
		if err != nil {
			return err
		}
	}

	// A stdio server's image: runs on this machine's daemon whatever step grants it, so it is pre-pulled and checked like any other.
	for i := range c.MCPServers {
		server := c.MCPServers[i]

		err := fn(fmt.Sprintf("mcp_servers %q", server.Name), containerSettings{Image: server.Image}.from("mcp_server", server.Name))
		if err != nil {
			return err
		}
	}

	return nil
}

// lazyImageArtifacts builds job's artifact names on first need: every
// load-time rule walks visitContainerSettings, and most steps name no image
// of their own.
func (c *Config) lazyImageArtifacts(job Job) func(image string) bool {
	var artifacts map[string]bool

	return func(image string) bool {
		if image == "" {
			return false
		}

		if artifacts == nil {
			artifacts = c.jobImageArtifacts(job)
		}

		return artifacts[image]
	}
}

// rejectOnGetAndPut is the shared rule for every execution setting but tags:
// they describe how a task's or agent's own command runs, so a get (which has
// no such command) and a put (whose command comes from its resource type)
// can't scope one. tags: is the exception because it describes WHERE, which a
// get or put does decide — see validateTagRules. A try: wrapper is refused for a different reason — the
// value would be accepted and then ignored, since resolution reads the wrapped
// step, never the wrapper.
//
// set reports whether this step declared the setting at all, which differs per
// field: user:/image: use non-empty, env: uses non-nil (an explicit `env: []`
// is a real declaration).
func (c *Config) rejectOnGetAndPut(field string, set func(*Step) bool) error {
	for _, job := range c.Jobs {
		err := job.visitSteps(func(label string, step *Step) error {
			if !set(step) {
				return nil
			}

			switch kind, _ := step.Kind(); kind {
			case StepKindGet:
				return fmt.Errorf("%s (get %q): %s is not valid on get steps; set it on the resource_type instead", label, step.Get, field)
			case StepKindPut:
				return fmt.Errorf("%s (put %q): %s is not valid on put steps; set it on the resource_type instead", label, step.Put, field)
			case StepKindTry:
				return fmt.Errorf("%s: %s is not valid on a try: step; set it on the step try: wraps", label, field)
			case StepKindTask, StepKindAgent, StepKindInParallel, StepKindRace, StepKindEnsemble,
				StepKindLoadVar, StepKindApproval, StepKindAsk, StepKindDo:
				// Task and Agent are the kinds these settings are FOR; the blocks are refused by their own placement rules.
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// PlacedImage is the image a placed step runs in: its own or its task's or agent's, or for a get or put its resource type's; "" runs bare.
func (c *Config) PlacedImage(step Step) string {
	// A try: wrapper is visited as well as what it wraps, and carries the wrapped step's tag: its image is the wrapped step's too.
	for step.Try != nil {
		step = *step.Try
	}

	if image := c.resolvedStepImage(step); image != "" {
		return image
	}

	name, ok := step.resourceName()
	if !ok {
		return ""
	}

	resource, err := c.FindResource(name)
	if err != nil {
		return ""
	}

	resourceType, err := c.FindResourceType(resource.Type)
	if err != nil {
		return ""
	}

	return resourceType.Image
}

// FitsAnyWorker is a get or put that names no image and brings a default of its own for a worker that only runs containers (the built-in s3's curl, the built-in git's DefaultGitImage), so neither kind of worker has to refuse it.
func (c *Config) FitsAnyWorker(step Step) bool {
	name, ok := step.resourceName()
	if !ok || c.PlacedImage(step) != "" {
		return false
	}

	resource, err := c.FindResource(name)
	if err != nil {
		return false
	}

	resourceType, err := c.FindResourceType(resource.Type)

	return err == nil && resourceType != nil && (resourceType.Config.Backend() == BackendS3 || resourceType.ContainerImage != "")
}

// resolvedStepImage reports the image a task/agent step would actually run
// under, merging the step's own image: over the entry it references. It
// answers "" for anything it cannot resolve, leaving that error to whichever
// validator owns it — an unknown task/agent name is not this walk's to report.
func (c *Config) resolvedStepImage(step Step) string {
	if step.Image != "" {
		return step.Image
	}

	switch kind, _ := step.Kind(); kind {
	case StepKindTask:
		task := c.taskEntry(step)
		if task == nil {
			return ""
		}

		return task.Image
	case StepKindAgent:
		agent, err := c.FindAgent(step.Agent)
		if err != nil {
			return ""
		}

		return agent.Image
	case StepKindGet, StepKindPut, StepKindTry, StepKindInParallel, StepKindRace, StepKindEnsemble,
		StepKindLoadVar, StepKindApproval, StepKindAsk, StepKindDo:
		// Only task/agent reference an entry carrying an image; a put's comes from its resource type and every rule that consults this rejects put/get first.
	}

	return ""
}

// overriddenBy merges the execution settings a step may override on the tasks: or agents: entry it references: image:, user:, network: and limits: are set-wins; env: is DECLARED-wins, because an explicit `env: []` on a step means "nothing beyond the baseline" and a non-empty test would silently keep the entry's list instead.
func (c containerSettings) overriddenBy(step Step) containerSettings {
	if step.Image != "" {
		c.Image = step.Image
	}

	if step.Env != nil {
		c.Env = step.Env
	}

	if step.User != "" {
		c.User = step.User
	}

	if step.Network != "" {
		c.Network = step.Network
	}

	// True-wins rather than set-wins: there is no spelling for "force unprivileged from a step whose entry asked for it", matching how image: has no spelling for "force host execution". A step that needs the narrower grant does not reference that entry.
	if step.Privileged {
		c.Privileged = true
	}

	if step.Limits != nil {
		c.Limits = step.Limits
	}

	// True-only, like Privileged: a step can fence an entry that did not ask, never unfence one that did.
	if step.Sandboxed() {
		c.Sandbox = true
	}

	return c
}
