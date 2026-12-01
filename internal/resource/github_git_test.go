package resource

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/shell"
)

// TestCheckCloneURLKeepsTheTokenOffCleartext: the clone URL comes from GitHub's answer and the token goes with it, so it is held to source.endpoint's rule.
func TestCheckCloneURLKeepsTheTokenOffCleartext(t *testing.T) {
	t.Parallel()

	for raw, ok := range map[string]bool{
		"https://github.com/acme/app.git":    true,
		"http://127.0.0.1:8080/acme/app.git": true,
		"http://localhost/acme/app.git":      true,
		"http://github.com/acme/app.git":     false,
		"git@github.com:acme/app.git":        false,
		"ssh://git@github.com/acme/app.git":  false,
		"/srv/acme/app.git":                  false,
		"":                                   false,
	} {
		err := checkCloneURL(raw)
		if (err == nil) != ok {
			t.Errorf("checkCloneURL(%q) = %v, want ok=%v", raw, err, ok)
		}
	}
}

// TestCheckoutGitRefusesACommitSpelledAsAnOption: a version's sha is pinned by hand too, and git would read --upload-pack=... in its argv as an option.
func TestCheckoutGitRefusesACommitSpelledAsAnOption(t *testing.T) {
	t.Parallel()

	for _, sha := range []string{"--upload-pack=touch /tmp/owned", "main", "ABCDEF0123456789abcdef0123456789abcdef01", ""} {
		err := checkoutGit(t.Context(), gitClone{url: "https://github.com/acme/app.git", sha: sha, number: "7", base: "main", dir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "is not a commit id") {
			t.Errorf("checkoutGit(sha %q) = %v, want it refused before git runs", sha, err)
		}
	}
}

// TestWriteFilesInImageLaysTheMetadataBesideTheClone runs the script a container runs, on a host runner: every file whole, each ignored by the clone, and one the tree already has refused rather than overwritten.
func TestWriteFilesInImageLaysTheMetadataBesideTheClone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	runner, err := shell.NewRunner(shell.RunnerSpec{Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}

	diff := strings.Repeat("+a line with 'quotes' and $dollars\n", 20000)
	clone := gitClone{dir: dir, runner: runner, image: "test", files: map[string][]byte{"pr.json": []byte(`{"n":7}`), "pr.diff": []byte(diff)}}

	err = clone.writeFilesInImage(t.Context())
	if err != nil {
		t.Fatalf("writeFilesInImage: %v", err)
	}

	for name, want := range map[string]string{"pr.json": `{"n":7}`, "pr.diff": diff, ".git/info/exclude": "/pr.diff\n/pr.json\n"} {
		got, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // the test's own directory
		if err != nil || string(got) != want {
			t.Errorf("%s = %d bytes (%v), want %d", name, len(got), err, len(want))
		}
	}

	err = clone.writeFilesInImage(t.Context())
	if err == nil || !strings.Contains(err.Error(), "the tree already has a pr.diff at its root") {
		t.Errorf("a second write = %v, want the collision refused", err)
	}
}
