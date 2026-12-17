package config

// container_limits: and privileged: — the two execution settings that change
// what a containerized command is ALLOWED to do, rather than where it runs.

import (
	"cmp"
	"fmt"
)

// ContainerLimits caps a container's CPU, memory and processes, mirroring Concourse's
// container_limits: (concourse-ci.org/docs/steps/task/) plus pids:, which Concourse does not have.
//
// Every field is optional and independent: setting one and not the others is
// the common case, since memory is the limit people actually reach for.
type ContainerLimits struct {
	// CPU is docker's `--cpu-shares`: a RELATIVE weight against other
	// containers, not a core count and not a percentage. 1024 is the default
	// weight, so 512 is "half the share of a default container when both are
	// contending" — and it caps nothing at all on an idle machine. Named cpu:
	// to match Concourse rather than renamed to something more honest, since a
	// pipeline moving between the two should mean the same thing in both.
	CPU int `yaml:"cpu,omitempty"`
	// Memory is docker's `--memory`, in BYTES. A container exceeding it is
	// OOM-killed by the kernel, which surfaces as exit code 137 — worth
	// knowing, because that reads as an ordinary command failure and not as a
	// limit being enforced.
	Memory int64 `yaml:"memory,omitempty"`
	// Pids is docker's `--pids-limit`. Omitted, every container gets dockerapi's default (4096) anyway — a runaway fork must hit a wall whether or not the pipeline thought of one — so the field only raises, lowers, or with -1 (docker's own spelling) removes it.
	Pids int64 `yaml:"pids,omitempty"`
}

// set reports whether l asks for anything.
func (l *ContainerLimits) set() bool {
	return l != nil && (l.CPU > 0 || l.Memory > 0 || l.Pids != 0)
}

// CPUShares and MemoryBytes unpack an optional limits block into the
// zero-means-omit form the shell runner takes, nil included — so every
// construction site reads the same and none of them needs a nil branch.
//
// Methods on the type rather than a helper copied into each consuming
// package: they were duplicated verbatim in internal/pipeline and
// internal/agent, which is two places for a future default to be added and
// one of them to be missed.
func (l *ContainerLimits) CPUShares() int {
	if l == nil {
		return 0
	}

	return l.CPU
}

// MemoryBytes is CPUShares' counterpart for --memory. See its doc comment.
func (l *ContainerLimits) MemoryBytes() int64 {
	if l == nil {
		return 0
	}

	return l.Memory
}

// PidsLimit is CPUShares' counterpart for --pids-limit: zero takes the default, -1 is unlimited.
func (l *ContainerLimits) PidsLimit() int64 {
	if l == nil {
		return 0
	}

	return l.Pids
}

// DefaultContainerLimits fills, field by field, what a task's or agent's container leaves unset in container_limits:, as Concourse's CONCOURSE_DEFAULT_TASK_{CPU,MEMORY}_LIMIT do for a task (task_step.go). A resource's container is not a task's and keeps its own, Concourse's rule too; a host command has no container to cap.
func (c *Config) DefaultContainerLimits(defaults ContainerLimits) {
	if !defaults.set() {
		return
	}

	// The entry as well as the steps, for the invocations no step names: a sub-agent, a judge, a responder.
	for i := range c.Agents {
		if c.Agents[i].Image != "" {
			c.Agents[i].Limits = c.Agents[i].Limits.withDefaults(defaults)
		}
	}

	for _, job := range c.Jobs {
		_ = job.visitSteps(func(_ string, step *Step) error {
			limits, image := c.stepContainer(*step)
			if image != "" {
				step.Limits = limits.withDefaults(defaults)
			}

			return nil
		})
	}
}

// stepContainer is the limits and image a task or agent step resolves to, the entry's under the step's; "" for every other step, and for one that does not resolve (another validator's to report).
func (c *Config) stepContainer(step Step) (*ContainerLimits, string) {
	kind, _ := step.Kind()

	if kind == StepKindTask {
		rt, err := c.ResolveTask(step)
		if err == nil {
			return rt.Limits, rt.Image
		}
	}

	if kind == StepKindAgent {
		ri, err := c.ResolveAgentInvocation(step)
		if err == nil {
			return ri.Limits, ri.Image
		}
	}

	return nil, ""
}

// withDefaults is a copy of l with each field it leaves unset taken from defaults; a copy because an entry's block may be shared by every step that names it.
func (l *ContainerLimits) withDefaults(defaults ContainerLimits) *ContainerLimits {
	var filled ContainerLimits
	if l != nil {
		filled = *l
	}

	filled.CPU = cmp.Or(filled.CPU, defaults.CPU)
	filled.Memory = cmp.Or(filled.Memory, defaults.Memory)
	filled.Pids = cmp.Or(filled.Pids, defaults.Pids)

	return &filled
}

// validateLimitsRules groups the container_limits:/privileged: load-time
// checks, mirroring validateNetworkRules.
func (c *Config) validateLimitsRules() error {
	err := c.validateLimitValues()
	if err != nil {
		return err
	}

	// Placement before needs-image, for the reason network: does it: a
	// privileged: on a put should report "not valid on put steps" rather than
	// the needs-image rule tripping first on a step whose image this walk
	// cannot resolve.
	err = c.rejectOnGetAndPut("privileged", func(s *Step) bool { return s.Privileged })
	if err != nil {
		return err
	}

	err = c.rejectOnGetAndPut("container_limits", func(s *Step) bool { return s.Limits != nil })
	if err != nil {
		return err
	}

	return c.validateLimitsNeedImage()
}

// validateLimitValues rejects a limit that is present but not a limit.
//
// A negative or zero value written explicitly is a mistake worth catching: it
// reads as "no limit" to docker, so the pipeline would claim a cap it does not
// have. Omitting cpu or memory is how you say "unlimited"; pids, capped by default, says it with -1.
func (c *Config) validateLimitValues() error {
	return c.visitContainerSettings(func(context string, settings containerSettings) error {
		if settings.Limits == nil {
			return nil
		}

		if settings.Limits.CPU < 0 {
			return fmt.Errorf("%s: container_limits.cpu must be a positive share weight (omit it for no limit)", context)
		}

		if settings.Limits.Memory < 0 {
			return fmt.Errorf("%s: container_limits.memory must be a positive number of bytes (omit it for no limit)", context)
		}

		if settings.Limits.Pids < -1 {
			return fmt.Errorf("%s: container_limits.pids must be a positive number of processes, or -1 for no limit (omit it for the default)", context)
		}

		if !settings.Limits.set() {
			return fmt.Errorf("%s: container_limits sets none of cpu, memory or pids, so it changes nothing — omit it, or give it a limit", context)
		}

		return nil
	})
}

// validateLimitsNeedImage rejects either setting without image:, for the
// reason network: is rejected.
//
// Both describe a CONTAINER. A host-executed command has no cgroup to cap and
// no privilege to raise, so accepting either there would promise a limit (or a
// capability) that is not applied — and a limit believed to be in force is
// worse than one visibly absent.
func (c *Config) validateLimitsNeedImage() error {
	return c.visitContainerSettings(func(context string, settings containerSettings) error {
		if settings.Image != "" {
			return nil
		}

		if settings.Privileged {
			return fmt.Errorf("%s: privileged requires image: — a host-executed command already runs with whatever privileges started steps, so this would promise an elevation it does not perform", context)
		}

		if settings.Limits != nil {
			return fmt.Errorf("%s: container_limits requires image: — a host-executed command has no container to cap, so this would promise a limit it cannot enforce", context)
		}

		return nil
	})
}
