package e2e

import (
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/store"
)

// TestADaemonHoldsItsPipelinesVersionPins: a daemon prunes on every delivery it receives, so the pipeline it serves holds its gets' version: pins from the moment it is set, and a set that moves the pin moves what is held.
func TestADaemonHoldsItsPipelinesVersionPins(t *testing.T) {
	t.Setenv("STEPS_TEST_GITHUB_SECRET", githubSecret)

	dir := t.TempDir()

	pinned := func(id string) string {
		return writePipeline(t, dir, `
defaults:
  version_history: 1

resources:
- name: push
  type: webhook
  source:
    provider: github
    secret_env: STEPS_TEST_GITHUB_SECRET
jobs:
- name: deploy
  plan:
  - get: push
    version:
      id: `+id+`
  - task: note
    run: "true"
`)
	}

	path := pinned("d1")

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)
	url := fmt.Sprintf("http://%s/p/%s/hooks/push", served.addr, name)

	deliver := func(ids ...string) {
		t.Helper()

		for _, id := range ids {
			body := []byte(`{"after":"` + id + `"}`)

			status := postDelivery(t, url, githubDelivery(githubSecret, "push", id, body), body)
			if status != http.StatusOK {
				t.Fatalf("delivery %s answered %d, want 200", id, status)
			}
		}
	}

	deliver("d1", "d2", "d3")

	if got, want := deliveryIDs(t, served.state, name), []string{"d1", "d3"}; !slices.Equal(got, want) {
		t.Errorf("push history = %v, want %v: the pinned d1 and the newest", got, want)
	}

	pinned("d3")

	err := stepsRun(t, []string{"pipeline", "set", "-p", name, "-c", path, "-n", "--target", served.target()})
	if err != nil {
		t.Fatalf("pipeline set: %v", err)
	}

	deliver("d4", "d5")

	if got, want := deliveryIDs(t, served.state, name), []string{"d3", "d5"}; !slices.Equal(got, want) {
		t.Errorf("push history after the pin moved = %v, want %v: d1 let go, the newly pinned d3 kept", got, want)
	}
}

// deliveryIDs is every delivery id the push resource's history holds, sorted.
func deliveryIDs(t *testing.T, state, name string) []string {
	t.Helper()

	st := waitForStore(t, state, name)
	defer func() { _ = st.Close() }()

	orders, err := st.VersionOrders(t.Context(), "push")
	if err != nil {
		t.Fatalf("VersionOrders: %v", err)
	}

	ids := make([]string, 0, len(orders))

	for version := range orders {
		decoded, err := store.DecodeVersion(version)
		if err != nil {
			t.Fatal(err)
		}

		ids = append(ids, fmt.Sprint(decoded["id"]))
	}

	slices.Sort(ids)

	return ids
}

// TestAGetsVersionPinOutlivesTheVersionHistoryCap: a get pinned by version: in the pipeline names a version no queue row records, and a webhook cannot be asked for it again, so the cap must keep it however many newer deliveries land — or the pinned job can never run.
func TestAGetsVersionPinOutlivesTheVersionHistoryCap(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	built := filepath.Join(dir, "built.log")

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  version_history: 1

resources:
- name: push
  type: webhook
  source:
    provider: github
    secret_env: STEPS_TEST_UNSET_SECRET
    version:
      sha: 'payload.after'
jobs:
- name: receive
  plan:
  - task: note
    run: "true"
- name: deploy
  plan:
  - get: push
    version:
      sha: aaa
  - task: note
    inputs: [push]
    run: cat push/version.json >> %[1]s
`, built))

	for _, sha := range []string{"aaa", "bbb", "ccc"} {
		captured := filepath.Join(dir, sha+".http")
		writeCaptured(t, captured, "POST / HTTP/1.1\nX-GitHub-Event: push\nX-GitHub-Delivery: "+sha+"\nContent-Type: application/json\n\n{\"after\":\""+sha+"\"}\n")

		mustRun(t, "run", path, "--job", "receive", "--deliver", "push="+captured)
	}

	mustRun(t, "run", path, "--job", "deploy")

	if got := readFileString(t, built); !strings.Contains(got, `"aaa"`) {
		t.Errorf("deploy built %q, want the pinned aaa", got)
	}
}

// TestARunsPinOutlivesTheCapItsOwnDeliveriesHit: --pin on steps run is held for the run's own prunes too, so delivering newer versions in the same invocation cannot take the one it pins.
func TestARunsPinOutlivesTheCapItsOwnDeliveriesHit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	built := filepath.Join(dir, "built.log")

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  version_history: 1

resources:
- name: push
  type: webhook
  source:
    provider: github
    secret_env: STEPS_TEST_UNSET_SECRET
    version:
      sha: 'payload.after'
jobs:
- name: receive
  plan:
  - task: note
    run: "true"
- name: deploy
  plan:
  - get: push
  - task: note
    inputs: [push]
    run: cat push/version.json >> %[1]s
`, built))

	captured := func(sha string) string {
		at := filepath.Join(dir, sha+".http")
		writeCaptured(t, at, "POST / HTTP/1.1\nX-GitHub-Event: push\nX-GitHub-Delivery: "+sha+"\nContent-Type: application/json\n\n{\"after\":\""+sha+"\"}\n")

		return at
	}

	mustRun(t, "run", path, "--job", "receive", "--deliver", "push="+captured("aaa"))
	mustRun(t, "run", path, "--job", "deploy", "--pin", "sha=aaa", "--deliver", "push="+captured("bbb"))

	if got := readFileString(t, built); !strings.Contains(got, `"aaa"`) {
		t.Errorf("deploy built %q, want the pinned aaa", got)
	}
}
