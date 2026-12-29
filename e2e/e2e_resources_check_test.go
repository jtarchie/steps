package e2e

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// TestEndToEndACheckFromAVersionMakesAPinReachable is the issue's own case (#418): the check reports only its newest version, so a get pinned to an older one finds nothing in history until steps resources check --from files it; the run then fetches exactly the pin.
func TestEndToEndACheckFromAVersionMakesAPinReachable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fetched := filepath.Join(dir, "fetched.txt")
	path := writePipeline(t, dir, `
resource_types:
- name: counted
  config:
    check: |
      from={{ with .version }}{{ .ref | shellquote }}{{ end }}
      if [ -z "$from" ]; then echo '[{"ref":"5"}]'; exit 0; fi
      out=""
      for n in $(seq "$from" 5); do out="$out,{\"ref\":\"$n\"}"; done
      echo "[${out#,}]"
    in: echo {{ .version.ref | shellquote }} > ref.txt
resources:
- name: feed
  type: counted
  source: {}
jobs:
- name: build
  plan:
  - get: feed
    version: { ref: "3" }
  - task: note
    inputs: [feed]
    run: cat feed/ref.txt >> `+fetched+`
`)

	served := startWebFor(t, path)
	defer served.stop(t)

	name := cli.PipelineName(path)

	err := stepsRun(t, []string{"resources", "check", "feed", "--from", "ref=2", "-p", name, "--target", served.target()})
	if err != nil {
		t.Fatalf("steps resources check feed --from ref=2: %v", err)
	}

	// The command returns once the poller has the ask, so the pinned build is retried until the backfill has landed.
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		served.trigger(t, name, "build")

		if seen, _ := os.ReadFile(fetched); len(seen) > 0 { //nolint:gosec // a t.TempDir() file this test named
			break
		}
	}

	seen, err := os.ReadFile(fetched) //nolint:gosec // a t.TempDir() file this test named
	if err != nil || !strings.HasPrefix(string(seen), "3\n") {
		t.Fatalf("the pinned build fetched %q (%v), want version 3, which only the check from ref 2 could have filed", seen, err)
	}
}

// TestEndToEndAPinNobodyRecordedIsCheckedFrom: the check reports only its newest version, so a get pinned to an older one, in the pipeline or by --pin, finds it by checking from the pin as Concourse does (#418), and the job beside it still builds the newest. A version that does not exist still fails by name.
func TestEndToEndAPinNobodyRecordedIsCheckedFrom(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fetched := filepath.Join(dir, "fetched.txt")
	path := writePipeline(t, dir, `
resource_types:
- name: counted
  config:
    check: |
      from={{ with .version }}{{ .ref | shellquote }}{{ end }}
      if [ -z "$from" ]; then echo '[{"ref":"5"}]'; exit 0; fi
      out=""
      for n in $(seq "$from" 1 5); do out="$out,{\"ref\":\"$n\"}"; done
      echo "[${out#,}]"
    in: echo {{ .version.ref | shellquote }} > ref.txt
resources:
- name: feed
  type: counted
  source: {}
jobs:
- name: newest
  plan:
  - get: feed
  - {task: note, inputs: [feed], run: "cat feed/ref.txt >> `+fetched+`"}
- name: pinned
  plan:
  - get: feed
    version: { ref: "3" }
  - {task: note, inputs: [feed], run: "cat feed/ref.txt >> `+fetched+`"}
`)

	mustRun(t, path, "--job", "newest")
	mustRun(t, path, "--job", "pinned")
	mustRun(t, path, "--job", "newest", "--pin", "ref=2")
	mustRun(t, path, "--job", "newest", "--force")

	if got := readFileString(t, fetched); got != "5\n3\n2\n5\n" {
		t.Errorf("the runs fetched %q, want 5, the pipeline's pin 3, --pin's 2, and 5 again: an older version filed late is not the latest", got)
	}

	err := stepsRun(t, []string{"run", path, "--job", "newest", "--pin", "ref=9"})
	if err == nil || !strings.Contains(err.Error(), "no version matches pin") {
		t.Errorf("a pin to a version that does not exist = %v, want it refused by name", err)
	}
}

// TestEndToEndTheResourcePageChecksFromAnOlderVersion: the page's form reaches the same check steps resources check --from makes (#418), and the versions it files appear on the page to run a job with.
func TestEndToEndTheResourcePageChecksFromAnOlderVersion(t *testing.T) {
	t.Parallel()

	path := writePipeline(t, t.TempDir(), `
resource_types:
- name: counted
  config:
    check: |
      from={{ with .version }}{{ .ref | shellquote }}{{ end }}
      if [ -z "$from" ]; then echo '[{"ref":"5"}]'; exit 0; fi
      echo "[{\"ref\":\"$from\"},{\"ref\":\"5\"}]"
    in: "true"
resources:
- name: feed
  type: counted
  source: {}
jobs:
- name: build
  plan:
  - get: feed
`)

	served := startWebFor(t, path)
	defer served.stop(t)

	page := "/p/" + cli.PipelineName(path) + "/resources/feed"

	awaitOnPage := func(want string) string {
		t.Helper()

		var body string

		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			_, body = served.get(t, page)
			if strings.Contains(body, want) {
				return body
			}
		}

		t.Fatalf("%s never appeared on the page:\n%s", want, body)

		return ""
	}

	served.trigger(t, cli.PipelineName(path), "build")

	if body := awaitOnPage(`name="from.ref"`); strings.Contains(body, `name="pin.ref" value="3"`) {
		t.Fatal("ref 3 is listed before anything checked from it")
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, served.target()+page+"/check", strings.NewReader("from.ref=3"))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the form answered %d, want the page again", resp.StatusCode)
	}

	awaitOnPage(`name="pin.ref" value="3"`)
}
