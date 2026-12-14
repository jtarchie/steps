package telemetry

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// ObserveWorkers reports each worker's state and when it last answered, and nothing for a contact that never happened.
func TestObserveWorkersReportsStateAndLastContact(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()

	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)

		_ = provider.Shutdown(context.Background())
	})

	answered := time.Unix(1_700_000_000, 0)
	stop := ObserveWorkers(func() []WorkerState {
		return []WorkerState{{Tag: "box", Stalled: true, Contact: answered}, {Tag: "never"}}
	})
	defer stop()

	stalled, contact := map[string]int64{}, map[string]float64{}

	for _, m := range collected(t, reader) {
		switch data := m.Data.(type) {
		case metricdata.Gauge[int64]:
			byWorker(data, stalled)
		case metricdata.Gauge[float64]:
			byWorker(data, contact)
		}
	}

	if stalled["box"] != 1 || stalled["never"] != 0 || len(stalled) != 2 {
		t.Errorf("steps.worker.stalled = %v, want box=1 never=0", stalled)
	}

	if contact["box"] != float64(answered.Unix()) || len(contact) != 1 {
		t.Errorf("steps.worker.last_contact = %v, want box=%d and nothing for a worker never reached", contact, answered.Unix())
	}
}

func byWorker[N int64 | float64](gauge metricdata.Gauge[N], into map[string]N) {
	for _, point := range gauge.DataPoints {
		tag, _ := point.Attributes.Value("steps.worker")
		into[tag.AsString()] = point.Value
	}
}
