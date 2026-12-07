package scheduler

import (
	"sync"
	"sync/atomic"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/pipeline"
	"github.com/jtarchie/steps/internal/store"
)

// Pipeline is one held pipeline as the drain sees it: its name, its store handle, the bus its runs publish on, and the configuration being served. Two held pipelines may share a state FILE (see --db), but never a store handle: each one is scoped to its own pipeline row, which is what keeps their histories and caches apart.
type Pipeline struct {
	// Slug is the name `steps pipeline set` was given: the route, the store's pipelines.name and the Config's name are ONE identity, not three kept in agreement.
	Slug string
	// cfg is swapped by a `steps pipeline set` while handlers, the drain and the poller read it, so a plain field would be a data race rather than a stale read.
	cfg   atomic.Pointer[config.Config]
	Store store.Store
	// Bus carries live run events for runs this process itself executes.
	// Runs started by a separate `steps run` land in the store but not on
	// this bus, which is why every live view falls back to replaying the
	// stored events rather than assuming the bus saw everything.
	Bus *events.Bus
	// Inputs is a one-off's uploads, set before its drain starts and never after.
	Inputs map[string]pipeline.Upload
	// Passed, when set, is told the job a build of this pipeline went green for, which is when a job gated on it by passed: can first run. Built by the caller (trigger.Requests), so the release stays the poller's.
	Passed func(job string)
	// claimMu lets one worker at a time ask the queue for a row. ClaimNextJob checks for pending rows on the read pool and only then goes to the file's one writer, so without this every worker passes that check while any row is pending and queues a claim that finds nothing — ahead of the winners' own writes.
	claimMu sync.Mutex
	// wake is how the runner's queue watch tells a parked worker its pipeline has a pending row. One token: the worker that claims passes it on, so as many wake as there are rows to take.
	wake chan struct{}
}

// NewPipeline is a constructor rather than a struct literal because a literal would leave cfg nil for whatever reads it before the caller filled it in.
func NewPipeline(slug string, cfg *config.Config, st store.Store, bus *events.Bus) *Pipeline {
	held := &Pipeline{Slug: slug, Store: st, Bus: bus, wake: make(chan struct{}, 1)}
	held.cfg.Store(cfg)

	return held
}

// nudge wakes one parked worker, or leaves the token for the next to park.
func (p *Pipeline) nudge() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// finished tells Passed about a build that went green.
func (p *Pipeline) finished(job string, runErr error) {
	if runErr == nil && p.Passed != nil {
		p.Passed(job)
	}
}

// Config is the configuration being served right now.
//
// Every reader goes through here rather than holding the pointer across a
// swap: a job started before a reload must run the plan it was queued
// against, which it does by taking this once, while the NEXT job takes the
// new one.
func (p *Pipeline) Config() *config.Config { return p.cfg.Load() }

// SetConfig swaps in a configuration a `steps pipeline set` just applied.
func (p *Pipeline) SetConfig(cfg *config.Config) { p.cfg.Store(cfg) }
