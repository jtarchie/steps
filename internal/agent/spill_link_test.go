package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jtarchie/steps/internal/agent/tree"
)

// The spill directory is made, and written, through the workspace: a link planted at its name that leads out is neither adopted nor followed.
func TestTheSpillDirectoryDoesNotFollowALinkOutOfTheWorkspace(t *testing.T) {
	t.Parallel()

	outside, dir := t.TempDir(), t.TempDir()
	planted := filepath.Join(dir, tree.SpillDirName)

	err := os.Symlink(outside, planted)
	if err != nil {
		t.Fatal(err)
	}

	if got := newToolOutputSpillDir(context.Background(), dir, "worker"); got != "" {
		t.Errorf("newToolOutputSpillDir adopted a link out of the workspace: %q", got)
	}

	if path, ok := spillToFile(context.Background(), "content", planted); ok {
		t.Errorf("spillToFile wrote %s through a link out of the workspace", path)
	}

	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Errorf("%d entries were written through the link (%v)", len(entries), err)
	}
}
