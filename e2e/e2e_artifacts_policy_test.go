package e2e

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/dockerapi"
	"github.com/jtarchie/steps/internal/store"
)

// makeOnBox is a placed producer whose output a docker worker keeps, with rest after it.
func makeOnBox(rest string) string {
	return `
jobs:
- name: build
  plan:
  - task: make
    tags: [box]
    image: ` + dockerE2EImage + `
    outputs: [src]
    run: echo made > src/word
` + rest
}

const readHere = "  - task: publish\n    inputs: [src]\n    run: cat src/word\n"

func setPolicyPipeline(t *testing.T, served *webProcess, path, body string) (string, error) {
	t.Helper()
	writePipelineFile(t, path, body)

	var err error

	out := captureStdout(t, func() {
		err = stepsRun(t, []string{"pipeline", "set", "-p", "app", "-c", path, "-n", "--target", served.target()})
	})

	return out, err
}

// buildUnderPolicy triggers build and waits for its nth run to finish: the run, and its page.
func buildUnderPolicy(t *testing.T, served *webProcess, state string, nth int) (store.RunRow, string) {
	t.Helper()
	served.trigger(t, "app", "build")

	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		runs := listRuns(t, state, "app", "build")
		if len(runs) == nth && runs[0].Status != store.RunRunning {
			_, page := served.get(t, "/p/app/runs/"+runs[0].ID)

			return runs[0], page
		}
	}

	t.Fatalf("run %d never finished", nth)

	return store.RunRow{}, ""
}

func mustSetPolicyPipeline(t *testing.T, served *webProcess, path, body string) {
	t.Helper()

	_, err := setPolicyPipeline(t, served, path, body)
	if err != nil {
		t.Fatalf("the daemon refused a pipeline it should accept: %v", err)
	}
}

// A daemon under placed needs only its database: a tick fetched here and an artifact made here both reach the worker, the edit stays there, and with every other file gone the failed run still resumes in a new process. The step fails until its cache on the worker remembers it, so the resume must bring it the tick again.
func TestArtifactsPlacedNeedsOnlyTheDatabase(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	worker, _ := dockerSSHWorker(t)
	dir := t.TempDir()
	state, path := filepath.Join(dir, "daemon.db"), filepath.Join(dir, "app.yml")
	args := []string{"--db", state, "--worker", "box=" + worker, "--artifacts", "placed"}

	served := startWeb(t, args...)

	mustSetPolicyPipeline(t, served, path, `
resources:
- name: tick
  type: cron
  source: {expression: "0 0 29 2 *", fire_immediately: true}
jobs:
- name: build
  plan:
  - get: tick
  - task: seed
    outputs: [notes]
    run: echo here > notes/a
  - task: edit
    tags: [box]
    image: `+dockerE2EImage+`
    inputs: [notes]
    outputs: [notes]
    run: echo there >> notes/a
  - task: use
    tags: [box]
    image: `+dockerE2EImage+`
    inputs: [tick, notes]
    caches: [{path: seen}]
    run: |
      [ -n "$(ls tick)" ] || exit 3
      [ -f seen/once ] || { touch seen/once; exit 1; }
      echo got-$(cat notes/a | tr '\n' '-')
`)

	run, _ := buildUnderPolicy(t, served, state, 1)
	if run.Status != store.RunFailed {
		t.Fatalf("the first pass ended %s, want failed", run.Status)
	}

	scratch := filepath.Dir(run.Workspace)
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })

	_, err := os.Stat(filepath.Join(dir, "workspace"))
	if !os.IsNotExist(err) {
		t.Errorf("placed made a workspace beside its database: %v", err)
	}

	served.stop(t)

	err = os.RemoveAll(scratch)
	if err != nil {
		t.Fatal(err)
	}

	served = startWeb(t, args...)
	defer served.stop(t)

	status := postEmpty(t, "http://"+served.addr+"/p/app/runs/"+run.ID+"/resume")
	if status != http.StatusOK {
		t.Fatalf("the resume answered %d", status)
	}

	page := ""

	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		run = listRuns(t, state, "app", "build")[0]
		if run.Status == store.RunSucceeded {
			_, page = served.get(t, "/p/app/runs/"+run.ID)

			break
		}
	}

	if !strings.Contains(page, "got-here-there-") {
		t.Errorf("the resumed run ended %s, without the tick and the edited artifact", run.Status)
	}
}

// The operator's say over files reaching the daemon's machine: placed refuses at set the step that would copy one, accepts the plan that keeps it on the worker, and stops in the run the copy the file could not show (the guarded producer never runs, so src is still the worker's).
func TestArtifactsPlacedKeepsAWorkersFilesOffTheDaemon(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	worker, _ := dockerSSHWorker(t)
	dir := t.TempDir()
	state, path := filepath.Join(dir, "daemon.db"), filepath.Join(dir, "app.yml")

	served := startWeb(t, "--db", state, "--worker", "box="+worker, "--artifacts", "placed")
	defer served.stop(t)

	_, err := setPolicyPipeline(t, served, path, makeOnBox(readHere))
	if err == nil || !strings.Contains(err.Error(), "artifacts: placed") || !strings.Contains(err.Error(), `reads "src" on this machine`) {
		t.Fatalf("placed accepted a step here that reads a worker's artifact: %v", err)
	}

	mustSetPolicyPipeline(t, served, path, makeOnBox("  - task: consume\n    tags: [box]\n    image: "+dockerE2EImage+"\n    inputs: [src]\n    run: echo got-$(cat src/word)\n"))

	run, page := buildUnderPolicy(t, served, state, 1)
	if run.Status != store.RunSucceeded || !strings.Contains(page, "got-made") {
		t.Errorf("a plan that stays on its worker ended %s under placed", run.Status)
	}

	mustSetPolicyPipeline(t, served, path, makeOnBox("  - task: remake\n    when: {run: \"false\"}\n    outputs: [src]\n    run: echo here > src/word\n"+readHere))

	run, page = buildUnderPolicy(t, served, state, 2)
	if run.Status == store.RunSucceeded || !strings.Contains(page, "artifacts: placed") {
		t.Errorf("a copy only the run could see ended %s, without the policy's reason on its page", run.Status)
	}
}

// warn is how an operator finds out what placed would refuse: the set lists it, the run says it, and both still go ahead; validate answers from the daemon's file alone.
func TestArtifactsWarnListsWhatWouldComeHome(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	worker, _ := dockerSSHWorker(t)
	dir := t.TempDir()
	state, path, config := filepath.Join(dir, "daemon.db"), filepath.Join(dir, "app.yml"), filepath.Join(dir, "steps.yml")

	writeConfigFile(t, config, "web:\n  artifacts: warn\n  worker:\n    box: "+worker+"\n")

	served := startWeb(t, "--db", state, "--config", config)
	defer served.stop(t)

	out, err := setPolicyPipeline(t, served, path, makeOnBox(readHere))
	if err != nil || !strings.Contains(out, "warning: artifacts:") || !strings.Contains(out, `reads "src" on this machine`) {
		t.Fatalf("set under warn = %v, without the step it should list:\n%s", err, out)
	}

	run, page := buildUnderPolicy(t, served, state, 1)
	if run.Status != store.RunSucceeded || !strings.Contains(page, "artifacts: warn") {
		t.Errorf("the run ended %s; want it to pass and say what it copied", run.Status)
	}

	stderr := captureStderr(t)

	err = stepsRun(t, []string{"validate", "--syntax-only", "--config", config, path})
	if err != nil || !strings.Contains(stderr(), `reads "src" on this machine`) {
		t.Errorf("validate under warn = %v, without the step:\n%s", err, stderr())
	}

	writeConfigFile(t, config, "web:\n  artifacts: placed\n  worker:\n    box: "+worker+"\n")

	err = stepsRun(t, []string{"validate", "--syntax-only", "--config", config, path})
	if err == nil || !strings.Contains(err.Error(), "artifacts: placed") {
		t.Errorf("validate under placed = %v, want the set's refusal", err)
	}
}

func TestArtifactsRefusesWhatItCannotMean(t *testing.T) {
	t.Parallel()

	db := filepath.Join(t.TempDir(), "daemon.db")

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--artifacts", "loud"}, "any, warn or placed"},
		{[]string{"--artifacts", "placed", "--artifact-store", "s3://bucket/prefix"}, "--artifact-store"},
	} {
		err := stepsRun(t, append([]string{"web", "--listen", "127.0.0.1:1", "--db", db}, tc.args...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("web %v = %v, want a refusal naming %q", tc.args, err, tc.want)
		}
	}
}

// Only the job's latest failure keeps its files from eviction (steps#412): the next run to finish gives back the one before it, failed or not, and keeps its own if it failed.
func TestAFailedRunsFilesAreReleasedByTheJobsNextRun(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	dir := t.TempDir()
	path := filepath.Join(dir, "pipeline.yml")

	docker, err := dockerapi.New("")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = docker.Close() }()

	pins := func(run string) int {
		t.Helper()

		volumes, err := docker.ListVolumes(t.Context(), map[string]string{"steps.cache": "pin", "steps.run": run})
		if err != nil {
			t.Fatal(err)
		}

		return len(volumes)
	}

	run := func(word, last string) string {
		t.Helper()
		writePipelineFile(t, path, "jobs:\n- name: build\n  plan:\n"+untaggedProducer()+"      echo "+word+" > src/word\n  - task: last\n    run: \""+last+"\"\n")

		err := stepsRun(t, []string{path})
		if (err == nil) != (last == "true") {
			t.Fatalf("run %s: %v", word, err)
		}

		runs, err := openStoreFor(t, path).ListRuns(t.Context(), "build", 1)
		if err != nil || len(runs) != 1 {
			t.Fatalf("ListRuns: %v (%d)", err, len(runs))
		}

		return runs[0].ID
	}

	first := run("one", "false")
	if pins(first) == 0 {
		t.Fatal("a failed run kept nothing for a resume")
	}

	second := run("two", "false")
	if pins(first) != 0 || pins(second) == 0 {
		t.Errorf("after a second failure the first holds %d and the second %d; want only the second's", pins(first), pins(second))
	}

	run("three", "true")

	if pins(second) != 0 {
		t.Errorf("after a success the failure before it still holds %d", pins(second))
	}
}
