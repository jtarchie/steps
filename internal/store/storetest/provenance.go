package storetest

// Who set a pipeline and who renamed it (steps#326).

import (
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// TestASetSaysWhoSetIt: the setter and the time travel with the set, and a later set replaces both.
func (s suite) TestASetSaysWhoSetIt(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	before, err := st.Provenance(ctx)
	if err != nil {
		t.Fatalf("Provenance: %v", err)
	}

	if before.SetByKnown || !before.SetAt.IsZero() {
		t.Errorf("a pipeline nobody set reads as set: %+v", before)
	}

	start := time.Now().Add(-time.Second)

	must(t, "RecordRevision", st.RecordRevision(ctx, "sha-one", pipelineSource(1), nil))
	must(t, "SetCurrentRevision", st.SetCurrentRevision(ctx, "sha-one", "/src/app/pipeline.yml", "local:alex"))

	got := provenanceOf(t, st)
	if !got.SetByKnown || got.SetBy != "local:alex" || got.SetAt.Before(start) {
		t.Errorf("after alex's set Provenance = %+v, want local:alex, now", got)
	}

	must(t, "RecordRevision", st.RecordRevision(ctx, "sha-two", pipelineSource(2), nil))
	must(t, "SetCurrentRevision", st.SetCurrentRevision(ctx, "sha-two", "/src/app/pipeline.yml", "local:sam"))

	if got := provenanceOf(t, st); got.SetBy != "local:sam" {
		t.Errorf("after sam's set the setter is %q, want local:sam", got.SetBy)
	}
}

// TestAnOpenAccessSetterIsKnownAndEmpty: the empty actor is a recorded answer, distinct from a setter nobody recorded.
func (s suite) TestAnOpenAccessSetterIsKnownAndEmpty(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	must(t, "RecordRevision", st.RecordRevision(ctx, "sha-one", pipelineSource(1), nil))
	must(t, "SetCurrentRevision", st.SetCurrentRevision(ctx, "sha-one", "/src/app/pipeline.yml", ""))

	if got := provenanceOf(t, st); !got.SetByKnown || got.SetBy != "" {
		t.Errorf("an open-access set reads as %+v, want a known empty setter", got)
	}
}

// TestARenameKeepsTheSetter: the renamer is recorded beside the setter, never over it, and a Rename alone (which is also how a refused rename is undone) records nothing.
func (s suite) TestARenameKeepsTheSetter(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	must(t, "RecordRevision", st.RecordRevision(ctx, "sha-one", pipelineSource(1), nil))
	must(t, "SetCurrentRevision", st.SetCurrentRevision(ctx, "sha-one", "/src/app/pipeline.yml", "local:alex"))
	must(t, "Rename", st.Rename(ctx, "moved"))

	if got := provenanceOf(t, st); !got.RenamedAt.IsZero() || got.RenamedBy != "" {
		t.Errorf("a bare Rename recorded a renamer: %+v", got)
	}

	must(t, "RecordRename", st.RecordRename(ctx, "local:sam"))

	got := provenanceOf(t, st)
	if got.SetBy != "local:alex" || got.RenamedBy != "local:sam" || got.RenamedAt.IsZero() {
		t.Errorf("after sam renamed alex's pipeline Provenance = %+v", got)
	}

	rows, err := st.Reader().Pipelines(ctx)
	must(t, "Pipelines", err)

	for _, row := range rows {
		if row.Name == "moved" {
			if row.Provenance != got {
				t.Errorf("the reader lists %+v, want what the handle reads: %+v", row.Provenance, got)
			}

			return
		}
	}

	t.Errorf("the reader does not list the renamed pipeline: %+v", rows)
}

func provenanceOf(t *testing.T, st store.Store) store.Provenance {
	t.Helper()

	got, err := st.Provenance(ctxFor(t))
	if err != nil {
		t.Fatalf("Provenance: %v", err)
	}

	return got
}
