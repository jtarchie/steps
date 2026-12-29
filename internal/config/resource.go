package config

// Resources and resource types: their schema, the get-step check that a
// referenced resource exists, and lookup by name.

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// ResourceType defines a resource kind as a set of shell command templates. Its Name is never hashed: a step is keyed by what the type DOES — the rendered template, image, env, user, network, limits — so renaming a type re-runs nothing, and two types that do the same thing share a cache entry, which is what content-addressing means.
type ResourceType struct {
	Name string `yaml:"name"`
	// Image, when set, runs check/in/out in a fresh `docker run --rm`
	// container from this image instead of on the host. Empty (the default)
	// keeps host execution, byte-identical to before this field existed.
	Image string `yaml:"image,omitempty"`
	// ContainerImage is a built-in's image for a worker that only runs containers, used when Image is empty; no YAML can set it, and it is outside the version history's hash, so placing a resource on such a worker keeps its history.
	ContainerImage string `json:"-" yaml:"-"`
	// ImageTag is the tag Image was written as, once a run or poll swapped in the digest it names (WithTypeImages); no YAML can set it. Never hashed: Image is what runs and is keyed.
	ImageTag string `json:"-" yaml:"-"`
	// Env names host environment variables check/in/out are allowed to see,
	// on top of the always-allowed baseline (see shell.HostEnv). Names only —
	// see validateEnvValues. This is how a resource type reaches a registry
	// credential or deploy token without it being written into the pipeline.
	Env []string `yaml:"env,omitempty"`
	// User is the container user check/in/out execute as (docker's --user).
	// Empty takes the image's own user.
	User string `yaml:"user,omitempty"`
	// Network is the container network check/in/out join (docker's
	// --network); "none" cuts off egress entirely. Requires Image (except
	// "none" beside Sandbox) — and note
	// that most resource types exist to reach the network, so this is rarely
	// what you want on one.
	Network string `yaml:"network,omitempty"`
	// ExtraHosts are names check/in/out resolve through the container's /etc/hosts (docker's --add-host), each to an IP or host-gateway, docker's alias for the daemon's machine. Requires Image, and is refused beside network: none.
	ExtraHosts ExtraHosts `yaml:"extra_hosts,omitempty"`
	// Privileged runs this command's container with `docker run --privileged`.
	// Mirrors Concourse's privileged: (concourse-ci.org/docs/steps/task/).
	// Container-only, like Network — a host command has nothing to elevate,
	// so it is a load error without image:.
	Privileged bool `yaml:"privileged,omitempty"`
	// Limits caps the container's CPU and memory. Mirrors Concourse's
	// container_limits:; container-only for the same reason Privileged is.
	Limits *ContainerLimits `yaml:"container_limits,omitempty"`
	// Sandbox fences this entity's host commands with the OS sandbox: writes only under the step's workspace and a private TMPDIR, credential directories unreadable, and network: none becomes legal on the host. See internal/config/sandbox.go for the rules and docs/infra.md for the policy.
	Sandbox bool `yaml:"sandbox,omitempty"`
	// ImageLogin is the registry login image: is pulled with, for a private image. A type: registry-image entry says the same in its source:.
	ImageLogin *ImageLogin `yaml:"image_login,omitempty"`
	// Type, Source and Defaults are Concourse's spelling of a resource type that is a resource image: `type: registry-image` with `source: {repository, tag}` (steps#237). Rewritten at load into Image and Config (see desugarConcourseTypes), which is what is hashed; Defaults is laid under each of this type's resources' source:, which is hashed there.
	Type     string             `yaml:"type,omitempty"`
	Source   map[string]any     `yaml:"source,omitempty"`
	Defaults map[string]any     `yaml:"defaults,omitempty"`
	Config   ResourceTypeConfig `yaml:"config"`
}

// ImageLogin is a registry login for one image pull: the user and the NAME of the variable holding the password or token, read from the daemon's environment, since a resource type has no secrets: of its own.
type ImageLogin struct {
	Username    string `yaml:"username"`
	PasswordEnv string `yaml:"password_env"`
}

// ResourceTypeConfig holds the check/in/out shell command templates.
// Templates may reference {{ source.x }} and (for in/out) {{ version.y }}.
//
// MCP, when set, is mutually exclusive with Check/In/Out: this resource
// type's check/in/out are calls to a configured mcp_servers: entry instead
// of shell commands (see MCPResourceConfig, validateResourceTypeConfig).
type ResourceTypeConfig struct {
	Check string              `yaml:"check,omitempty"`
	In    string              `yaml:"in,omitempty"`
	Out   string              `yaml:"out,omitempty"`
	MCP   *MCPResourceConfig  `yaml:"mcp,omitempty"`
	Expr  *ExprResourceConfig `yaml:"expr,omitempty"`
	// Webhook marks the built-in webhook type, which no YAML can declare: its versions arrive as deliveries rather than from a check.
	Webhook bool `yaml:"-"`
	// Cron marks the built-in cron type, which no YAML can declare either: its check reads a clock against an expression, and runs nothing.
	Cron bool `yaml:"-"`
	// Concourse marks a type: registry-image entry, whose Check, In and Out are fixed scripts that read Concourse's request on stdin; no YAML can set it directly.
	Concourse bool `yaml:"-"`
	// GitHub names which built-in github-* type this is (see github.go), which no YAML can declare: steps calls the API itself. Keyed, unlike Cron and Webhook, because several share a source: shape and do different things with it.
	GitHub string `yaml:"-"`
	// Linear names which built-in linear-* type this is (see linear.go), which no YAML can declare: steps calls Linear's GraphQL API itself. Keyed as GitHub is, because the types share a client and do different things with it.
	Linear string `yaml:"-"`
	// Reactions marks the built-in slack-reaction type, whose check steps runs itself, beside an expr: in and out, so that every resource on one token can share a list. Never hashed: a node is keyed by the version a check found, and in and out are keyed as text.
	Reactions bool `yaml:"-"`
	// Registry marks the built-in registry-image type, which no YAML can declare: steps speaks the registry protocol itself (registryimage.go).
	Registry bool `yaml:"-"`
	// S3 marks the built-in s3 type, which no YAML can declare: steps signs each request itself and hands the transfer a link (s3.go).
	S3 bool `yaml:"-"`
}

// ResourceBackend is which way a resource type implements its three lifecycle
// stages. A type picks exactly one (see validateOneResourceTypeConfig).
type ResourceBackend string

// The backends. These exist so every dispatch over them can be a TAGGED
// switch, which golangci-lint's `exhaustive` checks — adding a backend then
// fails the build at each site that has not answered for it, rather than
// leaving one to silently take a default arm.
//
// config.Step reaches the same place through Step.Kind(), with
// tools/kindswitch refusing the tagless spelling (`switch { case s.Put !=
// "": }`) that exhaustive cannot see.
const (
	BackendShell ResourceBackend = "shell"
	BackendMCP   ResourceBackend = "mcp"
	BackendExpr  ResourceBackend = "expr"
	// BackendWebhook has no check and no out: each delivery the daemon receives IS a version, and in writes out what it carried.
	BackendWebhook ResourceBackend = "webhook"
	// BackendCron has a check that reads the clock and no out: a version is a moment its expression named.
	BackendCron ResourceBackend = "cron"
	// BackendConcourse runs a Concourse resource image's own /opt/resource scripts, handing each Concourse's JSON request on stdin.
	BackendConcourse ResourceBackend = "concourse"
	// BackendGitHub calls GitHub's API from this process: two of its types find work and have no out, three publish and have no check (see github.go).
	BackendGitHub ResourceBackend = "github"
	// BackendLinear calls Linear's GraphQL API from this process: one type finds work and has no out, two publish and have no check (see linear.go).
	BackendLinear ResourceBackend = "linear"
	// BackendRegistry calls an OCI registry from this process: check finds a tag's digest, in names it, out pushes an image tarball.
	BackendRegistry ResourceBackend = "registry"
	// BackendS3 lists a bucket from this process and runs each transfer as a curl of a presigned URL, wherever the step is placed.
	BackendS3 ResourceBackend = "s3"
)

// Backend reports how this resource type is implemented.
//
// Shell is the default rather than a detected state: a type with an empty
// config: is shell-backed with nothing to run, which is a type that can
// neither detect nor fetch nor publish, and the errors for that are stage
// rules (validateResourceGet, validateResourcePut) rather than a fourth
// backend meaning "none".
//
//nolint:cyclop // one arm per backend
func (c ResourceTypeConfig) Backend() ResourceBackend {
	switch {
	case c.Webhook:
		return BackendWebhook
	case c.Cron:
		return BackendCron
	case c.GitHub != "":
		return BackendGitHub
	case c.Linear != "":
		return BackendLinear
	case c.Registry:
		return BackendRegistry
	case c.S3:
		return BackendS3
	case c.Concourse:
		return BackendConcourse
	case c.MCP != nil:
		return BackendMCP
	case c.Expr != nil:
		return BackendExpr
	default:
		return BackendShell
	}
}

// Resource is a named instance of a resource type, configured with a source.
type Resource struct {
	Name   string         `yaml:"name"`
	Type   string         `yaml:"type"`
	Source map[string]any `yaml:"source"`
	// Env names host environment variables THIS resource's check/in/out may
	// see, ON TOP OF whatever its resource type's own env: already allows —
	// the two lists union at run time, rather than one replacing the other.
	//
	// It exists for the case a type's own env: cannot cover: a resource type
	// is shared by every resource of that type in the pipeline, so its env:
	// names ONE fixed credential variable — but two resources of the same
	// type may need two DIFFERENT-named tokens (two Slack bots in one
	// pipeline), or an operator's secret may already be named something
	// other than the type's documented default. Widening the type's own
	// env: would grant every resource of that type the new name; this grants
	// only the one resource that asked for it, so the type's declared
	// allow-list stays the complete picture of what a shared, possibly
	// third-party type can read.
	//
	// Names only — see validateEnvValues. Meaningful only for an expr:- or
	// shell-backed type; an mcp-backed type authenticates via its
	// mcp_servers: entry and never consults env: at all.
	Env []string `yaml:"env,omitempty"`
	// Secrets maps an environment variable this resource's check, in and out see (and a native type's token_env may name) to a ((source:name)) reference the daemon resolves. Hashed by NAME only, with env: (see HashedEnv): which variables the commands can read changes what they see, while which credential answers a name decides access to a version, not what the version is.
	Secrets map[string]string `secret:"ref" yaml:"secrets,omitempty"`
	// Tags names the worker this resource's check, in and out run on, for a
	// source only reachable from that machine's network. A get or put step's
	// own tags: overrides it for that step, and it overrides a tag the step
	// would inherit from a job or block; empty runs them here.
	//
	// A deliberate divergence from Concourse, whose resource tags place only
	// the check and must be repeated on every get and put: a get's own
	// version check and its in: have to land on the same machine, and the
	// repetition is the papercut Concourse's docs warn about. Same shape as a
	// step's tags: — one entry, not hashed (see Step.Tags).
	Tags []string `yaml:"tags,omitempty"`
	// CheckTimeout is the longest one check of this resource may run (e.g. "30s", "5m"); empty means DefaultCheckTimeout. A check that outlives it is cancelled and fails like any other failed check, so a hung check cannot hold up the resources polled after it. Concourse's check_timeout. Never hashed: it bounds how long discovering versions may take and not what a step computes.
	CheckTimeout string `yaml:"check_timeout,omitempty"`
}

// DefaultCheckTimeout is Concourse's default for check_timeout.
const DefaultCheckTimeout = time.Hour

// CheckLimit is the deadline one check of r is held to. A parse failure (unreachable against a validated config) falls back to the default rather than to no deadline.
func (r Resource) CheckLimit() time.Duration {
	d, err := ParseTimeout(r.CheckTimeout)
	if err != nil || d == 0 {
		return DefaultCheckTimeout
	}

	return d
}

// validateResourcePut rejects a put step against a resource type that declares
// no way to put: an mcp-backed type with no out: tool, or a shell-backed type
// with no out: command.
//
// The shell half is what makes a built-in like `git` honest about being
// read-only — `put: repo` against it is a load error naming the reason, rather
// than a run that reaches the put and fails obscurely, or (worse) a type
// carrying a placeholder `out: "true"` that silently succeeds having pushed
// nothing. That placeholder is exactly the ritual this repo's own examples
// used to copy around.
//
//nolint:cyclop // one arm per backend
func validateResourcePut(label, put string, resourceType *ResourceType) error {
	switch resourceType.Config.Backend() {
	case BackendMCP:
		if resourceType.Config.MCP.Out == nil {
			return fmt.Errorf("%s: put %q targets mcp-backed resource type %q, which sets no mcp.out.tool; add one, or respond via an agent step granted the server's tools instead", label, put, resourceType.Name)
		}
	case BackendExpr:
		if strings.TrimSpace(resourceType.Config.Expr.Out) == "" {
			return fmt.Errorf("%s: put %q targets expr-backed resource type %q, which sets no expr.out; add one to describe what publishing means for this type", label, put, resourceType.Name)
		}
	case BackendShell, BackendConcourse:
		if strings.TrimSpace(resourceType.Config.Out) == "" {
			return fmt.Errorf("%s: put %q targets resource type %q, which declares no out: command; add one to describe what publishing means for this type", label, put, resourceType.Name)
		}
	case BackendWebhook, BackendCron:
		return receiveOnlyPutRefusal(label, put, resourceType.Config.Backend())
	case BackendGitHub:
		return githubPutRefusal(label, put, resourceType.Config.GitHub)
	case BackendLinear:
		return linearPutRefusal(label, put, resourceType.Config.Linear)
	case BackendRegistry, BackendS3:
	}

	return nil
}

// receiveOnlyPutRefusal is the put error for a built-in that only ever has versions minted for it.
func receiveOnlyPutRefusal(label, put string, backend ResourceBackend) error {
	if backend == BackendWebhook {
		return fmt.Errorf("%s: put %q targets a webhook resource, which only receives: its versions are deliveries, and there is nothing to publish to", label, put)
	}

	return fmt.Errorf("%s: put %q targets a cron resource, which only tells time: there is nothing to publish to", label, put)
}

// validateResourceGet rejects a get step against an mcp-backed resource type
// that declares no check: — the mirror of validateResourcePut, and the reason
// mcp.check: is optional at all.
//
// A publish-only type (post a reply, file an issue) has no versions to
// discover, and naming a check tool it never calls would be a ritual, not a
// declaration. So the rule moves to where a get actually appears: this type
// cannot be fetched, and says so at load rather than at the first poll.
//
//nolint:cyclop // one arm per backend
func validateResourceGet(label, get string, resourceType *ResourceType) error {
	switch resourceType.Config.Backend() {
	case BackendMCP:
		if resourceType.Config.MCP.Check == nil {
			return fmt.Errorf(
				"%s: get %q targets mcp-backed resource type %q, which sets no mcp.check.tool; that type can only be published to (put:), so either add a check tool or fetch this from a type that has one",
				label, get, resourceType.Name)
		}
	case BackendExpr:
		if strings.TrimSpace(resourceType.Config.Expr.Check) == "" && !resourceType.Config.Reactions {
			return fmt.Errorf(
				"%s: get %q targets expr-backed resource type %q, which sets no expr.check; that type can only be published to (put:), so either add a check expression or fetch this from a type that has one",
				label, get, resourceType.Name)
		}
	case BackendShell, BackendConcourse:
		// A shell type with no check: is not rejected here: an empty command
		// runs, prints nothing, and fails as "could not parse JSON output",
		// which names the real problem. The mcp arm above cannot do that —
		// there is no tool to call at all — which is why the rule exists for
		// one backend and not the other.
	case BackendGitHub:
		if !GitHubFinds(resourceType.Config.GitHub) {
			return fmt.Errorf("%s: get %q targets a %s resource, which only publishes; find the work with a %s, %s or %s resource instead",
				label, get, resourceType.Config.GitHub, GitHubPRsType, GitHubIssuesType, GitHubCommentsType)
		}
	case BackendLinear:
		if !LinearFinds(resourceType.Config.Linear) {
			return fmt.Errorf("%s: get %q targets a %s resource, which only publishes; find the work with a %s resource instead",
				label, get, resourceType.Config.Linear, LinearIssuesType)
		}
	case BackendWebhook, BackendCron, BackendRegistry, BackendS3:
	}

	return nil
}

// validateVersionEvery rejects `version: every` anywhere it cannot actually
// fan out.
//
// Any get the build fetches (Job.BuildGets) may be `every`: each one advances
// its own cursor one step per input set, in lockstep with its siblings,
// Concourse's model (atc/scheduler/algorithm's individualResolver calls
// NextEveryVersion per input). A get anywhere else is refused outright, and
// this names why `every` in particular could not work there.
//
// Two `every` gets resolving to the SAME resource (via resource: aliasing)
// are also rejected: the cursor is per (job, resource), so they would share
// one high-water mark and silently consume each other's versions.
func (c *Config) validateVersionEvery() error {
	for i := range c.Jobs {
		job := &c.Jobs[i]

		everySeen := map[string]string{} // resource name -> the get that fans on it
		superseding := ""

		fetched := map[*Step]bool{}

		eachBuildGet(job.Plan, func(step *Step) { fetched[step] = true })

		err := job.visitSteps(func(label string, step *Step) error {
			if step.Supersede != "" {
				if !step.VersionEvery() {
					return fmt.Errorf(
						"%s: supersede: is only valid on a get with version: every, where each version is its own build that a newer one can replace; add version: every, or drop the supersede field",
						label)
				}

				if superseding != "" {
					return fmt.Errorf(
						"%s: get %q and get %q both declare supersede:; a job's builds are grouped by one version field, so keep it on one get",
						label, superseding, step.Get)
				}

				superseding = step.Get
			}

			if !step.VersionEvery() {
				return nil
			}

			if !fetched[step] {
				return fmt.Errorf(
					"%s: version: every is only valid on a get the build fetches: a plan step, or a branch of an in_parallel: plan step, where each one gives every version a build of its own; here it would fetch a single version (the oldest, every time). Move it there, or drop version: every",
					label)
			}

			resource := step.GetResourceName()
			if prior, dup := everySeen[resource]; dup {
				return fmt.Errorf(
					"%s: get %q and get %q both declare version: every on resource %q; the version cursor is per resource, so they would share one and silently consume each other's versions",
					label, prior, step.Get, resource)
			}

			everySeen[resource] = step.Get

			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// validateResourceTypes refuses a resource whose type names nothing — no
// resource_types: entry and no built-in. It used to load: FindResourceType is
// called when a check/in/out actually runs, so the failure arrived mid-build,
// after a get had already been fetched and a put's work possibly done. The
// gap has a second shape that a run never shows: a pipeline validated on a
// machine whose steps binary carries a built-in, then served by one built
// before that type existed, is refused here instead of at the step.
//
// It runs over resources rather than over steps on purpose — an unreferenced
// resource is still a declaration that cannot work, and saying so at the
// declaration names the line to fix.
func (c *Config) validateResourceTypes() error {
	for _, resource := range c.Resources {
		_, err := c.FindResourceType(resource.Type)
		if err != nil {
			return fmt.Errorf("resource %q: %w", resource.Name, err)
		}
	}

	return nil
}

// validateStepResource enforces that a step's resource: is only set on get or
// put steps and names an existing resource. The fetched or published resource
// is Resource when set, else Get/Put (see Step.Resource); two steps may alias
// the same resource under different names.
func (c *Config) validateStepResource() error {
	for _, job := range c.Jobs {
		err := job.visitSteps(func(label string, step *Step) error {
			if step.Resource == "" {
				return nil
			}

			kind, name := "get", step.Get
			if step.Put != "" {
				kind, name = "put", step.Put
			}

			if name == "" {
				return fmt.Errorf("%s: resource: is only valid on get and put steps", label)
			}

			_, err := c.FindResource(step.Resource)
			if err != nil {
				return fmt.Errorf("%s (%s %q): %w", label, kind, name, err)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// FindResource returns the resource with the given name, or an error if not found.
func (c *Config) FindResource(name string) (*Resource, error) {
	if strings.HasPrefix(name, ImageResourcePrefix) {
		return findNamed("resource", name, c.imageResources, func(r Resource) string { return r.Name })
	}

	return findNamed("resource", name, c.Resources, func(r Resource) string { return r.Name })
}

// ResourceNames lists every resource this job's plan touches — the resource
// a get fetches and the resource a put publishes to (resolving resource:, so
// an aliased step names the real one) — across plan steps and hooks alike, in
// plan order, deduplicated.
//
// The mirror of AgentNames, and it exists for the same reason: preflight
// checks only what THIS job needs. A pipeline with ten resources whose job
// touches two connects to two.
func (j Job) ResourceNames() []string {
	var names []string

	seen := map[string]bool{}

	add := func(name string) {
		if name == "" || seen[name] {
			return
		}

		seen[name] = true
		names = append(names, name)
	}

	_ = j.visitSteps(func(_ string, step *Step) error {
		name, _ := step.resourceName()
		add(name)

		return nil
	})

	return names
}

// GetResourceNames lists every resource this job's plan or hooks fetch, in
// first-appearance order and without repeats, resolving aliases the way
// GetResourceName does.
//
// Deduped because two gets of one resource are two artifacts of the same
// thing: a caller asking what to load for this job wants each answered once.
//
// A get after a put is left out: it fetches what the put recorded, so nothing
// about its resource needs checking or loading for it.
func (j Job) GetResourceNames() []string {
	var names []string

	for _, step := range j.CheckedGets() {
		if name := step.GetResourceName(); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}

	return names
}

// CheckedGets are the job's get steps whose version a check decides, in plan order: every one but a get that follows a put of its resource.
func (j Job) CheckedGets() []Step {
	var gets []Step

	bound, _ := j.putBindings()

	_ = j.visitSteps(func(_ string, step *Step) error {
		if _, follows := bound[step]; step.Get != "" && !follows {
			gets = append(gets, *step)
		}

		return nil
	})

	return gets
}

// GetsResource reports whether this job's plan or hooks fetch the named
// resource, resolving aliases the way GetResourceName does.
//
// Preflight needs it to judge only the stages a job actually reaches: the
// check:/in: tools are a get's concern, and a job that merely publishes to a
// resource must not be blocked from running because that resource's check
// tool is missing or its source does not satisfy it.
func (j Job) GetsResource(resource string) bool {
	found := false

	_ = j.visitSteps(func(_ string, step *Step) error {
		if step.Get != "" && step.GetResourceName() == resource {
			found = true
		}

		return nil
	})

	return found
}

// ResourceGets returns every get step in this job's plan and hooks that
// fetches the named resource, resolving aliases the way GetResourceName does.
func (j Job) ResourceGets(resource string) []Step {
	var gets []Step

	_ = j.visitSteps(func(_ string, step *Step) error {
		if step.Get != "" && step.GetResourceName() == resource {
			gets = append(gets, *step)
		}

		return nil
	})

	return gets
}

// Gets is what a one-off's --input is judged against: any get, in the plan or a hook, may be replaced by an upload, as fly execute -i may replace any input.
func (j Job) Gets() map[string]string {
	gets := map[string]string{}

	_ = j.visitSteps(func(_ string, step *Step) error {
		if step.Get != "" {
			gets[step.Get] = step.GetResourceName()
		}

		return nil
	})

	return gets
}

// TriggersOn reports whether this job has a trigger:true get step resolving
// to resourceName, walking the same nested tree PolledResourceNames does (a
// get inside an in_parallel: block is an input of the build like any other).
//
// Exported because internal/trigger.AffectedJobs needs it from outside this
// package (visitSteps is unexported): AffectedJobs used to scan job.Plan
// flatly, which was symmetric with the old Resources() before it started
// delegating to PolledResourceNames — once the poller started reaching a
// nested trigger:true get, a flat AffectedJobs stopped being able to find
// the job for it, so the resource's baseline in the check cursor would
// advance on every poll while the job it was meant to trigger was never
// enqueued.
func (j Job) TriggersOn(resourceName string) bool {
	found := false

	_ = j.visitSteps(func(_ string, step *Step) error {
		if step.Trigger && step.GetResourceName() == resourceName {
			found = true
		}

		return nil
	})

	return found
}

// PutSteps returns every step in this job's plan and hooks that publishes to
// the named resource.
//
// Preflight needs it to answer a question that is a property of the STEP, not
// of the resource: an mcp out: with no args: sends the put's own params: as
// the tool's arguments, so whether the tool's required arguments will be
// there depends on which put is asking. Mirrors StepsForAgent.
//
// Job-scoped is the useful scope for a `steps run`: whether THIS job can work
// cannot depend on how some other job spells its own put to a resource this
// one only gets. Config.PutSteps is the whole-pipeline form, for the
// daemon, which is going to run every job.
func (j Job) PutSteps(resource string) []Step {
	var steps []Step

	_ = j.visitSteps(func(_ string, step *Step) error {
		if step.Put != "" && step.PutResourceName() == resource {
			steps = append(steps, *step)
		}

		return nil
	})

	return steps
}

// PutSteps returns every step in the pipeline that publishes to the named
// resource, across every job's plan and hooks — the whole-pipeline form of
// Job.PutSteps, whose doc comment explains when each scope is the right one.
func (c *Config) PutSteps(resource string) []Step {
	steps := make([]Step, 0, len(c.Jobs))

	for i := range c.Jobs {
		steps = append(steps, c.Jobs[i].PutSteps(resource)...)
	}

	return steps
}

// PolledResourceNames returns every resource a get step references with
// trigger: true or passed: anywhere in the pipeline, in first-seen order —
// the resources internal/trigger's poller checks on an interval and owns the
// check-cursor baseline for (internal/trigger.Resources delegates here).
//
// passed: counts alongside trigger: true because a constrained get needs its
// version OBSERVED for the constraint to be judged at all, even when a
// change to it triggers nothing: without this a `get: artifacts, passed:
// [build]` with no trigger: was never checked, so the constraint could never
// be judged. Polling it enqueues nothing on its own, though: AffectedJobs
// still requires trigger: true, so a change to a passed:-only resource
// cannot start a build that never asked to be started by it.
//
// A resource reached only by a plain get is deliberately excluded — nothing
// polls it, and internal/pipeline's per-run refresh records its version
// instead (see internal/pipeline/passed.go's recordResolvedVersion, gated by
// ResourceIsPolled below), which must never touch a resource this function
// names, or a run would corrupt the poller's dirty-bit baseline for it.
func (c *Config) PolledResourceNames() []string {
	seen := map[string]bool{}

	names := make([]string, 0)

	for _, job := range c.Jobs {
		// visitSteps, not job.Plan directly: a get is rejected inside do:/
		// try:/a hook, but is legal (just not version:every-eligible) inside
		// an in_parallel:/race: branch, and still trigger:/passed: eligible
		// there — GetResourceNames a few lines below already walks this far
		// for the same reason. A flat scan over job.Plan silently drops one.
		_ = job.visitSteps(func(_ string, step *Step) error {
			if !stepIsPolled(*step) {
				return nil
			}

			name := step.GetResourceName()
			if seen[name] {
				return nil
			}

			seen[name] = true

			names = append(names, name)

			return nil
		})
	}

	return names
}

// ResourceIsPolled reports whether resourceName is in PolledResourceNames —
// for a caller (internal/pipeline's recordResolvedVersion) that asks this
// once per fetched version and only ever wants a yes/no answer. A second,
// independent traversal here would risk answering a different question than
// PolledResourceNames does the moment one of them changes and the other
// doesn't; delegating makes that impossible by construction.
func (c *Config) ResourceIsPolled(resourceName string) bool {
	return slices.Contains(c.PolledResourceNames(), resourceName)
}

// stepIsPolled is the one predicate PolledResourceNames and ResourceIsPolled
// share: a get step is polled when it sets trigger: true or names an
// upstream job via passed: — see PolledResourceNames for why passed: counts.
func stepIsPolled(step Step) bool {
	return step.Get != "" && (step.Trigger || len(step.Passed) > 0)
}

// ResourceConfigHashes is what each resource's version history belongs to, by name: its type's name, that type's image, and its source (type defaults already laid under). Concourse keys versions the same way — base type name or custom type's own config, plus source — and starts a fresh history when any of them changes (steps#280). A type's commands are deliberately left out: a built-in type's change with a steps upgrade must not empty every pipeline's history, as Concourse's base types do not.
func (c *Config) ResourceConfigHashes() (map[string]string, error) {
	hashes := make(map[string]string, len(c.Resources)+len(c.imageResources))

	for _, resource := range slices.Concat(c.Resources, c.imageResources) {
		identity := map[string]any{"type": resource.Type, "source": resource.Source}

		resourceType, err := c.FindResourceType(resource.Type)
		if err == nil {
			identity["image"] = cmp.Or(resourceType.ImageTag, resourceType.Image)
		}

		encoded, err := json.Marshal(identity)
		if err != nil {
			return nil, fmt.Errorf("resource %q: could not hash its configuration: %w", resource.Name, err)
		}

		sum := sha256.Sum256(encoded)
		hashes[resource.Name] = hex.EncodeToString(sum[:])
	}

	return hashes, nil
}

// FindResourceType returns the resource type with the given name, or an error if not found.
func (c *Config) FindResourceType(name string) (*ResourceType, error) {
	return findNamed("resource_type", name, c.ResourceTypes, func(rt ResourceType) string { return rt.Name })
}

// UnionEnv combines a resource type's own env: with one resource instance's
// additional env: (config.Resource.Env), without mutating either slice —
// both are shared config data that later calls (or other resources of the
// same type) still read.
//
// It lives here rather than in internal/resource because internal/merkle
// folds the identical union into a get/put node's hashed content — the env
// NAMES are cache identity for the same reason resourceType.Env alone
// already was (see merkle.GetNodeContent) — and the two packages must agree
// on what that union is without merkle importing resource.
// A name repeated between the two lists appears once, in first-occurrence
// order. It IS a union, and a resource restating a name its type already
// allows means nothing new — but a duplicate would otherwise reach
// shell.RunnerSpec.Env twice and, worse, hash differently from the identical
// effective allow-list without the repeat, missing the merkle cache for no
// semantic change.
func UnionEnv(typeEnv, extraEnv []string) []string {
	if len(extraEnv) == 0 {
		return typeEnv
	}

	union := make([]string, 0, len(typeEnv)+len(extraEnv))
	seen := make(map[string]bool, len(typeEnv)+len(extraEnv))

	for _, name := range slices.Concat(typeEnv, extraEnv) {
		if seen[name] {
			continue
		}

		seen[name] = true

		union = append(union, name)
	}

	return union
}

// HashedEnv is what a resource's content keys on for its environment: env: and the names of secrets:, never a secret's reference or value.
func (r Resource) HashedEnv() []string {
	return UnionEnv(r.Env, slices.Sorted(maps.Keys(r.Secrets)))
}
