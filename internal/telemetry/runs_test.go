package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/codes"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/jtarchie/steps/internal/events"
)

func recordRun(t *testing.T, published ...events.Event) map[string]sdktrace.ReadOnlySpan {
	t.Helper()

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	tracer, err := newRunTracer(provider.Tracer("test"), metricnoop.NewMeterProvider().Meter("test"))
	if err != nil {
		t.Fatal(err)
	}

	at := time.Now()
	ctx := events.WithRunID(context.Background(), "r1")

	for i, event := range published {
		event.RunID = "r1"
		event.At = at.Add(time.Duration(i) * time.Millisecond)

		switch event.Type {
		case events.TypeJobStarted:
			ctx = tracer.StartRun(ctx, event.RunID, event.Job)
		case events.TypeJobFinished:
			tracer.EndRun(ctx, event.RunID, event.Status, event.Text)
		default:
			tracer.Event(ctx, event)
		}
	}

	spans := map[string]sdktrace.ReadOnlySpan{}
	for _, stub := range exporter.GetSpans().Snapshots() {
		spans[stub.Name()] = stub
	}

	return spans
}

func attr(span sdktrace.ReadOnlySpan, key string) string {
	for _, kv := range span.Attributes() {
		if string(kv.Key) == key {
			return kv.Value.String()
		}
	}

	return ""
}

// A chain skip publishes only its skip, so its span is drawn whole from that one event, under the run.
func TestAChainSkipIsASpanOfItsOwn(t *testing.T) {
	spans := recordRun(t,
		events.Event{Type: events.TypeJobStarted, Job: "build"},
		events.Event{Type: events.TypeStepSkipped, StepID: 1, StepKind: "task", StepName: "unchanged", Status: "skipped", Text: "replayed from cache"},
		events.Event{Type: events.TypeJobFinished, Job: "build", Status: "succeeded"},
	)

	skipped, ok := spans["task unchanged"]
	if !ok {
		t.Fatalf("no span for the skipped step among %v", spans)
	}

	if skipped.Parent().SpanID() != spans["RUN build"].SpanContext().SpanID() {
		t.Error("the skipped step is not under the run")
	}

	if attr(skipped, "cicd.pipeline.task.run.result") != "skip" || attr(skipped, "steps.skip.reason") != "replayed from cache" {
		t.Errorf("the skip does not say so: %v", skipped.Attributes())
	}
}

// A get's build hangs where the get does, even inside a container and after a cached get's skip closed it, while the get's hook stays under the get (#400).
func TestAGetsBuildHangsBesideTheGet(t *testing.T) {
	spans := recordRun(t,
		events.Event{Type: events.TypeJobStarted, Job: "build"},
		events.Event{Type: events.TypeStepStarted, StepID: 1, StepKind: "do"},
		events.Event{Type: events.TypeStepStarted, StepID: 2, ParentStepID: 1, StepKind: "get", StepName: "repo"},
		events.Event{Type: events.TypeStepStarted, StepID: 3, ParentStepID: 2, StepKind: events.KindHook, StepName: "ensure"},
		events.Event{Type: events.TypeStepFinished, StepID: 3, ParentStepID: 2, StepKind: events.KindHook, StepName: "ensure", Status: "succeeded"},
		events.Event{Type: events.TypeStepStarted, StepID: 4, ParentStepID: 2, StepKind: "task", StepName: "test"},
		events.Event{Type: events.TypeStepFinished, StepID: 4, ParentStepID: 2, StepKind: "task", StepName: "test", Status: "succeeded"},
		events.Event{Type: events.TypeStepFinished, StepID: 2, ParentStepID: 1, StepKind: "get", StepName: "repo", Status: "succeeded"},
		events.Event{Type: events.TypeStepSkipped, StepID: 5, ParentStepID: 1, StepKind: "get", StepName: "cached", Status: "skipped"},
		events.Event{Type: events.TypeStepSkipped, StepID: 6, ParentStepID: 5, StepKind: "task", StepName: "replayed", Status: "skipped"},
		events.Event{Type: events.TypeStepFinished, StepID: 1, StepKind: "do", Status: "succeeded"},
		events.Event{Type: events.TypeJobFinished, Job: "build", Status: "succeeded"},
	)

	under := func(child, parent string) {
		t.Helper()

		if spans[child].Parent().SpanID() != spans[parent].SpanContext().SpanID() {
			t.Errorf("%s is not under %s", child, parent)
		}
	}

	under("get repo", "do")
	under("hook ensure", "get repo")
	under("task test", "do")
	under("get cached", "do")
	under("task replayed", "do")
}

// The daemon's tracer lives for every run it ever starts, so a run's gets go with it.
func TestARunsGetsEndWithIt(t *testing.T) {
	tracer, _, _ := meteredTracer(t)
	ctx := tracer.StartRun(context.Background(), "r1", "build")

	tracer.Event(ctx, events.Event{Type: events.TypeStepSkipped, RunID: "r1", StepID: 1, StepKind: "get", Status: "skipped"})
	tracer.Event(ctx, events.Event{Type: events.TypeStepStarted, RunID: "r1", StepID: 2, StepKind: "get"})
	tracer.Event(ctx, events.Event{Type: events.TypeStepFetched, RunID: "r1", StepID: 2, StepKind: "get", Status: "succeeded"})
	tracer.EndRun(ctx, "r1", "aborted", "")

	if len(tracer.gets) != 0 || len(tracer.fetched) != 0 {
		t.Errorf("gets held after the run ended: %v, %v", tracer.gets, tracer.fetched)
	}
}

// A get's span is its fetch (#400): its build's later failure, carried by the get's step_finished, is neither a second span nor the get's outcome.
func TestAGetEndsWithItsFetch(t *testing.T) {
	t.Parallel()

	tracer, exporter, reader := meteredTracer(t)
	ctx := tracer.StartRun(context.Background(), "r1", "build")

	get := events.Event{RunID: "r1", StepID: 1, StepKind: "get", StepName: "repo"}
	for _, event := range []events.Event{
		{Type: events.TypeStepStarted},
		{Type: events.TypeStepFetched, Status: "succeeded", DurationMS: 5},
		{Type: events.TypeStepFinished, Status: "failed", Text: "task last failed", DurationMS: 900},
	} {
		event.RunID, event.StepID, event.StepKind, event.StepName = get.RunID, get.StepID, get.StepKind, get.StepName
		tracer.Event(ctx, event)
	}

	tracer.EndRun(ctx, "r1", "failed", "")

	gets := len(slices.DeleteFunc(exporter.GetSpans().Snapshots(), func(s sdktrace.ReadOnlySpan) bool { return s.Name() != "get repo" }))
	span := spanNamed(t, exporter, "get repo")
	if gets != 1 || span.Status().Code == codes.Error || attr(span, "cicd.pipeline.task.run.result") != "success" {
		t.Errorf("%d get spans, the get's ending %v (%s), want one, the fetch's success", gets, span.Status(), attr(span, "cicd.pipeline.task.run.result"))
	}

	if measured := stepDurations(t, reader); len(measured) != 1 || measured["success"] != 1 {
		t.Errorf("the get measured %v, want one success", measured)
	}
}

// stepDurations counts steps.step.duration's points by result.
func stepDurations(t *testing.T, reader *sdkmetric.ManualReader) map[string]uint64 {
	t.Helper()

	measured := map[string]uint64{}

	for _, m := range collected(t, reader) {
		histogram, ok := m.Data.(metricdata.Histogram[float64])
		if m.Name != "steps.step.duration" || !ok {
			continue
		}

		for _, point := range histogram.DataPoints {
			result, _ := point.Attributes.Value("cicd.pipeline.task.run.result")
			measured[result.AsString()] += point.Count
		}
	}

	return measured
}

// A note's text is data, never the event's name: a backend groups by name, and a version or a PR title in it is a new name per run.
func TestANoteIsAnEventWithAFixedName(t *testing.T) {
	spans := recordRun(t,
		events.Event{Type: events.TypeJobStarted, Job: "build"},
		events.Event{Type: events.TypeStepStarted, StepID: 1, StepKind: "get", StepName: "ticket"},
		events.Event{Type: events.TypeStepNote, StepID: 1, Name: events.NoteFact, Detail: "url", Text: "https://x/1"},
		events.Event{Type: events.TypeStepNote, StepID: 1, Status: "info", Text: "get: ticket (version: 7)"},
		events.Event{Type: events.TypeStepFinished, StepID: 1, StepKind: "get", StepName: "ticket", Status: "succeeded"},
		events.Event{Type: events.TypeJobFinished, Job: "build", Status: "succeeded"},
	)

	got := spans["get ticket"].Events()
	if len(got) != 2 || got[0].Name != "steps.note" || got[1].Name != "steps.note" {
		t.Fatalf("span events = %v, want two named steps.note", got)
	}

	if said(got[0], "steps.note.fact") != "url" || said(got[0], "steps.note.text") != "https://x/1" {
		t.Errorf("the fact's event = %v, want its name and value apart", got[0].Attributes)
	}

	if said(got[1], "steps.note.text") != "get: ticket (version: 7)" || said(got[1], "steps.note.level") != "info" || said(got[1], "steps.note.fact") != "" {
		t.Errorf("the note's event = %v, want its text and level and no fact", got[1].Attributes)
	}
}

func said(event sdktrace.Event, key string) string {
	for _, kv := range event.Attributes {
		if string(kv.Key) == key {
			return kv.Value.String()
		}
	}

	return ""
}

// A failed command's error quotes its script, and the status message is copied onto every span above the step.
func TestAFailedSpansMessageIsBounded(t *testing.T) {
	long := "x" + strings.Repeat("é", 20_000)

	spans := recordRun(t,
		events.Event{Type: events.TypeJobStarted, Job: "build"},
		events.Event{Type: events.TypeStepStarted, StepID: 1, StepKind: "task", StepName: "big"},
		events.Event{Type: events.TypeStepFinished, StepID: 1, StepKind: "task", StepName: "big", Status: "failed", Text: long},
		events.Event{Type: events.TypeJobFinished, Job: "build", Status: "failed", Text: "short"},
	)

	got := spans["task big"].Status().Description
	if len(got) > statusLimit+100 || !strings.HasPrefix(got, "xéé") || !strings.Contains(got, "truncated") || !utf8.ValidString(got) {
		t.Errorf("status message is %d bytes (%.40q…), want it cut to about %d, valid, and saying so", len(got), got, statusLimit)
	}

	if got := spans["RUN build"].Status().Description; got != "short" {
		t.Errorf("a short message became %q", got)
	}
}

// A step its job cut off still ends, under the job's verdict, rather than leaking an open span.
func TestAStepOpenWhenItsJobEndsIsEnded(t *testing.T) {
	spans := recordRun(t,
		events.Event{Type: events.TypeJobStarted, Job: "build"},
		events.Event{Type: events.TypeStepStarted, StepID: 1, StepKind: "task", StepName: "wedged"},
		events.Event{Type: events.TypeJobFinished, Job: "build", Status: "aborted"},
	)

	if _, ok := spans["task wedged"]; !ok {
		t.Fatal("the cut-off step's span never ended")
	}

	if got := attr(spans["RUN build"], "cicd.pipeline.result"); got != "cancellation" {
		t.Errorf("an aborted run's result = %q, want cancellation", got)
	}
}

func TestResultOfMapsEveryFinishStatus(t *testing.T) {
	for _, status := range []string{events.StatusSucceeded, events.StatusFailed, events.StatusErrored, events.StatusAborted, events.StatusSkipped} {
		if got := resultOf(status); got == status {
			t.Errorf("resultOf(%q) fell through to the default; map it to a CI/CD result", status)
		}
	}
}

// A poll's check is a trace of its own: named by its resource alone, carrying the pipeline it was polled for, and an error when the check failed.
func TestACheckIsARootSpanNamedByItsResource(t *testing.T) {
	check := checked(t, errors.New("exit 3"))
	if check.Name() != "CHECK repo" || check.Parent().IsValid() {
		t.Fatalf("span = %q under %v, want a root named CHECK repo", check.Name(), check.Parent())
	}

	if attr(check, "steps.resource") != "repo" || attr(check, "steps.pipeline") != "ci" || len(check.Attributes()) != 2 {
		t.Errorf("attributes = %v, want the resource once and its pipeline", check.Attributes())
	}

	if check.Status().Code != codes.Error || check.Status().Description != "exit 3" {
		t.Errorf("status = %v, want the check's error", check.Status())
	}

	if got := checked(t, nil).Status().Code; got != codes.Unset {
		t.Errorf("a check that passed has status %v", got)
	}
}

// A phase under a check (#409: the ssh dial before its first engine call) is a span under the CHECK, carrying its error.
func TestAPhaseIsASpanUnderTheCheck(t *testing.T) {
	t.Parallel()

	tracer, exporter, _ := meteredTracer(t)

	ctx, endCheck := tracer.StartCheck(context.Background(), events.Check{Resource: "repo", Type: "git"})
	_, endDial := tracer.Span(ctx, "ssh connect")
	endDial(errors.New("refused"))
	endCheck(nil, "")

	check, dial := spanNamed(t, exporter, "CHECK repo"), spanNamed(t, exporter, "ssh connect")
	if dial.Parent().SpanID() != check.SpanContext().SpanID() || dial.SpanContext().TraceID() != check.SpanContext().TraceID() {
		t.Errorf("ssh connect is under %v, want the CHECK span %v", dial.Parent(), check.SpanContext())
	}

	if dial.Status().Code != codes.Error || dial.Status().Description != "refused" {
		t.Errorf("status = %v, want the phase's error", dial.Status())
	}
}

// checked is the one span a check of repo, polled for pipeline ci and ending on err, leaves behind.
func checked(t *testing.T, err error) sdktrace.ReadOnlySpan {
	t.Helper()

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	tracer, newErr := newRunTracer(provider.Tracer("test"), metricnoop.NewMeterProvider().Meter("test"))
	if newErr != nil {
		t.Fatal(newErr)
	}

	ctx, end := tracer.StartCheck(events.WithLogAttrs(context.Background(), slog.String("pipeline", "ci"), slog.String("resource", "repo")), events.Check{Resource: "repo"})
	if !trace.SpanContextFromContext(ctx).IsValid() {
		t.Fatal("work under the check has no span to sit under")
	}

	end(err, "")

	spans := exporter.GetSpans().Snapshots()
	if len(spans) != 1 {
		t.Fatalf("spans = %v, want one", spans)
	}

	return spans[0]
}

// A teardown runs on a context of its own, and an HTTP client takes its provider from its context's span: so the span carried across has to be the real one, which a traceparent string cannot rebuild.
func TestWorkUnderACarriedTraceIsUnderTheSpanItCameFrom(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	tracer, err := newRunTracer(provider.Tracer("test"), metricnoop.NewMeterProvider().Meter("test"))
	if err != nil {
		t.Fatal(err)
	}

	under, step := provider.Tracer("test").Start(context.Background(), "step")
	carry := tracer.Carry(under)
	step.End()

	later := carry(context.Background())

	_, teardown := trace.SpanFromContext(later).TracerProvider().Tracer("client").Start(later, "teardown")
	teardown.End()

	spans := exporter.GetSpans().Snapshots()
	if len(spans) != 2 || spans[1].Parent().SpanID() != spans[0].SpanContext().SpanID() {
		t.Fatalf("spans = %v, want the teardown exported under the step", spans)
	}
}

func measuringTracer(t *testing.T) (*runTracer, *tracetest.InMemoryExporter) {
	t.Helper()

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	tracer, err := newRunTracer(provider.Tracer("test"), metricnoop.NewMeterProvider().Meter("test"))
	if err != nil {
		t.Fatal(err)
	}

	return tracer, exporter
}

func TestAMeasureLandsOnItsOpenStep(t *testing.T) {
	t.Parallel()

	tracer, exporter := measuringTracer(t)
	ctx := tracer.StartRun(context.Background(), "r1", "build")
	tracer.Event(ctx, events.Event{Type: events.TypeStepStarted, RunID: "r1", StepID: 1, StepKind: "task", StepName: "work", At: time.Now()})

	tracer.Measure(ctx, "r1", 1, events.IntMeasure("steps.worker.bytes_sent", 42), events.FloatMeasure("steps.across.cell_time_s", 1.5))

	tracer.Event(ctx, events.Event{Type: events.TypeStepFinished, RunID: "r1", StepID: 1, StepKind: "task", StepName: "work", Status: events.StatusSucceeded, At: time.Now()})
	tracer.EndRun(ctx, "r1", events.StatusSucceeded, "")

	span := spanNamed(t, exporter, "task work")

	if got := attr(span, "steps.worker.bytes_sent"); got != "42" {
		t.Errorf("bytes_sent = %q, want 42", got)
	}

	if got := attr(span, "steps.across.cell_time_s"); got != "1.5" {
		t.Errorf("cell_time_s = %q, want 1.5", got)
	}

	for _, kv := range span.Attributes() {
		if kv.Key == "steps.worker.bytes_sent" && kv.Value.Type().String() != "INT64" {
			t.Errorf("bytes_sent is a %s, want an int", kv.Value.Type())
		}
	}
}

// A measure with nowhere open to go is dropped, and never opens an entry: one arriving after its run ended would be one nothing drains.
func TestAMeasureWithNoOpenStepIsDropped(t *testing.T) {
	t.Parallel()

	tracer, exporter := measuringTracer(t)
	ctx := tracer.StartRun(context.Background(), "r1", "build")
	tracer.Event(ctx, events.Event{Type: events.TypeStepStarted, RunID: "r1", StepID: 1, StepKind: "task", StepName: "work", At: time.Now()})

	tracer.Measure(ctx, "r1", 0, events.IntMeasure("steps.worker.bytes_sent", 1))
	tracer.Measure(ctx, "elsewhere", 1, events.IntMeasure("steps.worker.bytes_sent", 2))
	tracer.EndRun(ctx, "r1", events.StatusAborted, "")
	tracer.Measure(ctx, "r1", 1, events.IntMeasure("steps.worker.bytes_sent", 3))

	if len(tracer.open) != 0 {
		t.Errorf("open = %v after the run ended, want nothing left", tracer.open)
	}

	for _, name := range []string{"RUN build", "task work"} {
		if got := attr(spanNamed(t, exporter, name), "steps.worker.bytes_sent"); got != "" {
			t.Errorf("%s carries bytes_sent = %q, want none", name, got)
		}
	}
}
