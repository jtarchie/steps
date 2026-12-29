package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// bareFixture is a bare clone of a one-commit fixture: a remote a put can push to by path.
func bareFixture(t *testing.T) string {
	t.Helper()

	bare := filepath.Join(t.TempDir(), "x.git")
	gitIn(t, t.TempDir(), "clone", "-q", "--bare", fixtureRepo(t, "served\n"), bare)
	quietRemote(t, bare)

	return bare
}

// quietRemote: since git 2.47 receive-pack's detached auto-maintenance outlives the push and writes objects/maintenance.lock, racing t.TempDir()'s cleanup into "directory not empty" (#261).
func quietRemote(t *testing.T, repo string) {
	t.Helper()

	gitIn(t, repo, "config", "receive.autogc", "false")
}

// Every fixture a put pushes into — bare, or a working repo pushed to on another branch (the factory's) — spawns no maintenance from receive-pack.
func TestGitFixturesSpawnNoMaintenanceOnPush(t *testing.T) {
	t.Parallel()

	for name, remote := range map[string]func(*testing.T) string{
		"bare": bareFixture,
		"working": func(t *testing.T) string {
			t.Helper()

			return fixtureRepo(t, "served\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			target := remote(t)
			trace := filepath.Join(t.TempDir(), "trace2")

			cmd := exec.CommandContext(t.Context(), "git", "push", "-q", target, "HEAD:refs/heads/pushed") //nolint:gosec // fixture paths
			cmd.Dir = fixtureRepo(t, "pusher\n")
			cmd.Env = append(os.Environ(), "GIT_TRACE2_EVENT="+trace)

			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("push: %v\n%s", err, out)
			}

			events, err := os.ReadFile(trace) //nolint:gosec // under t.TempDir()
			if err != nil {
				t.Fatal(err)
			}

			if strings.Contains(string(events), `"maintenance"`) {
				t.Errorf("receive-pack started git maintenance in the %s fixture:\n%s", name, events)
			}
		})
	}
}

// A get's fetch spawns no detached maintenance in the checkout, which steps removes as the run ends: its lock file failed that removal.
func TestEndToEndBuiltinGitGetSpawnsNoMaintenance(t *testing.T) {
	for name, source := range map[string]string{
		"branch": "branch: main",
		"tag":    `tag_pattern: "v*"`,
	} {
		t.Run(name, func(t *testing.T) {
			origin := fixtureRepo(t, "served\n")
			gitIn(t, origin, "tag", "v1")

			path := writePipeline(t, t.TempDir(), `
resources:
- name: repo
  type: git
  env: [GIT_TRACE2_EVENT]
  source:
    uri: `+origin+`
    `+source+`
jobs:
- name: build
  plan:
  - get: repo
`)

			trace := filepath.Join(t.TempDir(), "trace2")
			t.Setenv("GIT_TRACE2_EVENT", trace)

			logs := captureStderr(t)

			err := stepsRun(t, []string{path})
			if err != nil {
				t.Fatalf("run: %v\n%s", err, logs())
			}

			events, err := os.ReadFile(trace) //nolint:gosec // under t.TempDir()
			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(string(events), `"hierarchy":"fetch"`) {
				t.Fatalf("the trace holds no fetch, so it proves nothing:\n%s", events)
			}

			if strings.Contains(string(events), `"maintenance"`) {
				t.Errorf("the get's fetch started git maintenance in its checkout:\n%s", events)
			}
		})
	}
}

// refPipeline gets main, makes two commits (first, second) and records both shas, then puts with the given params.
func refPipeline(t *testing.T, bare, dir, params string) string {
	t.Helper()

	return writePipeline(t, dir, `
resources:
- name: repo
  type: git
  source:
    uri: `+bare+`
    branch: main
jobs:
- name: build
  plan:
  - get: repo
  - task: change
    inputs: [repo]
    outputs: [repo]
    run: |
      cd repo
      git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m first
      git rev-parse HEAD > `+filepath.Join(dir, "first")+`
      git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m second
  - put: repo
    inputs: [repo]
    params:
      repository: repo
      branch: pushed
`+params)
}

func readSHA(t *testing.T, path string) string {
	t.Helper()

	got, err := os.ReadFile(path) //nolint:gosec // a t.TempDir()-scoped file the pipeline wrote
	if err != nil {
		t.Fatal(err)
	}

	return strings.TrimSpace(string(got))
}

// params.ref pushes that commit instead of HEAD; the put's version is the sha pushed.
func TestEndToEndBuiltinGitPutRefPushesThatCommit(t *testing.T) {
	t.Parallel()

	bare := bareFixture(t)
	dir := t.TempDir()
	path := refPipeline(t, bare, dir, "      ref: HEAD~1\n")

	logs := captureStderr(t)

	err := stepsRun(t, []string{path})
	out := logs()

	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	first := readSHA(t, filepath.Join(dir, "first"))

	if got := gitOut(t, bare, "rev-parse", "refs/heads/pushed"); got != first {
		t.Errorf("pushed is %s, want ref's commit %s, not HEAD", got, first)
	}

	if want := "result=map[ref:" + first + "]"; !strings.Contains(out, want) {
		t.Errorf("the put's version is not the sha pushed; want %s in:\n%s", want, out)
	}
}

// A ref that is no commit in the repository fails the put by name, and sends nothing.
func TestEndToEndBuiltinGitPutBadRefFailsNamingIt(t *testing.T) {
	t.Parallel()

	bare := bareFixture(t)
	path := refPipeline(t, bare, t.TempDir(), "      ref: no-such-commit\n")

	logs := captureStderr(t)

	err := stepsRun(t, []string{path})
	if err == nil {
		t.Fatal("the put succeeded with a ref that is no commit")
	}

	if got := logs(); !strings.Contains(got, "params.ref") {
		t.Errorf("the failure does not name params.ref:\n%s", got)
	}

	if out := gitOut(t, bare, "branch", "--list", "pushed"); out != "" {
		t.Errorf("the remote has %q after a failed put", out)
	}
}

// ref does not weaken the lease: the branch moved past it, so the push is refused.
func TestEndToEndBuiltinGitPutRefKeepsTheLease(t *testing.T) {
	t.Parallel()

	bare := bareFixture(t)
	stale := gitOut(t, bare, "rev-parse", "refs/heads/main")
	moved := gitOut(t, bare, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit-tree", "-p", stale, "-m", "a teammate's", stale+"^{tree}")
	gitIn(t, bare, "update-ref", "refs/heads/pushed", moved)

	path := refPipeline(t, bare, t.TempDir(), "      ref: HEAD~1\n      force_with_lease: "+stale+"\n")

	logs := captureStderr(t)

	err := stepsRun(t, []string{path})
	if err == nil {
		t.Fatal("the put succeeded over a branch that moved past its lease")
	}

	if got := logs(); !strings.Contains(got, "stale info") {
		t.Errorf("the put did not fail on the lease:\n%s", got)
	}

	if head := gitOut(t, bare, "rev-parse", "refs/heads/pushed"); head != moved {
		t.Errorf("pushed is %s, want the teammate's %s left alone", head, moved)
	}
}

// With the right lease and a force push, ref still lands the commit it names.
func TestEndToEndBuiltinGitPutRefWithLeaseAdvances(t *testing.T) {
	t.Parallel()

	bare := bareFixture(t)
	stale := gitOut(t, bare, "rev-parse", "refs/heads/main")
	gitIn(t, bare, "update-ref", "refs/heads/pushed", stale)

	dir := t.TempDir()
	path := refPipeline(t, bare, dir, "      ref: HEAD~1\n      force_with_lease: "+stale+"\n")

	logs := captureStderr(t)

	err := stepsRun(t, []string{path})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, logs())
	}

	if got, first := gitOut(t, bare, "rev-parse", "refs/heads/pushed"), readSHA(t, filepath.Join(dir, "first")); got != first {
		t.Errorf("pushed is %s, want %s", got, first)
	}
}

// TestEndToEndBuiltinGitPinsACommitOlderThanItsFirstCheck is #418's own case: the first check saw only the branch's head, and a get pinned to the commit before it still builds, without making that commit the latest. A sha the remote never had is refused by name.
func TestEndToEndBuiltinGitPinsACommitOlderThanItsFirstCheck(t *testing.T) {
	t.Parallel()

	origin := fixtureRepo(t, "served\n")
	older := gitOut(t, origin, "rev-parse", "HEAD")
	head := commitTouching(t, origin, "later.txt")

	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	pipeline := func(pin string) string {
		return `
resources:
- name: repo
  type: git
  source: {uri: ` + origin + `, branch: main}
jobs:
- name: newest
  plan:
  - get: repo
  - {task: note, inputs: [repo], run: "git -C repo rev-parse HEAD >> ` + seen + `"}
- name: pinned
  plan:
  - {get: repo, version: {ref: ` + pin + `}}
  - {task: note, inputs: [repo], run: "git -C repo rev-parse HEAD >> ` + seen + `"}
`
	}
	path := writePipeline(t, dir, pipeline(older))

	mustRun(t, path, "--job", "newest")
	mustRun(t, path, "--job", "pinned")
	mustRun(t, path, "--job", "newest", "--force")

	if got := readFileString(t, seen); got != head+"\n"+older+"\n"+head+"\n" {
		t.Errorf("the runs built %q, want the head %s, the pin %s, then the head again", got, head, older)
	}

	err := os.WriteFile(path, []byte(pipeline(strings.Repeat("0", 39)+"1")), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = stepsRun(t, []string{"run", path, "--job", "pinned"})
	if err == nil || !strings.Contains(err.Error(), "no version matches pin") {
		t.Errorf("a pin to a commit the remote never had = %v, want it refused by name", err)
	}
}
