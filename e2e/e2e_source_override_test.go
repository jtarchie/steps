package e2e

// steps#345: `steps runs trigger --source` runs named jobs of a pipeline the daemon holds against another source: — another branch — in a one-off copy, leaving the real pipeline's versions and passed: graph as they were.

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/sqlite"
)

// branchedRepo is a fixture whose main says main and whose cool-branch, one commit on, says cool.
func branchedRepo(t *testing.T) string {
	t.Helper()

	origin := fixtureRepo(t, "main\n")

	gitIn(t, origin, "checkout", "-q", "-b", "cool-branch")

	err := os.WriteFile(filepath.Join(origin, "README.md"), []byte("cool\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	gitIn(t, origin, "commit", "-q", "-am", "cool")
	gitIn(t, origin, "checkout", "-q", "main")

	return origin
}

// realState is what a one-off must never touch in the pipeline it copies: the versions it knows, what each job passed, and the runs it has.
type realState struct {
	versions []store.VersionKey
	passed   map[string][]store.PassedVersion
	runs     map[string]int
}

func readRealState(t *testing.T, state, name string, jobs ...string) realState {
	t.Helper()

	st, err := sqlite.OpenStore(state, name)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}

	defer func() { _ = st.Close() }()

	got := realState{passed: map[string][]store.PassedVersion{}, runs: map[string]int{}}

	got.versions, err = st.ResourceVersionsJSON(t.Context(), "repo")
	if err != nil {
		t.Fatal(err)
	}

	for _, job := range jobs {
		got.passed[job], err = st.PassedVersions(t.Context(), job, 25)
		if err != nil {
			t.Fatal(err)
		}

		runs, err := st.ListRuns(t.Context(), job, 20)
		if err != nil {
			t.Fatal(err)
		}

		got.runs[job] = len(runs)
	}

	return got
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	got, err := os.ReadFile(path) //nolint:gosec // a t.TempDir()-scoped file the pipeline wrote
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	return string(got)
}

func TestRunsTriggerSourceBuildsAnotherBranchAndLeavesThePipelineAlone(t *testing.T) {
	t.Parallel()

	origin := branchedRepo(t)
	dir := t.TempDir()
	built, tested, deployed := filepath.Join(dir, "built"), filepath.Join(dir, "tested"), filepath.Join(dir, "deployed")

	path := writePipeline(t, dir, `
resources:
- name: repo
  type: git
  source:
    uri: `+origin+`
    branch: main

jobs:
- name: build
  plan:
  - get: repo
  - task: build
    inputs: [repo]
    run: cat repo/README.md >> `+built+`
- name: test
  plan:
  - get: repo
    passed: [build]
  - task: test
    inputs: [repo]
    run: cat repo/README.md >> `+tested+`
- name: deploy
  plan:
  - get: repo
    passed: [test]
  - task: deploy
    run: touch `+deployed+`
`)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)

	for _, job := range []string{"build", "test"} {
		err := stepsRun(t, []string{"runs", "trigger", "-p", name, job, "-w", "--progress", "plain", "--target", served.target()})
		if err != nil {
			t.Fatalf("the real %s: %v", job, err)
		}
	}

	before := readRealState(t, served.state, name, "build", "test", "deploy")

	var err error

	out := captureStdout(t, func() {
		err = stepsRun(t, []string{"runs", "trigger", "-p", name, "build", "test", "--source", "repo.branch=cool-branch", "-w", "--progress", "plain", "--target", served.target()})
	})
	if err != nil {
		t.Fatalf("steps runs trigger --source: %v\n%s", err, out)
	}

	if got := readFile(t, built); got != "main\ncool\n" {
		t.Errorf("build read %q, want main's README and then cool-branch's", got)
	}

	if got := readFile(t, tested); got != "main\ncool\n" {
		t.Errorf("test read %q, want main's README and then cool-branch's, the version build passed in the one-off", got)
	}

	if fileExists(deployed) {
		t.Error("deploy ran, and nobody named it")
	}

	if !strings.Contains(out, "one-off.") {
		t.Errorf("the terminal never named the one-off the run went to:\n%s", out)
	}

	after := readRealState(t, served.state, name, "build", "test", "deploy")
	if !reflect.DeepEqual(before, after) {
		t.Errorf("the real pipeline changed under a one-off:\nbefore %+v\nafter  %+v", before, after)
	}
}

// A gate on a job left unnamed takes what that job passed in the real pipeline, as fly execute --inputs-from does; a gate on the resource --source replaces cannot, so it is refused before anything is queued.
func TestRunsTriggerSourceTakesWhatAnUnnamedJobPassed(t *testing.T) {
	t.Parallel()

	origin := branchedRepo(t)
	dir := t.TempDir()
	toolsVersions := filepath.Join(dir, "tools.json")
	built := filepath.Join(dir, "built")

	err := os.WriteFile(toolsVersions, []byte(`[{"n":"1"}]`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	path := writePipeline(t, dir, `
resource_types:
- name: listed
  config:
    check: cat `+toolsVersions+`
    in: "true"

resources:
- name: repo
  type: git
  source:
    uri: `+origin+`
    branch: main
- name: tools
  type: listed
  source: {}

jobs:
- name: prep
  plan:
  - get: tools
  - get: repo
- name: build
  plan:
  - get: tools
    passed: [prep]
  - get: repo
  - task: build
    inputs: [repo]
    run: cat repo/README.md >> `+built+`
- name: test
  plan:
  - get: repo
    passed: [prep]
  - task: test
    run: "true"
`)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)

	err = stepsRun(t, []string{"runs", "trigger", "-p", name, "prep", "-w", "--progress", "plain", "--target", served.target()})
	if err != nil {
		t.Fatalf("the real prep: %v", err)
	}

	// Newer than what prep passed, and the only version a check now reports: a one-off that asked the check would build n=2.
	err = os.WriteFile(toolsVersions, []byte(`[{"n":"2"}]`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	out := captureStdout(t, func() {
		err = stepsRun(t, []string{"runs", "trigger", "-p", name, "build", "--source", "repo.branch=cool-branch", "-w", "--progress", "plain", "--target", served.target()})
	})
	if err != nil {
		t.Fatalf("steps runs trigger --source: %v\n%s", err, out)
	}

	if !strings.Contains(out, `get: tools (version: {"n":"1"})`) {
		t.Errorf("build did not take the tools prep passed in the real pipeline:\n%s", out)
	}

	if got := readFile(t, built); got != "cool\n" {
		t.Errorf("build read %q, want cool-branch's README", got)
	}

	err = stepsRun(t, []string{"runs", "trigger", "-p", name, "test", "--source", "repo.branch=cool-branch", "--target", served.target()})
	if err == nil || !strings.Contains(err.Error(), `job "test" gets repo passed: prep`) {
		t.Errorf("a gate on the replaced resource from an unnamed job = %v, want refused naming the job, the resource and the upstream", err)
	}
}

// A failed job gates what follows it in the chain, which never runs, and the terminal exits as the failure.
func TestRunsTriggerSourceStopsTheChainAtAFailure(t *testing.T) {
	t.Parallel()

	origin := branchedRepo(t)
	dir := t.TempDir()
	tested := filepath.Join(dir, "tested")

	path := writePipeline(t, dir, `
resources:
- name: repo
  type: git
  source:
    uri: `+origin+`
    branch: main

jobs:
- name: build
  plan:
  - get: repo
  - task: build
    inputs: [repo]
    run: grep -q main repo/README.md
- name: test
  plan:
  - get: repo
    passed: [build]
  - task: test
    run: touch `+tested+`
`)

	served := startWebFor(t, path, "--interval", "1h", "--one-off-history", "1")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)

	var err error

	out := captureStdout(t, func() {
		err = stepsRun(t, []string{"runs", "trigger", "-p", name, "build", "test", "--source", "repo.branch=cool-branch", "-w", "--progress", "plain", "--target", served.target()})
	})
	if outcome.ExitCode(err) != outcome.ExitFailed {
		t.Errorf("a chain whose first job failed = %v, want the failure as the exit\n%s", err, out)
	}

	if !strings.Contains(out, "not run: test, as build did not pass") {
		t.Errorf("the terminal never said test would not run:\n%s", out)
	}

	stopped := regexp.MustCompile(`one-off\.[a-z0-9]+`).FindString(out)

	// A chain that can queue nothing more is settled, so a newer one-off finishing pushes it past --one-off-history 1.
	err = stepsRun(t, []string{"runs", "trigger", "-p", name, "build", "--source", "repo.branch=main", "-w", "--progress", "plain", "--target", served.target()})
	if err != nil {
		t.Fatalf("a second one-off: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)

	for {
		code, _ := served.get(t, "/api/pipelines/"+stopped+"/runs")
		if code == http.StatusNotFound {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("%s is still served (%d): a chain stopped by a failure never counted as settled", stopped, code)
		}

		time.Sleep(100 * time.Millisecond)
	}

	if fileExists(tested) {
		t.Error("test ran after build failed")
	}
}

// --pin names a version on the replaced source for every job of the chain, and --input still uploads a folder in place of a get. A listing type rather than git, whose check reports only a branch's head, so the pin is not the version a check would pick anyway.
func TestRunsTriggerSourceTakesAPinAndAnInput(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	built, tested := filepath.Join(dir, "built"), filepath.Join(dir, "tested")

	for branch, versions := range map[string]string{"main": `[{"ref":"m1"}]`, "cool": `[{"ref":"c1"},{"ref":"c2"}]`} {
		err := os.WriteFile(filepath.Join(dir, branch+".json"), []byte(versions), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	notes := t.TempDir()

	err := os.WriteFile(filepath.Join(notes, "note.txt"), []byte("uploaded\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	path := writePipeline(t, dir, `
resource_types:
- name: branches
  config:
    check: cat `+dir+`/{{ .source.branch }}.json
    in: echo {{ .version.ref | shellquote }} > ref
- name: unreachable
  config:
    check: exit 1
    in: exit 1

resources:
- name: repo
  type: branches
  source:
    branch: main
- name: notes
  type: unreachable
  source: {}

jobs:
- name: build
  plan:
  - get: repo
  - get: notes
  - task: build
    inputs: [repo, notes]
    run: cat repo/ref notes/note.txt >> `+built+`
- name: test
  plan:
  - get: repo
    passed: [build]
  - task: test
    inputs: [repo]
    run: cat repo/ref >> `+tested+`
`)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)

	out := captureStdout(t, func() {
		err = stepsRun(t, []string{"runs", "trigger", "-p", name, "build", "test", "--source", "repo.branch=cool", "--source", "repo.note=noted", "--pin", "ref=c1",
			"--input", "notes=" + notes, "-w", "--progress", "plain", "--target", served.target()})
	})
	if err != nil {
		t.Fatalf("steps runs trigger --source --pin --input: %v\n%s", err, out)
	}

	assertOverridesNamed(t, out)

	if got := readFile(t, built); got != "c1\nuploaded\n" {
		t.Errorf("build read %q, want the pinned version and the uploaded note", got)
	}

	if got := readFile(t, tested); got != "c1\n" {
		t.Errorf("test read %q, want the pinned version", got)
	}
}

// assertOverridesNamed holds the pin test's terminal to naming each override before anything is queued, by name only: a replaced uri: may carry a token.
func assertOverridesNamed(t *testing.T, out string) {
	t.Helper()

	for _, want := range []string{"source: repo.branch replaced", "source: repo.note ADDED"} {
		if !strings.Contains(out, want) || strings.Index(out, want) > strings.Index(out, "queued:") {
			t.Errorf("the terminal did not say %q before queueing:\n%s", want, out)
		}
	}

	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "source: ") && (strings.Contains(line, "cool") || strings.Contains(line, "noted")) {
			t.Errorf("the terminal printed an override's value: %s", line)
		}
	}
}
