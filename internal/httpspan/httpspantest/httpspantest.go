// Package httpspantest records the spans httpspan makes, for the tests of the packages that use it.
package httpspantest

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

var propagating sync.Once

// Record returns a context whose requests are traced into a recorder of their own, so a parallel test needs no global provider, and the spans ended so far under it.
func Record(t testing.TB) (context.Context, func() []sdktrace.ReadOnlySpan) {
	t.Helper()

	// The one steps installs, so Sniff finding no traceparent proves a client refused to send it rather than that nothing would have; set once and never put back, since parallel tests share it.
	propagating.Do(func() { otel.SetTextMapPropagator(propagation.TraceContext{}) })

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	ctx, span := provider.Tracer("httpspantest").Start(t.Context(), "test")
	t.Cleanup(func() { span.End() })

	return ctx, recorder.Ended
}

// Attr is a span's attribute as text, "" when it has none by that key.
func Attr(span sdktrace.ReadOnlySpan, key string) string {
	for _, attr := range span.Attributes() {
		if string(attr.Key) == key {
			return attr.Value.String()
		}
	}

	return ""
}

// Leaks names each attribute of span that is url.full or holds any of needles: a query or path the span was to leave out.
func Leaks(span sdktrace.ReadOnlySpan, needles ...string) []string {
	var leaks []string

	for _, attr := range span.Attributes() {
		value := attr.Value.String()
		if attr.Key == "url.full" || containsAny(value, needles) {
			leaks = append(leaks, string(attr.Key)+"="+value)
		}
	}

	return leaks
}

func containsAny(value string, needles []string) bool {
	for _, needle := range needles {
		if strings.Contains(value, needle) {
			return true
		}
	}

	return false
}

// AssertClean fails t for each span exporting url.full or any of needles, and for each traceparent the server was sent.
func AssertClean(t testing.TB, spans []sdktrace.ReadOnlySpan, traceparents []string, needles ...string) {
	t.Helper()

	for _, span := range spans {
		if leaks := Leaks(span, needles...); len(leaks) > 0 {
			t.Errorf("%s exports %q", span.Name(), leaks)
		}
	}

	if len(traceparents) > 0 {
		t.Errorf("the server was sent traceparent %q: a third party is not part of the trace", traceparents)
	}
}

// Get fails the test rather than return an error, since only the span the request leaves is under test.
func Get(t testing.TB, ctx context.Context, client interface { //nolint:revive // t first, as this package's other helpers
	Do(*http.Request) (*http.Response, error)
}, target string,
) {
	t.Helper()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()
}

// Sniff wraps a fake server's handler to keep every traceparent header it is sent.
func Sniff(next http.Handler) (http.Handler, func() []string) {
	var (
		mu   sync.Mutex
		seen []string
	)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if header := r.Header.Get("Traceparent"); header != "" {
				mu.Lock()
				seen = append(seen, header)
				mu.Unlock()
			}

			next.ServeHTTP(w, r)
		}), func() []string {
			mu.Lock()
			defer mu.Unlock()

			return append([]string(nil), seen...)
		}
}
