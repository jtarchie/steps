package cli

import (
	"errors"
	"fmt"
	"io"
	"slices"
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

// fencePolicy is what judges a pipeline: the word, and under enforce the daemon file's half of each opt-out.
type fencePolicy struct {
	mode string
	// allow is allow-unfenced:, pipeline name to the entities it may run unfenced.
	allow map[string][]string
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

// parseAllowUnfenced holds allow-unfenced: to a map of pipeline names to lists of "<kind> <name>", so a mistyped entry is refused rather than read as granting nothing.
func parseAllowUnfenced(raw any) (map[string][]string, error) {
	const shape = "allow-unfenced: must map each pipeline name to a list of entities, e.g. {app: [task post]}"

	pipelines, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New(shape)
	}

	allow := map[string][]string{}

	for name, value := range pipelines {
		list, ok := value.([]any)
		if !ok {
			return nil, fmt.Errorf("%s; %q is not a list", shape, name)
		}

		for _, item := range list {
			entity, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s; %q holds %v", shape, name, item)
			}

			kind, rest, _ := strings.Cut(entity, " ")
			if !slices.Contains(config.EntityKinds(), kind) || strings.TrimSpace(rest) == "" {
				return nil, fmt.Errorf("allow-unfenced: %s: %q is not an entity; want one of %s followed by its name, as fence: warn lists it", name, entity, strings.Join(config.EntityKinds(), ", "))
			}

			allow[name] = append(allow[name], entity)
		}
	}

	return allow, nil
}

// judge is what the policy makes of cfg, set as name, on this machine: the lines it lists, and under enforce the refusal of every entity both keys do not opt out.
func (p fencePolicy) judge(name string, cfg *config.Config) ([]string, error) {
	if p.mode != fenceWarn && p.mode != fenceEnforce {
		return nil, nil
	}

	var listed, refused []string

	for _, host := range cfg.Unfenced(shell.SandboxAvailable() == nil) {
		tag := "[" + host.Entity
		if host.Reason != "" {
			tag += fmt.Sprintf(", unfenced: %q", host.Reason)
		}

		tag += "]"
		line := fmt.Sprintf("%s: %s %s", host.Where, host.Why, tag)

		if p.mode == fenceWarn {
			listed = append(listed, line)

			continue
		}

		switch {
		case host.Reason == "":
			refused = append(refused, line+" — the pipeline declares no unfenced: on it")
		case !slices.Contains(p.allow[name], host.Entity):
			refused = append(refused, fmt.Sprintf("%s — allow-unfenced: does not name %q for %s", line, host.Entity, name))
		default:
			// Both keys opted it out, so Why's way to fence it is advice the operator already declined: the place and the reason are the record.
			listed = append(listed, host.Where+" "+tag)
		}
	}

	if len(refused) > 0 {
		return nil, fmt.Errorf("%s %w; fence each as its line says, or opt it out with BOTH unfenced: \"<reason>\" on it in the pipeline and its [entity] under allow-unfenced: %s in the daemon's config:\n  %s", name, errUnfenced, name, strings.Join(refused, "\n  "))
	}

	return listed, nil
}

// unfenced is what the policy lists for a configuration accept already passed, so judge has nothing left to refuse.
func (d *daemon) unfenced(name string, cfg *config.Config) []string {
	lines, _ := d.fence.judge(name, cfg)

	return lines
}

// stale is each allow-unfenced: entry for name that nothing in cfg runs outside the fence under on this machine: an opt-out a steps upgrade or an edit made unnecessary, which would otherwise sit in both files excusing nothing until it quietly excused something new. Only under enforce, the one policy that reads the list, and only ever a warning: a restored pipeline is never broken over it.
func (p fencePolicy) stale(name string, cfg *config.Config) []string {
	if p.mode != fenceEnforce {
		return nil
	}

	used := map[string]bool{}
	for _, host := range cfg.Unfenced(shell.SandboxAvailable() == nil) {
		used[host.Entity] = true
	}

	var lines []string

	for _, entity := range p.allow[name] {
		if !used[entity] {
			lines = append(lines, fmt.Sprintf("allow-unfenced: names %q for %s, and nothing in %s runs outside the fence under it; remove it here and its unfenced: from the pipeline", entity, name, name))
		}
	}

	return lines
}

// sayStale prints stale's lines, one warning each.
func sayStale(out io.Writer, lines []string) {
	for _, line := range lines {
		sayf(out, "warning: %s\n", line)
	}
}

// optedOut is whether every line the policy lists is an exception both keys allowed rather than a warning: true under enforce, which refuses the rest.
func (p fencePolicy) optedOut() bool { return p.mode == fenceEnforce }

// sayUnfenced is the listing set and validate print, one place per line: under enforce (optedOut), every one is an allowed exception, not a warning.
func sayUnfenced(out io.Writer, lines []string, optedOut bool) {
	if len(lines) == 0 {
		return
	}

	if optedOut {
		sayf(out, "fence: enforce: %d command(s) run unfenced, each opted out by unfenced: and allow-unfenced::\n", len(lines))
	} else {
		sayf(out, "warning: fence: %d command(s) run unfenced:\n", len(lines))
	}

	for _, line := range lines {
		sayf(out, "  %s\n", line)
	}
}
