package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/markbates/goth/providers/github"

	"github.com/jtarchie/steps/internal/httpspan/httpspantest"
)

// TestSignInsDefaultClientIsTraced: with no client of a test's, goth's requests to the provider are client spans by route, sending the provider no trace context.
func TestSignInsDefaultClientIsTraced(t *testing.T) {
	t.Parallel()

	handler, traceparents := httpspantest.Sniff(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	provider, ok := GitHubSignIn("c", "s", "http://steps.example", nil).provider.(*github.Provider)
	if !ok {
		t.Fatal("not a goth GitHub provider")
	}

	ctx, spans := httpspantest.Record(t)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/user?access_token=sekrit", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := provider.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	got := spans()
	if len(got) != 1 || got[0].Name() != "GET "+strings.TrimPrefix(server.URL, "http://") || httpspantest.Attr(got[0], "url.path") != "/user" {
		t.Fatalf("spans %v, want one GET by host with path /user", got)
	}

	if leaks := httpspantest.Leaks(got[0], "sekrit"); len(leaks) > 0 {
		t.Errorf("exports %q", leaks)
	}

	if seen := traceparents(); len(seen) > 0 {
		t.Errorf("the provider was sent traceparent %q", seen)
	}
}
