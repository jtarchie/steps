package workspace

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// maxHeldFileBytes caps one file read from the worker holding its tree (steps#412); a larger one brings the tree home, where its reader's own limit applies.
const maxHeldFileBytes = 16 << 20

// ReadHeldFiles reads each file this process needs from the worker holding its input, and reports the inputs that must still come home whole: those already in here, and any whose file its holder could not hand over (a link, a missing or oversized file), so the reader here answers for it as it always has.
func ReadHeldFiles(ctx context.Context, bw BuildWorkspace, here, files []string) ([]string, map[string][]byte) {
	read := map[string][]byte{}

	for _, file := range files {
		input := TopInput(file)
		if input == "" || slices.Contains(here, input) {
			continue
		}

		body, held, err := bw.ReadHeld(ctx, input, strings.TrimPrefix(path.Clean(file), input+"/"), maxHeldFileBytes)
		if !held || err != nil {
			here = append(here, input)

			continue
		}

		read[path.Clean(file)] = body
	}

	// A file read before a later one sent its input home is in that copy already.
	maps.DeleteFunc(read, func(file string, _ []byte) bool { return slices.Contains(here, TopInput(file)) })

	return here, read
}

// WriteHeldFiles lays each file read from a holder out under dir as the step's directory would have it.
func WriteHeldFiles(dir string, files map[string][]byte) error {
	for file, body := range files {
		dst := filepath.Join(dir, filepath.FromSlash(file))

		err := os.MkdirAll(filepath.Dir(dst), 0o750)
		if err == nil {
			err = os.WriteFile(dst, body, 0o600)
		}

		if err != nil {
			return fmt.Errorf("placing %s, read from its worker: %w", file, err)
		}
	}

	return nil
}

// TopInput is the first element of rel, the step directory entry it lies under, or "" for a path naming no entry.
func TopInput(rel string) string {
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return ""
	}

	first, _, _ := strings.Cut(clean, "/")

	return first
}
