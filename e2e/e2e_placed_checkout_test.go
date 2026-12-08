package e2e

// checkout: git in the type's image (#263), and placed on a worker (#320): the clone runs in a container, the metadata files are written into the same tree, and a placed clone's repository stays on the worker.

import (
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/testdocker"
)

// gitImage has git and no ENTRYPOINT, which alpine/git has: steps execs into its container, as into a task's.
//
// ponytail: pinned below 1.24, whose Wolfi coreutils die of SIGILL (exit 132) on an arm64 VM that advertises SME; dev (2026-12-05) runs, so unpin once a release past 1.24.1 ships.
const gitImage = "concourse/git-resource:1.23.0"

// imageCheckoutPipeline is gitPRPipeline in gitImage, the clone reaching the fake through a loopback forwarder, with tags on the resource and checks the task runs.
func imageCheckoutPipeline(t *testing.T, fake *fakeGitHub, tags, task string) string {
	t.Helper()

	endpoint, err := url.Parse(fake.URL())
	if err != nil {
		t.Fatal(err)
	}

	port, err := strconv.Atoi(endpoint.Port())
	if err != nil {
		t.Fatal(err)
	}

	return `
resource_types:
- name: github-prs
  image: ` + gitImage + `
  network: container:` + testdocker.Loopback(t, port) + `
resources:
- name: pr
  type: github-prs` + tags + `
  source:
    repo: ` + fakeRepo + `
    endpoint: ` + fake.URL() + `
    checkout: git
jobs:
- name: look
  plan:
  - get: pr
` + task
}

func TestGitHubCheckoutGitInAnImageKeepsItsMetadata(t *testing.T) {
	t.Parallel()
	requireDockerE2E(t)
	dockerSlot(t)

	fake := newFakeGitHub(t)
	repo := newFakeGitRepo(t)
	fake.serveGit(repo)
	fake.addPR(gitPR(repo))

	dir := t.TempDir()
	marker := filepath.Join(dir, "ok")
	path := writePipeline(t, dir, imageCheckoutPipeline(t, fake, "", `
  - task: check
    inputs: [pr]
    run: |`+gitChecks("pr", repo, marker)))

	mustRun(t, "run", path, "--job", "look")

	assertMarker(t, marker)
}

// The issue's test: the clone runs in a container on the worker the resource's tag names, the next placed step reads the repository and its metadata there, and the repository never comes through this machine.
func TestGitHubCheckoutGitClonesOnTheWorker(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	worker, _ := dockerSSHWorker(t)

	fake := newFakeGitHub(t)
	repo := newFakeGitRepo(t)
	fake.serveGit(repo)
	fake.addPR(gitPR(repo))

	dir := t.TempDir()
	path := writePipeline(t, dir, imageCheckoutPipeline(t, fake, "\n  tags: [box]", `
  - task: check
    tags: [box]
    image: `+gitImage+`
    inputs: [pr]
    run: |`+gitChecks("pr", repo, "/dev/null")))

	mustRun(t, "run", path, "--job", "look", "--worker", "box="+worker)

	placements := runPlacements(t, path)

	get := placementNamed(t, placements, "pr")
	if !strings.HasPrefix(get.Address, "docker+ssh://") {
		t.Errorf("the get ran at %q, want the docker+ssh worker", get.Address)
	}

	for _, name := range []string{"pr", "check"} {
		if got := placementNamed(t, placements, name).BytesReceived; got != 0 {
			t.Errorf("%s brought %d bytes home; the repository belongs on the worker", name, got)
		}
	}

	if sent := placementNamed(t, placements, "check").BytesSent; sent > 4096 {
		t.Errorf("check sent %d bytes to the worker; the repository was already there", sent)
	}
}
