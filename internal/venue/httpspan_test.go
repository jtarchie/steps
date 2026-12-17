package venue

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/httpspan/httpspantest"
)

// TestTheCloudAPIsAreClientSpans: a DigitalOcean or AWS API request is a client span carrying its route and status, and the cloud is sent no trace context.
func TestTheCloudAPIsAreClientSpans(t *testing.T) {
	t.Setenv("DIGITALOCEAN_ACCESS_TOKEN", "test-token")

	handler, traceparents := httpspantest.Sniff(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	host := strings.TrimPrefix(server.URL, "http://")
	ctx, spans := httpspantest.Record(t)

	do, err := doFor(Worker{})
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := loadAWSConfig(ctx, "us-east-1")
	if err != nil {
		t.Fatal(err)
	}

	for _, client := range []interface {
		Do(*http.Request) (*http.Response, error)
	}{do.http, cfg.HTTPClient} {
		httpspantest.Get(t, ctx, client, server.URL+"/v2/droplets/7?tag_name=x")
	}

	got := spans()
	if len(got) != 2 {
		t.Fatalf("%d spans, want one per client", len(got))
	}

	for _, span := range got {
		if span.Name() != "GET "+host || httpspantest.Attr(span, "url.path") != "/v2/droplets/7" || httpspantest.Attr(span, "http.response.status_code") != "404" {
			t.Errorf("span %s path %q status %q, want GET %s /v2/droplets/7 404", span.Name(), httpspantest.Attr(span, "url.path"), httpspantest.Attr(span, "http.response.status_code"), host)
		}
	}

	httpspantest.AssertClean(t, got, traceparents(), "tag_name")
}
