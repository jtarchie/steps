package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cachingBuild builds a provider with the resource cache enabled over root,
// returning one build workspace from it.
func cachingBuild(t *testing.T, root string, maxEntries int) BuildWorkspace {
	t.Helper()

	provider, err := newTestProvider(&Settings{Root: root, ResourceCacheMaxEntries: maxEntries}, false)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = provider.Close() })

	bw, err := provider.NewBuild(context.Background(), "build")
	if err != nil {
		t.Fatal(err)
	}

	return bw
}

// storeFilingBuild is cachingBuild with the inline bound off, for a test of the store's own mechanics on a tree of a few bytes.
func storeFilingBuild(t *testing.T, root string, maxEntries int) BuildWorkspace {
	t.Helper()

	bw := cachingBuild(t, root, maxEntries)
	bw.(*isolatingBuild).cache.inlineMax = 0

	return bw
}

// TestResourceCacheReusesAcrossBuilds is the whole feature: the second build
// gets the first build's content without the fetch running again. Agent and
// put steps make their chains unskippable, so without this every real run
// re-fetches every get.
func TestResourceCacheReusesAcrossBuilds(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fetches := 0

	fetch := func(dir string) error {
		fetches++

		return os.WriteFile(filepath.Join(dir, "NOTES.txt"), []byte("fetched once"), 0o600)
	}

	first := cachingBuild(t, root, 10)

	dir, err := first.FetchResource(context.Background(), "repo", "key-abc", fetch)
	if err != nil {
		t.Fatalf("FetchResource: %v", err)
	}

	if got := readFile(t, filepath.Join(dir, "NOTES.txt")); got != "fetched once" {
		t.Errorf("first build content = %q", got)
	}

	second := cachingBuild(t, root, 10)

	dir, err = second.FetchResource(context.Background(), "repo", "key-abc", fetch)
	if err != nil {
		t.Fatalf("FetchResource (second build): %v", err)
	}

	if fetches != 1 {
		t.Errorf("fetches = %d, want 1 — the second build should have reused the cached version", fetches)
	}

	if got := readFile(t, filepath.Join(dir, "NOTES.txt")); got != "fetched once" {
		t.Errorf("second build content = %q, want the cached content", got)
	}
}

// TestResourceCacheDistinguishesKeys guards the obvious way to get this
// catastrophically wrong: serving one version's bytes for another.
func TestResourceCacheDistinguishesKeys(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	write := func(content string) func(string) error {
		return func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "V"), []byte(content), 0o600)
		}
	}

	bw := cachingBuild(t, root, 10)

	_, err := bw.FetchResource(context.Background(), "repo", "key-v1", write("v1"))
	if err != nil {
		t.Fatal(err)
	}

	dir, err := bw.FetchResource(context.Background(), "other", "key-v2", write("v2"))
	if err != nil {
		t.Fatal(err)
	}

	if got := readFile(t, filepath.Join(dir, "V")); got != "v2" {
		t.Errorf("content = %q, want v2 — a different key must not hit v1's entry", got)
	}
}

// TestResourceCacheDoesNotStoreAFailedFetch pins the ordering: caching before
// knowing the fetch succeeded would poison every later build with a
// half-written tree, which is far worse than fetching again.
func TestResourceCacheDoesNotStoreAFailedFetch(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	boom := errors.New("fetch failed")

	bw := cachingBuild(t, root, 10)

	_, err := bw.FetchResource(context.Background(), "repo", "key-abc", func(dir string) error {
		_ = os.WriteFile(filepath.Join(dir, "PARTIAL"), []byte("half"), 0o600)

		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the fetch's own error", err)
	}

	called := false

	_, err = bw.FetchResource(context.Background(), "repo", "key-abc", func(dir string) error {
		called = true

		return os.WriteFile(filepath.Join(dir, "GOOD"), []byte("whole"), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}

	if !called {
		t.Error("the retry reused a cache entry seeded by a FAILED fetch")
	}
}

// TestResourceCacheEmptyKeyIsNotCached covers the caller's escape hatch: the
// pipeline passes "" when it could not compute a key, and that must mean
// "fetch normally", never "cache everything under one name".
func TestResourceCacheEmptyKeyIsNotCached(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fetches := 0

	fetch := func(string) error {
		fetches++

		return nil
	}

	bw := cachingBuild(t, root, 10)

	for range 2 {
		_, err := bw.FetchResource(context.Background(), "repo", "", fetch)
		if err != nil {
			t.Fatal(err)
		}
	}

	if fetches != 2 {
		t.Errorf("fetches = %d, want 2 — an empty key must not be cached", fetches)
	}
}

// TestResourceCacheEvictsLeastRecentlyUsed keeps an unbounded cache from
// filling the disk on a long-lived watch host.
func TestResourceCacheEvictsLeastRecentlyUsed(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	bw := cachingBuild(t, root, 2)

	write := func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "V"), []byte("x"), 0o600)
	}

	for _, key := range []string{"key-1", "key-2", "key-3"} {
		_, err := bw.FetchResource(context.Background(), "repo", key, write)
		if err != nil {
			t.Fatal(err)
		}
	}

	kept := 0

	for _, key := range []string{"key-1", "key-2", "key-3"} {
		trees, _ := indexFor(root).CacheEntry(context.Background(), kindResource, key)
		if len(trees) > 0 {
			kept++
		}
	}

	if kept > 2 {
		t.Errorf("the index holds %d entries, want at most 2", kept)
	}
}

// TestSweepStaleBuildsSpareTheCache is the interaction that would otherwise
// quietly undo the whole feature: the crash sweep and the cache share a root,
// and a sweep that took everything would throw away the asset with the
// garbage.
func TestSweepStaleBuildsSpareTheCache(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	bw := storeFilingBuild(t, root, 10)

	_, err := bw.FetchResource(context.Background(), "repo", "key-abc", func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "NOTES.txt"), []byte("cached"), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}

	entry := onlyStoreTree(t, root)

	// A fresh provider over the same root sweeps on Validate.
	provider, err := newTestProvider(&Settings{Root: root}, false)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = provider.Close() }()

	err = provider.Validate()
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}

	_, err = os.Stat(entry)
	if err != nil {
		t.Errorf("the startup sweep removed a cache entry: %v", err)
	}
}

// TestResourceCacheIsOnUnderADurableRootOnly: Concourse keeps resource caches with no opt-in, so a durable root reuses a fetch; a temp root is removed with the invocation, so nothing there is kept to reuse.
func TestResourceCacheIsOnUnderADurableRootOnly(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		settings func(t *testing.T) *Settings
		want     int
	}{
		"durable root": {func(t *testing.T) *Settings { t.Helper(); return &Settings{Root: t.TempDir()} }, 1},
		"temp root":    {func(*testing.T) *Settings { return nil }, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			settings := tc.settings(t)
			fetches := 0

			for range 2 {
				provider, err := newTestProvider(settings, false)
				if err != nil {
					t.Fatal(err)
				}

				bw, err := provider.NewBuild(context.Background(), "build")
				if err != nil {
					t.Fatal(err)
				}

				_, err = bw.FetchResource(context.Background(), "repo", "key-abc", func(string) error { fetches++; return nil })
				if err != nil {
					t.Fatal(err)
				}

				_ = provider.Close()
			}

			if fetches != tc.want {
				t.Errorf("fetches = %d, want %d", fetches, tc.want)
			}
		})
	}
}

// TestResourceCacheRefusesASymlinkedEntry is the guard materializeSpace and
// Capture already apply, extended to the cache: the copy backend's
// `cp -R -P -p src/. dst` dereferences a symlink at src itself despite -P, and
// a step's shell commands can reach the cache by absolute path.
func TestResourceCacheRefusesASymlinkedEntry(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	bw := storeFilingBuild(t, root, 10)

	_, err := bw.FetchResource(context.Background(), "repo", "key-abc", func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "V"), []byte("real"), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}

	// Swap the cache entry for a symlink to somewhere it must never copy from.
	secret := t.TempDir()

	err = os.WriteFile(filepath.Join(secret, "SECRET"), []byte("do not exfiltrate"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	entry := onlyStoreTree(t, root)

	err = os.RemoveAll(entry)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(secret, entry)
	if err != nil {
		t.Fatal(err)
	}

	fetched := false

	dir, err := bw.FetchResource(context.Background(), "repo2", "key-abc", func(d string) error {
		fetched = true

		return os.WriteFile(filepath.Join(d, "V"), []byte("refetched"), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}

	if !fetched {
		t.Error("a symlinked cache entry was restored instead of refused")
	}

	_, statErr := os.Stat(filepath.Join(dir, "SECRET"))
	if statErr == nil {
		t.Error("the symlink target's contents were copied into the resource directory")
	}
}

// TestResourceCacheRefusesToStoreASymlink is the mirror: an in: that replaced
// its own output directory with a symlink must not get that target copied into
// the cache and served to every later build.
func TestResourceCacheRefusesToStoreASymlink(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	bw := cachingBuild(t, root, 10)

	secret := t.TempDir()

	err := os.WriteFile(filepath.Join(secret, "SECRET"), []byte("do not exfiltrate"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = bw.FetchResource(context.Background(), "repo", "key-abc", func(dir string) error {
		// Stand in for an in: that swapped its directory for a symlink.
		rmErr := os.RemoveAll(dir)
		if rmErr != nil {
			return fmt.Errorf("removing %q: %w", dir, rmErr)
		}

		linkErr := os.Symlink(secret, dir)
		if linkErr != nil {
			return fmt.Errorf("symlinking %q: %w", dir, linkErr)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	trees, _ := indexFor(root).CacheEntry(context.Background(), kindResource, "key-abc")
	if len(trees) > 0 {
		t.Error("a symlinked fetch result was stored in the cache")
	}
}

// onlyStoreTree is the one tree root's store holds.
func onlyStoreTree(t *testing.T, root string) string {
	t.Helper()

	trees := storeTreesIn(t, &treeStore{dir: filepath.Join(root, storeDirName)})
	if len(trees) != 1 {
		t.Fatalf("store holds %v, want one tree", trees)
	}

	return filepath.Join(root, storeDirName, trees[0])
}

// TestASmallFetchedTreeIsFiledInTheIndexNotTheStore (steps#412 rung 3): a get that ran on no worker (a cron tick) is a few small files, which ride in the entry's own row, so this machine's store holds nothing for it and the next build still skips the fetch.
func TestASmallFetchedTreeIsFiledInTheIndexNotTheStore(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fetches := 0

	fetch := func(dir string) error {
		fetches++

		return os.WriteFile(filepath.Join(dir, "version.json"), []byte(`{"ref":"v1"}`), 0o600)
	}

	_, err := cachingBuild(t, root, 10).FetchResource(context.Background(), "tick", "key-small", fetch)
	if err != nil {
		t.Fatalf("FetchResource: %v", err)
	}

	if trees := storeTreesIn(t, &treeStore{dir: filepath.Join(root, storeDirName)}); len(trees) != 0 {
		t.Errorf("the store holds %v, want nothing: a small tree is filed in the index", trees)
	}

	dir, err := cachingBuild(t, root, 10).FetchResource(context.Background(), "tick", "key-small", fetch)
	if err != nil {
		t.Fatalf("FetchResource (second build): %v", err)
	}

	if got := readFile(t, filepath.Join(dir, "version.json")); fetches != 1 || got != `{"ref":"v1"}` {
		t.Errorf("the second build fetched %d times and read %q, want the first build's tree from the index", fetches, got)
	}
}

// TestATreeOverTheInlineBoundIsFiledInTheStore: the index is rows in the state database, which a checkout must not grow.
func TestATreeOverTheInlineBoundIsFiledInTheStore(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	_, err := cachingBuild(t, root, 10).FetchResource(context.Background(), "repo", "key-big", bigFetch)
	if err != nil {
		t.Fatalf("FetchResource: %v", err)
	}

	onlyStoreTree(t, root)
}

// bigFetch writes a tree over inlineTreeMax, which the resource cache files in the store.
func bigFetch(dir string) error {
	return os.WriteFile(filepath.Join(dir, "blob.bin"), make([]byte, inlineTreeMax+1), 0o600) //nolint:wrapcheck // a fetch stand-in
}

// TestAnInlineTreeThatIsNotItsDigestIsAMiss: a row is a claim, as a store tree is (#119), so bytes that do not hash to it are fetched again instead of served.
func TestAnInlineTreeThatIsNotItsDigestIsAMiss(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fetches := 0

	fetch := func(dir string) error {
		fetches++

		return os.WriteFile(filepath.Join(dir, "V"), []byte("real"), 0o600)
	}

	_, err := cachingBuild(t, root, 10).FetchResource(context.Background(), "tick", "key", fetch)
	if err != nil {
		t.Fatal(err)
	}

	index := indexFor(root)
	entry := index.entries[kindResource+"/key"]
	record := entry[resourceHeldKey]
	record.Digest = strings.Repeat("0", len(record.Digest))
	entry[resourceHeldKey] = record

	dir, err := cachingBuild(t, root, 10).FetchResource(context.Background(), "tick", "key", fetch)
	if err != nil {
		t.Fatal(err)
	}

	if got := readFile(t, filepath.Join(dir, "V")); fetches != 2 || got != "real" {
		t.Errorf("fetched %d times and read %q, want a second fetch: the row's bytes are not its digest", fetches, got)
	}
}

// TestAnInlineTreeIsNotServedToAnotherRoot: the index outlives a workspace root, and a new or emptied root has always been an empty cache, which --workspace-root on a second run relies on to fetch again.
func TestAnInlineTreeIsNotServedToAnotherRoot(t *testing.T) {
	t.Parallel()

	first, second := t.TempDir(), t.TempDir()
	indexes.Store(second, indexFor(first))

	fetches := 0

	fetch := func(dir string) error {
		fetches++

		return os.WriteFile(filepath.Join(dir, "V"), []byte("real"), 0o600)
	}

	for _, root := range []string{first, second} {
		_, err := cachingBuild(t, root, 10).FetchResource(context.Background(), "tick", "key", fetch)
		if err != nil {
			t.Fatal(err)
		}
	}

	if fetches != 2 {
		t.Errorf("fetched %d times across two roots sharing an index, want 2", fetches)
	}
}
