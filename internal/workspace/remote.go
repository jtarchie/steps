package workspace

// Artifacts held elsewhere (steps#138, rung 2).
//
// A placed step's outputs stay on the worker that produced them. The build
// records that — the digest and who holds it — and brings the bytes home
// only when something here reads them: a step materializing the artifact as
// an input, a cache that lives on this disk, an in-process reader. Until
// then the orchestrator is one holder among the workers, and not this one.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jtarchie/steps/internal/config"
)

// HoldLedger keeps what a build tree holds elsewhere past the process that made the holds: a resume or a replay continues from another one. It is the run's row in the state database, never a file in the tree, so a failed run's tree need not stay on disk to carry it (steps#412).
type HoldLedger interface {
	// SaveHolds replaces tree's record; filed says the tree was removed with every artifact in holds.
	SaveHolds(tree string, filed bool, holds []byte) error
	// Holds is tree's last record, nil when it has none.
	Holds(tree string) ([]byte, error)
}

// heldRecord is a RemoteArtifact without its Pull, which only the pipeline can make.
type heldRecord struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
	Holder string `json:"holder"`
	// Inline is the tree itself as a tar: a cache entry's, in the index row, or a held artifact's no worker holds.
	Inline string `json:"-"`
	// Tree is Inline as a run's record keeps it, compressed, since a tar of a few small files is mostly padding.
	Tree []byte `json:"tree,omitempty"`
}

// RemoteArtifact is where an artifact's bytes are when they are not here.
type RemoteArtifact struct {
	// Name is the output the producing step declared, before any output_mapping; empty means the artifact's own name. The digest does not depend on it.
	Name string
	// Digest names the tree as the holder filed it: treedigest's, the name a local copy of it has too, which the holder proves before handing it back.
	Digest string
	// Holder is the worker, as the mapping was written, for the error that
	// names it when the tree cannot be brought home.
	Holder string
	// Pull fills dst — an existing, empty directory the build created — with
	// the tree. Injected rather than imported: this package does not know
	// how a worker is dialled, and must not.
	Pull func(ctx context.Context, dst string) error
	// inline is the tree itself, for one the run's record carries; Holder is then empty.
	inline string
}

// HoldRemote: whatever this build held locally under
// name is superseded by what the worker holds. Called AFTER the step's
// Capture, which files the local directory — empty, for a deferred output —
// and drops any older hold; this replaces that copy, and the first reader
// pulls, so nothing here has to know which outputs were kept.
func (b *isolatingBuild) HoldRemote(name string, remote RemoteArtifact) error {
	err := config.ValidateArtifactPath(name)
	if err != nil {
		return fmt.Errorf("remote artifact %q: %w", name, err)
	}

	if remote.Digest == "" || remote.Pull == nil {
		return fmt.Errorf("remote artifact %q: no digest or no way to pull it", name)
	}

	// The local copy — a get's empty resource directory, or an earlier
	// producer's tree — would otherwise be read as the artifact by anything
	// that looked before pulling.
	err = b.backend.remove(filepath.Join(b.artifacts, name))
	if err != nil {
		return fmt.Errorf("remote artifact %q: replacing the local copy: %w", name, err)
	}

	b.remoteMu.Lock()

	if b.remote == nil {
		b.remote = map[string]RemoteArtifact{}
	}

	maps.DeleteFunc(b.remote, func(held string, _ RemoteArtifact) bool { return isPart(held, []string{name}) })

	b.remote[name] = remote
	err = b.saveHeld(false)
	b.remoteMu.Unlock()

	b.forgetDigests([]string{name})

	if err != nil {
		return fmt.Errorf("remote artifact %q: %w", name, err)
	}

	return nil
}

func (b *isolatingBuild) ReadHeld(ctx context.Context, name, rel string, limit int) ([]byte, bool, error) {
	b.remoteMu.Lock()
	remote, ok := b.remote[name]
	b.remoteMu.Unlock()

	holds, _ := ctx.Value(holdsKey{}).(Holds)
	if !ok || remote.Holder == "" || holds.Read == nil {
		return nil, false, nil
	}

	body, there, err := holds.Read(ctx, remote.Holder, remote.Digest, rel, limit)
	if err != nil {
		return nil, true, fmt.Errorf("artifact %q is held by worker %s: %w", name, remote.Holder, err)
	}

	if there {
		slog.InfoContext(ctx, "workspace.read_held", "artifact", name, "holder", remote.Holder, "file", rel, "bytes", len(body))
	}

	return body, there, nil
}

// saveHeld writes every current hold, with remoteMu held; filed is Shelve's, once the tree holds nothing else.
func (b *isolatingBuild) saveHeld(filed bool) error {
	if b.ledger == nil {
		return nil
	}

	records := make(map[string]heldRecord, len(b.remote))
	for name, remote := range b.remote {
		records[name] = heldRecord{Name: remote.Name, Digest: remote.Digest, Holder: remote.Holder, Tree: compressInline(remote.inline)}
	}

	data, err := json.Marshal(records)
	if err != nil {
		return fmt.Errorf("recording what workers hold: %w", err)
	}

	err = b.ledger.SaveHolds(filepath.Base(b.root), filed, data)
	if err != nil {
		return fmt.Errorf("recording what workers hold: %w", err)
	}

	return nil
}

// RestoreHeld takes the ledger this build records its holds in, and reads back what a previous process recorded there for this tree. A record whose artifact is on disk again is stale (a later capture or fetch replaced it, or a pull landed) and is skipped, which is also what makes not rewriting the record on every forget safe.
func (b *isolatingBuild) RestoreHeld(ledger HoldLedger, pull func(holder, digest string) func(context.Context, string) error) error {
	b.ledger = ledger
	if ledger == nil {
		return nil
	}

	records, err := b.recordedHolds(ledger)
	if err != nil {
		return fmt.Errorf("reading what workers hold for %s: %w", b.root, err)
	}

	b.remoteMu.Lock()
	defer b.remoteMu.Unlock()

	if b.remote == nil {
		b.remote = map[string]RemoteArtifact{}
	}

	for name, record := range records {
		if b.staleHold(name, record) {
			continue
		}

		if record.Inline != "" {
			b.remote[name] = b.inlineArtifact(record)

			continue
		}

		// No holder is the store beside the tree; one that lost the tree leaves the artifact absent, which a resume refuses before it gets here (ShelvedGone).
		if record.Holder == "" {
			if b.shelf != nil && b.shelf.has(record.Digest) {
				b.remote[name] = RemoteArtifact{Name: record.Name, Digest: record.Digest, Pull: b.shelf.pull(record.Digest)}
			}

			continue
		}

		b.remote[name] = RemoteArtifact{Name: record.Name, Digest: record.Digest, Holder: record.Holder, Pull: pull(record.Holder, record.Digest)}
	}

	return nil
}

func (b *isolatingBuild) recordedHolds(ledger HoldLedger) (map[string]heldRecord, error) {
	data, err := ledger.Holds(filepath.Base(b.root))
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	// ponytail: a run that failed before steps#412 recorded its holds in the tree; read until no such tree can be left (its pins last 48h), then delete.
	if len(data) == 0 {
		data, _ = os.ReadFile(filepath.Join(b.root, "held.json"))
	}

	return decodeHolds(data)
}

func decodeHolds(data []byte) (map[string]heldRecord, error) {
	if len(data) == 0 {
		return nil, nil //nolint:nilnil // no record is no holds, and ranging a nil map is that
	}

	var records map[string]heldRecord

	err := json.Unmarshal(data, &records)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	for name, record := range records {
		record.Inline, err = expandInline(record.Tree)
		if err != nil {
			return nil, fmt.Errorf("artifact %q: %w", name, err)
		}

		record.Tree = nil
		records[name] = record
	}

	return records, nil
}

func (b *isolatingBuild) staleHold(name string, record heldRecord) bool {
	if config.ValidateArtifactPath(name) != nil || record.Digest == "" {
		return true
	}

	_, err := os.Lstat(filepath.Join(b.artifacts, name))

	return err == nil
}

func (b *isolatingBuild) remoteArtifact(name string) (RemoteArtifact, bool) {
	b.remoteMu.Lock()
	defer b.remoteMu.Unlock()

	remote, ok := b.remote[name]

	return remote, ok
}

// forgetRemote drops the records of artifacts whose bytes are now here, or
// are gone: a restored cache entry, a reset, a pull that landed.
func (b *isolatingBuild) forgetRemote(names []string) {
	b.remoteMu.Lock()
	defer b.remoteMu.Unlock()

	maps.DeleteFunc(b.remote, func(held string, _ RemoteArtifact) bool {
		return slices.Contains(names, held) || isPart(held, names)
	})
}

// remoteNames lists every artifact held elsewhere, for a listing that must
// see the whole store.
func (b *isolatingBuild) remoteNames() []string {
	b.remoteMu.Lock()
	defer b.remoteMu.Unlock()

	names := make([]string, 0, len(b.remote))
	for name := range b.remote {
		// A part of a collection is no artifact of its own, and its parent's directory is here.
		if !strings.Contains(name, "/") {
			names = append(names, name)
		}
	}

	return names
}

// ensureLocal brings an artifact home if a worker holds it; a holder that lost the tree fails by name, since running the reader against nothing is worse. Concurrent readers (in_parallel: branches sharing an input) pull once and the rest wait, since a second pull fetches the same tree again; a waiter whose pull failed tries again rather than inherit what may be the first reader's own cancellation.
func (b *isolatingBuild) ensureLocal(ctx context.Context, name, why string) error {
	err := b.partsHome(ctx, name, why)
	if err != nil {
		return err
	}

	for {
		remote, pending, ok := b.claimPull(name)
		if !ok {
			return nil
		}

		if pending == nil {
			return b.pull(ctx, name, remote, why)
		}

		select {
		case <-pending:
		case <-ctx.Done():
			return fmt.Errorf("artifact %q: waiting for it to be brought home: %w", name, ctx.Err())
		}
	}
}

// claimPull reports whether name is held elsewhere and, if so, either a pull
// already in flight to wait for or — pending nil — the caller's turn to pull.
func (b *isolatingBuild) claimPull(name string) (remote RemoteArtifact, pending <-chan struct{}, ok bool) {
	b.remoteMu.Lock()
	defer b.remoteMu.Unlock()

	remote, ok = b.remote[name]
	if !ok {
		return remote, nil, false
	}

	if done, busy := b.pulling[name]; busy {
		return remote, done, true
	}

	if b.pulling == nil {
		b.pulling = map[string]chan struct{}{}
	}

	b.pulling[name] = make(chan struct{})

	return remote, nil, true
}

func (b *isolatingBuild) pull(ctx context.Context, name string, remote RemoteArtifact, why string) error {
	defer func() {
		b.remoteMu.Lock()
		defer b.remoteMu.Unlock()

		close(b.pulling[name])
		delete(b.pulling, name)
	}()

	dst := filepath.Join(b.artifacts, name)

	// A part of a collection whose cell came from the cache was never captured, so nothing made the directories above it.
	err := os.MkdirAll(filepath.Dir(dst), 0o750)
	if err != nil {
		return fmt.Errorf("artifact %q: %w", name, err)
	}

	// Staged: staleHold takes an artifact on disk as landed, so one filled in place and cut short would be a truncated input a resume accepts.
	err = replaceTree(dst, b.backend.remove, func(staged string) error {
		createErr := b.backend.createEmpty(ctx, staged)
		if createErr != nil {
			return createErr
		}

		return remote.Pull(ctx, staged)
	})
	if err != nil {
		if remote.Inline() {
			return fmt.Errorf("artifact %q could not be written out of the run's record: %w", name, err)
		}

		if remote.Holder == "" {
			return fmt.Errorf("artifact %q was filed in the store and could not be restored: %w", name, err)
		}

		return fmt.Errorf("artifact %q is held by worker %s and could not be brought home: %w", name, remote.Holder, err)
	}

	b.forgetRemote([]string{name})
	b.forgetDigests([]string{name})

	// The copy nobody who placed every step expects (steps#412): said with its reader, so the log is the list of what still comes home and why.
	if remote.Holder != "" {
		slog.InfoContext(ctx, "workspace.brought_home", "artifact", name, "holder", remote.Holder, "digest", remote.Digest, "why", why)
	}

	return nil
}

// stepLabel is the step a space directory was made for: steps/NN-label, less the counter.
func stepLabel(dir string) string {
	_, label, found := strings.Cut(filepath.Base(dir), "-")
	if !found {
		return filepath.Base(dir)
	}

	return label
}
