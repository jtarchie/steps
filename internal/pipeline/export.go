package pipeline

import (
	"context"
	"sync"
	"time"

	"github.com/jtarchie/steps/internal/agent"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/venue"
)

// The export server is agent's — it is built from the same tools an agent step runs — and reaches the daemon through here, the one package between them that both may import.
type (
	// ExportServer is one MCP export, served.
	ExportServer = agent.ExportServer
	// ExportHooks are what the mounting server decides about each call.
	ExportHooks = agent.ExportHooks
	// ExportWho is the person a call is made as, as the rules checking it see them.
	ExportWho = agent.ExportWho
	// OperatorToolHooks are a daemon's hooks around every agent tool call.
	OperatorToolHooks = agent.OperatorToolHooks
)

var (
	// WithExportWho carries who is calling to the rules checking the call.
	WithExportWho = agent.WithExportWho //nolint:gochecknoglobals // a re-export, not state
	// WithOperatorToolHooks carries a daemon's hooks to every agent built under the context.
	WithOperatorToolHooks = agent.WithOperatorToolHooks //nolint:gochecknoglobals // a re-export, not state
	// ErrRateLimited is a call past an export's rate:.
	ErrRateLimited = agent.ErrRateLimited //nolint:gochecknoglobals // a re-export, not state
)

// exportImageCheckEvery is how stale the digest an export's call runs may be: Concourse's default interval between checks of a resource type, and what keeps a registry request off every call.
const exportImageCheckEvery = time.Minute

// exportPins are the digests an export's image: tags named when last checked. A call belongs to no run, so the check is the call's own, at most one per tag per every (steps#404).
type exportPins struct {
	cfg   *config.Config
	st    store.Versions
	every time.Duration
	now   func() time.Time

	mu      sync.Mutex
	checked map[string]exportPin
}

type exportPin struct {
	at        time.Time
	reference string
}

// pinned is what image runs as now. Held across the check, so calls arriving together make one registry request, not one each.
func (p *exportPins) pinned(ctx context.Context, image string) string {
	use, ok := p.cfg.ExportImageUse(image)
	if !ok {
		return image
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if pin, held := p.checked[image]; held && p.now().Sub(pin.at) < p.every {
		return pin.reference
	}

	reference := image

	if found := tagImagesFrom(checkImageUses(ctx, p.cfg, p.st, []config.ImageUse{use}, shellDaemon{}, true))[use.Resource]; found.err == nil && found.reference != "" {
		reference = found.reference
	}

	p.checked[image] = exportPin{at: p.now(), reference: reference}

	return reference
}

// NewExportServer builds and serves an export, its image: calls through the venue so they run on volumes like every other container step, in the digest each tag names.
func NewExportServer(ctx context.Context, cfg *config.Config, st store.Versions, export config.MCPExport, hooks ExportHooks) (*ExportServer, error) {
	pins := &exportPins{cfg: cfg, st: st, every: exportImageCheckEvery, now: time.Now, checked: map[string]exportPin{}}

	hooks.Runner = func(ctx context.Context, spec shell.RunnerSpec) (shell.Runner, error) {
		spec.Image = pins.pinned(ctx, spec.Image)

		return newRunner(venue.Worker{}, spec)
	}

	cfg = PinServerImages(ctx, cfg, st, cfg.ExportServers(export)...)

	return agent.NewExportServer(ctx, cfg, export, hooks) //nolint:wrapcheck // the export names itself
}
