package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
)

// GatherHeld makes a collected artifact one tree again once its cells are done: held whole where the cells left their parts, when one worker has them all, and otherwise brought home. Until it runs, a reader of name would see only the parts that are here.
func (b *isolatingBuild) GatherHeld(ctx context.Context, name string) error {
	// The block reset name before its cells ran, so a tree held as name itself is one cell's, filed over every other's.
	if _, whole := b.remoteArtifact(name); whole {
		return fmt.Errorf("collected artifact %q: %w", name, ErrFiledWhole)
	}

	parts := b.partsOf(name)
	if len(parts) == 0 {
		return nil
	}

	remote, ok := b.compose(ctx, name, parts)
	if ok {
		return b.HoldRemote(name, remote)
	}

	return b.partsHome(ctx, name, "its cells' parts are not all on one worker that could put them together")
}

// partsOf are the trees workers hold inside name, by their directory in it.
func (b *isolatingBuild) partsOf(name string) map[string]RemoteArtifact {
	b.remoteMu.Lock()
	defer b.remoteMu.Unlock()

	parts := map[string]RemoteArtifact{}

	for held, remote := range b.remote {
		if dir, inside := strings.CutPrefix(held, name+"/"); inside {
			parts[dir] = remote
		}
	}

	return parts
}

func (b *isolatingBuild) partsHome(ctx context.Context, name, why string) error {
	for dir := range b.partsOf(name) {
		err := b.ensureLocal(ctx, name+"/"+dir, why)
		if err != nil {
			return err
		}
	}

	return nil
}

// compose asks the one worker holding every part to put them together; not ok for anything it cannot, which costs a copy here and never the artifact.
func (b *isolatingBuild) compose(ctx context.Context, name string, parts map[string]RemoteArtifact) (RemoteArtifact, bool) {
	holds, ok := holdsFrom(ctx)
	if !ok || holds.Compose == nil {
		return RemoteArtifact{}, false
	}

	digests, err := emptyDirs(filepath.Join(b.artifacts, name))
	if err != nil {
		return RemoteArtifact{}, false
	}

	holder := ""

	for dir, part := range parts {
		if part.Holder == "" || (holder != "" && part.Holder != holder) {
			return RemoteArtifact{}, false
		}

		holder, digests[dir] = part.Holder, part.Digest
	}

	digest, err := holds.Compose(ctx, holder, digests)
	if err != nil {
		slog.WarnContext(ctx, "workspace.compose_failed", "artifact", name, "holder", holder, "error", err)

		return RemoteArtifact{}, false
	}

	return RemoteArtifact{Digest: digest, Holder: holder, Pull: holds.Pull(holder, digest)}, true
}

// ErrFiledWhole is steps losing a matrix's outputs, not a step failing: no try: tolerates it.
var ErrFiledWhole = errors.New("a cell's output was filed as the whole artifact instead of under the cell's own directory, so the other cells' outputs are lost; this is a bug in steps, not in the pipeline")

var errPartHere = errors.New("a part of the tree is on this machine")

// emptyDirs are the directories under root, each with no digest, for a tree with nothing else in it: a cell that produced nothing still leaves its directory.
func emptyDirs(root string) (map[string]string, error) {
	dirs := map[string]string{}

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}

		if !entry.IsDir() {
			return errPartHere
		}

		rel, err := filepath.Rel(root, path)
		dirs[filepath.ToSlash(rel)] = ""

		return err //nolint:wrapcheck // the caller only asks whether it could
	})
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	return dirs, nil
}

// isPart reports whether held is a tree inside one of names.
func isPart(held string, names []string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(held, name+"/") })
}
