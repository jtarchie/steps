package shell

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A spill directory swapped for a link out of its parent is refused where the file would be created: the capture degrades to a cut, and nothing is written through the link.
func TestCaptureDoesNotSpillThroughALinkOutOfItsParent(t *testing.T) {
	t.Parallel()

	outside := t.TempDir()
	spill := filepath.Join(t.TempDir(), "spill")

	err := os.Symlink(outside, spill)
	if err != nil {
		t.Fatal(err)
	}

	capture := NewCapture(8, spill)
	_, _ = capture.Write([]byte(strings.Repeat("x", 64)))

	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Errorf("%d entries were written through the link (%v)", len(entries), err)
	}

	if got := capture.Result(); !strings.HasPrefix(got, "xxxxxxxx") || strings.Contains(got, outside) {
		t.Errorf("capture = %q, want the head, cut, and no pointer into the linked directory", got)
	}
}

// A link that stays inside the parent is the step's own business, and a plain directory spills as it always did.
func TestCaptureSpillsIntoItsDirectory(t *testing.T) {
	t.Parallel()

	spill := filepath.Join(t.TempDir(), "spill")

	err := os.Mkdir(spill, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	capture := NewCapture(8, spill)
	_, _ = capture.Write([]byte(strings.Repeat("x", 64)))

	if got := readOneSpillFile(t, spill); got != strings.Repeat("x", 64) {
		t.Errorf("spill file = %q", got)
	}

	if got := capture.Result(); !strings.Contains(got, spill) {
		t.Errorf("capture = %q, want a pointer to the file under %s", got, spill)
	}
}
