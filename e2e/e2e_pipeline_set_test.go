package e2e

// Every test here crosses the HTTP boundary on purpose: set→adopt, compare-and-set, pause and restart are seams a test of either half alone proves nothing about.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/store/sqlite"
	"github.com/jtarchie/steps/internal/web"
)

// TestPipelineSetServesAndPollsWhatWasSet: an empty daemon, one set, and the poll that set causes.
func TestPipelineSetServesAndPollsWhatWasSet(t *testing.T) {
	t.Parallel()

	fixture := newWatchFixture(t, cursorFeed)
	fixture.items(t, 1)

	served := startWeb(t, "--db", fixture.db, "--interval", "100ms")
	defer served.stop(t)

	// An empty daemon must say how to fill it rather than 404 or redirect to nothing.
	code, body := served.get(t, "/")
	if code != http.StatusOK || !strings.Contains(body, "steps pipeline set") {
		t.Fatalf("an empty daemon's root = %d, want 200 saying how to set a pipeline:\n%s", code, body)
	}

	out := captureStdout(t, func() { served.set(t, "items", fixture.pipeline) })
	if !strings.Contains(out, "created") {
		t.Errorf("set did not say it created the pipeline:\n%s", out)
	}

	// The cold start builds the newest version, which proves polling and draining both reached the set pipeline.
	waitForDid(t, fixture, "1")

	out = captureStdout(t, func() { served.pipeline(t, "list") })
	if !strings.Contains(out, "items") || !strings.Contains(out, fixture.pipeline) {
		t.Errorf("pipeline list does not name the pipeline that was set, and the file it was set from:\n%s", out)
	}

	// Served under its name.
	code, _ = served.get(t, "/p/items")
	if code != http.StatusOK {
		t.Errorf("/p/items = %d, want 200", code)
	}

	// And -p is an override, not a requirement: without one the name is the
	// YAML's base name, which is what the empty daemon's own instructions and
	// every doc example rely on.
	err := stepsRun(t, []string{"pipeline", "set", "-c", fixture.pipeline, "-n", "--target", served.target()})
	if err != nil {
		t.Fatalf("steps pipeline set with no -p: %v", err)
	}

	if code, _ := served.get(t, "/p/"+cli.PipelineName(fixture.pipeline)); code != http.StatusOK {
		t.Errorf("a set with no -p did not land under the YAML's base name (%s)", cli.PipelineName(fixture.pipeline))
	}
}

// TestPipelineSetAppliesAnEdit: setting is the ONLY way a served pipeline changes, and a trigger the edit adds is polled after the set.
func TestPipelineSetAppliesAnEdit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	versions := filepath.Join(dir, "versions.json")
	log := filepath.Join(dir, "ran.log")

	writePipelineFile(t, versions, `[{"n":"1"}]`)
	reloadPipeline(t, path, "build")

	served := startWebFor(t, path, "--interval", "100ms")
	defer served.stop(t)

	// Nothing watches the file any more, so this edit must change nothing served.
	writePipelineFile(t, path, `
defaults:
  preflight:
    disabled: true
resource_types:
- name: feed
  config:
    check: cat `+versions+`
    in: "true"
resources:
- name: items
  type: feed
  source: {}
jobs:
- name: build
  plan:
  - get: items
    trigger: true
  - task: compile
    inputs: [items]
    run: echo built >> `+log+`
- name: deploy
  plan:
  - task: ship
    inputs: []
    run: echo shipped
`)

	time.Sleep(300 * time.Millisecond)

	if _, page := served.get(t, "/p/"+cli.PipelineName(path)); strings.Contains(page, "deploy") {
		t.Fatal("the daemon picked up an edit nobody set")
	}

	if fileExists(log) {
		t.Fatal("the daemon polled a trigger nobody set")
	}

	served.set(t, cli.PipelineName(path), path)

	waitForServedPage(t, served, "/p/"+cli.PipelineName(path), "deploy")
	waitForFile(t, log)
}

// TestPipelineSetCarriesIncludes: a run_file: is pipeline-relative and the daemon has no sibling filesystem, so the script must travel with the set.
func TestPipelineSetCarriesIncludes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	log := filepath.Join(dir, "ran.log")

	err := os.MkdirAll(filepath.Join(dir, "ci"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	writePipelineFile(t, filepath.Join(dir, "ci", "build.sh"), "echo from-the-include >> "+log+"\n")

	// Several, so get's listing has an order to keep.
	for _, name := range []string{"e", "a", "d", "b", "c"} {
		writePipelineFile(t, filepath.Join(dir, "ci", name+".sh"), "true\n")
	}

	writePipelineFile(t, path, `
jobs:
- name: build
  plan:
  - task: compile
    inputs: []
    run_file: ci/build.sh
  - task: e
    run_file: ci/e.sh
  - task: a
    run_file: ci/a.sh
  - task: d
    run_file: ci/d.sh
  - task: b
    run_file: ci/b.sh
  - task: c
    run_file: ci/c.sh
`)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stop(t)

	// Removed AFTER the set so a daemon reading its own disk instead of the bundle would fail here.
	err = os.Remove(filepath.Join(dir, "ci", "build.sh"))
	if err != nil {
		t.Fatal(err)
	}

	served.trigger(t, cli.PipelineName(path), "build")
	waitForFile(t, log)

	if got := readFileString(t, log); !strings.Contains(got, "from-the-include") {
		t.Errorf("the job ran %q, want the included script's output", got)
	}

	// What was set must be readable back, or the daemon is the only copy of a configuration nobody can see.
	out := captureStdout(t, func() { served.pipeline(t, "get", "-p", cli.PipelineName(path)) })
	if !strings.Contains(out, "run_file: ci/build.sh") {
		t.Errorf("get does not print the configuration that was set:\n%s", out)
	}

	listed := regexp.MustCompile(`(?m)^# --- (\S+) `).FindAllStringSubmatch(out, -1)

	includes := make([]string, 0, len(listed))
	for _, match := range listed {
		includes = append(includes, match[1])
	}

	if want := []string{"ci/a.sh", "ci/b.sh", "ci/build.sh", "ci/c.sh", "ci/d.sh", "ci/e.sh"}; !slices.Equal(includes, want) {
		t.Errorf("get listed the includes as %v, want %v: one order, so two gets of one configuration diff clean", includes, want)
	}
}

// TestPipelineSetRefusesWhatCannotRunHere: the refusal must land in the terminal that asked, which is why the transport is HTTP.
func TestPipelineSetRefusesWhatCannotRunHere(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := pipelinePath(t, dir)

	writePipelineFile(t, path, `
agents:
- name: reviewer
  source:
    model: openrouter/qwen/qwen3.7-flash
    api_key_env: STEPS_TEST_ABSENT_KEY
jobs:
- name: review
  plan:
  - agent: reviewer
    messages: [hi]
`)

	served := startWebFor(t, path, "--interval", "1h", "--skip-set")
	defer served.stop(t)

	err := stepsRun(t, []string{"pipeline", "set", "-p", "review", "-c", path, "-n", "--target", served.target()})
	if err == nil {
		t.Fatal("set accepted a pipeline whose api_key_env is not set on the daemon's machine")
	}

	if !strings.Contains(err.Error(), "STEPS_TEST_ABSENT_KEY") {
		t.Errorf("the refusal does not name what is missing: %v", err)
	}

	if code, _ := served.get(t, "/p/review"); code != http.StatusNotFound {
		t.Errorf("/p/review = %d after a refused set, want 404", code)
	}
}

// TestARefusedSetLeavesNothingForTheNextRestartToChokeOn.
//
// The record is DURABLE and the workspace check is the last thing that can
// refuse, so ordering them the other way round bricked the daemon: the
// configuration became current, the set was refused, and the next restart
// read that row, failed the same check, and exited — with no endpoint left to
// fix it through, because the endpoint is what the daemon was going to serve.
//
// The lever is a file at `--workspace-root` — ENOTDIR for every user, root included — which refuses at NewProvider, before Probe/Validate (TestTheDaemonsWorkspaceCheckRefusesARootItCannotWrite covers those).
func TestARefusedSetLeavesNothingForTheNextRestartToChokeOn(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	root := filepath.Join(dir, "unwritable")

	breakRoot(t, root)

	writePipelineFile(t, path, `
jobs:
- name: build
  plan:
  - task: compile
    inputs: []
    run: echo built
`)

	served := startWebFor(t, path, "--interval", "1h", "--skip-set", "--workspace-root", root)

	err := stepsRun(t, []string{"pipeline", "set", "-p", "app", "-c", path, "-n", "--target", served.target()})
	if err == nil {
		t.Fatal("a set whose workspace root is a file, not a directory, was accepted")
	}

	if !strings.Contains(err.Error(), "workspace") {
		t.Errorf("the refusal does not name the workspace: %v", err)
	}

	served.stop(t)

	// The proof: a daemon reading what that set left behind still starts, and
	// still serves nothing rather than refusing to run at all.
	restarted := startWeb(t, "--db", served.state, "--interval", "1h", "--workspace-root", root)
	defer restarted.stop(t)

	code, body := restarted.get(t, "/")
	if code != http.StatusOK || !strings.Contains(body, "steps pipeline set") {
		t.Fatalf("after a refused set the daemon restarted to %d, want the empty index:\n%s", code, body)
	}
}

// TestARestartServesTheRestAndShowsTheBrokenOne: a pipeline a restart cannot serve used to stop the daemon from starting at all, taking every healthy pipeline down with it. It is served-or-shown now: never dropped, never the reason the rest are not served, and repaired by setting it again.
func TestARestartServesTheRestAndShowsTheBrokenOne(t *testing.T) {
	t.Parallel()

	restarted, root, path := restartWithABrokenPipeline(t)
	defer restarted.stopIfRunning(t)

	if code, _ := restarted.get(t, "/p/healthy"); code != http.StatusOK {
		t.Fatalf("/p/healthy = %d after a restart with a broken neighbour, want it served", code)
	}

	if reason := restarted.onrootBrokenReason(t); !strings.Contains(reason, "not found on PATH") {
		t.Errorf("/api/pipelines lists onroot broken with %q, want the missing mcp command named", reason)
	}

	code, page := restarted.get(t, "/")
	if code != http.StatusOK || !strings.Contains(page, "onroot") || !strings.Contains(page, "not serving") || !strings.Contains(page, "not found on PATH") {
		t.Errorf("/ = %d, want the overview naming the broken pipeline rather than redirecting past it:\n%s", code, page)
	}

	err := stepsRun(t, []string{"pipeline", "get", "-p", "onroot", "--target", restarted.target()})
	if err == nil || !strings.Contains(err.Error(), "not found on PATH") {
		t.Errorf("steps pipeline get on the broken pipeline = %v, want the reason", err)
	}

	assertASetRepairs(t, restarted, root, path)

	restarted.stop(t)
}

// assertASetRepairs puts the tool back and sets the same configuration again, which is the ordinary repair.
func assertASetRepairs(t *testing.T, restarted *webProcess, tool, path string) {
	t.Helper()

	writeTool(t, tool)

	out := captureStdout(t, func() { restarted.set(t, "onroot", path) })
	if !strings.Contains(out, "repaired") {
		t.Errorf("the repairing set said %q, want it called a repair", out)
	}

	if reason := restarted.onrootBrokenReason(t); reason != "" {
		t.Errorf("/api/pipelines still lists onroot broken after the repair: %s", reason)
	}

	if code, _ := restarted.get(t, "/p/onroot"); code != http.StatusOK {
		t.Errorf("/p/onroot = %d after the repair, want it served", code)
	}
}

// restartWithABrokenPipeline sets healthy and onroot, stops, removes the command onroot's mcp server names — something this machine checks of one pipeline and not the other, which a daemon-wide --workspace-root no longer is — and restarts, returning the command's path and onroot's pipeline file.
func restartWithABrokenPipeline(t *testing.T) (*webProcess, string, string) {
	t.Helper()

	return restartWithABrokenPipelineOn(t, filepath.Join(t.TempDir(), "state.db"))
}

// restartWithABrokenPipelineOn is restartWithABrokenPipeline against a state database the caller names.
func restartWithABrokenPipelineOn(t *testing.T, state string) (*webProcess, string, string) {
	t.Helper()

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	tool := filepath.Join(dir, "tool")

	writeTool(t, tool)

	writePipelineFile(t, path, `
mcp_servers:
- name: probe
  command: `+tool+`
jobs:
- name: build
  plan:
  - task: compile
    inputs: []
    run: echo built
`)

	healthy := filepath.Join(dir, "healthy.yml")
	writePipelineFile(t, healthy, "jobs:\n- name: build\n  plan:\n  - task: compile\n    inputs: []\n    run: echo built\n")

	served := startWeb(t, "--db", state, "--interval", "1h")
	served.set(t, "healthy", healthy)
	served.set(t, "onroot", path)
	served.stop(t)

	err := os.Remove(tool)
	if err != nil {
		t.Fatal(err)
	}

	return startWeb(t, "--db", state, "--interval", "1h"), tool, path
}

// writeTool puts an executable at path, which is all an mcp server's command needs to pass the set-time check.
func writeTool(t *testing.T, path string) {
	t.Helper()

	err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700) //nolint:gosec // an executable is the point
	if err != nil {
		t.Fatal(err)
	}
}

// breakRoot leaves a workspace root this machine cannot supply for ANY user: a
// regular file where the provider needs the directory, so the MkdirAll it does
// there fails with ENOTDIR. A read-only mode cannot stand in for this — root
// writes through one, so the "broken" state never happens and the test passes
// vacuously (#251). root must be a path this test made, since it is removed
// first.
func breakRoot(t *testing.T, root string) {
	t.Helper()

	err := os.RemoveAll(root)
	if err != nil {
		t.Fatal(err)
	}

	writePipelineFile(t, root, "")
}

// onrootBrokenReason is why /api/pipelines lists onroot as held and not served, empty when it does not.
func (w *webProcess) onrootBrokenReason(t *testing.T) string {
	t.Helper()

	_, body := w.get(t, "/api/pipelines")

	var rows []web.PipelineSummary

	err := json.Unmarshal([]byte(body), &rows)
	if err != nil {
		t.Fatalf("/api/pipelines: %v: %s", err, body)
	}

	reason := ""

	for _, row := range rows {
		if row.Name == "onroot" && row.Broken != "" {
			reason = row.Broken
		}
	}

	return reason
}

// TestPipelineSetIsCompareAndSet: a set that diffed against a revision that has since moved must be refused, not applied over the newer one.
func TestPipelineSetIsCompareAndSet(t *testing.T) {
	t.Parallel()

	path := flagFixture(t)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stop(t)

	name := cli.PipelineName(path)

	body, err := json.Marshal(map[string]any{
		"source":     "jobs:\n- name: build\n  plan:\n  - task: compile\n    inputs: []\n    run: echo stale\n",
		"expect_sha": "not-the-current-one",
	})
	if err != nil {
		t.Fatal(err)
	}

	status, reply := served.put(t, "/api/pipelines/"+name, body)
	if status != http.StatusConflict {
		t.Fatalf("a set against a stale sha answered %d, want 409: %s", status, reply)
	}

	// A refused set must leave what is served untouched.
	out := captureStdout(t, func() { served.pipeline(t, "get", "-p", name) })
	if strings.Contains(out, "echo stale") {
		t.Error("a refused set changed what is served")
	}

	// The CLI diffs first and sends the sha it saw, so its set goes through.
	served.set(t, name, path)
}

// TestPipelinePauseIsTheCircuitBreaker: paused means no polling, no
// admission and a refused trigger, until unpause. A webhook delivery to a
// paused pipeline is TestWebhookDeliveryWhilePausedBuildsOnUnpause's.
//
// Every window here is longer than the drainer's own idle backoff, which is
// what a sabotage pass showed to be load-bearing: a shorter one passes with
// the admission gate removed, because the drain was merely between naps.
func TestPipelinePauseIsTheCircuitBreaker(t *testing.T) {
	t.Parallel()

	fixture := newWatchFixture(t, cursorFeed)
	fixture.items(t, 1)

	served := startWebFor(t, fixture.pipeline, "--interval", "100ms")
	defer served.stop(t)

	name := cli.PipelineName(fixture.pipeline)

	waitForDid(t, fixture, "1")

	served.pipeline(t, "pause", "-p", name)

	// A poll already in flight is allowed to finish before the feed grows.
	time.Sleep(300 * time.Millisecond)
	fixture.items(t, 2)

	trigger := fmt.Sprintf("http://%s/p/%s/jobs/build/trigger", served.addr, name)
	if status := postEmpty(t, trigger); status != http.StatusConflict {
		t.Errorf("manual trigger on a paused pipeline answered %d, want 409", status)
	}

	// A row queued BEFORE the pause is the drain's own gate, and the only way
	// to see it: with the poller stopped, nothing else puts work in front of
	// the drain to be refused.
	enqueueDirectly(t, served.state, name, "build")

	time.Sleep(drainIdleWindow)

	if did := fixture.did(t); strings.Join(did, " ") != "1" {
		t.Fatalf("a paused pipeline built %v, want nothing after 1", did)
	}

	if !queueHasPending(t, served.state, name) {
		t.Error("a paused pipeline claimed the row that was queued before it was paused")
	}

	if _, page := served.get(t, "/p/"+name); !strings.Contains(page, "paused") {
		t.Error("the pipeline's page does not say it is paused")
	}

	served.pipeline(t, "unpause", "-p", name)

	waitForDid(t, fixture, "1", "2")
}

// drainIdleWindow is longer than the drainer's own idle backoff, so a claim
// that did not happen inside it did not happen because it was refused rather
// than because the worker was asleep.
const drainIdleWindow = 2 * time.Second

// TestTheOverviewSaysWhatStateAPipelineIsInAndReleasesIt: the root of a daemon
// holding several pipelines is the first page an operator opens, and a paused
// pipeline there looked exactly like a quiet one — the table said name, jobs
// and file, none of which changes when everything stops. The remedy has to be
// on the same page: pause lived only on /api, which refuses a browser on
// purpose (docs/web.md, Security), so the UI could report a state it had no
// way to change and told the reader to go find a terminal.
func TestTheOverviewSaysWhatStateAPipelineIsInAndReleasesIt(t *testing.T) {
	t.Parallel()

	fixture := newWatchFixture(t, cursorFeed)
	fixture.items(t, 1)

	served := startWebFor(t, fixture.pipeline, "--interval", "100ms")
	defer served.stop(t)

	name := cli.PipelineName(fixture.pipeline)

	// A second pipeline, because / redirects straight through to the board when a daemon holds exactly one.
	served.set(t, "quiet", flagFixture(t))

	waitForDid(t, fixture, "1")

	// The task writing its line is not the build being over: the row says running until the run is finalized.
	waitForOverviewRow(t, served, name, "passed")

	served.pipeline(t, "pause", "-p", name)

	code, page := served.get(t, "/")
	if code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200:\n%s", code, page)
	}

	row := overviewRow(t, page, name)

	if !strings.Contains(row, "paused") {
		t.Errorf("the overview's row for a paused pipeline does not say so:\n\t%s", row)
	}

	if !strings.Contains(row, "passed") {
		t.Errorf("the overview's row does not say how the pipeline last ran:\n\t%s", row)
	}

	if quiet := overviewRow(t, page, "quiet"); strings.Contains(quiet, "paused") {
		t.Errorf("a running pipeline's row claims to be paused:\n\t%s", quiet)
	}

	// Paused is paused: a version that arrives now builds on unpause and not before.
	time.Sleep(300 * time.Millisecond)
	fixture.items(t, 2)

	time.Sleep(drainIdleWindow)

	if did := fixture.did(t); strings.Join(did, " ") != "1" {
		t.Fatalf("a paused pipeline built %v, want nothing after 1", did)
	}

	if status := served.post(t, "/p/"+name+"/unpause"); status != http.StatusSeeOther {
		t.Fatalf("the browser's unpause answered %d, want 303", status)
	}

	waitForDid(t, fixture, "1", "2")

	// And back, because a control that only releases is one an operator cannot use twice.
	if status := served.post(t, "/p/"+name+"/pause"); status != http.StatusSeeOther {
		t.Fatalf("the browser's pause answered %d, want 303", status)
	}

	if _, page := served.get(t, "/"); !strings.Contains(overviewRow(t, page, name), "paused") {
		t.Error("a pipeline paused from the browser does not read as paused")
	}
}

// TestPauseAllStopsEveryPipelineAndHandsEachItsOwnStateBack: a stop gap for
// the whole daemon in one press rather than one per pipeline, and releasing
// it is not "unpause everything" — a pipeline somebody paused on purpose
// before stays paused, because the daemon-wide pause never touched it.
func TestPauseAllStopsEveryPipelineAndHandsEachItsOwnStateBack(t *testing.T) {
	t.Parallel()

	fixture := newWatchFixture(t, cursorFeed)
	fixture.items(t, 1)

	served := startWebFor(t, fixture.pipeline, "--interval", "100ms")
	defer served.stop(t)

	name := cli.PipelineName(fixture.pipeline)

	served.set(t, "held", flagFixture(t))
	served.pipeline(t, "pause", "-p", "held")

	waitForDid(t, fixture, "1")

	if _, page := served.get(t, "/"); !strings.Contains(page, `action="/pause-all"`) {
		t.Fatalf("the overview offers no way to pause everything:\n%s", page)
	}

	if status := served.post(t, "/pause-all"); status != http.StatusSeeOther {
		t.Fatalf("pause all answered %d, want 303", status)
	}

	time.Sleep(300 * time.Millisecond)
	fixture.items(t, 2)

	trigger := fmt.Sprintf("http://%s/p/%s/jobs/build/trigger", served.addr, name)
	if status := postEmpty(t, trigger); status != http.StatusConflict {
		t.Errorf("manual trigger under pause all answered %d, want 409", status)
	}

	enqueueDirectly(t, served.state, name, "build")

	time.Sleep(drainIdleWindow)

	if did := fixture.did(t); strings.Join(did, " ") != "1" {
		t.Fatalf("pause all let a pipeline build %v, want nothing after 1", did)
	}

	_, page := served.get(t, "/")
	if !strings.Contains(page, `action="/unpause-all"`) {
		t.Errorf("the overview under pause all does not offer to resume:\n%s", page)
	}

	if _, board := served.get(t, "/p/"+name); !strings.Contains(board, "everything is paused") {
		t.Error("a pipeline's own page does not say the daemon is paused")
	}

	if status := served.post(t, "/unpause-all"); status != http.StatusSeeOther {
		t.Fatalf("unpause all answered %d, want 303", status)
	}

	waitForDid(t, fixture, "1", "2")

	_, page = served.get(t, "/")
	if !strings.Contains(overviewRow(t, page, "held"), "paused") {
		t.Error("unpause all released a pipeline that was paused on its own before")
	}

	if strings.Contains(overviewRow(t, page, name), "paused") {
		t.Error("unpause all left a pipeline paused that was running before")
	}
}

// overviewRow slices the row the overview's pipeline table draws for one
// slug. Scoped to that table rather than to the page: the run feed below it
// links every pipeline too, so a page-wide search would let one pipeline's
// state satisfy an assertion about another's.
func overviewRow(t *testing.T, page, slug string) string {
	t.Helper()

	table := strings.Index(page, `id="pipelines-table"`)
	if table < 0 {
		t.Fatalf("the overview has no pipeline table:\n%s", page)
	}

	rest := page[table:]

	mark := strings.Index(rest, `href="/p/`+slug+`"`)
	if mark < 0 {
		t.Fatalf("the overview's pipeline table has no row for %q:\n%s", slug, page)
	}

	open := strings.LastIndex(rest[:mark], "<tr")

	shut := strings.Index(rest[mark:], "</tr>")
	if open < 0 || shut < 0 {
		t.Fatalf("the overview's row for %q is not a table row:\n%s", slug, page)
	}

	return rest[open : mark+shut]
}

// TestPipelineDestroyForgetsEverything: destroy is one DELETE, so the route, the rows and the history all go.
func TestPipelineDestroyForgetsEverything(t *testing.T) {
	// A destroy or rename acts on the mcp logins filed under the pipeline's name, so not the real user's.
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("STEPS_ENCRYPTION_KEY", testEncryptionKey)
	t.Setenv("HOME", dir)

	path := flagFixture(t)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stop(t)

	name := cli.PipelineName(path)

	served.trigger(t, name, "build")
	waitForQueueSuccess(t, served.state, name, 1)

	served.pipeline(t, "destroy", "-p", name, "-n")

	if code, _ := served.get(t, "/p/"+name); code != http.StatusNotFound {
		t.Errorf("/p/%s = %d after destroy, want 404", name, code)
	}

	reader, err := sqlite.OpenReader(served.state)
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}

	defer func() { _ = reader.Close() }()

	rows, err := reader.Pipelines(t.Context())
	if err != nil {
		t.Fatalf("Pipelines: %v", err)
	}

	for _, row := range rows {
		if row.Name == name {
			t.Errorf("destroy left the pipelines row behind: %+v", row)
		}
	}

	// Destroyed rather than stopped: a re-set starts with no history.
	served.set(t, name, path)

	// A run's row carries the st-passed class; the word alone is also the status chip's, which a page with no runs still draws.
	if code, page := served.get(t, "/p/"+name+"/runs"); code != http.StatusOK || strings.Contains(page, "st-passed") {
		t.Errorf("a re-set pipeline still shows the destroyed one's runs (%d):\n%s", code, page)
	}
}

// TestPipelineRenameKeepsHistory: a rename is one UPDATE, so the old name's runs become the new name's.
func TestPipelineRenameKeepsHistory(t *testing.T) {
	// A destroy or rename acts on the mcp logins filed under the pipeline's name, so not the real user's.
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("STEPS_ENCRYPTION_KEY", testEncryptionKey)
	t.Setenv("HOME", dir)

	path := flagFixture(t)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stop(t)

	name := cli.PipelineName(path)

	served.trigger(t, name, "build")
	waitForQueueSuccess(t, served.state, name, 1)

	served.pipeline(t, "rename", "-p", name, "--to", "renamed")

	if code, _ := served.get(t, "/p/"+name); code != http.StatusNotFound {
		t.Errorf("/p/%s = %d after rename, want 404", name, code)
	}

	code, page := served.get(t, "/p/renamed/runs")
	if code != http.StatusOK || !strings.Contains(page, "passed") {
		t.Errorf("/p/renamed/runs = %d, want the run recorded under the old name:\n%s", code, page)
	}

	// The read commands must follow the name, or history is reachable from the browser and not the terminal.
	out := captureStdout(t, func() {
		err := stepsRun(t, []string{"runs", "-p", "renamed", "--db", served.state})
		if err != nil {
			t.Fatalf("steps runs under the new name: %v", err)
		}
	})

	if !strings.Contains(out, "succeeded") {
		t.Errorf("steps runs -p renamed does not list the run:\n%s", out)
	}
}

// TestPipelineRenameRefusesWhileABuildRuns: a rename rebuilds the served pipeline, which cancels its drain, so one that went ahead mid-build aborted work nobody asked to stop.
func TestPipelineRenameRefusesWhileABuildRuns(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("STEPS_ENCRYPTION_KEY", testEncryptionKey)
	t.Setenv("HOME", dir)

	started := filepath.Join(dir, "started")
	release := filepath.Join(dir, "release")

	path := writePipeline(t, dir, `
jobs:
- name: slow
  plan:
  - task: wait
    inputs: []
    run: |
      touch `+started+`
      until [ -f `+release+` ]; do sleep 0.05; done
`)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })

	name := cli.PipelineName(path)

	served.trigger(t, name, "slow")
	waitForFile(t, started)

	runID := newestRun(t, served.state, name, "slow").ID

	err := stepsRun(t, []string{"pipeline", "rename", "-p", name, "--to", "renamed", "--target", served.target()})
	if err == nil {
		t.Fatal("a rename went ahead with a build running")
	}

	if !strings.Contains(err.Error(), runID) || !strings.Contains(err.Error(), "steps runs abort") {
		t.Errorf("the refusal does not name the running build and how to stop it: %v", err)
	}

	if code, _ := served.get(t, "/p/"+name); code != http.StatusOK {
		t.Errorf("/p/%s = %d after a refused rename, want it still served", name, code)
	}

	if got := newestRun(t, served.state, name, "slow").Status; got != "running" {
		t.Errorf("the build is %q after a refused rename, want still running", got)
	}

	err = os.WriteFile(release, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	waitForRunStatus(t, served.state, name, runID, "succeeded")

	served.pipeline(t, "rename", "-p", name, "--to", "renamed")

	if got := newestRun(t, served.state, "renamed", "slow").ID; got != runID {
		t.Errorf("the newest run under the new name is %s, want %s — the one that finished", got, runID)
	}

	served.stop(t)
}

// TestPipelineSetSurvivesARestart: a restart serves what was set from the database, with nobody setting it again.
func TestPipelineSetSurvivesARestart(t *testing.T) {
	t.Parallel()

	fixture := newWatchFixture(t, cursorFeed)
	fixture.items(t, 1)

	served := startWebFor(t, fixture.pipeline, "--interval", "100ms")
	name := cli.PipelineName(fixture.pipeline)

	waitForDid(t, fixture, "1")
	served.stop(t)

	// With the file gone, only the daemon's own record can serve the pipeline.
	err := os.Remove(fixture.pipeline)
	if err != nil {
		t.Fatal(err)
	}

	served = startWeb(t, "--db", fixture.db, "--interval", "100ms")
	defer served.stop(t)

	if code, _ := served.get(t, "/p/"+name); code != http.StatusOK {
		t.Fatalf("/p/%s = %d after a restart, want the pipeline served from the database", name, code)
	}

	fixture.items(t, 2)
	waitForDid(t, fixture, "1", "2")
}

// TestPipelineSetVarsArePerPipeline: one file set twice under two vars is two pipelines, each running under its own.
func TestPipelineSetVarsArePerPipeline(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	log := filepath.Join(dir, "greetings.log")

	writePipelineFile(t, path, `
jobs:
- name: build
  plan:
  - task: greet
    inputs: []
    run: echo ((greeting)) >> `+log+`
`)

	served := startWeb(t, "--db", filepath.Join(dir, "state.db"), "--interval", "1h")
	defer served.stop(t)

	served.set(t, "hello", path, "-v", "greeting=hello")
	served.set(t, "goodbye", path, "-v", "greeting=goodbye")

	served.trigger(t, "hello", "build")
	served.trigger(t, "goodbye", "build")

	deadline := time.Now().Add(20 * time.Second)

	for time.Now().Before(deadline) {
		if fileExists(log) && strings.Count(readFileString(t, log), "\n") == 2 {
			break
		}

		time.Sleep(50 * time.Millisecond)
	}

	got := readFileString(t, log)
	if !strings.Contains(got, "hello") || !strings.Contains(got, "goodbye") {
		t.Errorf("the two pipelines ran with %q, want one greeting each", got)
	}
}

// TestWebTakesNoPipelineArguments pins the pure-server decision: set configures the daemon and nothing else does.
func TestWebTakesNoPipelineArguments(t *testing.T) {
	t.Parallel()

	err := stepsRun(t, []string{"web", flagFixture(t), "--listen", "127.0.0.1:1"})
	if err == nil {
		t.Fatal("steps web accepted a pipeline file argument")
	}

	if !strings.Contains(err.Error(), "could not parse flags") {
		t.Errorf("the argument was rejected by the command rather than by the grammar: %v", err)
	}

	for _, flag := range []string{"--once", "--var", "--vars-file", "--name"} {
		err = stepsRun(t, []string{"web", flag, "x", "--listen", "127.0.0.1:1"})
		if err == nil || !strings.Contains(err.Error(), "could not parse flags") {
			t.Errorf("steps web still accepts %s: %v", flag, err)
		}
	}
}

func (w *webProcess) set(t *testing.T, name, path string, extra ...string) {
	t.Helper()

	args := append([]string{"pipeline", "set", "-p", name, "-c", path, "-n", "--target", w.target()}, extra...)

	err := stepsRun(t, args)
	if err != nil {
		t.Fatalf("steps pipeline set %s: %v", name, err)
	}
}

func (w *webProcess) pipeline(t *testing.T, args ...string) {
	t.Helper()

	err := stepsRun(t, append(append([]string{"pipeline"}, args...), "--target", w.target()))
	if err != nil {
		t.Fatalf("steps pipeline %v: %v", args, err)
	}
}

// Through the UI's own route, so the trigger is the one a person's click sends.
//
// Redirects are not followed: a trigger answers 303 to the waiting room, and
// following it would report the waiting room's own 200 instead.
func (w *webProcess) trigger(t *testing.T, name, job string) {
	t.Helper()

	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	url := fmt.Sprintf("http://%s/p/%s/jobs/%s/trigger", w.addr, name, job)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("trigger %s/%s answered %d, want 303", name, job, resp.StatusCode)
	}
}

func (w *webProcess) target() string { return "http://" + w.addr }

func (w *webProcess) get(t *testing.T, path string) (int, string) {
	t.Helper()

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+w.addr+path, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)

	return resp.StatusCode, string(body)
}

// Raw HTTP rather than the CLI, because the CLI always sends the sha it just fetched and cannot send a stale one.
func (w *webProcess) put(t *testing.T, path string, body []byte) (int, string) {
	t.Helper()

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://"+w.addr+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("PUT %s: %v", path, err)
	}

	defer func() { _ = resp.Body.Close() }()

	reply, _ := io.ReadAll(resp.Body)

	return resp.StatusCode, string(reply)
}

// reloadPipeline writes a pipeline whose job names are the caller's, so a set is visible on the pages the daemon serves.
func reloadPipeline(t *testing.T, path string, jobs ...string) {
	t.Helper()

	body := &strings.Builder{}
	body.WriteString("jobs:\n")

	for _, job := range jobs {
		body.WriteString("- name: " + job + "\n  plan:\n  - task: compile\n    inputs: []\n    run: echo " + job + "\n")
	}

	writePipelineFile(t, path, body.String())
}

// waitForServedPage polls a real backgrounded daemon's page until it says what the caller expects.
func waitForServedPage(t *testing.T, served *webProcess, path, want string) {
	t.Helper()

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	deadline := time.Now().Add(15 * time.Second)

	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+served.addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}

		resp, err := client.Do(req)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if strings.Contains(string(body), want) {
				return
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("the served page %s never said %q", path, want)
}

// waitForOverviewRow polls / until one pipeline's row says want; the caller's own assertion reports a row that never does.
func waitForOverviewRow(t *testing.T, served *webProcess, name, want string) {
	t.Helper()

	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, page := served.get(t, "/"); strings.Contains(overviewRow(t, page, name), want) {
			return
		}
	}
}
