package events

import (
	"context"
	"log/slog"
	"os"
	"slices"
	"sync/atomic"
	"time"
)

// Tracer turns a run's lifecycle events into spans. It is an interface here so every package that runs a step reaches tracing through this leaf, and only the one package that implements it imports a tracing SDK.
type Tracer interface {
	// StartRun opens a run's span the moment the run begins, before it has published anything, so a run refused by validation or preflight is still a trace; work under the returned context is traced beneath it.
	StartRun(ctx context.Context, runID, job string) context.Context
	// EndRun closes a run's span with the status its job finished on, and anything of it still open.
	EndRun(ctx context.Context, runID, status, text string)
	// StartCheck opens a span for a resource check made outside any run (a poll), which would otherwise leave its engine calls as roots with nothing above them; the func ends it with the check's error and its class (see Event.ErrorType).
	StartCheck(ctx context.Context, check Check) (context.Context, func(err error, errorType string))
	// Event is told every event a run publishes, inline and in order, before it reaches the bus.
	Event(ctx context.Context, event Event)
	// Scope returns ctx under the span for a run's step (0 for the run itself), so work the step does is traced beneath it.
	Scope(ctx context.Context, runID string, stepID int64) context.Context
	// Traceparent is the W3C trace context ctx is under, or "".
	Traceparent(ctx context.Context) string
	// Carry returns what puts another context under the span ctx is under.
	Carry(ctx context.Context) func(context.Context) context.Context
	// ChildUsage puts a finished child's own CPU and peak memory on the span ctx is under.
	ChildUsage(ctx context.Context, state *os.ProcessState)
	// CheckPolled counts a resource check by whether it reported a version.
	CheckPolled(ctx context.Context, foundNew bool)
	// Span opens a span named name under the one ctx is under, for a phase no outbound call's own span covers; the func ends it with the phase's error.
	Span(ctx context.Context, name string) (context.Context, func(err error))
	// Measure puts numbers on the open span of a run's step; it does nothing for step 0 or a step whose span is not open, and never opens one.
	Measure(ctx context.Context, runID string, stepID int64, measures ...Measure)
}

// Measure is one number put on a step's span. Numbers only, on purpose: a string would reach a trace without the scrub every note goes through.
type Measure struct {
	Key     string
	Int     int64
	Float   float64
	IsFloat bool
}

// IntMeasure is a whole-number Measure.
func IntMeasure(key string, v int64) Measure { return Measure{Key: key, Int: v} }

// FloatMeasure is a fractional Measure.
func FloatMeasure(key string, v float64) Measure { return Measure{Key: key, Float: v, IsFloat: true} }

// MeasureStep puts measures on the span of the step ctx names (WithStepID), when a tracer is installed and that span is open.
func MeasureStep(ctx context.Context, measures ...Measure) {
	if t := currentTracer(); t != nil {
		t.Measure(ctx, RunID(ctx), StepID(ctx), measures...)
	}
}

// ponytail: process-wide, like the tracer provider it fronts; a ctx-carried tracer would need every command's context to be built through one funnel first.
var tracer atomic.Pointer[Tracer]

// SetTracer installs t for every run in the process; nil removes it. The previous one is returned so an owner can put it back.
func SetTracer(t Tracer) Tracer {
	var prev *Tracer
	if t == nil {
		prev = tracer.Swap(nil)
	} else {
		prev = tracer.Swap(&t)
	}

	if prev == nil {
		return nil
	}

	return *prev
}

func currentTracer() Tracer {
	if t := tracer.Load(); t != nil {
		return *t
	}

	return nil
}

// Traceparent is the W3C trace context a command started under ctx should continue, or "" with no tracer installed.
func Traceparent(ctx context.Context) string {
	if t := currentTracer(); t != nil {
		return t.Traceparent(ctx)
	}

	return ""
}

// CarryTrace returns what puts another context under the span ctx is under, for work that outlives ctx: a teardown runs on a context of its own, and a struct may hold this where it may not hold a context. Never nil.
//
// The span itself is carried, not its traceparent: an HTTP client with no provider of its own takes the one its context's span came from, and a span rebuilt from a string has none, so every call under it was silently untraced.
func CarryTrace(ctx context.Context) func(context.Context) context.Context {
	if t := currentTracer(); t != nil {
		return t.Carry(ctx)
	}

	return func(ctx context.Context) context.Context { return ctx }
}

// LogAttrs is what WithLogAttrs put on ctx, which is also a run's identity (pipeline, revision, run, job) to anything recording it.
func LogAttrs(ctx context.Context) []slog.Attr {
	attrs, _ := ctx.Value(logAttrsKey{}).([]slog.Attr)

	return slices.Clone(attrs)
}

// StartRun opens the run ctx names (WithRunID) as a span, when a tracer is installed.
func StartRun(ctx context.Context, job string) context.Context {
	if t := currentTracer(); t != nil {
		return t.StartRun(ctx, RunID(ctx), job)
	}

	return ctx
}

// EndRun closes what StartRun opened.
func EndRun(ctx context.Context, status, text string) {
	if t := currentTracer(); t != nil {
		t.EndRun(ctx, RunID(ctx), status, text)
	}
}

// Check is one resource check as telemetry keys it.
type Check struct {
	Resource string
	Type     string
	// Worker is where the check is placed, in Event.Worker's shape and for its reasons.
	Worker string
}

// StartCheck opens a span for check, when a tracer is installed; the func it returns ends it and is never nil.
func StartCheck(ctx context.Context, check Check) (context.Context, func(err error, errorType string)) {
	if t := currentTracer(); t != nil {
		return t.StartCheck(ctx, check)
	}

	return ctx, func(error, string) {}
}

// StartSpan opens a span for a phase of work under ctx's, when a tracer is installed; the func it returns ends it and is never nil.
func StartSpan(ctx context.Context, name string) (context.Context, func(err error)) {
	if t := currentTracer(); t != nil {
		return t.Span(ctx, name)
	}

	return ctx, func(error) {}
}

// RecordChild puts a finished child's CPU and peak memory on the span ctx is under, when a tracer is installed; state is the child's, from its own wait, so it stays right under concurrent steps.
func RecordChild(ctx context.Context, state *os.ProcessState) {
	if t := currentTracer(); t != nil {
		t.ChildUsage(ctx, state)
	}
}

// RecordCheck counts a resource check, when a tracer is installed, by whether it found a version.
func RecordCheck(ctx context.Context, foundNew bool) {
	if t := currentTracer(); t != nil {
		t.CheckPolled(ctx, foundNew)
	}
}

func traceEvent(ctx context.Context, event Event) Event {
	t := currentTracer()
	if t == nil {
		return event
	}

	// Stamped here rather than by the bus so the span and the recorded event agree on when it happened.
	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}

	t.Event(ctx, event)

	return event
}

func traceScope(ctx context.Context, id int64) context.Context {
	if t := currentTracer(); t != nil {
		return t.Scope(ctx, RunID(ctx), id)
	}

	return ctx
}
