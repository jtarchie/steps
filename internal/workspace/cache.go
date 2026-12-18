package workspace

// The cross-build resource cache: a fetched version is kept so the next build need not fetch it again.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/jtarchie/steps/internal/wire"
)

// resourceCache indexes one tree per fetched version, keyed by everything that determines what a fetch produces, in the store or in docker (heldcache.go): baggageclaim's resource caches, so a second build need not pay the network again.
type resourceCache struct {
	backend    treeBackend
	store      *treeStore
	index      CacheIndex
	maxEntries int
	// rootID names the workspace root an inline tree was filed from. The index is the state database and outlives a root, and a new or emptied root has always meant an empty cache.
	rootID string
	// inlineMax is the largest tar filed in the index row itself; zero files every tree in the store.
	inlineMax int
}

// Fetch files only after fetch succeeded, so a failed fetch caches nothing; everything but the fetch is best-effort, since an optimization that can fail a build is a liability.
func (c *resourceCache) Fetch(ctx context.Context, key, dst string, fetch func() error) error {
	if c.restore(ctx, key, dst) {
		return nil
	}

	err := fetch()
	if errors.Is(err, errFiledHeld) {
		return nil
	}

	if err != nil {
		return err
	}

	c.file(ctx, key, dst)

	return nil
}

// restore replaces dst with a copy of the stored tree the entry names, reporting whether it managed to. Staged beside dst, so a failed restore leaves the empty directory the caller created for its fetch exactly as it was.
func (c *resourceCache) restore(ctx context.Context, key, dst string) bool {
	records, err := c.index.CacheEntry(ctx, kindResource, key)
	if err != nil {
		slog.WarnContext(ctx, "workspace.cache_lookup_failed", "key", key, "error", err)

		return false
	}

	// A tree docker holds is fetchHeld's to answer.
	record, ok := records[resourceHeldKey]
	if !ok || record.Holder != "" {
		return false
	}

	err = replaceTree(dst, c.backend.remove, func(staged string) error {
		if record.Inline != "" {
			return c.unpackInline(ctx, record, staged)
		}

		return c.store.materialize(ctx, record.Digest, staged)
	})
	if err != nil {
		slog.WarnContext(ctx, "workspace.cache_restore_failed", "key", key, "error", err)

		return false
	}

	c.touch(ctx, key)

	slog.DebugContext(ctx, "workspace.cache_hit", "key", key)

	return true
}

// touch keeps a version fetched once and reused daily from being evicted for being old.
func (c *resourceCache) touch(ctx context.Context, key string) {
	err := c.index.TouchCacheEntry(ctx, kindResource, key)
	if err != nil {
		slog.DebugContext(ctx, "workspace.cache_touch_failed", "key", key, "error", err)
	}
}

// file puts a freshly fetched directory in the store and points the entry at it.
func (c *resourceCache) file(ctx context.Context, key, src string) {
	if record, ok := packInline(src, c.inlineMax); ok && c.rootID != "" {
		// Name is a holder's name for a held tree; an inline one has no holder, so it carries the root that filed it.
		record.Name = c.rootID
		c.point(ctx, key, record)

		return
	}

	digest, err := c.store.put(ctx, src)
	if err != nil {
		slog.WarnContext(ctx, "workspace.cache_store_failed", "key", key, "error", err)

		return
	}

	c.point(ctx, key, CachedTree{Digest: digest})
}

// point indexes a resource entry as record's tree, then removes the trees it and the count bound released.
func (c *resourceCache) point(ctx context.Context, key string, record CachedTree) {
	released, err := c.index.RecordCacheEntry(ctx, kindResource, key, map[string]CachedTree{resourceHeldKey: record}, c.maxEntries)
	if err != nil {
		slog.WarnContext(ctx, "workspace.cache_store_failed", "key", key, "error", err)

		return
	}

	c.store.release(released)

	slog.DebugContext(ctx, "workspace.cache_store", "key", key, "held", record.Holder != "")
}

// inlineTreeMax is the largest tar the index keeps in a row. A cron tick or a webhook body is a few hundred bytes; a checkout belongs in the store, and the state database must not grow by one per version.
const inlineTreeMax = 1 << 20

var errInlineTooBig = errors.New("the tree is over the inline bound")

// cappedBuffer fails the write that would pass max, so a large tree stops being packed at the bound.
type cappedBuffer struct {
	bytes.Buffer

	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		return 0, errInlineTooBig
	}

	return b.Buffer.Write(p) //nolint:wrapcheck // a bytes.Buffer write never fails
}

// packInline is src as an index row's own tree, when it is small enough and holds nothing a tar refuses. Any failure is a tree for the store, which reports its own.
func packInline(src string, limit int) (CachedTree, bool) {
	if limit <= 0 {
		return CachedTree{}, false
	}

	packed := &cappedBuffer{max: limit}

	// The store refuses a symlinked source by name; packing one here would file whatever it points at.
	err := rejectSymlinkSrc(src)
	if err == nil {
		err = wire.PackTree(packed, src)
	}

	if err != nil {
		return CachedTree{}, false
	}

	digest, err := digestTree(src)
	if err != nil {
		return CachedTree{}, false
	}

	return CachedTree{Digest: digest, Inline: packed.String()}, true
}

// unpackInline writes a row's tree to dst and proves it is the bytes the row names, as the store does for its own (#119).
func (c *resourceCache) unpackInline(ctx context.Context, record CachedTree, dst string) error {
	if record.Name != c.rootID {
		return fmt.Errorf("%w: another workspace root filed it", errStoreTreeGone)
	}

	err := c.backend.createEmpty(ctx, dst)
	if err != nil {
		return err
	}

	err = wire.UnpackTree(strings.NewReader(record.Inline), dst, wire.UnpackOptions{MaxBytes: inlineTreeMax, MaxEntries: inlineTreeMax})
	if err != nil {
		return fmt.Errorf("unpacking an inline tree: %w", err)
	}

	got, err := digestTree(dst)
	if err != nil || got != record.Digest {
		return fmt.Errorf("%w: the inline tree hashes %q, its row says %q (%w)", errStoreTreeGone, got, record.Digest, err)
	}

	return nil
}

// rootIDName is the file under a workspace root holding its id.
const rootIDName = "cache-id"

// rootID reads the id of the workspace root at root, making one the first time. Empty when it can be neither read nor written, which files nothing inline.
func rootID(root string) string {
	path := filepath.Join(root, rootIDName)

	data, err := os.ReadFile(path) //nolint:gosec // a file this package wrote under its own root
	if err == nil && len(data) > 0 {
		return string(data)
	}

	id := newInvocationToken() + newInvocationToken()

	err = os.WriteFile(path, []byte(id), 0o600)
	if err != nil {
		slog.Warn("workspace.cache_id_failed", "root", root, "error", err)

		return ""
	}

	return id
}
