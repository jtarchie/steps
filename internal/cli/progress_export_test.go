package cli

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/telemetry"
)

// TestALiveViewExportsALogLineScrubbed: the live view's log handler copies each record to OTLP, and a copy taken before the run's scrub ships whatever the run masks everywhere else (#371).
func TestALiveViewExportsALogLineScrubbed(t *testing.T) {
	// Not t.Parallel(): the environment, and telemetry's process-wide log bridge.
	var (
		mu       sync.Mutex
		exported bytes.Buffer
	)

	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		if r.URL.Path == "/v1/logs" {
			mu.Lock()
			exported.Write(body)
			mu.Unlock()
		}

		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")

	flush, err := telemetry.Start(t.Context(), "test")
	if err != nil {
		t.Fatalf("telemetry.Start: %v", err)
	}

	scrub := func(text string) string { return strings.ReplaceAll(text, "hunter2tok", "***") }

	ctx, _, stop := newLive(events.WithScrub(t.Context(), scrub), &bytes.Buffer{}, nil)

	handler, ok := ctx.Value(logKey{}).(slog.Handler)
	if !ok {
		t.Fatal("the live view installed no log handler")
	}

	slog.New(handler).InfoContext(ctx, "probe.export", "said", "token hunter2tok")

	stop()
	flush(context.WithoutCancel(t.Context()))

	mu.Lock()
	defer mu.Unlock()

	if !bytes.Contains(exported.Bytes(), []byte("probe.export")) {
		t.Fatalf("the collector was sent no probe.export record (%d bytes)", exported.Len())
	}

	if bytes.Contains(exported.Bytes(), []byte("hunter2tok")) {
		t.Error("the exported record carries the masked value raw")
	}
}
