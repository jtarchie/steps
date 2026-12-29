package store

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"io"
)

// ZipOutput compresses one piece of a kept output, or answers it as it came with false when that would not make it smaller. Command output shrinks about eightfold, and it is the largest thing a run keeps besides its agents' turns (steps#446).
func ZipOutput(chunk []byte) ([]byte, bool) {
	var zipped bytes.Buffer

	// Neither call can fail: the writer is a buffer.
	writer := zlib.NewWriter(&zipped)
	_, _ = writer.Write(chunk)
	_ = writer.Close()

	if zipped.Len() >= len(chunk) {
		return chunk, false
	}

	return zipped.Bytes(), true
}

// UnzipOutput is ZipOutput undone.
func UnzipOutput(chunk []byte, zipped bool) ([]byte, error) {
	if !zipped {
		return chunk, nil
	}

	reader, err := zlib.NewReader(bytes.NewReader(chunk))
	if err != nil {
		return nil, fmt.Errorf("could not decompress a kept output: %w", err)
	}

	whole, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("could not decompress a kept output: %w", err)
	}

	return whole, nil
}
