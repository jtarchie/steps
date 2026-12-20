package events

import (
	"context"
	"testing"
)

type measureTracer struct {
	Tracer

	runID    string
	stepID   int64
	measures []Measure
}

func (m *measureTracer) Measure(_ context.Context, runID string, stepID int64, measures ...Measure) {
	m.runID, m.stepID, m.measures = runID, stepID, measures
}

// Not parallel: the tracer is process-wide.
func TestMeasureStepNamesTheStepItsContextCarries(t *testing.T) {
	ctx := WithStepID(WithRunID(t.Context(), "r1"), 7)
	MeasureStep(ctx, IntMeasure("k", 1))

	tracer := &measureTracer{}
	previous := SetTracer(tracer)
	t.Cleanup(func() { SetTracer(previous) })

	MeasureStep(ctx, IntMeasure("a", 3), FloatMeasure("b", 0.5))

	if tracer.runID != "r1" || tracer.stepID != 7 {
		t.Errorf("measured run %q step %d, want r1 step 7", tracer.runID, tracer.stepID)
	}

	want := []Measure{{Key: "a", Int: 3}, {Key: "b", Float: 0.5, IsFloat: true}}
	if len(tracer.measures) != 2 || tracer.measures[0] != want[0] || tracer.measures[1] != want[1] {
		t.Errorf("measures = %+v, want %+v", tracer.measures, want)
	}
}
