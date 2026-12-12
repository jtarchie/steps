package telemetry

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/jtarchie/steps/internal/events"
)

// activeSteps is steps.step.active summed over the points whose attributes include want, -1 when none does.
func activeSteps(t *testing.T, reader *sdkmetric.ManualReader, want map[string]string) int64 {
	t.Helper()

	total := int64(-1)

	for _, m := range collected(t, reader) {
		if m.Name != "steps.step.active" {
			continue
		}

		sum, ok := m.Data.(metricdata.Sum[int64])
		if !ok {
			t.Fatalf("steps.step.active is %T, want a Sum[int64]", m.Data)
		}

		for _, point := range sum.DataPoints {
			matched := true

			for key, value := range want {
				got, _ := point.Attributes.Value(attribute.Key(key))
				matched = matched && got.AsString() == value
			}

			if matched {
				total = max(total, 0) + point.Value
			}
		}
	}

	return total
}

func startedStep(ctx context.Context, tracer *runTracer, id int64, name, worker string) {
	tracer.Event(ctx, events.Event{Type: events.TypeStepStarted, RunID: "r1", StepID: id, StepKind: "task", StepName: name, Worker: worker, At: time.Now()})
}

func runningPipeline(tracer *runTracer) context.Context {
	return tracer.StartRun(events.WithLogAttrs(events.WithRunID(context.Background(), "r1"), "pipeline", "ci"), "r1", "build")
}

// A step counts as running from its start, by pipeline, job, step and worker, and stops counting when it finishes: the gate step that ran 27 minutes with no span was visible only this way.
func TestARunningStepIsCountedUntilItFinishes(t *testing.T) {
	t.Parallel()

	tracer, _, reader := meteredTracer(t)
	ctx := runningPipeline(tracer)

	startedStep(ctx, tracer, 1, "gate", "popos (docker+ssh://jt@popos)")

	where := map[string]string{"steps.pipeline": "ci", "cicd.pipeline.name": "build", "cicd.pipeline.task.name": "gate", "steps.worker": "popos (docker+ssh://jt@popos)"}
	if got := activeSteps(t, reader, where); got != 1 {
		t.Fatalf("active steps for the gate = %d, want 1", got)
	}

	tracer.Event(ctx, events.Event{Type: events.TypeStepFinished, RunID: "r1", StepID: 1, StepKind: "task", StepName: "gate", Status: events.StatusSucceeded, Worker: "popos (docker+ssh://jt@popos)", At: time.Now()})

	if got := activeSteps(t, reader, where); got != 0 {
		t.Errorf("active steps after the gate finished = %d, want 0", got)
	}
}

// A run cut off (cancelled, aborted) ends its open steps through EndRun, which must uncount them too.
func TestACancelledRunsStepsStopCounting(t *testing.T) {
	t.Parallel()

	tracer, _, reader := meteredTracer(t)
	ctx := runningPipeline(tracer)

	startedStep(ctx, tracer, 1, "gate", "")
	startedStep(ctx, tracer, 2, "lint", "")
	tracer.EndRun(ctx, "r1", events.StatusAborted, "")

	if got := activeSteps(t, reader, nil); got != 0 {
		t.Errorf("active steps after the run was cancelled = %d, want 0", got)
	}
}

// A daemon shutting down mid-run exports one last time: the count it sends must be zero, or a backend shows the step running forever.
func TestAShutdownStopsCountingWhatWasStillRunning(t *testing.T) {
	t.Parallel()

	tracer, _, reader := meteredTracer(t)
	ctx := runningPipeline(tracer)

	startedStep(ctx, tracer, 1, "gate", "")
	tracer.Drain(context.Background())

	if got := activeSteps(t, reader, nil); got != 0 {
		t.Errorf("active steps after a drain = %d, want 0", got)
	}

	if got := activeRuns(t, reader); got != 0 {
		t.Errorf("active runs after a drain = %d, want 0", got)
	}

	// The run ending after the drain must not count it below zero.
	tracer.EndRun(ctx, "r1", events.StatusAborted, "")

	if got := activeSteps(t, reader, nil); got != 0 {
		t.Errorf("active steps after a drain and the run's end = %d, want 0", got)
	}
}

// A chain skip publishes only its skip, so it was never counted and must not be uncounted.
func TestASkipWithNoStartIsNeverUncounted(t *testing.T) {
	t.Parallel()

	tracer, _, reader := meteredTracer(t)
	ctx := runningPipeline(tracer)

	startedStep(ctx, tracer, 1, "gate", "")
	tracer.Event(ctx, events.Event{Type: events.TypeStepSkipped, RunID: "r1", StepID: 2, StepKind: "task", StepName: "cached", Status: events.StatusSkipped, At: time.Now()})

	if got := activeSteps(t, reader, nil); got != 1 {
		t.Errorf("active steps = %d, want the gate still counted alone", got)
	}
}

// A failed step's span says why in error.type, as the event classed it.
func TestAFailedStepSpanCarriesItsErrorType(t *testing.T) {
	t.Parallel()

	tracer, exporter, _ := meteredTracer(t)
	ctx := runningPipeline(tracer)

	startedStep(ctx, tracer, 1, "gate", "")
	tracer.Event(ctx, events.Event{Type: events.TypeStepFinished, RunID: "r1", StepID: 1, StepKind: "task", StepName: "gate", Status: events.StatusErrored, ErrorType: "worker_unreachable", At: time.Now()})

	if got := attr(spanNamed(t, exporter, "task gate"), "error.type"); got != "worker_unreachable" {
		t.Errorf("error.type = %q, want worker_unreachable", got)
	}
}

// A check's span names the worker it was placed on and its class; its duration is recorded failed or not, by pipeline, type, worker and class, never by resource name.
func TestACheckIsTimedAndClassedWherePlaced(t *testing.T) {
	t.Parallel()

	tracer, exporter, reader := meteredTracer(t)

	ctx := events.WithLogAttrs(context.Background(), "pipeline", "ci", "resource", "repo")
	_, end := tracer.StartCheck(ctx, events.Check{Resource: "repo", Type: "git", Worker: "popos (docker+ssh://jt@popos)"})
	end(errors.New("unreachable worker"), "worker_unreachable")

	check := spanNamed(t, exporter, "CHECK repo")
	if attr(check, "steps.worker") != "popos (docker+ssh://jt@popos)" || attr(check, "error.type") != "worker_unreachable" {
		t.Errorf("check attributes = %v, want its worker and error.type", check.Attributes())
	}

	point := checkDurationPoint(t, reader)
	for key, want := range map[string]string{"steps.pipeline": "ci", "steps.resource.type": "git", "steps.worker": "popos (docker+ssh://jt@popos)", "error.type": "worker_unreachable"} {
		if got, _ := point.Attributes.Value(attribute.Key(key)); got.AsString() != want {
			t.Errorf("steps.check.duration %s = %q, want %q", key, got.AsString(), want)
		}
	}

	for _, kv := range point.Attributes.ToSlice() {
		if strings.Contains(string(kv.Key), "resource") && kv.Key != "steps.resource.type" {
			t.Errorf("steps.check.duration carries %s, a per-resource attribute", kv.Key)
		}
	}
}

// checkDurationPoint is steps.check.duration's one point, failing the test when there is not exactly one.
func checkDurationPoint(t *testing.T, reader *sdkmetric.ManualReader) metricdata.HistogramDataPoint[float64] {
	t.Helper()

	for _, m := range collected(t, reader) {
		histogram, ok := m.Data.(metricdata.Histogram[float64])
		if m.Name == "steps.check.duration" && ok && len(histogram.DataPoints) == 1 {
			return histogram.DataPoints[0]
		}
	}

	t.Fatal("a failed check recorded no single steps.check.duration point")

	return metricdata.HistogramDataPoint[float64]{}
}

// The flush a command runs on its way out drains the recorder before the final export, so a daemon stopped mid-step leaves nothing counted.
func TestStartsFlushDrainsWhatIsStillRunning(t *testing.T) {
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_METRIC_EXPORT_TIMEOUT", "1")

	flush, err := Start(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}

	installed := events.SetTracer(nil)
	events.SetTracer(installed)

	recorder, ok := installed.(*runTracer)
	if !ok {
		t.Fatalf("Start installed %T, want the run tracer", installed)
	}

	ctx := runningPipeline(recorder)
	startedStep(ctx, recorder, 1, "gate", "")

	flush(context.Background())

	recorder.mu.Lock()
	defer recorder.mu.Unlock()

	if len(recorder.active) != 0 || len(recorder.runs) != 0 {
		t.Errorf("after the flush %d steps and %d runs are still counted, want none", len(recorder.active), len(recorder.runs))
	}
}
