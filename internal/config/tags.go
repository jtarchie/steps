package config

// The tags: field: which machine a step's, or a resource's, commands run on.
//
// A tag names a capability the step needs, and the invocation maps that name to
// a machine (see --worker). The split is deliberate and matches Concourse's:
// a pipeline that named hosts would stop being portable the moment anyone else
// ran it.

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// validateTagRules groups the tags:-related load-time checks, mirroring
// validateNetworkRules.
func (c *Config) validateTagRules() error {
	err := c.validateTagValues()
	if err != nil {
		return err
	}

	err = c.validateTagsRejectTry()
	if err != nil {
		return err
	}

	err = c.validateTagsOnAgent()
	if err != nil {
		return err
	}

	err = c.validateTagsRejectNonShell()
	if err != nil {
		return err
	}

	return c.validateDefaultTagCheckouts()
}

// validateTagValues rejects a tag that cannot name anything, on a step or on
// a resource.
func (c *Config) validateTagValues() error {
	for _, resource := range c.Resources {
		err := validateTagList("resource "+resource.Name, resource.Tags)
		if err != nil {
			return err
		}
	}

	for _, job := range c.Jobs {
		err := validateTagList(job.label()+job.at(), job.Tags)
		if err != nil {
			return err
		}

		err = job.visitSteps(func(label string, step *Step) error {
			return validateTagList(label, step.Tags)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// validateTagList is the shape of one tags: list, wherever it appears.
//
// One tag, not several: Concourse intersects a step's tags against a pool of
// workers advertising their own, and there is no pool here — an invocation
// maps one name to one machine. Two tags would be two machines and the step
// would have no home, so the ambiguity is refused rather than resolved by a
// rule nobody would guess.
func validateTagList(label string, tags []string) error {
	if tags == nil {
		return nil
	}

	if len(tags) == 0 {
		return fmt.Errorf("%s: tags: is empty — remove it, or name the worker it needs", label)
	}

	if len(tags) > 1 {
		return fmt.Errorf("%s: tags: names %d workers (%s); commands run on one machine, so name one",
			label, len(tags), strings.Join(tags, ", "))
	}

	if strings.TrimSpace(tags[0]) == "" {
		return fmt.Errorf("%s: tags: has a blank entry", label)
	}

	return nil
}

// validateTagsRejectTry refuses tags: on a try: wrapper, for the reason every
// execution setting is: the value would be accepted and then ignored, since
// resolution reads the wrapped step, never the wrapper.
func (c *Config) validateTagsRejectTry() error {
	for _, job := range c.Jobs {
		err := job.visitSteps(func(label string, step *Step) error {
			if step.Try != nil && len(step.Tags) > 0 {
				return fmt.Errorf("%s: tags is not valid on a try: step; set it on the step try: wraps", label)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// validateTagsOnAgent holds a placed agent to the one shape in which it is whole: every file tool reaching the same tree its run_shell reaches. The conversation itself always stays here — it is the tool calls that have to agree about which filesystem they are on, and image: is what makes them agree, because a containerized agent's file tools run in that container through the image's own userland. Without it only run_shell would travel, which is a model reading one filesystem and writing to another with no way to tell.
func (c *Config) validateTagsOnAgent() error {
	return c.visitPlacements(func(label string, step *Step, placed placement) error {
		if len(placed.tags) == 0 {
			return nil
		}

		where := placed.describe(label)

		if step.Agent != "" {
			err := c.checkPlacedAgent(where, *step)
			if err != nil {
				return placed.hint(err)
			}
		}

		// Same split, reached a different way: a task's fix: builds an
		// agent from THIS step, with its file tools on the local directory
		// and its run_shell on the runner the task uses. The agent rule
		// above does not see it, because the step is a task.
		//
		// The RESOLVED fix:, for the same reason the agent rule above reads
		// a resolved step: a step that names a tasks: entry inherits
		// that entry's fix: (see ResolveTask), so checking only the step's
		// own let exactly this split through — the command ran on the
		// worker while the repair agent read the local workspace.
		if c.resolvedStepFix(*step) != nil {
			return placed.hint(fmt.Errorf("%s: tags: is not valid on a task with fix: — the repair agent reads this machine's copy of the step while its commands would run on the worker",
				where))
		}

		return nil
	})
}

// validateTagsRejectNonShell refuses placing a resource whose type is not
// shell-backed.
//
// The same split as an agent: an mcp: type's tool call and an expr: type's
// program both run in this process and write the fetched files with their own
// hands, so a tag could only move a fraction of the stage. Only a shell or
// Concourse type's check/in/out are commands a worker can run whole.
func (c *Config) validateTagsRejectNonShell() error {
	for _, resource := range c.Resources {
		if len(resource.Tags) == 0 || c.placeableClone(resource) {
			continue
		}

		err := c.rejectNonShellPlacement("resource "+resource.Name, resource.Type)
		if err != nil {
			return err
		}
	}

	return c.visitPlacements(func(label string, step *Step, placed placement) error {
		name, ok := step.resourceName()
		if !ok || len(placed.tags) == 0 {
			return nil
		}

		resource, err := c.FindResource(name)
		if err != nil || c.placeableClone(*resource) {
			return nil //nolint:nilerr // reported by the rule that owns unknown resources
		}

		return placed.hint(c.rejectNonShellPlacement(placed.describe(label), resource.Type))
	})
}

// resourceName is the resource a get or put step names, and false for every
// other kind.
func (s Step) resourceName() (string, bool) {
	switch kind, _ := s.Kind(); kind {
	case StepKindGet:
		return s.GetResourceName(), true
	case StepKindPut:
		return s.PutResourceName(), true
	case StepKindTask, StepKindAgent, StepKindTry, StepKindInParallel, StepKindRace, StepKindEnsemble,
		StepKindLoadVar, StepKindApproval, StepKindAsk, StepKindDo:
	}

	return "", false
}

func (c *Config) rejectNonShellPlacement(label, typeName string) error {
	resourceType, err := c.FindResourceType(typeName)
	if err != nil {
		return nil //nolint:nilerr // reported by the rule that owns unknown types
	}

	if placeableBackend(resourceType.Config.Backend()) {
		return nil
	}

	backend := resourceType.Config.Backend()

	if clonesWithGit(typeName) {
		return fmt.Errorf("%s: tags: is not valid on a resource of type %q unless it clones on the worker — set source.checkout: git and give the type an image: (a resource_types: entry of its name with only image:); its check and metadata stay in this process",
			label, typeName)
	}

	return fmt.Errorf("%s: tags: is not valid on a resource of type %q — its %s in/out run inside this process, so only their files could move; make the type shell-backed to place it",
		label, typeName, backend)
}

// placeableBackend is whether a type's check/in/out are commands a worker can run whole.
func placeableBackend(backend ResourceBackend) bool {
	return backend == BackendShell || backend == BackendConcourse || backend == BackendS3
}

// placeableClone is a github-prs or github-comments resource whose checkout: git runs in its type's image: the one command an in-process type has, and so the one stage a tag can move. The check and the metadata files stay in this process.
func (c *Config) placeableClone(resource Resource) bool {
	resourceType, err := c.FindResourceType(resource.Type)
	if err != nil || resourceType == nil {
		return false
	}

	return resourceType.Image != "" && githubClonesWithGit(resourceType.Config.GitHub, resource.Source)
}

// PlaceableCheck is whether a resource's check runs commands a worker can run; an in-process check, a placed clone's included, is asked from here whatever the resource's tags.
func (c *Config) PlaceableCheck(name string) bool {
	return c.placeableResource(name)
}

// placesGet is whether a get or put of the named resource runs anything a tag can move.
func (c *Config) placesGet(name string) bool {
	if c.placeableResource(name) {
		return true
	}

	resource, err := c.FindResource(name)

	return err == nil && resource != nil && c.placeableClone(*resource)
}

// placeableResource is placeableBackend for a resource by name; an unknown resource or type answers true, leaving the refusal to whichever rule owns it.
func (c *Config) placeableResource(name string) bool {
	resource, err := c.FindResource(name)
	if err != nil {
		return true
	}

	resourceType, err := c.FindResourceType(resource.Type)
	if err != nil {
		return true
	}

	return placeableBackend(resourceType.Config.Backend())
}

// validateDefaultTagCheckouts refuses, under a default tag, a github-prs or github-comments get that lays a pull request's tree down in this process: the tree lands on the daemon's machine and is relayed to the worker on every build, the load the default exists to keep off it. A checkout: git in the type's image clones on the worker instead (placeableClone) and passes.
func (c *Config) validateDefaultTagCheckouts() error {
	if c.defaultTag == "" {
		return nil
	}

	for _, job := range c.Jobs {
		err := job.visitSteps(func(label string, step *Step) error {
			if kind, _ := step.Kind(); kind != StepKindGet {
				return nil
			}

			resource, err := c.FindResource(step.GetResourceName())
			if err != nil {
				return nil //nolint:nilerr // reported by the rule that owns unknown resources
			}

			resourceType, err := c.FindResourceType(resource.Type)
			if err != nil || !githubLaysTree(resourceType.Config.GitHub, resource.Source) || c.placeableClone(*resource) {
				return nil //nolint:nilerr // reported by the rule that owns unknown types
			}

			return fmt.Errorf("%s: get %q lays the pull request's tree on the daemon's machine, which the daemon's default-tag %q keeps work off; set checkout: git on resource %q and give type %q an image: (a resource_types: entry of its name with only image:) so the clone runs on the worker, or set checkout: false and clone the repository in a task there",
				label, resource.Name, c.defaultTag, resource.Name, resource.Type)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// githubLaysTree is whether a github-* get lays a pull request down: github-prs unless checkout: false, and github-comments the same unless it watches only issues, which have no tree.
func githubLaysTree(kind string, source map[string]any) bool {
	switch kind {
	case GitHubPRsType:
		parsed, err := ParseGitHubPRsSource(source)

		return err == nil && parsed.Checkout != GitHubCheckoutNone
	case GitHubCommentsType:
		parsed, _, err := ParseGitHubCommentsSource(source)

		return err == nil && parsed.Checkout != GitHubCheckoutNone && !slices.Equal(parsed.WatchedKinds(), []string{GitHubCommentIssue})
	}

	return false
}

// checkPlacedAgent is the three things a tagged agent must be. A resolution failure answers nil rather than inventing a second error for it: whichever validator owns that failure reports it with the context this one lacks.
func (c *Config) checkPlacedAgent(label string, step Step) error {
	ri, err := c.ResolveAgentInvocation(step)
	if err != nil {
		return nil //nolint:nilerr // reported by the rule that owns agent resolution
	}

	if ri.Image == "" {
		return fmt.Errorf("%s (agent %q): tags: needs image: on an agent — a placed agent's file tools run in its container, so without one only its shell commands would move and the model would read this machine while writing to the worker",
			label, step.Agent)
	}

	// A CLI agent passes the same checks (#241): with image: every tool it has arrives over the bridge and runs in the step's container, so placing the step moves that container and nothing else. The CLI process stays here and reads only what was here when the step began — settings: project, context_paths: — exactly as it does for an untagged image: step, whose container is a volume and never this machine's directory either.
	for _, spec := range ri.ToolSpecs {
		err := c.checkPlacedAgentTool(label, step.Agent, spec)
		if err != nil {
			return err
		}
	}

	return nil
}

// checkPlacedAgentTool refuses the two grants that would open a second tree on a placed agent. A sub-agent builds its own runner, so placing it is a second session and a second copy of the tree on the worker; a stdio MCP server is spawned here against the local directory, so it would index files the agent's own edits never reach. An HTTP server has no working directory and is unaffected.
func (c *Config) checkPlacedAgentTool(label, agentName string, spec ToolSpec) error {
	if spec.Agent != "" {
		return fmt.Errorf("%s (agent %q): tags: is not valid on an agent granting the sub-agent %q — the child runs its own tools in its own container, which on a worker is a second copy of the tree neither of them would see the other edit",
			label, agentName, spec.Agent)
	}

	if spec.MCP == "" {
		return nil
	}

	server, err := c.FindMCPServer(spec.MCP)
	if err != nil {
		return nil //nolint:nilerr // reported by the rule that owns unknown servers
	}

	if server.Command != "" && server.Cwd != "" && !filepath.IsAbs(server.Cwd) {
		return fmt.Errorf("%s (agent %q): tags: is not valid alongside the stdio mcp server %q, whose cwd: %q points into this machine's copy of the step directory — the server would index files the placed agent's edits never reach",
			label, agentName, spec.MCP, server.Cwd)
	}

	return nil
}

// resolvedStepFix reports the fix: a task step would actually run with,
// merging the step's own over the tasks: entry it references. It answers nil
// for anything it cannot resolve, leaving that error to whichever validator
// owns it.
func (c *Config) resolvedStepFix(step Step) *FixSpec {
	if step.Fix != nil {
		return step.Fix
	}

	task := c.taskEntry(step)
	if task == nil {
		return nil
	}

	return task.Fix
}

// placement is the tags: a step runs under and, when it did not say so
// itself, where they came from.
type placement struct {
	tags []string
	// from labels the job or block the tags were inherited from; empty when
	// the step or its resource declared them.
	from string
	// byDefault marks the daemon's default-tag, which an in-process type ignores rather than refuses.
	byDefault bool
}

// describe is label, plus where an inherited tag came from — the one thing a
// refusal of a step that never wrote tags: has to say for anyone to find it.
func (p placement) describe(label string) string {
	if p.from == "" {
		return label
	}

	return fmt.Sprintf("%s (tags: [%s] inherited from %s)", label, strings.Join(p.tags, ", "), p.from)
}

// hint appends the fix to a refusal of an inherited tag. There is no opt-out
// from one (tags: [] is refused, and left free to mean that later), so the fix
// is to scope the tag rather than to cancel it.
func (p placement) hint(err error) error {
	if err == nil || p.from == "" {
		return err
	}

	if p.byDefault {
		return fmt.Errorf("%w; give the step what it needs — the daemon's default-tag places every step that names no tag of its own", err)
	}

	return fmt.Errorf("%w; give the step what it needs, or move tags: onto a do: around only the steps that belong on the worker", err)
}

// visitPlacements calls fn for every step with the tags it runs under: its
// own, else its resource's (a get or put), else the nearest enclosing do: or
// in_parallel:, else the job's, else the daemon's default-tag. Override, never union.
//
// A step's hooks inherit what that step resolved to, as in Concourse
// (concourse#9606): a tagged step's untagged on_failure:/ensure: runs on the
// step's worker, a get's on its resource's, a declaring block's on the
// block's. There is no opt-out (tags: [] is refused), so a hook that must run
// elsewhere is restructured out from under the tag: moved onto an untagged
// do: around the step, whose hooks take what the do: resolved to.
func (c *Config) visitPlacements(fn func(label string, step *Step, placed placement) error) error {
	for _, job := range c.Jobs {
		var start placement

		switch {
		case len(job.Tags) > 0:
			start = placement{tags: job.Tags, from: job.label()}
		case c.defaultTag != "":
			start = placement{tags: []string{c.defaultTag}, from: "the daemon's default-tag", byDefault: true}
		}

		err := walkJob(job, start, c.handDownPlacement, func(label string, step *Step, received placement) error {
			return fn(label, step, c.effectivePlacement(step, received))
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// handDownPlacement is what a step's children and its hooks inherit. Children
// take a declaring block's tags:, else whatever the step itself inherited;
// hooks take what the step resolved to, and name the step as the origin when
// the step or its resource declared the tag, so a refused hook still says
// where its tag came from.
func (c *Config) handDownPlacement(label string, step *Step, received placement) (placement, placement) {
	kind, ok := step.Kind()
	if !ok {
		return received, received
	}

	switch kind {
	case StepKindDo, StepKindInParallel:
		if len(step.Tags) > 0 {
			declared := placement{tags: step.Tags, from: label}

			return declared, declared
		}

		return received, received
	case StepKindGet, StepKindTask, StepKindPut, StepKindAgent:
		resolved := c.effectivePlacement(step, received)
		// Only an in-process get or put ignoring the default resolves to nothing under a tag; its hooks run commands, which the default still places.
		if len(resolved.tags) == 0 {
			return received, received
		}

		if resolved.from == "" {
			resolved.from = label
		}

		return received, resolved
	case StepKindTry, StepKindRace, StepKindEnsemble, StepKindLoadVar, StepKindApproval, StepKindAsk:
		return received, received
	}

	return received, received
}

// effectivePlacement is the tags a step runs under. Only a step that runs
// commands inherits; the rest keep their own, which for a block is what its
// children inherit instead (handDownPlacement).
//
// A resource's tags: beat an inherited one — the one order Concourse cannot
// have an opinion on, its resource tags placing only the check. A resource tag
// states a network fact (the source is reachable only from there); a job or
// block tag is a default, and letting the default win would move a fetch onto
// a machine that cannot reach the source.
func (c *Config) effectivePlacement(step *Step, received placement) placement {
	own := placement{tags: step.Tags}

	kind, ok := step.Kind()
	if !ok || len(step.Tags) > 0 {
		return own
	}

	switch kind {
	case StepKindGet, StepKindPut:
		name, _ := step.resourceName()

		resource, err := c.FindResource(name)
		if err == nil && len(resource.Tags) > 0 {
			return placement{tags: resource.Tags}
		}

		if received.byDefault && !c.placesGet(name) {
			return own
		}

		return received
	case StepKindTask, StepKindAgent:
		return received
	case StepKindTry, StepKindInParallel, StepKindRace, StepKindEnsemble,
		StepKindLoadVar, StepKindApproval, StepKindAsk, StepKindDo:
		return own
	}

	return own
}

// resolveTags writes every step's effective tags (visitPlacements) onto the
// step, after validation, so everything downstream reads one field.
//
// Resolved at load rather than at each reader, the way ResolveTask merges a
// step over its tasks: entry: the readers are many (which machine to dial,
// what the run record says, whether an image is pulled here, whether a job
// can be placed at all) and a fallback missed in one of them is a step
// quietly running on the wrong machine. Tags are not hashed, so this changes
// nothing about what a step produces.
//
// A declaring block's own tags: are cleared once handed down: kept, they would
// demand a --worker mapping for a tag every child overrides, and stamp a
// worker on the block's own row, which runs nothing.
func (c *Config) resolveTags() {
	_ = c.visitPlacements(func(_ string, step *Step, placed placement) error {
		if step.Do != nil || step.InParallel != nil {
			step.Tags = nil

			return nil
		}

		if len(step.Tags) == 0 && len(placed.tags) > 0 {
			step.Tags = slices.Clone(placed.tags)
		}

		return nil
	})

	if c.defaultTag == "" {
		return
	}

	// After the steps, never before: a stamped default would read as the resource's own tag and beat a job's.
	for i := range c.Resources {
		if len(c.Resources[i].Tags) == 0 && c.placeableResource(c.Resources[i].Name) {
			c.Resources[i].Tags = []string{c.defaultTag}
		}
	}
}
