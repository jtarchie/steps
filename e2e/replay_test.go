package e2e

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// replayIDPattern pulls the forked run's id out of the line a replay prints.
var replayIDPattern = regexp.MustCompile(`replay: ([A-Za-z0-9]+) from`)

// TestReplayRerunsOnlyTheTargetStep is the whole feature: tuning the LAST step
// of a plan must not cost the plan.
//
// Agent steps are unconditionally unskippable, so editing a synthesizer's
// prompt re-runs every lens, compiler and reviewer ahead of it — at full price,
// every time. Replay restores the state the source run reached instead: the
// forked workspace carries what earlier steps produced, and their step record
// says they ran.
func TestReplayRerunsOnlyTheTargetStep(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	expensive := filepath.Join(dir, "expensive.log")
	tuned := filepath.Join(dir, "tuned.log")

	pipeline := func(message string) string {
		return fmt.Sprintf(`
jobs:
- name: publish
  plan:
  - task: expensive
    outputs: [artifact]
    run: |
      echo ran >> %[1]s
      echo produced > artifact/file.txt
  - task: tuned
    inputs: [artifact]
    run: |
      echo %[3]s >> %[2]s
      test -s artifact/file.txt
`, expensive, tuned, message)
	}

	path := writePipeline(t, dir, pipeline("first"))

	// --keep-workspace, because a replay forks the tree the source run left.
	err := stepsRun(t, []string{"run", path, "--job", "publish", "--keep-workspace"})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}

	assertLineCount(t, expensive, 1)
	assertLineCount(t, tuned, 1)

	source := runIDFromStore(t, path)

	// The edit under test: only the last step's text changes.
	writePipeline(t, dir, pipeline("second"))

	out := captureStdout(t, func() {
		err = stepsRun(t, []string{"run", path, "--job", "publish", "--replay", source, "--from", "tuned", "--keep-workspace"})
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
	})

	if !replayIDPattern.MatchString(out) {
		t.Errorf("the replay did not report a forked run id:\n%s", out)
	}

	// The expensive step did NOT run again — that is the entire point.
	assertLineCount(t, expensive, 1)

	// ...and the tuned step did, against the artifact the first run produced.
	assertLineCount(t, tuned, 2)

	if !strings.Contains(readFileString(t, tuned), "second") {
		t.Error("the replayed step ran the old text, so the edit under test was not what executed")
	}
}

// TestReplayRerunsAnUnchangedStep: a replay is asked for to run the step again, so the steps it skips must not chain it onto the source run's nodes, where an unchanged step would find its own success and replay nothing.
func TestReplayRerunsAnUnchangedStep(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	again := filepath.Join(dir, "again.log")

	path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: publish
  plan:
  - task: first
    run: echo first
  - task: again
    run: echo ran >> %[1]s
`, again))

	err := stepsRun(t, []string{"run", path, "--job", "publish", "--keep-workspace"})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}

	captureStdout(t, func() {
		err = stepsRun(t, []string{"run", path, "--job", "publish", "--replay", runIDFromStore(t, path), "--from", "again"})
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
	})

	assertLineCount(t, again, 2)
}

// TestReplayForksRatherThanMutating pins the choice not to re-enter the source
// run: the run being compared against has to still be there afterwards, or
// measuring a prompt change destroys its own baseline.
func TestReplayForksRatherThanMutating(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran.log")

	path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: publish
  plan:
  - task: first
    run: echo ran >> %[1]s
  - task: second
    run: echo ran >> %[1]s
`, marker))

	err := stepsRun(t, []string{"run", path, "--job", "publish", "--keep-workspace"})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}

	source := runIDFromStore(t, path)

	out := captureStdout(t, func() {
		err = stepsRun(t, []string{"run", path, "--job", "publish", "--replay", source, "--from", "second", "--keep-workspace"})
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
	})

	match := replayIDPattern.FindStringSubmatch(out)
	if match == nil {
		t.Fatalf("no replay id reported:\n%s", out)
	}

	if match[1] == source {
		t.Error("the replay reused the source run's id, so the baseline it was meant to be compared against is gone")
	}

	// The source run's own record survives untouched.
	if !runExists(t, path, source) {
		t.Error("the source run disappeared; a replay must fork history, not overwrite it")
	}
}

// TestReplayRefusesAnUnknownStep keeps a typo from silently replaying the
// whole plan, which is exactly what the feature exists to avoid paying for.
func TestReplayRefusesAnUnknownStep(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran.log")

	path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: publish
  plan:
  - task: only
    run: echo ran >> %s
`, marker))

	err := stepsRun(t, []string{"run", path, "--job", "publish", "--keep-workspace"})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}

	source := runIDFromStore(t, path)

	err = stepsRun(t, []string{"run", path, "--job", "publish", "--replay", source, "--from", "typo"})
	if err == nil {
		t.Fatal("a replay from a step that does not exist was accepted")
	}

	if !strings.Contains(err.Error(), "no step named") {
		t.Errorf("the error does not name the problem: %v", err)
	}
}

// TestReplayNeedsAFromStep refuses the spelling that would quietly re-run
// everything at full price.
func TestReplayNeedsAFromStep(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran.log")

	path := writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: publish
  plan:
  - task: only
    run: echo ran >> %s
`, marker))

	err := stepsRun(t, []string{"run", path, "--job", "publish", "--keep-workspace"})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}

	err = stepsRun(t, []string{"run", path, "--job", "publish", "--replay", runIDFromStore(t, path)})
	if err == nil {
		t.Fatal("--replay without --from was accepted")
	}

	if !strings.Contains(err.Error(), "--from") {
		t.Errorf("the error does not say what is missing: %v", err)
	}
}

// counterResource is a resource whose check answers what versions holds and whose in: logs each fetch to fetches.
func counterResource(versions, fetches string) string {
	return fmt.Sprintf(`
resource_types:
- name: counter
  config:
    check: cat %s
    in: echo {{ .version.n | shellquote }} > n.txt; echo ran >> %s

resources:
- name: ticks
  type: counter
  source: {}
`, versions, fetches)
}

// TestReplayFromAnEarlierStepInsideTheBuild is #362: a run that failed at its last step, whose fix belongs to an earlier step, is replayed from that step with the edit applied, without running what came before it again, against the version the run fetched rather than the newest.
func TestReplayFromAnEarlierStepInsideTheBuild(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		from string
	}{
		// prepare finished inside the build, so the replay keeps its artifact and the fetch it changed.
		"a later step": {from: "compile"},
		// Nothing in the build finished, so the get is fetched again at the version the run was created with; the resource cache answers it, and the step cache the unchanged prepare.
		"the step after the get": {from: "prepare"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			log := func(step string) string { return filepath.Join(dir, step+".log") }
			versions := filepath.Join(dir, "versions.json")

			writePipelineFile(t, versions, `[{"n":"1"}]`)

			pipeline := func(result string) string {
				return counterResource(versions, log("fetch")) + fmt.Sprintf(`
jobs:
- name: build
  plan:
  - get: ticks
  - task: prepare
    outputs: [out]
    run: echo ran >> %[1]s; echo prepared > out/prepared.txt
  - task: compile
    inputs: [ticks, out]
    outputs: [out]
    run: echo ran >> %[2]s; cp ticks/n.txt out/n.txt; echo %[3]s > out/result.txt
  - task: gate
    inputs: [out]
    run: echo ran >> %[4]s; test -s out/prepared.txt; test "$(cat out/n.txt)" = 1; test "$(cat out/result.txt)" = fixed
`, log("prepare"), log("compile"), result, log("gate"))
			}

			path := writePipeline(t, dir, pipeline("broken"))

			source, _ := failThenCapture(t, path)
			assertLineCount(t, log("gate"), 1)

			// A newer version arrives while the run sits failed; the replay must not build it.
			writePipelineFile(t, versions, `[{"n":"1"},{"n":"2"}]`)
			writePipeline(t, dir, pipeline("fixed"))

			out := captureStdout(t, func() {
				err := stepsRun(t, []string{"run", path, "--job", "build", "--replay", source, "--from", tc.from})
				if err != nil {
					t.Fatalf("replay: %v", err)
				}
			})

			if !replayIDPattern.MatchString(out) {
				t.Errorf("the replay did not report a forked run id:\n%s", out)
			}

			assertLineCount(t, log("fetch"), 1)
			assertLineCount(t, log("prepare"), 1)
			assertLineCount(t, log("compile"), 2)
			assertLineCount(t, log("gate"), 2)
		})
	}
}

// TestReplayInsideAGreenBuildRunsTheStepAgain: the get a replay restores hashes as the source's did, so with nothing edited the whole build read as an unchanged chain and was skipped, replaying nothing.
func TestReplayInsideAGreenBuildRunsTheStepAgain(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran.log")
	versions := filepath.Join(dir, "versions.json")

	writePipelineFile(t, versions, `[{"n":"1"}]`)

	path := writePipeline(t, dir, counterResource(versions, filepath.Join(dir, "fetch.log"))+fmt.Sprintf(`
jobs:
- name: publish
  plan:
  - get: ticks
  - task: again
    run: echo ran >> %s
`, marker))

	// --keep-workspace, because a green build's tree is otherwise removed.
	err := stepsRun(t, []string{"run", path, "--job", "publish", "--keep-workspace"})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}

	captureStdout(t, func() {
		err = stepsRun(t, []string{"run", path, "--job", "publish", "--replay", runIDFromStore(t, path), "--from", "again"})
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
	})

	assertLineCount(t, marker, 2)
}

// TestReplayInsideALoopFollowsTheRouteTheRunTook: the passes before --from are restored as the run walked them, so a loop the run went round is not walked again, and a replay from inside it starts at that step's first pass.
func TestReplayInsideALoopFollowsTheRouteTheRunTook(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		from   string
		checks int
	}{
		"the looping step": {from: "check", checks: 3},
		"after the loop":   {from: "report", checks: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			log := func(step string) string { return filepath.Join(dir, step+".log") }
			versions := filepath.Join(dir, "versions.json")

			writePipelineFile(t, versions, `[{"n":"1"}]`)

			// check fails until work has run twice, so the first run goes round the loop once.
			pipeline := func(report string) string {
				return counterResource(versions, log("fetch")) + fmt.Sprintf(`
jobs:
- name: build
  plan:
  - get: ticks
  - task: work
    run: echo ran >> %[1]s
  - task: check
    run: echo ran >> %[2]s; test "$(wc -l < %[1]s)" -ge 2
    to: { failure: work }
    max_visits: 3
  - task: report
    run: echo ran >> %[3]s; %[4]s
`, log("work"), log("check"), log("report"), report)
			}

			path := writePipeline(t, dir, pipeline("false"))

			source, _ := failThenCapture(t, path)
			assertLineCount(t, log("work"), 2)
			assertLineCount(t, log("check"), 2)

			writePipeline(t, dir, pipeline("true"))

			captureStdout(t, func() {
				err := stepsRun(t, []string{"run", path, "--job", "build", "--replay", source, "--from", tc.from})
				if err != nil {
					t.Fatalf("replay: %v", err)
				}
			})

			assertLineCount(t, log("work"), 2)
			assertLineCount(t, log("check"), tc.checks)
			assertLineCount(t, log("report"), 2)
		})
	}
}

// TestReplayCapturesAVarAgain: a load_var: is never recorded as done, since its value lives only in the run that captured it, so the replay walks past it and runs it again instead of refusing it as a step the run never completed.
func TestReplayCapturesAVarAgain(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	versions := filepath.Join(dir, "versions.json")
	use := filepath.Join(dir, "use.log")

	writePipelineFile(t, versions, `[{"n":"1"}]`)

	pipeline := func(last string) string {
		return counterResource(versions, filepath.Join(dir, "fetch.log")) + fmt.Sprintf(`
jobs:
- name: build
  plan:
  - get: ticks
  - task: meta
    outputs: [meta]
    run: echo v7 > meta/tag.txt
  - load_var: tag
    inputs: [meta]
    file: meta/tag.txt
    reveal: true
  - task: use
    run: echo ((.:tag)) >> %[1]s; %[2]s
`, use, last)
	}

	path := writePipeline(t, dir, pipeline("false"))

	source, _ := failThenCapture(t, path)

	writePipeline(t, dir, pipeline("true"))

	captureStdout(t, func() {
		err := stepsRun(t, []string{"run", path, "--job", "build", "--replay", source, "--from", "use"})
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
	})

	if got := readFileString(t, use); got != "v7\nv7\n" {
		t.Errorf("use.log = %q, want the captured tag on both runs", got)
	}
}

// TestReplayKeepsAJumpTheRunTook: a restored step routes on the outcome it recorded, so a step its to: jumped past in the run is not run by the replay.
func TestReplayKeepsAJumpTheRunTook(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	log := func(step string) string { return filepath.Join(dir, step+".log") }
	versions := filepath.Join(dir, "versions.json")

	writePipelineFile(t, versions, `[{"n":"1"}]`)

	pipeline := func(last string) string {
		return counterResource(versions, log("fetch")) + fmt.Sprintf(`
jobs:
- name: build
  plan:
  - get: ticks
  - task: first
    run: "true"
    to: { success: last, failure: middle }
  - task: middle
    run: echo ran >> %[1]s
  - task: last
    run: echo ran >> %[2]s; %[3]s
`, log("middle"), log("last"), last)
	}

	path := writePipeline(t, dir, pipeline("false"))

	source, _ := failThenCapture(t, path)

	writePipeline(t, dir, pipeline("true"))

	captureStdout(t, func() {
		err := stepsRun(t, []string{"run", path, "--job", "build", "--replay", source, "--from", "last"})
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
	})

	assertNoFile(t, log("middle"))
	assertLineCount(t, log("last"), 2)
}

// TestReplayRefusesAStepTheRunNeverReached: a --from past where the run stopped, or one a to: route jumped over, has no state to start from, so it is refused naming why rather than run against a tree the run never had.
func TestReplayRefusesAStepTheRunNeverReached(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		first, last, from, want string
	}{
		// first fails and routes to middle, which fails too.
		"past the failure": {first: "false", last: "false", from: "last", want: `never completed step 2 ("middle"), so it never reached "last"`},
		// first succeeds and jumps to last, which passes: the run is green and never ran middle.
		"routed past it": {first: "true", last: "true", from: "middle", want: `never reached "middle": the route it recorded went past it`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			versions := filepath.Join(dir, "versions.json")

			writePipelineFile(t, versions, `[{"n":"1"}]`)

			path := writePipeline(t, dir, counterResource(versions, filepath.Join(dir, "fetch.log"))+fmt.Sprintf(`
jobs:
- name: build
  plan:
  - get: ticks
  - task: first
    run: %[1]s
    to: { success: last, failure: middle }
  - task: middle
    run: "false"
  - task: last
    run: %[2]s
`, tc.first, tc.last))

			// --keep-workspace, so the green run's tree is there and the refusal is the route's.
			_ = stepsRun(t, []string{"run", path, "--job", "build", "--keep-workspace"})
			source := runIDFromStore(t, path)

			err := stepsRun(t, []string{"run", path, "--job", "build", "--replay", source, "--from", tc.from})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("replay = %v, want a refusal saying %s", err, tc.want)
			}

			if !strings.Contains(err.Error(), source) {
				t.Errorf("the refusal does not name the run: %v", err)
			}
		})
	}
}

// runIDFromStore returns the most recent run's id for a pipeline. Read from
// the store rather than scraped from stdout: a successful run prints no id,
// and it is successful runs a replay forks.
func runIDFromStore(t *testing.T, pipelinePath string) string {
	t.Helper()

	st := openStoreFor(t, pipelinePath)

	runs, err := st.ListRuns(context.Background(), "", 1)
	if err != nil {
		t.Fatal(err)
	}

	if len(runs) == 0 {
		t.Fatal("no runs recorded")
	}

	return runs[0].ID
}

// runExists reports whether a run's record survives.
func runExists(t *testing.T, pipelinePath, runID string) bool {
	t.Helper()

	st := openStoreFor(t, pipelinePath)

	_, ok, err := st.FindRunRow(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}

	return ok
}
