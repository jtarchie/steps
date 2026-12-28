package config

// The tasks: entry.

// Task is a named, reusable command a `task` step can invoke by name instead
// of carrying its own `run:` inline. A step with `task: <name>` and no `run:`
// resolves against this list. A step that does supply `run:` is
// always inline and never consults this list, even if a same-named entry
// exists here.
type Task struct {
	Name string `yaml:"name"`
	Run  string `yaml:"run"`
	// File loads every field of this task but name: from a YAML
	// document at a path relative to the pipeline file's directory (see
	// LoadConfig's resolveFileIncludes), so one task definition can be shared
	// across pipelines. Any field also set inline on this entry overrides the
	// loaded document's value for that field — the same "wins when set" idiom
	// ResolveTask already uses between a step and its tasks: entry. The
	// loaded document may not itself use file:/run_file:.
	File string `yaml:"file,omitempty"`
	// RunFile loads Run's text from a file at a path relative to the pipeline
	// file's directory, instead of writing it inline. Mutually exclusive with
	// Run.
	RunFile string `yaml:"run_file,omitempty"`
	// Image, when set, runs this task's run: (and its verdict re-run) in a
	// fresh `docker run --rm` container from this image instead of on the
	// host. A referencing step's own Image, if non-empty, overrides this for
	// that step only. Empty (the default) keeps
	// host execution, byte-identical to before this field existed.
	Image string `yaml:"image,omitempty"`
	// Env names host environment variables this task's run: is allowed to
	// see, on top of the always-allowed baseline (see shell.HostEnv). Names
	// only — see validateEnvValues. A referencing step's own Env, if
	// non-nil, overrides this for that step only.
	Env []string `yaml:"env,omitempty"`
	// Secrets maps an environment variable to a ((source:name)) reference the daemon resolves when the step runs; a step's own Secrets, if non-nil, replaces it (declared-wins, like Env). Hashed as the reference, never the value, so rotating a credential re-runs nothing.
	Secrets map[string]string `secret:"ref" yaml:"secrets,omitempty"`
	// User is the container user this task's run: executes as (docker's
	// --user). Empty takes the image's own user. Only meaningful alongside
	// Image.
	User string `yaml:"user,omitempty"`
	// Network is the container network this task's run: joins (docker's
	// --network); "none" cuts off egress entirely. Requires Image, except
	// "none" beside Sandbox.
	Network string `yaml:"network,omitempty"`
	// ExtraHosts are names this task's run: resolves through the container's /etc/hosts (docker's --add-host), each to an IP or host-gateway, docker's alias for the daemon's machine. Requires Image, and is refused beside network: none.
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
	// Timeout is a wall-clock deadline per attempt (e.g., "2m", "30s"). Empty
	// (default) means no timeout. Inherited by task steps unless overridden.
	Timeout string `yaml:"timeout,omitempty"`
	// Inputs/Outputs are what a step using this task sees; a referencing step's own Inputs/Outputs, if
	// non-nil, override these for that step only.
	//
	// Inputs is the same *InputSpec a step carries, so `inputs:` means one
	// thing in the schema rather than two types that happened to share a
	// name. The list form decodes identically; only the scalar `all` differs,
	// and that stays put-only (validateTaskInputsAll) — a reusable task
	// declaring "everything available" would depend on whichever job called
	// it, which is the opposite of reusable.
	Inputs  *InputSpec `yaml:"inputs,omitempty"`
	Outputs []string   `yaml:"outputs,omitempty"`
	// Caches are directories this task keeps between runs on the machine that ran it (see TaskCache). A referencing step's own Caches, if non-nil, override these for that step only.
	Caches []TaskCache `yaml:"caches,omitempty"`
	// Params declares the variables this task reads, each with its default (nil for none); a referencing step's own params: override per name and may name no other (taskparams.go).
	Params map[string]any `yaml:"params,omitempty"`
	// noInit is a built-in's, never a pipeline's (unexported, so no YAML reaches it); see builtinTasksWithoutInit.
	noInit bool
}

// FindTask returns the task with the given name, or an error if not found.
func (c *Config) FindTask(name string) (*Task, error) {
	return findNamed("task", name, c.Tasks, func(t Task) string { return t.Name })
}

// taskEntry is the tasks: entry step runs, or nil: an inline run: never consults one (see ResolveTask), and an unknown name is another validator's to report.
func (c *Config) taskEntry(step Step) *Task {
	if step.Task == "" || step.Run != "" {
		return nil
	}

	task, err := c.FindTask(step.Task)
	if err != nil {
		return nil
	}

	return task
}
