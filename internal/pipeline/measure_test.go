package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/venue"
)

type measured struct {
	stepID   int64
	measures map[string]events.Measure
}

// measuringTracer records what is measured and draws nothing.
type measuringTracer struct {
	mu   sync.Mutex
	seen []measured
}

func (m *measuringTracer) StartRun(ctx context.Context, _, _ string) context.Context { return ctx }
func (m *measuringTracer) EndRun(context.Context, string, string, string)            {}
func (m *measuringTracer) StartCheck(ctx context.Context, _ events.Check) (context.Context, func(error, string)) {
	return ctx, func(error, string) {}
}
func (m *measuringTracer) Event(context.Context, events.Event) {}
func (m *measuringTracer) Scope(ctx context.Context, _ string, _ int64) context.Context {
	return ctx
}
func (m *measuringTracer) Traceparent(context.Context) string { return "" }
func (m *measuringTracer) Carry(context.Context) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context { return ctx }
}
func (m *measuringTracer) ChildUsage(context.Context, *os.ProcessState) {}
func (m *measuringTracer) CheckPolled(context.Context, bool)            {}
func (m *measuringTracer) Span(ctx context.Context, _ string) (context.Context, func(error)) {
	return ctx, func(error) {}
}

func (m *measuringTracer) Measure(_ context.Context, _ string, stepID int64, measures ...events.Measure) {
	byKey := map[string]events.Measure{}
	for _, measure := range measures {
		byKey[measure.Key] = measure
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.seen = append(m.seen, measured{stepID: stepID, measures: byKey})
}

func (m *measuringTracer) with(key string) []measured {
	m.mu.Lock()
	defer m.mu.Unlock()

	var found []measured

	for _, seen := range m.seen {
		if _, ok := seen.measures[key]; ok {
			found = append(found, seen)
		}
	}

	return found
}

// Not parallel: the tracer is process-wide.
func installMeasuringTracer(t *testing.T) *measuringTracer {
	t.Helper()

	tracer := &measuringTracer{}
	previous := events.SetTracer(tracer)
	t.Cleanup(func() { events.SetTracer(previous) })

	return tracer
}

// A concurrent matrix's cell time is summed across goroutines, onto the matrix's own step rather than a cell's.
func TestAConcurrentMatrixMeasuresItsCellTime(t *testing.T) {
	m := newMatrixFixture(t)
	path := filepath.Join(m.dir, "fixture.yml")

	err := os.WriteFile(path, []byte(`
jobs:
- name: build
  plan:
  - across:
    - var: shard
      values: [a, b, c, d]
    max_in_flight: 2
    task: unit
    run: sleep 0.1
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}

	tracer := installMeasuringTracer(t)

	var (
		mu     sync.Mutex
		parent = map[int64]bool{}
	)

	bus := events.New(func(e events.Event) {
		if e.Type == events.TypeStepStarted && e.StepKind == "task" {
			mu.Lock()
			parent[e.ParentStepID] = true
			mu.Unlock()
		}
	})

	err = RunJob(events.WithBus(context.Background(), bus), cfg, &cfg.Jobs[0], m.inner, Run{Provider: m.provider})

	bus.Close()

	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	assertMatrixMeasured(t, tracer, parent)
}

// assertMatrixMeasured holds the one matrix measured to four cells two at a time, on the step its cells hang under.
func assertMatrixMeasured(t *testing.T, tracer *measuringTracer, parent map[int64]bool) {
	t.Helper()

	found := tracer.with("steps.across.cells")
	if len(found) != 1 {
		t.Fatalf("measured %d matrices, want 1", len(found))
	}

	matrix := found[0]

	if len(parent) != 1 || !parent[matrix.stepID] || matrix.stepID == 0 {
		t.Errorf("measured step %d, want the matrix its cells hang under (%v)", matrix.stepID, parent)
	}

	if got := matrix.measures["steps.across.cells"].Int; got != 4 {
		t.Errorf("cells = %d, want 4", got)
	}

	if got := matrix.measures["steps.across.max_in_flight"].Int; got != 2 {
		t.Errorf("max_in_flight = %d, want 2", got)
	}

	if got := matrix.measures["steps.across.cell_time_s"]; !got.IsFloat || got.Float < 0.4 {
		t.Errorf("cell_time_s = %+v, want at least the 0.4s the cells slept", got)
	}
}

// The bytes are measured whether or not a store records them, and a volume nothing weighed is left off rather than called zero.
func TestAPlacementIsMeasuredOnItsStep(t *testing.T) {
	tracer := installMeasuringTracer(t)

	weighed := int64(4096)

	for _, placement := range []venue.Placement{
		{Tag: "box", BytesSent: 10, BytesReceived: 20},
		{Tag: "box", BytesSent: 30, BytesReceived: 40, VolumeBytes: &weighed},
	} {
		ctx, sink := withPlacementSink(events.WithStepID(events.WithRunID(t.Context(), "run-1"), 7))
		sink.note(placement)

		recordPlacement(ctx, stepRunner{jobName: "build"}, sink, 0, placedStep{name: "work"})
	}

	found := tracer.with("steps.worker.bytes_sent")
	if len(found) != 2 {
		t.Fatalf("measured %d placements, want 2", len(found))
	}

	unweighed, weighedOne := found[0], found[1]

	if unweighed.stepID != 7 || unweighed.measures["steps.worker.bytes_sent"].Int != 10 || unweighed.measures["steps.worker.bytes_received"].Int != 20 {
		t.Errorf("first placement measured %+v on step %d, want 10 sent and 20 received on step 7", unweighed.measures, unweighed.stepID)
	}

	if _, ok := unweighed.measures["steps.worker.volume_bytes"]; ok {
		t.Error("volumes nothing weighed were measured")
	}

	if got := weighedOne.measures["steps.worker.volume_bytes"].Int; got != weighed {
		t.Errorf("volume_bytes = %d, want %d", got, weighed)
	}

	if got := weighedOne.measures["steps.worker.bytes_received"].Int; got != 40 {
		t.Errorf("bytes_received = %d, want 40", got)
	}
}
