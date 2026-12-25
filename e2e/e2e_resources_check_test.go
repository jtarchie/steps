package e2e

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
)

// TestEndToEndTheCLIChecksAResourceNothingPolls: steps resources check is Concourse's fly check-resource (#418), reaching a resource no trigger polls through the daemon that holds the pipeline; one the pipeline lacks is refused by name.
func TestEndToEndTheCLIChecksAResourceNothingPolls(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	checked := filepath.Join(dir, "checked.txt")
	path := writePipeline(t, dir, `
resource_types:
- name: marker
  config:
    check: |
      echo ran >> `+checked+`
      echo '[{"ref":"one"}]'
resources:
- name: feed
  type: marker
  source: {}
jobs:
- name: build
  plan:
  - get: feed
`)

	served := startWebFor(t, path)
	defer served.stop(t)

	name := cli.PipelineName(path)

	said := captureStdout(t, func() {
		err := stepsRun(t, []string{"resources", "check", "feed", "-p", name, "--target", served.target()})
		if err != nil {
			t.Errorf("steps resources check feed: %v", err)
		}
	})
	if !strings.Contains(said, "feed") {
		t.Errorf("the command said %q, want it to name the resource it asked about", said)
	}

	waitForLines(t, checked, 1)

	err := stepsRun(t, []string{"resources", "check", "nosuch", "-p", name, "--target", served.target()})
	if err == nil || !strings.Contains(err.Error(), "nosuch") {
		t.Errorf("checking a resource the pipeline lacks = %v, want a refusal naming it", err)
	}
}
