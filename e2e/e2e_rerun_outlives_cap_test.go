package e2e

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestARerunOutlivesTheVersionHistoryCap: a rerun builds exactly the versions its run was created with, as Concourse's does, so version_history: keeps every version a run it still keeps under run_history: took as an input.
func TestARerunOutlivesTheVersionHistoryCap(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	versions := filepath.Join(dir, "versions.json")
	built := filepath.Join(dir, "built.log")

	writePipelineFile(t, versions, `[{"n":"1"}]`)

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  version_history: 1

resource_types:
- name: counter
  config:
    check: cat %[1]s
    in: echo {{ .version.n | shellquote }} > n.txt

resources:
- name: ticks
  type: counter
  source: {}

jobs:
- name: build
  plan:
  - get: ticks
  - task: note
    inputs: [ticks]
    run: cat ticks/n.txt >> %[2]s
`, versions, built))

	mustRun(t, "run", path, "--job", "build")
	first := latestRunID(t, path)

	// The check no longer returns 1, and a history of one holds only 2 beside what a kept run names.
	writePipelineFile(t, versions, `[{"n":"2"}]`)
	mustRun(t, "run", path, "--job", "build")
	mustRun(t, "run", path, "--rerun", first)

	if got := strings.Join(strings.Fields(readFileString(t, built)), " "); got != "1 2 1" {
		t.Errorf("builds read %q, want %q: the rerun builds the version its run was created with", got, "1 2 1")
	}
}
