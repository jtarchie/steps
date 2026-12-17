package agent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/httpspan/httpspantest"
)

// TestWebFetchIsAClientSpanByHostAlone: a model's URL can carry anything in its path or query, so its span is named by host and records neither, and the page is sent no trace context.
func TestWebFetchIsAClientSpanByHostAlone(t *testing.T) {
	t.Parallel()

	handler, traceparents := httpspantest.Sniff(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("page"))
	}))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	ctx, spans := httpspantest.Record(t)
	_, impl := webFetchTool([]string{"127.0.0.1"})

	result := impl(ctx, map[string]any{"url": server.URL + "/private/doc?token=sekrit"}, toolEnv{})
	if result["status"] != http.StatusOK {
		t.Fatalf("result = %v, want 200", result)
	}

	got := spans()
	if len(got) != 1 || got[0].Name() != "GET "+strings.TrimPrefix(server.URL, "http://") {
		t.Fatalf("spans %v, want one GET by host", got)
	}

	if leaks := httpspantest.Leaks(got[0], "sekrit", "token", "private"); len(leaks) > 0 {
		t.Errorf("exports %q", leaks)
	}

	if status := httpspantest.Attr(got[0], "http.response.status_code"); status != "200" {
		t.Errorf("status = %q, want 200", status)
	}

	if seen := traceparents(); len(seen) > 0 {
		t.Errorf("the page was sent traceparent %q", seen)
	}
}
