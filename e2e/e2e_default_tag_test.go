package e2e

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/testsshd"
)

// An untagged task and an untagged resource's check both land on the worker the default names; a step's own tag still wins, and an in-process type sets cleanly and stays here.
func TestDefaultTagPlacesWhatNamesNoTag(t *testing.T) {
	t.Parallel()

	box := testsshd.New(t).URL
	other := testsshd.New(t).URL

	dir := t.TempDir()
	checks := filepath.Join(dir, "checks")
	untagged := filepath.Join(dir, "untagged")
	tagged := filepath.Join(dir, "tagged")

	path := writePipeline(t, dir, `
resource_types:
- name: probe
  config:
    check: echo "${STEPS_WORKER-here}" >> `+checks+`; echo '[{"ref":"1"}]'
    in: "true"
resources:
- name: r
  type: probe
  source: {}
- name: tick
  type: cron
  source:
    expression: "0 2 * * *"
jobs:
- name: build
  plan:
  - get: r
    trigger: true
  - task: untagged
    inputs: []
    run: echo "${STEPS_WORKER-here}" > `+untagged+`
  - task: tagged
    tags: [other]
    inputs: []
    run: echo "${STEPS_WORKER-here}" > `+tagged+`
- name: nightly
  plan:
  - get: tick
`)

	served := startWebFor(t, path, "--interval", "1h", "--worker", "box="+box, "--worker", "other="+other, "--default-tag", "box")
	defer served.stopIfRunning(t)

	waitForFile(t, checks)

	if got := readTrimmed(t, checks); !strings.HasPrefix(got, "box") {
		t.Errorf("the untagged resource's check ran on %q, want the default-tag's worker box", got)
	}

	waitForFile(t, tagged)

	if got := readTrimmed(t, untagged); got != "box" {
		t.Errorf("the untagged task ran on %q, want the default-tag's worker box", got)
	}

	if got := readTrimmed(t, tagged); got != "other" {
		t.Errorf("the task tagged other ran on %q: the default overrode a step's own tag", got)
	}
}

// Tags are outside the cache key, so turning the default on re-runs nothing a daemon without it already ran.
func TestDefaultTagReRunsNothing(t *testing.T) {
	t.Parallel()

	box := testsshd.New(t).URL

	dir := t.TempDir()
	log := filepath.Join(dir, "log")

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
  - task: stamp
    inputs: []
    run: echo ran >> `+log+`
`)
	name := cli.PipelineName(path)

	served := startWebFor(t, path, "--interval", "1h")
	state := served.state
	served.trigger(t, name, "build")
	waitForQueueSuccess(t, state, name, 1)
	served.stop(t)

	served = startWeb(t, "--db", state, "--interval", "1h", "--worker", "box="+box, "--default-tag", "box")
	defer served.stop(t)

	served.trigger(t, name, "build")
	waitForQueueSuccess(t, state, name, 2)

	if got := strings.Count(readFileString(t, log), "ran"); got != 1 {
		t.Errorf("the task ran %d times, want 1: turning default-tag on re-ran it", got)
	}
}

// What cannot be placed whole is refused at set, as under an inherited job tag, and the refusal names the option.
func TestDefaultTagRefusesWhatCannotBePlaced(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "app.yml")

	served := startWeb(t, "--db", filepath.Join(dir, "daemon.db"), "--worker", "box=local:", "--default-tag", "box")
	defer served.stop(t)

	for _, tc := range []struct{ why, body, want string }{
		{"an agent without image: would split its file tools from its shell", `
agents:
- name: coder
  source: {model: openrouter/qwen/qwen3.7-flash}
jobs:
- name: build
  plan:
  - agent: coder
    messages: [hi]
`, "needs image: on an agent"},
		{"a task's fix: agent reads this machine's copy", `
jobs:
- name: build
  plan:
  - task: t
    inputs: []
    run: "true"
    fix: coder
agents:
- name: coder
  source: {model: openrouter/qwen/qwen3.7-flash}
`, "task with fix:"},
		{"a pull request checkout lands on the daemon's machine", `
resources:
- name: prs
  type: github-prs
  source:
    repo: acme/app
jobs:
- name: review
  plan:
  - get: prs
`, "checkout: false"},
	} {
		writePipelineFile(t, path, tc.body)

		err := stepsRun(t, []string{"pipeline", "set", "-p", "app", "-c", path, "-n", "--target", served.target()})
		if err == nil || !strings.Contains(err.Error(), "default-tag") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s, yet set answered %v; want a refusal naming default-tag and %q", tc.why, err, tc.want)
		}
	}
}

// validate --config judges by the daemon's default-tag, as the set would.
func TestValidateJudgesByTheDefaultTag(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	config := filepath.Join(dir, "steps.yml")

	writeConfigFile(t, config, "web:\n  default-tag: box\n  worker:\n    box: \"local:\"\n")

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
  - task: t
    inputs: []
    run: "true"
    fix: coder
agents:
- name: coder
  source: {model: openrouter/qwen/qwen3.7-flash}
`)

	err := stepsRun(t, []string{"validate", "--syntax-only", path})
	if err != nil {
		t.Fatalf("without --config the pipeline is fine untagged: %v", err)
	}

	err = stepsRun(t, []string{"validate", "--syntax-only", "--config", config, path})
	if err == nil || !strings.Contains(err.Error(), "default-tag") {
		t.Fatalf("validate --config passed a pipeline the daemon's default-tag refuses: %v", err)
	}
}

// A default nothing maps is refused at startup, rather than as every set's refusal.
func TestDefaultTagNeedsAWorker(t *testing.T) {
	t.Parallel()

	err := stepsRun(t, []string{"web", "--listen", "127.0.0.1:1", "--db", filepath.Join(t.TempDir(), "daemon.db"), "--default-tag", "box"})
	if err == nil || !strings.Contains(err.Error(), "--worker box=") {
		t.Fatalf("web started with a default-tag no --worker maps: %v", err)
	}
}
