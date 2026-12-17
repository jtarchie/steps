package resource

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/httpspan/httpspantest"
)

// TestTheAPIClientsTraceEachAttemptByRoute: a GitHub, Linear or S3 request is a client span per attempt, named by host, carrying its path and status but never its query, a retry saying which resend it is, and the API is sent no trace context.
func TestTheAPIClientsTraceEachAttemptByRoute(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	handler, traceparents := httpspantest.Sniff(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r" && calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)

			return
		}

		_, _ = w.Write([]byte(`{"data": {}}`))
	}))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	host := strings.TrimPrefix(server.URL, "http://")
	ctx, spans := httpspantest.Record(t)

	github := &githubClient{api: server.URL, token: "sekrit"}

	_, err := github.get(ctx, "/repos/o/r?per_page=100&access_token=sekrit", githubJSON)
	if err != nil {
		t.Fatal(err)
	}

	linear := &linearClient{endpoint: server.URL + "/graphql", token: "sekrit"}

	err = linear.query(ctx, "{ viewer { id } }", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	s3, err := newS3Client(ctx, config.S3Source{Bucket: "b", Endpoint: server.URL, UsePathStyle: true})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(s3.close)

	_, _ = s3.list(ctx, "releases/")

	want := []struct {
		name, path, status, resend string
	}{
		{"GET " + host, "/repos/o/r", "429", ""},
		{"GET " + host, "/repos/o/r", "200", "1"},
		{"POST " + host, "/graphql", "200", ""},
		{"GET " + host, "/b/", "200", ""},
	}

	got := spans()
	if len(got) != len(want) {
		t.Fatalf("%d client spans, want %d", len(got), len(want))
	}

	for i, span := range got {
		w, have := want[i], []string{span.Name(), httpspantest.Attr(span, "url.path"), httpspantest.Attr(span, "http.response.status_code"), httpspantest.Attr(span, "http.request.resend_count")}
		if !slices.Equal(have, []string{w.name, w.path, w.status, w.resend}) {
			t.Errorf("span %d = %q, want %+v", i, have, w)
		}
	}

	httpspantest.AssertClean(t, got, traceparents(), "sekrit", "per_page", "prefix=")
}
