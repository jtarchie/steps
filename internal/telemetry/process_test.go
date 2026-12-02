package telemetry

import (
	"context"
	"os/exec"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// A finished child's own CPU lands on the span its ctx is under, and a nil state (a child that never started) adds nothing.
func TestChildUsageLandsOnTheCtxSpan(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	ctx, span := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)).Tracer("t").Start(context.Background(), "step")

	cmd := exec.CommandContext(t.Context(), "sh", "-c", "exit 0")
	err := cmd.Run()
	if err != nil {
		t.Fatal(err)
	}

	recordChildUsage(ctx, nil)
	recordChildUsage(ctx, cmd.ProcessState)
	span.End()

	got := map[string]bool{}
	for _, attr := range recorder.Ended()[0].Attributes() {
		got[string(attr.Key)] = true
	}

	for _, key := range []string{"steps.process.cpu.user_s", "steps.process.cpu.system_s"} {
		if !got[key] {
			t.Errorf("span lacks %s: %v", key, got)
		}
	}
}

// The process series are all reported at a collection, with CPU split by mode.
func TestObserveProcessReportsEverySeries(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	previous := otel.GetMeterProvider()

	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(previous) })

	stop := ObserveProcess()
	defer stop()

	var collected metricdata.ResourceMetrics
	err := reader.Collect(context.Background(), &collected)
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			seen[m.Name] = true
		}
	}

	for _, name := range []string{"process.cpu.time", "steps.children.cpu.time", "process.memory.usage", "process.runtime.go.goroutines", "process.runtime.go.gc.cycles", "process.runtime.go.gc.pause", "process.open_file_descriptors"} {
		if !seen[name] {
			t.Errorf("no %s in %v", name, seen)
		}
	}
}
