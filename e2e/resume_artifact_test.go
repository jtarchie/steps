package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// artifactResumePipeline is a job that changes a get's artifact in one step
// and needs that change in the next, which fails until flag exists. Every
// fetch appends to fetches.log, so a resume that fetches again is counted.
// tail follows the failing step.
func artifactResumePipeline(dir, versions, gets, tail string) string {
	return fmt.Sprintf(`
resource_types:
- name: counter
  config:
    check: cat %[1]s
    in: |
      echo {{ .version.n | shellquote }} >> %[2]s
      echo {{ .version.n | shellquote }} > n.txt
- name: recorder
  config:
    out: printf '{"published":"yes"}\n'

resources:
- name: ticks
  type: counter
  source: {}
- name: publication
  type: recorder
  source: {}

jobs:
- name: build
  on_failure:
    task: notify
    run: echo failed >> %[3]s
  plan:
%[6]s
  - task: change
    inputs: [repo]
    outputs: [repo]
    run: |
      echo change >> %[4]s
      echo "changed $(cat repo/n.txt)" > repo/changed.txt
  - task: fragile
    inputs: [repo]
    run: |
      cat repo/changed.txt >> %[5]s && { test -f %[7]s || test "$(cat repo/n.txt)" = one; }
%[8]s
`,
		versions,
		filepath.Join(dir, "fetches.log"),
		filepath.Join(dir, "notified.log"),
		filepath.Join(dir, "change.log"),
		filepath.Join(dir, "seen.log"),
		gets,
		filepath.Join(dir, "fixed"),
		tail,
	)
}

// failThenCapture runs the pipeline expecting failure, returning the run id
// and the workspace a resume of it continues in.
//
// The workspace comes from the run's row, not the "workspace kept at" line:
// that line names the job-level build, while the row is re-pointed at the
// tree the get fetched into, which is the one a resume reuses.
func failThenCapture(t *testing.T, path string, flags ...string) (string, string) {
	t.Helper()

	out := captureStdout(t, func() {
		err := stepsRun(t, append([]string{"run", path, "--job", "build"}, flags...))
		if err == nil {
			t.Fatal("expected the fragile step to fail")
		}
	})

	runID := resumeID(t, out)

	var root string

	err := openStateDB(t, path).QueryRowContext(t.Context(), `SELECT workspace FROM runs WHERE id = ?`, runID).Scan(&root)
	if err != nil {
		t.Fatal(err)
	}

	return runID, root
}

// TestResumeContinuesFromTheArtifactTheSkippedStepsChanged is #190: a resume
// fetched the get again, the fetch replaced the artifact, and the steps that
// had changed it were skipped as already succeeded — so the retried step ran
// on a clean checkout, missing everything the run was resumed to keep.
func TestResumeContinuesFromTheArtifactTheSkippedStepsChanged(t *testing.T) {
	t.Parallel()

	for name, gets := range map[string]struct {
		plan    string
		fetches int
	}{
		"plain get":      {"  - get: repo\n    resource: ticks", 1},
		"version: every": {"  - get: repo\n    resource: ticks\n    version: every", 1},
		// The second get of one version is answered by the resource cache, as Concourse's is.
		"in-place get": {"  - get: a\n    resource: ticks\n  - get: repo\n    resource: ticks", 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()

			versions := filepath.Join(dir, "versions.json")
			writePipelineFile(t, versions, `[{"n":"two"}]`)

			path := writePipeline(t, dir, artifactResumePipeline(dir, versions, gets.plan, ""))

			runID, _ := failThenCapture(t, path)
			assertLineCount(t, filepath.Join(dir, "fetches.log"), gets.fetches)

			writePipelineFile(t, filepath.Join(dir, "fixed"), "")

			out := captureStdout(t, func() {
				err := stepsRun(t, []string{"run", "--workspace-root", t.TempDir(), path, "--resume", runID})
				if err != nil {
					t.Fatalf("resume failed: %v", err)
				}
			})

			assertLineCount(t, filepath.Join(dir, "fetches.log"), gets.fetches)
			assertLineCount(t, filepath.Join(dir, "change.log"), 1)

			if got := readFileString(t, filepath.Join(dir, "seen.log")); strings.Count(got, "changed two") != 2 {
				t.Errorf("the retried step did not see the change the skipped step made: seen.log = %q", got)
			}

			if n := strings.Count(out, "skip: repo (already fetched)\n"); n != 1 {
				t.Errorf("the kept get was reported %d times in the documented form, want once:\n%s", n, out)
			}
		})
	}
}

// TestResumeRerunsAJobHookAfterEveryBuildFinished: every build went green and
// only the job's on_success failed, so each build's tree was removed. Nothing
// is left to keep, so the resume fetches into a fresh tree, skips every plan
// step, and runs the hook again — rather than refusing over a missing tree.
// The resumed get says nothing of a skip: it did fetch.
func TestResumeRerunsAJobHookAfterEveryBuildFinished(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	versions := filepath.Join(dir, "versions.json")
	writePipelineFile(t, versions, `[{"n":"one"}]`)

	// The put keeps the chain out of the step cache, which would otherwise
	// skip the build whole and never reach its get.
	hook := fmt.Sprintf("  - put: publication\n    inputs: [repo]\n  on_success:\n    task: announce\n    run: echo announce >> %s && test -f %s",
		filepath.Join(dir, "hook.log"), filepath.Join(dir, "fixed"))

	path := writePipeline(t, dir, artifactResumePipeline(dir, versions, "  - get: repo\n    resource: ticks", hook))

	runID, root := failThenCapture(t, path)
	assertLineCount(t, filepath.Join(dir, "hook.log"), 1)

	writePipelineFile(t, filepath.Join(dir, "fixed"), "")

	out := captureStdout(t, func() {
		err := stepsRun(t, []string{"run", "--workspace-root", t.TempDir(), path, "--resume", runID})
		if err != nil {
			t.Fatalf("resume failed: %v", err)
		}
	})

	assertLineCount(t, filepath.Join(dir, "hook.log"), 2)
	assertLineCount(t, filepath.Join(dir, "change.log"), 1)
	assertLineCount(t, filepath.Join(dir, "seen.log"), 1)
	assertLineCount(t, filepath.Join(dir, "fetches.log"), 2)

	for _, want := range []string{"skip: change (already succeeded)\n", "skip: fragile (already succeeded)\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("the resume did not say %q:\n%s", want, out)
		}
	}

	if strings.Contains(out, "skip: repo") {
		t.Errorf("a get with nothing to keep was reported kept:\n%s", out)
	}

	// The row still names the green build's removed tree; a fresh tree is
	// one the provider creates and cleans, not that path brought back.
	_, err := os.Stat(root)
	if err == nil {
		t.Errorf("the resume recreated the removed tree %s rather than fetching into a fresh one", root)
	}
}

// TestResumeRefusesWhenTheKeptArtifactIsGone: a get the skipped steps changed cannot be fetched fresh without losing their work, so an artifact missing from the kept tree, or reclaimed from the store a failed run filed it in, is named rather than quietly replaced.
func TestResumeRefusesWhenTheKeptArtifactIsGone(t *testing.T) {
	t.Parallel()

	for name, lose := range map[string]struct {
		flags []string
		lose  func(t *testing.T, root string)
		said  []string
	}{
		"filed in the store": {
			lose: reclaimStore,
			said: []string{`artifact "repo"`, "no longer in the store"},
		},
		"kept in the tree": {
			flags: []string{"--keep-workspace"},
			lose: func(t *testing.T, root string) {
				t.Helper()

				err := os.RemoveAll(filepath.Join(root, "artifacts", "repo"))
				if err != nil {
					t.Fatal(err)
				}
			},
			said: []string{`get "repo" was already fetched`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			versions := filepath.Join(dir, "versions.json")
			writePipelineFile(t, versions, `[{"n":"two"}]`)

			path := writePipeline(t, dir, artifactResumePipeline(dir, versions, "  - get: repo\n    resource: ticks", ""))

			runID, root := failThenCapture(t, path, lose.flags...)
			lose.lose(t, root)

			writePipelineFile(t, filepath.Join(dir, "fixed"), "")

			var err error

			out := captureStdout(t, func() {
				err = stepsRun(t, []string{"run", path, "--resume", runID})
			})

			if err == nil {
				t.Fatalf("the resume continued without the artifact the skipped steps changed:\n%s", out)
			}

			for _, want := range append(lose.said, root) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}

			assertLineCount(t, filepath.Join(dir, "fetches.log"), 1)
		})
	}
}

// TestResumeRefusesWhenTheKeptWorkspaceIsGone: a tree kept with its files in it (--keep-workspace files nothing away) and then removed leaves
// nothing to continue from, and that is said before anything runs.
func TestResumeRefusesWhenTheKeptWorkspaceIsGone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	versions := filepath.Join(dir, "versions.json")
	writePipelineFile(t, versions, `[{"n":"two"}]`)

	path := writePipeline(t, dir, artifactResumePipeline(dir, versions, "  - get: repo\n    resource: ticks", ""))

	runID, root := failThenCapture(t, path, "--keep-workspace")

	err := os.RemoveAll(root)
	if err != nil {
		t.Fatal(err)
	}

	out := captureStdout(t, func() {
		err = stepsRun(t, []string{"run", path, "--resume", runID})
	})

	if err == nil || !strings.Contains(err.Error(), "workspace "+root+" is gone") {
		t.Fatalf("want a refusal naming the missing workspace %s, got %v", root, err)
	}

	assertLineCount(t, filepath.Join(dir, "fetches.log"), 1)

	if strings.Contains(out, "resume with:") {
		t.Errorf("the refusal came after the run was put back in flight:\n%s", out)
	}
}

// TestResumeRerunsAGetIntoAnEmptyDirectory is #256: nothing after the get completed, so the resume fetches again — into the kept artifact directory, which still held the first attempt's fetch. An in: is handed an empty directory every time, as Concourse's is (a fresh volume per get), and git's own `remote add origin` is one of many scripts that rely on it.
func TestResumeRerunsAGetIntoAnEmptyDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fixed := filepath.Join(dir, "fixed")
	fetches := filepath.Join(dir, "fetches.log")

	path := writePipeline(t, dir, fmt.Sprintf(`
resource_types:
- name: once
  config:
    check: echo '[{"n":"one"}]'
    in: |
      echo fetch >> %[2]s
      test -z "$(ls -A)" || { echo "in: ran in a directory that is not empty: $(ls -A)" >&2; exit 3; }
      echo {{ .version.n | shellquote }} > n.txt

resources:
- name: repo
  type: once
  source: {}

jobs:
- name: build
  plan:
  - get: repo
  - task: flaky
    inputs: [repo]
    run: test -f %[1]s
`, fixed, fetches))

	runID, _ := failThenCapture(t, path)

	writePipelineFile(t, fixed, "")

	err := stepsRun(t, []string{"run", "--workspace-root", t.TempDir(), path, "--resume", runID})
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}

	assertLineCount(t, fetches, 2)
}

// TestARetriedGetStartsInAnEmptyDirectory: the same contract inside one run — attempt two must not see what attempt one left behind.
func TestARetriedGetStartsInAnEmptyDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	path := writePipeline(t, dir, fmt.Sprintf(`
resource_types:
- name: once
  config:
    check: echo '[{"n":"one"}]'
    in: |
      test -z "$(ls -A)" || { echo "in: ran in a directory that is not empty: $(ls -A)" >&2; exit 3; }
      touch partial
      test -f %[1]s || { touch %[1]s; exit 1; }

resources:
- name: repo
  type: once
  source: {}

jobs:
- name: build
  plan:
  - get: repo
    attempts: 2
`, filepath.Join(dir, "tried")))

	mustRun(t, path, "--job", "build")
}

// TestResumeRefusesWhenAnEditMovedTheKeptSteps: a resume skips finished steps by position, so a step inserted ahead of them would be credited as done without ever running; the resume refuses before anything runs.
func TestResumeRefusesWhenAnEditMovedTheKeptSteps(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	versions := filepath.Join(dir, "versions.json")
	writePipelineFile(t, versions, `[{"n":"two"}]`)

	get := "  - get: repo\n    resource: ticks"
	path := writePipeline(t, dir, artifactResumePipeline(dir, versions, get, ""))

	runID, _ := failThenCapture(t, path)

	writePipeline(t, dir, artifactResumePipeline(dir, versions, get+"\n  - task: inserted\n    run: \"true\"", ""))

	err := stepsRun(t, []string{"run", path, "--resume", runID})
	if err == nil || !strings.Contains(err.Error(), `was "change" and the pipeline now has "inserted" there`) {
		t.Fatalf("want a refusal naming the moved step, got %v", err)
	}

	assertLineCount(t, filepath.Join(dir, "change.log"), 1)
}
