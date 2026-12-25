package telemetry

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/jtarchie/steps/internal/events"
)

// runTracer draws a run as its display tree, and measures it: the job's span is the root, and each step's span sits under the step whose id is its ParentStepID, which is the tree the web transcript draws from the same events, except for a get's build (see container), and a get's span ends with its fetch (step_fetched), not that build.
type runTracer struct {
	tracer trace.Tracer

	runDuration   metric.Float64Histogram
	runsActive    metric.Int64UpDownCounter
	stepDuration  metric.Float64Histogram
	stepsActive   metric.Int64UpDownCounter
	checkDuration metric.Float64Histogram

	mu sync.Mutex
	// Keyed by step 0 for the run's own span, which no step can collide with because pipeline mints step ids from 1.
	open map[stepKey]trace.Span
	// active holds the attributes each running step was counted under, so its decrement matches its increment exactly.
	active map[stepKey]metric.MeasurementOption
	// runs holds what a run's metrics need at its end, read off its start, since only the job's context carries the pipeline's name.
	runs map[string]runInfo
	// Where each get hangs, kept past its span's end: a cached chain's skips arrive after the get's own skip closed it.
	gets map[stepKey]int64
	// A triggering get's step_finished comes after its build, once its fetch already ended its span; drawn or measured again it would be a second get with the build's outcome.
	fetched map[stepKey]bool
}

type runInfo struct {
	pipeline string
	job      string
	started  time.Time
}

type stepKey struct {
	run  string
	step int64
}

// Run metrics use the CI/CD conventions' names; a step has no conventional metric, hence steps.step.duration.
func newRunTracer(tracer trace.Tracer, meter metric.Meter) (*runTracer, error) {
	runDuration, err := meter.Float64Histogram("cicd.pipeline.run.duration", metric.WithUnit("s"),
		metric.WithDescription("How long a run of a job took, by result"))
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}

	runsActive, err := meter.Int64UpDownCounter("cicd.pipeline.run.active", metric.WithUnit("{run}"),
		metric.WithDescription("Runs executing now"))
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}

	stepDuration, err := meter.Float64Histogram("steps.step.duration", metric.WithUnit("s"),
		metric.WithDescription("How long a step took, by kind and result; a skip counts at zero, with its reason"))
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}

	stepsActive, err := meter.Int64UpDownCounter("steps.step.active", metric.WithUnit("{step}"),
		metric.WithDescription("Steps executing now, by where they run; a span exists only once a step ends"))
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}

	checkDuration, err := meter.Float64Histogram("steps.check.duration", metric.WithUnit("s"),
		metric.WithDescription("How long a poll's resource check took, by resource type, worker and error.type; failed checks included"))
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}

	return &runTracer{
		tracer:        tracer,
		runDuration:   runDuration,
		runsActive:    runsActive,
		stepDuration:  stepDuration,
		stepsActive:   stepsActive,
		checkDuration: checkDuration,
		open:          map[stepKey]trace.Span{},
		active:        map[stepKey]metric.MeasurementOption{},
		runs:          map[string]runInfo{},
		gets:          map[stepKey]int64{},
		fetched:       map[stepKey]bool{},
	}, nil
}

func (t *runTracer) Event(ctx context.Context, event events.Event) {
	t.mu.Lock()
	defer t.mu.Unlock()

	// Steps and their notes are the trace; the run's own span is StartRun/EndRun's, and output and agent turns stay in the transcript
	switch event.Type {
	case events.TypeStepStarted:
		t.startStep(ctx, event)
	case events.TypeStepFetched:
		t.endStep(ctx, event)
		t.fetched[stepKey{event.RunID, event.StepID}] = true
	case events.TypeStepFinished, events.TypeStepSkipped:
		key := stepKey{event.RunID, event.StepID}
		if t.fetched[key] {
			delete(t.fetched, key)

			return
		}

		t.endStep(ctx, event)
	case events.TypeStepNote:
		t.note(event)
	}
}

// note puts what a step said on its span, or the run's for a note made outside any step.
func (t *runTracer) note(event events.Event) {
	span, ok := t.open[stepKey{event.RunID, event.StepID}]
	if !ok {
		return
	}

	attrs := []attribute.KeyValue{
		attribute.String("steps.note.level", event.Status),
		attribute.String("steps.note.text", event.Text),
	}
	if events.IsFactNote(event) {
		attrs = append(attrs, attribute.String("steps.note.fact", event.Detail))
	}

	// One name for every note: a backend stores an event's name as a span's, and the text (a version, a PR title) was a new name each time.
	span.AddEvent("steps.note", trace.WithTimestamp(event.At), trace.WithAttributes(attrs...))
}

func (t *runTracer) StartRun(ctx context.Context, runID, job string) context.Context {
	t.mu.Lock()
	defer t.mu.Unlock()

	info := runInfo{job: job, started: time.Now()}
	identity := events.LogAttrs(ctx)
	attrs := make([]attribute.KeyValue, 0, 3+len(identity))
	attrs = append(attrs,
		attribute.String("cicd.pipeline.action.name", "RUN"),
		attribute.String("cicd.pipeline.name", job),
		attribute.String("cicd.pipeline.run.id", runID),
	)

	for _, attr := range identity {
		attrs = append(attrs, attribute.String("steps."+attr.Key, attr.Value.String()))

		if attr.Key == "pipeline" {
			info.pipeline = attr.Value.String()
		}
	}

	t.runs[runID] = info
	t.runsActive.Add(ctx, 1, metric.WithAttributes(info.attrs()...))

	ctx, span := t.tracer.Start(ctx, "RUN "+job,
		trace.WithSpanKind(trace.SpanKindServer), trace.WithTimestamp(info.started), trace.WithAttributes(attrs...))

	t.open[stepKey{runID, 0}] = span

	return ctx
}

// StartCheck draws a poll's check of one resource as a trace of its own, as Concourse does; a check inside a run sits under that run's span instead.
func (t *runTracer) StartCheck(ctx context.Context, check events.Check) (context.Context, func(err error, errorType string)) {
	attrs := []attribute.KeyValue{attribute.String("steps.resource", check.Resource)}
	// Like steps.check.polls, never the resource's name: the type and worker are what a slow fleet is grouped by.
	measured := []attribute.KeyValue{attribute.String("steps.resource.type", check.Type)}

	for _, attr := range events.LogAttrs(ctx) {
		if attr.Key != "resource" {
			attrs = append(attrs, attribute.String("steps."+attr.Key, attr.Value.String()))
		}

		if attr.Key == "pipeline" {
			measured = append(measured, attribute.String("steps.pipeline", attr.Value.String()))
		}
	}

	if check.Worker != "" {
		attrs = append(attrs, attribute.String("steps.worker", check.Worker))
		measured = append(measured, attribute.String("steps.worker", check.Worker))
	}

	started := time.Now()
	ctx, span := t.tracer.Start(ctx, "CHECK "+check.Resource, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))

	return ctx, func(err error, errorType string) {
		if err != nil {
			failed(span, "error", err.Error())
		}

		if errorType != "" {
			span.SetAttributes(attribute.String("error.type", errorType))
			measured = append(measured, attribute.String("error.type", errorType))
		}

		t.checkDuration.Record(ctx, time.Since(started).Seconds(), metric.WithAttributes(measured...))
		span.End()
	}
}

func (t *runTracer) startStep(ctx context.Context, event events.Event) {
	t.hangGet(event)

	_, span := t.tracer.Start(t.parent(ctx, event), stepSpanName(event),
		trace.WithTimestamp(event.At), trace.WithAttributes(
			attribute.String("cicd.pipeline.task.name", event.StepName),
			attribute.String("steps.step.kind", event.StepKind),
		))

	key := stepKey{event.RunID, event.StepID}
	t.open[key] = span

	counted := metric.WithAttributes(append(t.runs[event.RunID].attrs(),
		attribute.String("cicd.pipeline.task.name", event.StepName),
		attribute.String("steps.step.kind", event.StepKind),
		attribute.String("steps.worker", event.Worker),
	)...)
	t.active[key] = counted
	t.stepsActive.Add(ctx, 1, counted)
}

// settle stops counting a step as running, if it was counted.
func (t *runTracer) settle(ctx context.Context, key stepKey) {
	counted, ok := t.active[key]
	if !ok {
		return
	}

	delete(t.active, key)
	t.stepsActive.Add(ctx, -1, counted)
}

// endStep closes a step's span, or draws a zero-length one for a step that never announced a start: a chain skip publishes only its skip.
func (t *runTracer) endStep(ctx context.Context, event events.Event) {
	key := stepKey{event.RunID, event.StepID}

	span, ok := t.open[key]
	if !ok {
		t.hangGet(event)
		_, span = t.tracer.Start(t.parent(ctx, event), stepSpanName(event), trace.WithTimestamp(event.At),
			trace.WithAttributes(attribute.String("cicd.pipeline.task.name", event.StepName), attribute.String("steps.step.kind", event.StepKind)))
	}

	delete(t.open, key)
	t.settle(ctx, key)

	result := resultOf(event.Status)
	span.SetAttributes(attribute.String("cicd.pipeline.task.run.result", result))

	if event.Hash != "" {
		span.SetAttributes(attribute.String("steps.step.hash", event.Hash))
	}

	if event.Worker != "" {
		span.SetAttributes(attribute.String("steps.worker", event.Worker))
	}

	if event.ErrorType != "" {
		span.SetAttributes(attribute.String("error.type", event.ErrorType))
	}

	measured := []attribute.KeyValue{
		attribute.String("steps.pipeline", t.runs[event.RunID].pipeline),
		attribute.String("steps.step.kind", event.StepKind),
		attribute.String("cicd.pipeline.task.run.result", result),
	}

	if event.Type == events.TypeStepSkipped {
		span.SetAttributes(attribute.String("steps.skip.reason", event.Text))
		measured = append(measured, attribute.String("steps.skip.reason", event.Text))
	} else {
		failed(span, result, event.Text)
	}

	t.stepDuration.Record(ctx, seconds(event.DurationMS), metric.WithAttributes(measured...))

	span.End(trace.WithTimestamp(event.At))
}

func (t *runTracer) EndRun(ctx context.Context, runID, status, text string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	info, ok := t.runs[runID]
	if !ok {
		return
	}

	delete(t.runs, runID)

	for key := range t.gets {
		if key.run == runID {
			delete(t.gets, key)
		}
	}

	for key := range t.fetched {
		if key.run == runID {
			delete(t.fetched, key)
		}
	}

	result := resultOf(status)
	ended := time.Now()

	t.runsActive.Add(ctx, -1, metric.WithAttributes(info.attrs()...))
	t.runDuration.Record(ctx, ended.Sub(info.started).Seconds(),
		metric.WithAttributes(append(info.attrs(), attribute.String("cicd.pipeline.result", result))...))

	for key, span := range t.open {
		if key.run != runID {
			continue
		}

		// A step still open when its run ends was cut off by it; the run's own status says how.
		if key.step == 0 {
			span.SetAttributes(attribute.String("cicd.pipeline.result", result))
			failed(span, result, text)
		}

		span.End(trace.WithTimestamp(ended))
		delete(t.open, key)
		t.settle(ctx, key)
	}
}

// Drain stops counting every run and step still open, for a process about to exit: its last export must read zero, or a backend holds the final count forever.
func (t *runTracer) Drain(ctx context.Context) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for key := range t.active {
		t.settle(ctx, key)
	}

	for runID, info := range t.runs {
		t.runsActive.Add(ctx, -1, metric.WithAttributes(info.attrs()...))
		delete(t.runs, runID)
	}
}

// hangGet records where a get's span hangs, before its build's steps ask.
func (t *runTracer) hangGet(event events.Event) {
	if event.StepKind == kindGet {
		t.gets[stepKey{event.RunID, event.StepID}] = t.container(event)
	}
}

// container is the step id an event's span hangs under: its ParentStepID, except that a get contains the build its version triggered only in the display tree. In a trace the get is the fetch, and the steps after it are its siblings, as Concourse draws a build; only the get's own hooks stay under it.
func (t *runTracer) container(event events.Event) int64 {
	if event.StepKind == events.KindHook {
		return event.ParentStepID
	}

	if hung, ok := t.gets[stepKey{event.RunID, event.ParentStepID}]; ok {
		return hung
	}

	return event.ParentStepID
}

// parent is the span of the step an event's step ran inside, the run's span at the top of the plan, or whatever ctx carries when neither is open.
func (t *runTracer) parent(ctx context.Context, event events.Event) context.Context {
	if span, ok := t.open[stepKey{event.RunID, t.container(event)}]; ok {
		return trace.ContextWithSpan(ctx, span)
	}

	if span, ok := t.open[stepKey{event.RunID, 0}]; ok {
		return trace.ContextWithSpan(ctx, span)
	}

	return ctx
}

func (t *runTracer) Scope(ctx context.Context, runID string, stepID int64) context.Context {
	t.mu.Lock()
	span, ok := t.open[stepKey{runID, stepID}]
	t.mu.Unlock()

	if !ok {
		return ctx
	}

	return trace.ContextWithSpan(ctx, span)
}

// Measure reads t.open and nothing else: a measure arriving after its run ended (a placement recorded on a detached context) must not leave an entry nothing would drain.
func (t *runTracer) Measure(_ context.Context, runID string, stepID int64, measures ...events.Measure) {
	if stepID == 0 {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	span, ok := t.open[stepKey{runID, stepID}]
	if !ok {
		return
	}

	attrs := make([]attribute.KeyValue, 0, len(measures))
	for _, m := range measures {
		if m.IsFloat {
			attrs = append(attrs, attribute.Float64(m.Key, m.Float))
		} else {
			attrs = append(attrs, attribute.Int64(m.Key, m.Int))
		}
	}

	span.SetAttributes(attrs...)
}

func (t *runTracer) Traceparent(ctx context.Context) string {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)

	return carrier.Get("traceparent")
}

func (t *runTracer) ChildUsage(ctx context.Context, state *os.ProcessState) {
	recordChildUsage(ctx, state)
}

func (t *runTracer) CheckPolled(ctx context.Context, foundNew bool) { recordCheck(ctx, foundNew) }

func (t *runTracer) Span(ctx context.Context, name string) (context.Context, func(error)) {
	ctx, span := t.tracer.Start(ctx, name)

	return ctx, func(err error) {
		if err != nil {
			failed(span, "error", err.Error())
		}

		span.End()
	}
}

func (t *runTracer) Carry(ctx context.Context) func(context.Context) context.Context {
	span := trace.SpanFromContext(ctx)

	return func(ctx context.Context) context.Context { return trace.ContextWithSpan(ctx, span) }
}

// attrs is a run's identity as a metric sees it: never the run id, whose every value is new.
func (r runInfo) attrs() []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("steps.pipeline", r.pipeline),
		attribute.String("cicd.pipeline.name", r.job),
	}
}

func seconds(ms int64) float64 {
	return float64(ms) / 1000
}

// kindGet is config.StepKindGet as a step's events name it, which this package cannot import.
const kindGet = "get"

func stepSpanName(event events.Event) string {
	return strings.TrimSpace(event.StepKind + " " + event.StepName)
}

// resultOf maps a run status onto the CI/CD semantic conventions' result values.
func resultOf(status string) string {
	switch status {
	case events.StatusSucceeded:
		return "success"
	case events.StatusFailed:
		return "failure"
	case events.StatusErrored:
		return "error"
	case events.StatusAborted, events.StatusSuperseded:
		return "cancellation"
	case events.StatusSkipped:
		return "skip"
	default:
		return status
	}
}

// statusLimit bounds a failed span's message: a failed command's error quotes its whole script, and 20KB of it rode on the step, every container above it and the run.
const statusLimit = 1024

func failed(span trace.Span, result, text string) {
	if result != "failure" && result != "error" {
		return
	}

	if len(text) > statusLimit {
		text = strings.ToValidUTF8(text[:statusLimit], "") + "… (truncated; the run's transcript has the rest)"
	}

	span.SetStatus(codes.Error, text)
}
