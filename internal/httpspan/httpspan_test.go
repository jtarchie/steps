package httpspan_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/jtarchie/steps/internal/httpspan"
	"github.com/jtarchie/steps/internal/httpspan/httpspantest"
)

func TestASpanNamesTheHostAndKeepsThePathOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	handler, traceparents := httpspantest.Sniff(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	host := strings.TrimPrefix(server.URL, "http://")

	for _, tc := range []struct {
		detail httpspan.Detail
		path   string
	}{{httpspan.Host, ""}, {httpspan.Path, "/hooks/T1"}} {
		ctx, spans := httpspantest.Record(t)
		httpspantest.Get(t, ctx, &http.Client{Transport: httpspan.Transport(nil, tc.detail)}, server.URL+"/hooks/T1?api_key=sekrit")

		got := spans()
		if len(got) != 1 || got[0].Name() != "GET "+host {
			t.Fatalf("detail %d: spans %v, want one named GET %s", tc.detail, got, host)
		}

		span := got[0]
		if status := httpspantest.Attr(span, "http.response.status_code"); status != "418" {
			t.Errorf("detail %d: status %q, want 418", tc.detail, status)
		}

		if path := httpspantest.Attr(span, "url.path"); path != tc.path {
			t.Errorf("detail %d: url.path %q, want %q", tc.detail, path, tc.path)
		}

		needles := []string{"sekrit", "api_key"}
		if tc.detail == httpspan.Host {
			needles = append(needles, "hooks")
		}

		httpspantest.AssertClean(t, got, traceparents(), needles...)
	}
}

func TestARetrySaysWhichResendItIsAndHowLongItWaited(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)

	ctx, spans := httpspantest.Record(t)
	client := &http.Client{Transport: httpspan.Transport(nil, httpspan.Host)}

	ctx, check := trace.SpanFromContext(ctx).TracerProvider().Tracer("test").Start(ctx, "CHECK thing")

	req, err := http.NewRequestWithContext(httpspan.Retry(ctx, 2, 1500*time.Millisecond), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	check.End()

	got := spans()
	if len(got) != 2 {
		t.Fatalf("%d spans, want the request and the check", len(got))
	}

	events := got[1].Events()
	if len(events) != 1 || events[0].Name != "steps.http.retry" {
		t.Errorf("the check's events = %v, want one steps.http.retry", events)
	}

	if resend, wait := httpspantest.Attr(got[0], "http.request.resend_count"), httpspantest.Attr(got[0], "steps.http.retry.wait"); resend != "2" || wait != "1.5" {
		t.Errorf("resend_count=%q wait=%q, want 2 and 1.5", resend, wait)
	}
}
