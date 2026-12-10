package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// storeTreesIn lists the digests filed in a provider's store.
func storeTreesIn(t *testing.T, store *treeStore) []string {
	t.Helper()

	entries, err := os.ReadDir(store.dir)
	if err != nil {
		t.Fatal(err)
	}

	var trees []string

	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".") {
			trees = append(trees, entry.Name())
		}
	}

	return trees
}

// fileStep runs one step whose output holds content and files it, from a fresh build of provider.
func fileStep(t *testing.T, provider Provider, contentHash, content string) {
	t.Helper()

	req := stepRequest()
	req.ContentHash = contentHash
	bw := seededBuild(t, provider, "notes")
	res := mustRestore(t, bw, req)
	produceOutput(t, bw, req, content)

	err := bw.StoreStep(context.Background(), res.Key, req)
	if err != nil {
		t.Fatal(err)
	}
}

func TestStoreSweepsATreeNoEntryNamesAnyMore(t *testing.T) {
	t.Parallel()

	provider := stepCacheProvider(t, t.TempDir())
	p := provider.(*isolatingProvider)
	p.stepCache.maxEntries = 1
	p.store.grace = 0

	fileStep(t, provider, "first", "first bytes")

	before := storeTreesIn(t, p.store)
	if len(before) != 1 {
		t.Fatalf("store after one step = %v, want one tree", before)
	}

	fileStep(t, provider, "second", "second bytes")

	after := storeTreesIn(t, p.store)
	if len(after) != 1 || after[0] == before[0] {
		t.Fatalf("store after the first entry was evicted = %v, want only the second step's tree (the first was %s)", after, before[0])
	}
}

func TestStoreSweepSparesATreeYoungerThanItsGrace(t *testing.T) {
	t.Parallel()

	provider := stepCacheProvider(t, t.TempDir())
	p := provider.(*isolatingProvider)
	src := t.TempDir()

	err := os.WriteFile(filepath.Join(src, "f"), []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	digest, err := p.store.put(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}

	// Released by this index while another process sharing the root has just filed the same bytes, which this one cannot see.
	p.store.release([]string{digest})

	if !p.store.has(digest) {
		t.Fatal("a tree filed a moment ago was removed before anything could index it")
	}
}

// TestADurableRootDropsTheOldWholeTreeCaches: nothing reads cache/ and steps-cache/ since the store and the index replaced them, and they can hold gigabytes. cache/ goes only in the shape steps left it: hex-keyed entries and their staging leftovers.
func TestADurableRootDropsTheOldWholeTreeCaches(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	key := strings.Repeat("0a", 32)

	for _, dir := range []string{
		filepath.Join("cache", key, "tree"),
		filepath.Join("cache", key+stagedMarker+strings.Repeat("f1", 8)),
		filepath.Join("steps-cache", "entry"),
	} {
		err := os.MkdirAll(filepath.Join(root, dir), 0o750)
		if err != nil {
			t.Fatal(err)
		}
	}

	stepCacheProvider(t, root)

	for _, dir := range []string{"cache", "steps-cache"} {
		_, err := os.Stat(filepath.Join(root, dir))
		if err == nil {
			t.Errorf("%s/ survived; nothing reads it any more", dir)
		}
	}
}

// TestADurableRootSparesACacheDirItDidNotWrite: --workspace-root . in a project with its own cache/ must not wipe it, even beside something that looks like an old entry.
func TestADurableRootSparesACacheDirItDidNotWrite(t *testing.T) {
	t.Parallel()

	for name, plant := range map[string][]string{
		"a file":           {"notes.txt"},
		"a file and a key": {"notes.txt", strings.Repeat("0a", 32) + "/"},
		"a short hex dir":  {"abc123/"},
		"a hex-named file": {strings.Repeat("0a", 32)},
		"an uppercase key": {strings.Repeat("0A", 32) + "/"},
		"nothing":          nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			plantCache(t, root, plant)

			stepCacheProvider(t, root)

			_, err := os.Stat(filepath.Join(root, "cache"))
			if err != nil {
				t.Errorf("cache/ was removed: %v", err)
			}

			for _, child := range plant {
				_, err := os.Stat(filepath.Join(root, "cache", child))
				if err != nil {
					t.Errorf("cache/%s was removed: %v", child, err)
				}
			}
		})
	}
}

// plantCache makes root/cache holding children: a trailing / makes a directory, anything else a file.
func plantCache(t *testing.T, root string, children []string) {
	t.Helper()

	err := os.Mkdir(filepath.Join(root, "cache"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	for _, child := range children {
		path := filepath.Join(root, "cache", child)

		if strings.HasSuffix(child, "/") {
			err = os.MkdirAll(path, 0o750)
		} else {
			err = os.WriteFile(path, []byte("mine\n"), 0o600)
		}

		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestStoreBoundSparesTheTreeJustFiled: a tree bigger than the whole bound is still kept until the next one is filed, or the entry about to name it would be a miss before anything could hit it.
func TestStoreBoundSparesTheTreeJustFiled(t *testing.T) {
	t.Parallel()

	store, err := newTreeStore(copyBackend{}, t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}

	digests := make([]string, 0, 2)

	for _, content := range []string{"sixty bytes, well past a ten byte bound, first", "sixty bytes, well past a ten byte bound, second"} {
		src := t.TempDir()

		err = os.WriteFile(filepath.Join(src, "f"), []byte(content), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		digest, putErr := store.put(context.Background(), src)
		if putErr != nil {
			t.Fatal(putErr)
		}

		digests = append(digests, digest)
	}

	if store.has(digests[0]) || !store.has(digests[1]) {
		t.Errorf("first kept = %v, second kept = %v; want only the tree just filed", store.has(digests[0]), store.has(digests[1]))
	}
}

// TestStoreBoundEvictsTheLeastRecentlyUsed: a hit refreshes a tree, so the one evicted is the one used longest ago, not the one filed first.
func TestStoreBoundEvictsTheLeastRecentlyUsed(t *testing.T) {
	t.Parallel()

	store, err := newTreeStore(copyBackend{}, t.TempDir(), 25)
	if err != nil {
		t.Fatal(err)
	}

	put := func(content string) string {
		t.Helper()

		src := t.TempDir()

		writeErr := os.WriteFile(filepath.Join(src, "f"), []byte(content), 0o600)
		if writeErr != nil {
			t.Fatal(writeErr)
		}

		digest, putErr := store.put(context.Background(), src)
		if putErr != nil {
			t.Fatal(putErr)
		}

		return digest
	}

	first := put("ten bytes1")
	second := put("ten bytes2")

	// first filed an hour ago, second a minute after it; then first is used, and the hit is all that keeps it.
	filed := time.Now().Add(-time.Hour)
	for i, digest := range []string{first, second} {
		at := filed.Add(time.Duration(i) * time.Minute)

		chErr := os.Chtimes(filepath.Join(store.dir, digest), at, at)
		if chErr != nil {
			t.Fatal(chErr)
		}
	}

	err = store.materialize(context.Background(), first, filepath.Join(t.TempDir(), "hit"))
	if err != nil {
		t.Fatal(err)
	}

	put("ten bytes3")

	if !store.has(first) || store.has(second) {
		t.Errorf("used first kept = %v, unused second kept = %v; want the least recently used evicted", store.has(first), store.has(second))
	}
}

// TestStoreMeasuresATreeWhoseSizeWasNotRecorded: a size record lost (or a tree from before them) is measured, not counted as nothing, or the bound would never see it.
func TestStoreMeasuresATreeWhoseSizeWasNotRecorded(t *testing.T) {
	t.Parallel()

	store, err := newTreeStore(copyBackend{}, t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}

	src := t.TempDir()

	err = os.WriteFile(filepath.Join(src, "f"), []byte("12345"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	digest, err := store.put(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Remove(filepath.Join(store.dir, sizesDirName, digest))
	if err != nil {
		t.Fatal(err)
	}

	if got := store.size(digest); got != 5 {
		t.Errorf("size = %d, want the 5 bytes the tree holds", got)
	}
}

func TestStoreRefusesADigestThatIsAPath(t *testing.T) {
	t.Parallel()

	store, err := newTreeStore(copyBackend{}, t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}

	for _, digest := range []string{"", "..", "../escape", "ab/cd", "ABCD"} {
		_, pathErr := store.path(digest)
		if pathErr == nil {
			t.Errorf("path(%q) was accepted, want it refused", digest)
		}
	}
}

// TestStoreBoundReclaimsStagingASIGKILLLeft: a put or fetch killed mid-copy leaves its staging tree beside the trees, and nothing but the bound ever looks there. Only one a day old is taken: a younger one may be another process's copy on the shared default root.
func TestStoreBoundReclaimsStagingASIGKILLLeft(t *testing.T) {
	t.Parallel()

	store, err := newTreeStore(copyBackend{}, t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}

	stale := []string{".put" + stagedMarker + "0123456789abcdef", ".fetch" + stagedMarker + "fedcba9876543210"}
	fresh := ".put" + stagedMarker + "00000000000000aa"

	plantStaging(t, filepath.Join(store.dir, fresh), time.Now().Add(-store.grace-time.Hour))

	for _, name := range stale {
		plantStaging(t, filepath.Join(store.dir, name), time.Now().Add(-abandonedStagingAge-time.Minute))
	}

	src := t.TempDir()

	err = os.WriteFile(filepath.Join(src, "f"), []byte("filed"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.put(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range stale {
		if exists(filepath.Join(store.dir, name)) {
			t.Errorf("%s: still there; want an abandoned staging tree reclaimed", name)
		}
	}

	if !exists(filepath.Join(store.dir, fresh)) || !exists(filepath.Join(store.dir, sizesDirName)) {
		t.Errorf("staging younger than a day kept = %v, size records kept = %v; want both left alone",
			exists(filepath.Join(store.dir, fresh)), exists(filepath.Join(store.dir, sizesDirName)))
	}
}

// plantStaging leaves a half-copied staging tree last touched at, as a killed put or fetch does.
func plantStaging(t *testing.T, dir string, at time.Time) {
	t.Helper()

	err := os.MkdirAll(filepath.Join(dir, "half"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(dir, "half", "copied"), []byte("bytes"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Chtimes(dir, at, at)
	if err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// stallingBackend copies like copyBackend, but its first materialize backdates what it copied past any reclaim age and holds until released: a put still copying, as old as staging gets.
type stallingBackend struct {
	copyBackend

	stalled atomic.Bool
	copying chan string
	release chan struct{}
}

func (b *stallingBackend) materialize(ctx context.Context, src, dst string) error {
	err := b.copyBackend.materialize(ctx, src, dst)

	if b.stalled.CompareAndSwap(false, true) {
		old := time.Now().Add(-abandonedStagingAge - time.Hour)
		_ = os.Chtimes(dst, old, old)
		b.copying <- dst
		<-b.release
	}

	return err
}

// TestStoreBoundSparesStagingStillBeingCopied: age alone cannot tell a killed copy from a slow one, so a staging tree this process is still filling is never reclaimed, however old it looks — the bound a second put runs mid-copy would otherwise delete the first put's bytes under it.
func TestStoreBoundSparesStagingStillBeingCopied(t *testing.T) {
	t.Parallel()

	backend := &stallingBackend{copying: make(chan string), release: make(chan struct{})}

	store, err := newTreeStore(backend, t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}

	source := func(content string) string {
		src := t.TempDir()

		writeErr := os.WriteFile(filepath.Join(src, "f"), []byte(content), 0o600)
		if writeErr != nil {
			t.Fatal(writeErr)
		}

		return src
	}

	type filed struct {
		digest string
		err    error
	}

	slow := make(chan filed, 1)

	go func() {
		digest, putErr := store.put(context.Background(), source("slow copy"))
		slow <- filed{digest, putErr}
	}()

	staged := <-backend.copying

	_, err = store.put(context.Background(), source("quick copy"))
	if err != nil {
		t.Fatal(err)
	}

	survived := exists(staged)

	close(backend.release)

	got := <-slow
	if !survived || got.err != nil || !store.has(got.digest) {
		t.Fatalf("staging mid-copy survived the bound = %v, the slow put = %v, filed = %v; want it spared and filed", survived, got.err, store.has(got.digest))
	}
}
