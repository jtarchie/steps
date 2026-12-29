package venue

// Bringing a tree home from the worker that holds it (steps#138, rung 2): a deferred fetch left a step's outputs on a docker+ worker, filed under their digests, and this lands one where the caller says, checked against its digest.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/jtarchie/steps/internal/wire"
)

// Pull fills dst, an existing empty directory, with the tree the worker at holder holds under digest, and reports the bytes that crossed. A worker that no longer holds it is an error naming the worker; the caller decides what a lost holder costs. holder is a URL string, and stays one: it is recorded on an artifact and parsed on whichever step reads it later, which is a real serialized identity (see asStatic) rather than the resolve-to-dial handoff NewRunner takes as a struct.
func Pull(ctx context.Context, holder, digest, dst string) (int64, error) {
	worker, err := ParseWorker(holder)
	if err != nil {
		return 0, err
	}

	if !worker.dockerPlus() {
		return 0, fmt.Errorf("worker %s: %w", worker.Address(), errHoldsNothing)
	}

	err = mayLand(ctx, worker, "an artifact")
	if err != nil {
		return 0, err
	}

	received, err := pullPlus(ctx, worker, digest, dst)
	if err != nil {
		return 0, fmt.Errorf("worker %s: %w", worker.Address(), err)
	}

	return received, nil
}

// ReadHeld reads one regular file, at most limit bytes, out of the tree the worker at holder holds under digest, without bringing the tree home (steps#412). rel is a clean slash path inside the tree.
func ReadHeld(ctx context.Context, holder, digest, rel string, limit int64) ([]byte, error) {
	worker, err := ParseWorker(holder)
	if err != nil {
		return nil, err
	}

	if !worker.dockerPlus() {
		return nil, fmt.Errorf("worker %s: %w", worker.Address(), errHoldsNothing)
	}

	// The archive endpoint resolves a path as the container would, so a dotted one is never handed to it.
	if !fs.ValidPath(rel) || rel == "." {
		return nil, fmt.Errorf("%s: %w", rel, fs.ErrInvalid)
	}

	body, err := readPlus(ctx, worker, digest, rel, limit)
	if err != nil && ctx.Err() == nil && !answered(err) {
		// A tunnel that dropped mid-read is dialed again: a load_var: has no copy here to fall back on.
		body, err = readPlus(ctx, worker, digest, rel, limit)
	}

	if err != nil {
		return nil, fmt.Errorf("worker %s: %w", worker.Address(), err)
	}

	return body, nil
}

// answered reports whether a failed read is the holder's own answer, which asking again cannot change.
func answered(err error) bool {
	return errors.Is(err, ErrNotAFile) || errors.Is(err, ErrTooLarge) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotHeld)
}

// fetchLimits bounds every tree a worker sends home; a var so a test can make one too large without writing 64GB.
var fetchLimits = wire.FetchLimits

// errHoldsNothing is a Pull from a worker that keeps nothing between steps: an ssh:// worker brings every output home.
var errHoldsNothing = errors.New("an ssh:// worker holds nothing to pull")
