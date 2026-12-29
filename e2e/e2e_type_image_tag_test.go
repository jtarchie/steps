package e2e

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/pipeline"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/testdocker"
)

// TestEndToEndATypesTagThatMovesRunsTheNewImage: a resource type's image: tag is checked by each run that uses it, so after it moves the get runs again in the new image though the resource's version is unchanged, and the resource keeps its history (#404).
func TestEndToEndATypesTagThatMovesRunsTheNewImage(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	repository := testdocker.OpenRegistry(t) + "/type/busybox-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	first := pushMarked(t, repository+":v1", "one")

	path := writePipeline(t, t.TempDir(), `
resource_types:
- name: marked
  image: `+repository+`:v1
  config:
    check: printf '[{"ref":"fixed"}]'
    in: cat /marker > marker.txt
resources:
- name: src
  type: marked
  source: {}
jobs:
- name: build
  plan:
  - get: src
  - task: show
    inputs: [src]
    run: cat src/marker.txt
`)

	out := captureStdout(t, func() { runAskingRegistry(t, path) })
	if !strings.Contains(out, "one") {
		t.Fatalf("first run printed %q, want what the type's image fetched", out)
	}

	second := pushMarked(t, repository+":v1", "two")

	out = captureStdout(t, func() { runAskingRegistry(t, path) })
	if !strings.Contains(out, "two") {
		t.Errorf("second run printed %q, want the get run again in the image the type's tag moved to", out)
	}

	st := openStoreFor(t, path)

	if got := imageVersions(t, st, repository+":v1"); !slices.Equal(got, []string{first, second}) {
		t.Errorf("version_history for the type's tag = %v, want both digests it named, in order", got)
	}

	encoded, err := st.ResourceVersionsJSON(t.Context(), "src")
	if err != nil || len(encoded) != 1 {
		t.Errorf("src's versions = %v, %v; want its one version kept across the type's image moving", encoded, err)
	}
}

// TestEndToEndAPollChecksInTheImageATypesTagMovedTo: the daemon's poll checks a type's tag before its resources, so a check run after the tag moves runs the new image, which docker alone would never pull again (#404).
func TestEndToEndAPollChecksInTheImageATypesTagMovedTo(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	repository := testdocker.OpenRegistry(t) + "/polled/busybox-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pushMarked(t, repository+":v1", "one")

	path := writePipeline(t, t.TempDir(), `
resource_types:
- name: marked
  image: `+repository+`:v1
  config:
    check: printf '[{"ref":"%s"}]' "$(cat /marker)"
    in: cat /marker > marker.txt
resources:
- name: src
  type: marked
  source: {}
jobs:
- name: build
  plan:
  - get: src
    trigger: true
`)

	served := startWebForIn(t, func(ctx context.Context) context.Context {
		return pipeline.WithImageResolver(ctx, pipeline.RegistryImageResolver{})
	}, path, "--interval", "200ms")

	defer served.stop(t)

	name := cli.PipelineName(path)

	settle(t, served.state, name, "src")
	pushMarked(t, repository+":v1", "two")

	st := waitForStore(t, served.state, name)
	defer func() { _ = st.Close() }()

	deadline := time.Now().Add(60 * time.Second)

	for {
		versions, err := st.ResourceVersionsJSON(t.Context(), "src")
		if err != nil {
			t.Fatal(err)
		}

		if slices.ContainsFunc(versions, func(v store.VersionKey) bool { return strings.Contains(string(v), "two") }) {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("src's versions = %v, want one the check found in the image the tag moved to", versions)
		}

		time.Sleep(100 * time.Millisecond)
	}
}

// TestEndToEndAJobHooksTagThatMovesRunsTheNewImage: a job-level hook's image: tag is checked with the run's other tags, so the hook runs the digest the tag names now and not the copy the daemon first pulled (#404).
func TestEndToEndAJobHooksTagThatMovesRunsTheNewImage(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	repository := testdocker.OpenRegistry(t) + "/hook/busybox-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	first := pushMarked(t, repository+":v1", "one")

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - task: noop
    run: "true"
  on_success:
    task: report
    image: `+repository+`:v1
    run: cat /marker
`)

	out := captureStdout(t, func() { runAskingRegistry(t, path) })
	if !strings.Contains(out, "one") {
		t.Fatalf("first run printed %q, want the hook's output from the image its tag named", out)
	}

	second := pushMarked(t, repository+":v1", "two")

	out = captureStdout(t, func() { runAskingRegistry(t, path) })
	if !strings.Contains(out, "two") {
		t.Errorf("second run printed %q, want the hook run in the image its tag moved to", out)
	}

	if got := imageVersions(t, openStoreFor(t, path), repository+":v1"); !slices.Equal(got, []string{first, second}) {
		t.Errorf("version_history for the hook's tag = %v, want both digests it named, in order", got)
	}
}

// TestEndToEndAnMCPServersTagThatMovesRunsTheNewImage: an mcp_servers: entry's image: tag is checked by each run whose agents reach it, so the server starts in the digest the tag names now and the agent step, keyed on it, runs again (#404).
func TestEndToEndAnMCPServersTagThatMovesRunsTheNewImage(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	repository := testdocker.OpenRegistry(t) + "/mcp/busybox-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pushMarked(t, repository+":v1", "one")

	fake := newFakeLLM(t, callsTool("boxed__release", map[string]any{}), says("done"), callsTool("boxed__release", map[string]any{}), says("done"))

	path := writePipeline(t, t.TempDir(), `
defaults:
  preflight:
    disabled: true

mcp_servers:
- name: boxed
  image: `+repository+`:v1
  command: sh
  args:
    - -c
    - |`+strings.ReplaceAll(shellMCPServer, "/etc/alpine-release", "/marker")+`
agents:
- name: asker
  source: { model: openai/test-model, endpoint: `+fake.URL+`/v1/, api_key_env: STEPS_TEST_AGENT_API_KEY }
  tools: [{mcp: boxed}]

jobs:
- name: build
  plan:
  - agent: asker
    inputs: []
    messages:
      - Which release is this?
`)

	runAskingRegistry(t, path)

	if got := lastToolResult(t, fake.request(2)); !strings.Contains(got, "alpine one") {
		t.Fatalf("first run's tool result = %q, want the marker of the image the tag named", got)
	}

	pushMarked(t, repository+":v1", "two")
	runAskingRegistry(t, path)

	if got := lastToolResult(t, fake.request(4)); !strings.Contains(got, "alpine two") {
		t.Errorf("second run's tool result = %q, want the server run in the image its tag moved to", got)
	}
}
