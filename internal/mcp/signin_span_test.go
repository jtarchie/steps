package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/httpspan/httpspantest"
)

// TestSignInRequestsAreClientSpansByHostAlone: discovery and the challenge-reading connect are traced by host, since a server's URL can carry its key in the path, and an authorization server is sent no trace context.
func TestSignInRequestsAreClientSpansByHostAlone(t *testing.T) {
	t.Parallel()

	handler, traceparents := httpspantest.Sniff(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	host := strings.TrimPrefix(server.URL, "http://")
	ctx, spans := httpspantest.Record(t)

	for _, client := range []*http.Client{signInClient, challengeRepairClient()} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/sekrit-key/mcp?api_key=sekrit", nil)
		if err != nil {
			t.Fatal(err)
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()
	}

	got := spans()
	if len(got) != 2 {
		t.Fatalf("%d spans, want one per client", len(got))
	}

	for _, span := range got {
		if span.Name() != "GET "+host || httpspantest.Attr(span, "http.response.status_code") != "401" {
			t.Errorf("span %s status %q, want GET %s with 401", span.Name(), httpspantest.Attr(span, "http.response.status_code"), host)
		}

		if leaks := httpspantest.Leaks(span, "sekrit", "api_key"); len(leaks) > 0 {
			t.Errorf("exports %q", leaks)
		}
	}

	if seen := traceparents(); len(seen) > 0 {
		t.Errorf("the server was sent traceparent %q", seen)
	}
}
