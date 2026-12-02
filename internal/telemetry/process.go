package telemetry

import (
	"context"
	"os"
	"runtime"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// ObserveProcess reports the daemon's own CPU, memory, goroutines, GC and open files, and the CPU of every child it has waited for (claude CLI agents, sandboxed tasks, docker clients), so a hot machine can be read against steps.queue.pending as to who was burning it. Container work runs in the VM and is in none of it.
func ObserveProcess() func() {
	meter := otel.Meter(scope)

	var failed error

	keep := func(err error) {
		if err != nil && failed == nil {
			failed = err
		}
	}

	self, err := meter.Float64ObservableCounter("process.cpu.time", metric.WithUnit("s"),
		metric.WithDescription("CPU seconds the steps daemon itself has used, by mode"))
	keep(err)

	children, err := meter.Float64ObservableCounter("steps.children.cpu.time", metric.WithUnit("s"),
		metric.WithDescription("CPU seconds used by child processes the daemon has waited for, by mode"))
	keep(err)

	memory, err := meter.Int64ObservableGauge("process.memory.usage", metric.WithUnit("By"),
		metric.WithDescription("Memory the Go runtime holds from the OS"))
	keep(err)

	goroutines, err := meter.Int64ObservableGauge("process.runtime.go.goroutines", metric.WithUnit("{goroutine}"),
		metric.WithDescription("Goroutines alive; steady growth is a leak"))
	keep(err)

	gcCycles, err := meter.Int64ObservableCounter("process.runtime.go.gc.cycles", metric.WithUnit("{cycle}"),
		metric.WithDescription("Completed garbage-collection cycles"))
	keep(err)

	gcPause, err := meter.Float64ObservableCounter("process.runtime.go.gc.pause", metric.WithUnit("s"),
		metric.WithDescription("Total time the program was stopped for garbage collection"))
	keep(err)

	files, err := meter.Int64ObservableGauge("process.open_file_descriptors", metric.WithUnit("{file}"),
		metric.WithDescription("File descriptors the daemon holds open; steady growth is a leak"))
	keep(err)

	if failed != nil {
		otel.Handle(failed)

		return func() {}
	}

	registration, err := meter.RegisterCallback(func(_ context.Context, observer metric.Observer) error {
		observeCPU(observer, self, cpuSelf)
		observeCPU(observer, children, cpuChildren)

		var stats runtime.MemStats

		runtime.ReadMemStats(&stats)
		observer.ObserveInt64(memory, int64(stats.Sys)) //nolint:gosec // Sys is bytes held, far under int64
		observer.ObserveInt64(gcCycles, int64(stats.NumGC))
		observer.ObserveFloat64(gcPause, time.Duration(stats.PauseTotalNs).Seconds()) //nolint:gosec // nanoseconds paused, far under int64
		observer.ObserveInt64(goroutines, int64(runtime.NumGoroutine()))

		if open, ok := openFiles(); ok {
			observer.ObserveInt64(files, open)
		}

		return nil
	}, self, children, memory, goroutines, gcCycles, gcPause, files)
	if err != nil {
		otel.Handle(err)

		return func() {}
	}

	return func() { _ = registration.Unregister() }
}

func observeCPU(observer metric.Observer, counter metric.Float64ObservableCounter, who int) {
	user, system, ok := cpuTimes(who)
	if !ok {
		return
	}

	observer.ObserveFloat64(counter, user, metric.WithAttributes(attribute.String("cpu.mode", "user")))
	observer.ObserveFloat64(counter, system, metric.WithAttributes(attribute.String("cpu.mode", "system")))
}

// recordChildUsage puts a finished child's own CPU and peak memory on the span ctx is under, so a step reads as what it cost. It is the child's, taken from its own wait, so it stays right under concurrent steps where a delta of the process-wide children total would not.
func recordChildUsage(ctx context.Context, state *os.ProcessState) {
	if state == nil {
		return
	}

	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}

	attrs := []attribute.KeyValue{
		attribute.Float64("steps.process.cpu.user_s", state.UserTime().Seconds()),
		attribute.Float64("steps.process.cpu.system_s", state.SystemTime().Seconds()),
	}

	if peak, ok := peakMemory(state); ok {
		attrs = append(attrs, attribute.Int64("steps.process.memory.max_rss", peak))
	}

	span.SetAttributes(attrs...)
}

// recordCheck counts a resource poll by whether it found a version, so the steady state (nothing new, every poll) reads as a rate against the cost of polling.
func recordCheck(ctx context.Context, foundNew bool) {
	counter, err := otel.Meter(scope).Int64Counter("steps.check.polls", metric.WithUnit("{poll}"),
		metric.WithDescription("Resource checks made, by whether they reported a new version"))
	if err != nil {
		otel.Handle(err)

		return
	}

	counter.Add(ctx, 1, metric.WithAttributes(attribute.Bool("steps.check.new_version", foundNew)))
}
