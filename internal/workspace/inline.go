package workspace

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/jtarchie/steps/internal/wire"
)

// inlineHoldMax is the largest tar a placed build carries in a run's record. Smaller than inlineTreeMax because each run keeps its own copy, where the cache keeps one per version.
const inlineHoldMax = 64 << 10

// inlineRootID stands in for a workspace root's id where the root is throwaway: the state database is all a placed daemon keeps, so its small trees outlive the directory.
const inlineRootID = "placed"

// holdInline turns the small tree just fetched for name into a held artifact whose bytes the run's record carries, so nothing stays in the build tree and a worker is sent it from memory. A tree it cannot carry is left where the fetch put it.
func (b *isolatingBuild) holdInline(ctx context.Context, name string) {
	if !b.placed || b.keepFiles {
		return
	}

	if _, held := b.remoteArtifact(name); held {
		return
	}

	record, ok := packInline(filepath.Join(b.artifacts, name), inlineHoldMax)
	if !ok {
		return
	}

	err := b.HoldRemote(name, b.inlineArtifact(record))
	if err != nil {
		slog.WarnContext(ctx, "workspace.inline_hold_failed", "artifact", name, "error", err)
	}
}

func (b *isolatingBuild) inlineArtifact(record heldRecord) RemoteArtifact {
	return RemoteArtifact{Digest: record.Digest, inline: record.Inline, Pull: func(_ context.Context, dst string) error {
		return fillInline(record, dst)
	}}
}

// Inline reports a tree this process carries itself, which no worker holds.
func (r RemoteArtifact) Inline() bool { return r.inline != "" }

// shelved reports a tree this machine's store has.
func (r RemoteArtifact) shelved() bool { return r.Holder == "" && !r.Inline() }

// fillInline writes a record's own tree to dst, an empty directory, and proves it is the bytes the record names, as the store does for its own (#119).
func fillInline(record heldRecord, dst string) error {
	err := wire.UnpackTree(strings.NewReader(record.Inline), dst, wire.UnpackOptions{MaxBytes: inlineTreeMax, MaxEntries: inlineTreeMax})
	if err != nil {
		return fmt.Errorf("unpacking an inline tree: %w", err)
	}

	got, err := digestTree(dst)
	if err != nil || got != record.Digest {
		return fmt.Errorf("%w: the inline tree hashes %q, its row says %q (%w)", errStoreTreeGone, got, record.Digest, err)
	}

	return nil
}

func compressInline(tree string) []byte {
	if tree == "" {
		return nil
	}

	var packed bytes.Buffer

	writer := gzip.NewWriter(&packed)
	_, _ = io.WriteString(writer, tree)
	_ = writer.Close()

	return packed.Bytes()
}

func expandInline(packed []byte) (string, error) {
	if len(packed) == 0 {
		return "", nil
	}

	reader, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return "", fmt.Errorf("%w", err)
	}

	tree, err := io.ReadAll(io.LimitReader(reader, inlineTreeMax))
	if err != nil {
		return "", fmt.Errorf("%w", err)
	}

	return string(tree), nil
}
