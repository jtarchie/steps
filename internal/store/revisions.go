package store

import (
	"context"
	"time"
)

// Revisions is the configuration a run was executed under, interned once by its hash, and which of them a daemon currently serves.
type Revisions interface {
	// RecordRevision interns a configuration with the include contents it folded in; the same sha twice is one row.
	RecordRevision(ctx context.Context, sha, source string, includes map[string]string) error
	FindRevision(ctx context.Context, sha string) (Revision, bool, error)
	// SetCurrentRevision names the recorded revision a `steps pipeline set` made current and, in the same write, records from as the pipeline's source path and by as its setter, so they cannot disagree; the current one is never reaped.
	SetCurrentRevision(ctx context.Context, sha, from, by string) error
	// CurrentRevision is what a daemon serves for this pipeline at startup; false for a pipeline that only ever ran by hand.
	CurrentRevision(ctx context.Context) (Revision, bool, error)
	// Provenance is who set the current configuration and when, and who last renamed the pipeline.
	Provenance(ctx context.Context) (Provenance, error)
}

// Revision is one recorded configuration: the substituted source a run was started from, the includes it carried, and the hash that identifies both.
type Revision struct {
	SHA      string
	Source   string
	Includes map[string]string
}

// Provenance is who made a pipeline what it is now. An actor is its stored form (actor.Actor.String), and "" is the empty actor of an open-access daemon.
type Provenance struct {
	SetBy string
	// SetByKnown is false for a pipeline set before setters were recorded: unknown, which "" must never stand in for.
	SetByKnown bool
	SetAt      time.Time
	RenamedBy  string
	// RenamedAt, not RenamedBy, says whether a rename was recorded, since an open-access renamer is "".
	RenamedAt time.Time
}
