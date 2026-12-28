package shell

// Copying a few named files out of a step's container, for a check this machine makes of outputs that stay on the step's worker (steps#412).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// MaxCopyOutBytes caps one file CopyOut brings here; a check names a manifest, not a payload.
const MaxCopyOutBytes = 16 << 20

// ErrCopyOutTooLarge is a file past MaxCopyOutBytes.
var ErrCopyOutTooLarge = errors.New("is above the limit for a check to read from a worker")

// OutputHolder is a runner whose step's outputs can stay where its commands ran rather than under this machine's copy of the tree.
type OutputHolder interface {
	HoldsOutputs() bool
}

// HoldsOutputs reports whether runner keeps its step's outputs off this machine, so a reader here must ask the runner for them.
func HoldsOutputs(runner Runner) bool {
	holder, ok := runner.(OutputHolder)

	return ok && holder.HoldsOutputs()
}

// CopyOut lays files, paths in the step's directory, out under a new temporary directory as the step's own would have them: a directory as a directory, an empty file empty, a missing one absent, so a check written against a directory judges the copy unchanged. up is the way from where runner's commands start to the step's directory ("" when they start in it, "../" under a one-level dir:). The caller removes the directory, which is returned even on error.
func CopyOut(ctx context.Context, runner Runner, up string, files []string) (string, error) {
	dir, err := os.MkdirTemp("", "steps-copyout-")
	if err != nil {
		return "", fmt.Errorf("%w", err)
	}

	// Read-only, so a venue brings nothing home for it.
	ctx = ReadOnly(ctx)
	runner = runner.WithLabel("")

	for _, file := range files {
		quoted := "'" + strings.ReplaceAll(up+file, "'", `'\''`) + "'"
		dst := filepath.Join(dir, filepath.FromSlash(file))

		kind, err := RunCapture(ctx, runner, fmt.Sprintf("if [ -d %[1]s ]; then echo d; elif [ -e %[1]s ]; then echo f; else echo m; fi", quoted))
		if err != nil {
			return dir, fmt.Errorf("%s: %w", file, err)
		}

		switch strings.TrimSpace(string(kind)) {
		case "m":
			continue
		case "d":
			err = os.MkdirAll(dst, 0o750)
		default:
			err = copyOutFile(ctx, runner, quoted, dst)
		}

		if err != nil {
			return dir, fmt.Errorf("%s: %w", file, err)
		}
	}

	return dir, nil
}

func copyOutFile(ctx context.Context, runner Runner, quoted, dst string) error {
	body, err := RunCapture(ctx, runner, fmt.Sprintf("head -c %d %s", MaxCopyOutBytes+1, quoted))
	if err != nil {
		return err
	}

	if len(body) > MaxCopyOutBytes {
		return fmt.Errorf("%w of %d bytes", ErrCopyOutTooLarge, MaxCopyOutBytes)
	}

	err = os.MkdirAll(filepath.Dir(dst), 0o750)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	err = os.WriteFile(dst, body, 0o600)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	return nil
}
