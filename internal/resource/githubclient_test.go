package resource

import (
	"strconv"
	"testing"
)

func TestETagCacheEvictsOldestPastItsByteBudget(t *testing.T) {
	t.Parallel()

	cache := &etagCache{entries: map[string]etagEntry{}}
	body := make([]byte, etagMaxEntry)
	fits := etagCacheBudget / etagMaxEntry

	for i := range fits {
		cache.store(strconv.Itoa(i), etagEntry{etag: strconv.Itoa(i), body: body})
	}

	for i := range fits {
		if _, ok := cache.lookup(strconv.Itoa(i)); !ok {
			t.Fatalf("entry %d of %d gone while the cache was within its budget", i, fits)
		}
	}

	cache.store("next", etagEntry{etag: "next", body: body})

	if _, ok := cache.lookup("0"); ok {
		t.Error("the oldest answer stayed when the budget was exceeded")
	}

	if _, ok := cache.lookup("1"); !ok {
		t.Error("more than the oldest answer was dropped")
	}

	if _, ok := cache.lookup("next"); !ok {
		t.Error("the answer that crossed the budget was not kept")
	}

	if cache.bytes > etagCacheBudget {
		t.Errorf("cache holds %d bytes, over its %d budget", cache.bytes, etagCacheBudget)
	}
}

func TestETagCacheSkipsAnOversizedAnswer(t *testing.T) {
	t.Parallel()

	cache := &etagCache{entries: map[string]etagEntry{}}
	cache.store("small", etagEntry{etag: "s", body: []byte("x")})
	cache.store("huge", etagEntry{etag: "h", body: make([]byte, etagMaxEntry+1)})

	if _, ok := cache.lookup("huge"); ok {
		t.Error("an answer over the per-entry cap was cached")
	}

	if _, ok := cache.lookup("small"); !ok {
		t.Error("caching nothing evicted an answer anyway")
	}
}

func TestETagCacheReplacingAKeyCountsItOnce(t *testing.T) {
	t.Parallel()

	cache := &etagCache{entries: map[string]etagEntry{}}
	cache.store("k", etagEntry{etag: "1", body: make([]byte, 10)})
	cache.store("k", etagEntry{etag: "2", body: make([]byte, 20)})

	if cache.bytes != 20 || len(cache.order) != 1 {
		t.Errorf("bytes = %d, order = %v; want 20 bytes and one key", cache.bytes, cache.order)
	}
}
