package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// otelhttp records url.full with the query string, redacting only AWS and GCS signature parameters; an api_key= reached the collector as-is.
func TestExportedSpansCarryNoQueryValues(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()

	recorded := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(tracesExporter{recorded}))

	defer func() { _ = provider.Shutdown(context.Background()) }()

	transport := &http.Transport{}
	defer transport.CloseIdleConnections()

	client := &http.Client{Transport: otelhttp.NewTransport(transport, otelhttp.WithTracerProvider(provider))}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/v1?api_key=s3cr3t&page=2", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	spans := recorded.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("spans = %d, want the one client span", len(spans))
	}

	found := false

	for _, attr := range spans[0].Attributes {
		if attr.Key == "url.full" {
			found = true

			if got, want := attr.Value.AsString(), server.URL+"/v1?api_key=REDACTED&page=REDACTED"; got != want {
				t.Errorf("url.full = %q, want %q", got, want)
			}
		}
	}

	if !found {
		t.Error("no url.full attribute: otelhttp's semconv moved, so this test no longer covers the client span")
	}
}
