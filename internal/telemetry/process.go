package telemetry

import (
	"context"
	"runtime"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// ObserveProcess reports the daemon's own CPU and memory, and the CPU of every child it has waited for (claude CLI agents, sandboxed tasks, docker clients), so a hot machine can be read against steps.queue.pending as to who was burning it. Container work runs in the VM and is in neither.
func ObserveProcess() func() {
	meter := otel.Meter(scope)

	self, err := meter.Float64ObservableCounter("process.cpu.time", metric.WithUnit("s"),
		metric.WithDescription("CPU seconds the steps daemon itself has used, by mode"))
	if err != nil {
		otel.Handle(err)

		return func() {}
	}

	children, err := meter.Float64ObservableCounter("steps.children.cpu.time", metric.WithUnit("s"),
		metric.WithDescription("CPU seconds used by child processes the daemon has waited for, by mode"))
	if err != nil {
		otel.Handle(err)

		return func() {}
	}

	memory, err := meter.Int64ObservableGauge("process.memory.usage", metric.WithUnit("By"),
		metric.WithDescription("Memory the Go runtime holds from the OS"))
	if err != nil {
		otel.Handle(err)

		return func() {}
	}

	registration, err := meter.RegisterCallback(func(_ context.Context, observer metric.Observer) error {
		observeCPU(observer, self, cpuSelf)
		observeCPU(observer, children, cpuChildren)

		var stats runtime.MemStats

		runtime.ReadMemStats(&stats)
		observer.ObserveInt64(memory, int64(stats.Sys)) //nolint:gosec // Sys is bytes held, far under int64

		return nil
	}, self, children, memory)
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
