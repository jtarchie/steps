package telemetry

import (
	"context"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// WorkerState is one worker tag's health as steps.worker.stalled and steps.worker.last_contact report it.
type WorkerState struct {
	Tag     string
	Stalled bool
	// Contact is the last time the worker answered, zero if it never has.
	Contact time.Time
}

// ObserveWorkers reports each worker tag's state at every export: steps.worker.stalled, 1 while nothing is sent to it, and steps.worker.last_contact, the unix time it last answered. The returned func stops it.
func ObserveWorkers(states func() []WorkerState) func() {
	meter := otel.Meter(scope)

	stalled, err := meter.Int64ObservableGauge("steps.worker.stalled", metric.WithUnit("{worker}"),
		metric.WithDescription("1 while a worker is stalled and sent no work, 0 in service"))
	if err != nil {
		otel.Handle(err)

		return func() {}
	}

	contact, err := meter.Float64ObservableGauge("steps.worker.last_contact", metric.WithUnit("s"),
		metric.WithDescription("When a worker last answered, in unix seconds"))
	if err != nil {
		otel.Handle(err)

		return func() {}
	}

	registration, err := meter.RegisterCallback(func(_ context.Context, observer metric.Observer) error {
		for _, state := range states() {
			worker := metric.WithAttributes(attribute.String("steps.worker", state.Tag))

			value := int64(0)
			if state.Stalled {
				value = 1
			}

			observer.ObserveInt64(stalled, value, worker)

			if !state.Contact.IsZero() {
				observer.ObserveFloat64(contact, float64(state.Contact.UnixNano())/float64(time.Second), worker)
			}
		}

		return nil
	}, stalled, contact)
	if err != nil {
		otel.Handle(err)

		return func() {}
	}

	return func() { _ = registration.Unregister() }
}
