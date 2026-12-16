package blobstore

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/httpspan/httpspantest"
)

// TestAnObjectRequestIsAClientSpanByItsKey: the store's requests are client spans carrying the object's path and status, with no signature query and no trace context sent to the bucket.
func TestAnObjectRequestIsAClientSpanByItsKey(t *testing.T) {
	fake := &fakeS3{objects: map[string][]byte{}}
	handler, traceparents := httpspantest.Sniff(fake)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")

	opts, err := Parse("s3://cas/team?endpoint=" + server.URL + "&region=us-east-1")
	if err != nil {
		t.Fatal(err)
	}

	ctx, spans := httpspantest.Record(t)

	store, err := New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.HasTree(ctx, "abc123")
	if err != nil {
		t.Fatal(err)
	}

	got := spans()
	if len(got) != 1 || got[0].Name() != "HEAD "+strings.TrimPrefix(server.URL, "http://") {
		t.Fatalf("spans %v, want one HEAD to the endpoint", got)
	}

	if path := httpspantest.Attr(got[0], "url.path"); !strings.Contains(path, "abc123") {
		t.Errorf("url.path = %q, want the object's key", path)
	}

	if status := httpspantest.Attr(got[0], "http.response.status_code"); status != "404" {
		t.Errorf("status = %q, want 404", status)
	}

	if leaks := httpspantest.Leaks(got[0], "X-Amz"); len(leaks) > 0 {
		t.Errorf("exports %q", leaks)
	}

	if seen := traceparents(); len(seen) > 0 {
		t.Errorf("the bucket was sent traceparent %q", seen)
	}
}
