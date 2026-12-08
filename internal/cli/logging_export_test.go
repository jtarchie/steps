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

// A log line sent to the collector is the scrubbed one the terminal shows: the export sits under the handler that redacts, and this carries a secret across the two.
func TestAnExportedLogLineIsScrubbed(t *testing.T) {
	var (
		mu   sync.Mutex
		sent bytes.Buffer
	)

	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		_, _ = io.Copy(&sent, r.Body)
	}))
	t.Cleanup(server.Close)

	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", server.URL+"/v1/logs")

	flush, err := telemetry.Start(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}

	ctx := events.WithScrub(context.Background(), func(s string) string { return strings.ReplaceAll(s, "hunter2", "[scrubbed]") })
	slog.New(logHandler(io.Discard, "info", true)).InfoContext(ctx, "login with hunter2", "token", "hunter2")

	flush(context.Background())

	mu.Lock()
	defer mu.Unlock()

	// Protobuf carries a string as its bytes, so the wire body can be read for one without decoding it.
	if body := sent.String(); !strings.Contains(body, "login with [scrubbed]") || strings.Contains(body, "hunter2") {
		t.Errorf("the collector was sent %q, want the line with its secret scrubbed", body)
	}
}
