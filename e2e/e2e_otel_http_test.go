package e2e

import (
	"cmp"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// TestOTelTracesAnExprHTTPCallByItsHostAlone: an expr check's http() is a client span per attempt, named by method and host, carrying its status and which resend it was; nothing exported carries the URL's path or query, where a token rides, and the API never sees our trace context.
func TestOTelTracesAnExprHTTPCallByItsHostAlone(t *testing.T) {
	collector := newOTLPCollector(t)

	var (
		calls       atomic.Int32
		mu          sync.Mutex
		traceparent []string
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		traceparent = append(traceparent, r.Header.Get("Traceparent"))
		mu.Unlock()

		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)

			return
		}

		_, _ = w.Write([]byte(`{"id": "v1"}`))
	}))
	t.Cleanup(server.Close)

	path := pipelinePath(t, t.TempDir())
	writePipelineFile(t, path, `resource_types:
- name: api
  config:
    expr:
      check: |
        let reply = http({url: source.url + "/secret-path/items", query: {api_key: "sekrit"}}, {retry: {on: [429], max: 2}});
        [{id: reply.json.id}]
      in: |
        {"id.txt": version.id}

resources:
- name: thing
  type: api
  source:
    url: `+server.URL+`

jobs:
- name: build
  plan:
  - get: thing
`)

	err := stepsRun(t, []string{"run", path, "--job", "build"})
	if err != nil {
		t.Fatalf("steps run: %v", err)
	}

	host := strings.TrimPrefix(server.URL, "http://")
	spans, _ := collector.snapshot()
	attempts := clientSpansNamed(spans, "GET "+host)

	if len(attempts) != 2 {
		t.Fatalf("%d client spans named GET %s, want one per attempt, 2", len(attempts), host)
	}

	if first, second := intAttr(attempts[0], "http.response.status_code"), intAttr(attempts[1], "http.response.status_code"); first != http.StatusTooManyRequests || second != http.StatusOK {
		t.Errorf("statuses = %d, %d, want 429 then 200", first, second)
	}

	if got := intAttr(attempts[1], "http.request.resend_count"); got != 1 {
		t.Errorf("the retry's http.request.resend_count = %d, want 1", got)
	}

	assertNoURLExported(t, attempts, "sekrit", "api_key", "secret-path")

	mu.Lock()
	defer mu.Unlock()

	for _, header := range traceparent {
		if header != "" {
			t.Errorf("the API was sent traceparent %q: a third party is not part of the trace", header)
		}
	}
}

// clientSpansNamed is the client spans called name, oldest first.
func clientSpansNamed(spans []*tracepb.Span, name string) []*tracepb.Span {
	var named []*tracepb.Span

	for _, span := range spans {
		if span.GetKind() == tracepb.Span_SPAN_KIND_CLIENT && span.GetName() == name {
			named = append(named, span)
		}
	}

	slices.SortFunc(named, func(a, b *tracepb.Span) int { return cmp.Compare(a.GetStartTimeUnixNano(), b.GetStartTimeUnixNano()) })

	return named
}

func assertNoURLExported(t *testing.T, spans []*tracepb.Span, needles ...string) {
	t.Helper()

	for _, span := range spans {
		for _, attr := range span.GetAttributes() {
			value := attr.GetValue().String()
			if attr.GetKey() == "url.full" || slices.ContainsFunc(needles, func(needle string) bool { return strings.Contains(value, needle) }) {
				t.Errorf("%s exports %s=%s: an author's URL is recorded by host alone", span.GetName(), attr.GetKey(), value)
			}
		}
	}
}
