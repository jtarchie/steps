package e2e

import (
	"fmt"
	"path/filepath"
	"testing"
)

// A pin naming fewer fields than a version carries can match several; the newest is the one meant, as an unpinned get takes the newest and as fly pin-resource -v pins the latest match.
func TestAPartialPinBuildsTheNewestMatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	versions := filepath.Join(dir, "versions.json")
	built := filepath.Join(dir, "built")

	writePipelineFile(t, versions, `[{"branch":"main","sha":"old"},{"branch":"other","sha":"mid"},{"branch":"main","sha":"new"}]`)

	path := writePipeline(t, dir, fmt.Sprintf(`
resource_types:
- name: commits
  config:
    check: cat %s
    in: echo {{ .version.sha | shellquote }} > sha.txt
resources:
- name: repo
  type: commits
  source: {}
jobs:
- name: build
  plan:
  - get: repo
  - task: record
    inputs: [repo]
    run: cp repo/sha.txt %s
`, versions, built))

	err := stepsRun(t, []string{"run", path, "--pin", "branch=main"})
	if err != nil {
		t.Fatalf("steps run --pin: %v", err)
	}

	if got := readFileString(t, built); got != "new\n" {
		t.Errorf("built %q, want the newest version on main", got)
	}
}
