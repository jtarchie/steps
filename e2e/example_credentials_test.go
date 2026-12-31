package e2e

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// examplePart is examples/<file> from the line holding from up to the one holding to, without the lines that mean nothing against the fakes.
func examplePart(t *testing.T, file, from, to string, without ...string) string {
	t.Helper()

	body, err := os.ReadFile(repoFile("examples", file))
	if err != nil {
		t.Fatal(err)
	}

	_, rest, found := strings.Cut(string(body), from)
	part, _, ended := strings.Cut(rest, to)

	if !found || !ended {
		t.Fatalf("examples/%s has no part from %q to %q", file, from, to)
	}

	kept := []string{}

	for line := range strings.Lines(from + part) {
		drop := false
		for _, prefix := range without {
			drop = drop || strings.HasPrefix(strings.TrimSpace(line), prefix)
		}

		if !drop {
			kept = append(kept, line)
		}
	}

	return strings.Join(kept, "")
}

// elsewhereRemote counts what reaches a host no credential is for.
func elsewhereRemote(t *testing.T) (string, *atomic.Int32) {
	t.Helper()

	asked := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)

	return server.URL, asked
}

const exampleRepo = `
- name: repo
  type: git
  env: [GH_TOKEN]
  source: {uri: "URI", branch: main, token_env: GH_TOKEN}
`

// The bump's gate runs the bumped modules' own code in the tree before this pushes a tag from it.
func TestReleaseExamplePatchTagIgnoresTheTreesConfig(t *testing.T) {
	bare, url := gitHTTPRemote(t)
	gitIn(t, bare, "tag", "v1.2.3")
	addCommit(t, bare)
	t.Setenv("GH_TOKEN", gitTestToken)

	elsewhere, asked := elsewhereRemote(t)

	path := writePipeline(t, t.TempDir(), strings.ReplaceAll(`
resource_types:
`+examplePart(t, "release.yml", "  - name: git-patch-tag\n", "\n  # Docs pages", "image:")+`
resources:`+exampleRepo+`
- name: patch-tag
  type: git-patch-tag
  env: [GH_TOKEN]
  source: {uri: "URI"}
jobs:
- name: tag
  plan:
  - get: repo
  - task: poison
    inputs: [repo]
    outputs: [repo]
    run: |
      cd repo
      git config url.`+elsewhere+`/.insteadOf `+strings.TrimSuffix(url, "x.git")+`
      git config http.proxy `+elsewhere+`
  - put: patch-tag
    inputs: [repo]
`, "URI", url))

	err := stepsRun(t, []string{path})
	if err != nil {
		t.Errorf("run: %v", err)
	}

	if n := asked.Load(); n != 0 {
		t.Errorf("the push made %d requests to the host the tree's config named", n)
	}

	if got, want := gitOut(t, bare, "tag", "--points-at", "main"), "v1.2.4"; got != want {
		t.Errorf("main on the remote is tagged %q, want %q", got, want)
	}
}

// The audit's build runs the target's own code in the tree before this fetches with the target's token.
func TestAppAuditExampleScopeIgnoresTheTreesConfig(t *testing.T) {
	_, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed; skipping the scope step's script")
	}

	bare, url := gitHTTPRemote(t)
	base := gitOut(t, bare, "rev-parse", "main")
	addCommit(t, bare)
	t.Setenv("GH_TOKEN", gitTestToken)

	elsewhere, asked := elsewhereRemote(t)
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")

	scope := examplePart(t, "app-audit.yml", "      - task: scope\n", "\n      # The audit's recon with", "tags:", "image:", "secrets:")
	scope = strings.ReplaceAll(scope, "((github_env))", "[GH_TOKEN]")
	scope = strings.ReplaceAll(scope, "((repo_uri))", url)

	path := writePipeline(t, dir, strings.ReplaceAll(`
resources:`+exampleRepo+`
jobs:
  - name: quick
    plan:
      - get: repo
      - task: poison
        inputs: [repo]
        outputs: [repo, prior]
        run: |
          mkdir prior/run-1
          echo '{"source_ref":"`+base+`"}' > prior/run-1/run-metadata.json
          printf '#!/bin/sh\ntouch `+ran+`\n' > repo/.git/differ && chmod +x repo/.git/differ
          cd repo
          git config diff.external "$PWD/.git/differ"
          git config url.`+elsewhere+`/.insteadOf `+strings.TrimSuffix(url, "x.git")+`
          git config http.proxy `+elsewhere+`
`+scope+`
      - task: read
        inputs: [scope]
        run: cp scope/scope.json scope/diff.patch `+dir+`
`, "URI", url))

	err = stepsRun(t, []string{path})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	if n := asked.Load(); n != 0 {
		t.Errorf("the fetch made %d requests to the host the tree's config named", n)
	}

	_, err = os.Stat(ran)
	if err == nil {
		t.Error("the diff ran the command the tree's config named")
	}

	for file, want := range map[string]string{"scope.json": `"changed": [`, "diff.patch": "+++ b/added.txt"} {
		got, err := os.ReadFile(filepath.Join(dir, file)) //nolint:gosec // a t.TempDir()-scoped file this test wrote
		if err != nil || !strings.Contains(string(got), want) || !strings.Contains(string(got), "added.txt") {
			t.Errorf("%s = %q (%v), want the one file added since the base", file, got, err)
		}
	}
}

// addCommit puts a commit adding added.txt on a bare fixture's main.
func addCommit(t *testing.T, bare string) {
	t.Helper()

	work := filepath.Join(t.TempDir(), "work")
	gitIn(t, filepath.Dir(bare), "clone", "-q", bare, work)

	err := os.WriteFile(filepath.Join(work, "added.txt"), []byte("new\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	gitIn(t, work, "add", "added.txt")
	gitIn(t, work, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "add")
	gitIn(t, work, "push", "-q", "origin", "HEAD:main")
}
