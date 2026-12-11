package pipeline

import (
	"github.com/jtarchie/steps/internal/config"
	rsrc "github.com/jtarchie/steps/internal/resource"
	"github.com/jtarchie/steps/internal/store"
)

// HeldPins is every pin a prune must spare that no queue row records: each get's own version: map, for its resource, and the command line's --pin, for any resource whose versions carry its fields (rsrc.ResolveVersions).
func HeldPins(cfg *config.Config, cliPin map[string]string) []store.HeldPin {
	var pins []store.HeldPin

	if len(cliPin) > 0 {
		pins = append(pins, store.HeldPin{Fields: cliPin})
	}

	for _, job := range cfg.Jobs {
		_ = job.VisitSteps(func(_ string, step *config.Step) error {
			if step.Get == "" {
				return nil
			}

			if mode, fields := rsrc.VersionMode(*step); mode == rsrc.ModePinned && len(fields) > 0 {
				pins = append(pins, store.HeldPin{Resource: step.GetResourceName(), Fields: fields})
			}

			return nil
		})
	}

	return pins
}
