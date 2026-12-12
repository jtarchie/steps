package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
)

// The daemon's fence: policy (jtarchie/steps#263). Whether the OS sandbox exists is a fact about the machine that runs the commands, which is why this is judged here and not by the file validator.
const (
	fenceOff     = "off"
	fenceWarn    = "warn"
	fenceEnforce = "enforce"
)

// errUnfenced marks a refusal by fence: enforce, which a restart reads as the daemon's policy rather than the file's fault.
var errUnfenced = errors.New("runs commands unfenced, and fence: enforce accepts none")

// fencePolicy is what judges a pipeline. enforce has no exceptions: a command that must run unfenced needs a daemon whose fence allows it, not an opt-out a pipeline or its operator can grant.
type fencePolicy struct {
	mode string
}

// checkFence refuses any word but the three this daemon does: an operator who mistyped enforce believes the daemon refuses what it would run.
func checkFence(value string) error {
	switch value {
	case "", fenceOff, fenceWarn, fenceEnforce:
		return nil
	default:
		return fmt.Errorf("fence: %q is not a policy; want off, warn or enforce", value)
	}
}

// allowUnfencedRemoved answers a daemon config still naming the opt-out enforce once had, so the daemon never starts reading an allowlist as granting nothing.
const allowUnfencedRemoved = "allow-unfenced: was removed: fence: enforce has no exceptions; delete it, and fence each command it named, or run that pipeline on a daemon whose fence: is warn or off"

// judge is what the policy makes of cfg, set as name, on this machine: the lines warn lists, or enforce's refusal of every one.
func (p fencePolicy) judge(name string, cfg *config.Config) ([]string, error) {
	if p.mode != fenceWarn && p.mode != fenceEnforce {
		return nil, nil
	}

	var lines []string

	for _, host := range cfg.Unfenced(shell.SandboxAvailable() == nil) {
		lines = append(lines, fmt.Sprintf("%s: %s", host.Where, host.Why))
	}

	if p.mode == fenceEnforce && len(lines) > 0 {
		return nil, fmt.Errorf("%s %w; fence each as its line says:\n  %s", name, errUnfenced, strings.Join(lines, "\n  "))
	}

	return lines, nil
}

// unfenced is what the policy lists for a configuration accept already passed, so judge has nothing left to refuse.
func (d *daemon) unfenced(name string, cfg *config.Config) []string {
	lines, _ := d.fence.judge(name, cfg)

	return lines
}

// sayUnfenced is the listing set and validate print under warn, one place per line.
func sayUnfenced(out io.Writer, lines []string) {
	if len(lines) == 0 {
		return
	}

	sayf(out, "warning: fence: %d command(s) run unfenced:\n", len(lines))

	for _, line := range lines {
		sayf(out, "  %s\n", line)
	}
}
