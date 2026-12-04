package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
)

const statusSHA = "abababababababababababababababababababab"

// statusPipeline gets a commit from a custom type whose version carries only a git-style ref, sets pending from that input, runs task, and reports the outcome from the job's hooks, on a do: block, since a job-level hook takes no inputs; params is the pending put's params:.
func statusPipeline(fake *fakeGitHub, task, params string) string {
	return `
resource_types:
- name: commits
  config:
    check: echo '[{"ref":"` + statusSHA + `"}]'
    in: "true"
resources:
- name: commit
  type: commits
  source: {}
- name: status
  type: github-status
  source:
    repo: ` + fakeRepo + `
    endpoint: ` + fake.URL() + `
jobs:
- name: build
  plan:
  - get: commit
  - put: started
    resource: status
    inputs: [commit]
    params:` + params + `
  - do:
    - task: work
      inputs: []
      run: ` + task + `
    on_success:
      put: passed
      resource: status
      inputs: [commit]
      params: {state: success}
    on_failure:
      put: failed
      resource: status
      inputs: [commit]
      params: {state: failure}
`
}

// TestEndToEndGitHubStatusReportsAFailure: the failure branch no doc example runs. A block's on_failure hook still reads the get's version, so the failure lands on the commit the pending did, under the same context, and replaces it.
func TestEndToEndGitHubStatusReportsAFailure(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)

	err := stepsRun(t, []string{"run", writePipeline(t, t.TempDir(), statusPipeline(fake, "exit 1", "\n      state: pending")), "--job", "build"})
	if err == nil {
		t.Fatal("run succeeded, want the failing task to fail it")
	}

	want := []fakeStatus{{SHA: statusSHA, State: "pending", Context: "build"}, {SHA: statusSHA, State: "failure", Context: "build"}}
	if got := fake.postedStatuses(); !slices.Equal(got, want) {
		t.Errorf("statuses = %+v, want %+v", got, want)
	}
}

// TestEndToEndGitHubStatusLinksTheRun crosses the daemon's published address into the status: target_url is the run page of the run that set it.
func TestEndToEndGitHubStatusLinksTheRun(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)
	path := writePipeline(t, t.TempDir(), statusPipeline(fake, "true", "\n      state: pending"))

	served := startWebFor(t, path, "--interval", "1h", "--external-url", "https://ci.example/steps/")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)
	served.trigger(t, name, "build")

	deadline := time.Now().Add(time.Minute)
	for len(fake.postedStatuses()) < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	run := newestRun(t, served.state, name, "build")
	link := "https://ci.example/steps/p/" + name + "/runs/" + run.ID

	got := fake.postedStatuses()
	if len(got) != 2 || got[0].TargetURL != link || got[1].TargetURL != link || got[1].State != "success" {
		t.Errorf("statuses = %+v, want pending then success, each linking %s", got, link)
	}

	served.stop(t)
}

// TestEndToEndGitHubStatusNeedsOneCommit: two inputs that each name a commit leave the put to say which; it fails naming both rather than guessing.
func TestEndToEndGitHubStatusNeedsOneCommit(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)
	pipeline := strings.Replace(statusPipeline(fake, "true", "\n      state: pending"), "- name: status\n", `- name: other
  type: commits
  source: {kind: other}
- name: status
`, 1)
	pipeline = strings.Replace(pipeline, "  - get: commit\n  - put: started\n    resource: status\n    inputs: [commit]\n", "  - get: commit\n  - get: other\n  - put: started\n    resource: status\n    inputs: [commit, other]\n", 1)

	err := stepsRun(t, []string{"run", writePipeline(t, t.TempDir(), pipeline), "--job", "build"})
	if err == nil || !strings.Contains(err.Error(), "several inputs name a commit (commit, other)") {
		t.Fatalf("run = %v, want the put refused naming both inputs", err)
	}

	// The pending put failed before the block, so its hooks never fired.
	if got := fake.postedStatuses(); len(got) != 0 {
		t.Errorf("statuses = %+v, want none", got)
	}
}

// TestEndToEndGitHubStatusEndsOnSuccessEveryRun: a second run on the same state database, whose task is a cache hit, still sets pending and then success, so the commit never sits on pending.
func TestEndToEndGitHubStatusEndsOnSuccessEveryRun(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)
	dir := t.TempDir()
	path := writePipeline(t, dir, statusPipeline(fake, "true", "\n      state: pending"))

	for run := 1; run <= 2; run++ {
		mustRun(t, "run", path, "--job", "build", "--db", dir+"/state.db")

		got := fake.postedStatuses()
		if len(got) != 2*run || got[len(got)-2].State != "pending" || got[len(got)-1].State != "success" || got[len(got)-1].SHA != statusSHA {
			t.Fatalf("after run %d statuses = %+v, want each run to end pending then success on %s", run, got, statusSHA)
		}
	}
}

// TestEndToEndGitHubStatusAcrossSHAs: an across: put names each cell's commit with a rendered params.sha, which load cannot check yet; the put checks the value it rendered to, so a cell rendering a path is refused before it reaches the route.
func TestEndToEndGitHubStatusAcrossSHAs(t *testing.T) {
	t.Parallel()

	pipeline := func(fake *fakeGitHub, values string) string {
		return `
resources:
- name: status
  type: github-status
  source:
    repo: ` + fakeRepo + `
    endpoint: ` + fake.URL() + `
jobs:
- name: deploy
  plan:
  - across:
    - var: sha
      values: ` + values + `
    put: status
    params:
      state: success
      sha: "{{ .vars.sha }}"
`
	}

	fake := newFakeGitHub(t)
	other := strings.Repeat("cd", 20)

	mustRun(t, "run", writePipeline(t, t.TempDir(), pipeline(fake, `["`+statusSHA+`", "`+other+`"]`)), "--job", "deploy")

	got := fake.postedStatuses()
	if len(got) != 2 || got[0].SHA == got[1].SHA || !slices.ContainsFunc(got, func(s fakeStatus) bool { return s.SHA == other }) {
		t.Errorf("statuses = %+v, want one per cell's commit", got)
	}

	err := stepsRun(t, []string{"run", writePipeline(t, t.TempDir(), pipeline(fake, `["../../pulls/1"]`)), "--job", "deploy"})
	if err == nil || !strings.Contains(err.Error(), `params.sha: "../../pulls/1" is not a full commit hash`) {
		t.Fatalf("run = %v, want the rendered sha refused", err)
	}

	if got := fake.postedStatuses(); len(got) != 2 {
		t.Errorf("statuses = %+v, want the refused cell to have sent nothing", got)
	}
}

// TestValidateGitHubStatusRefusals: what is wrong with a status put without asking GitHub is a load error.
func TestValidateGitHubStatusRefusals(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)

	for name, tc := range map[string]struct{ params, want string }{
		"no state":         {"\n      description: hi", "params.state is required"},
		"abort":            {"\n      state: abort", `params.state: "abort" is not a commit status state (pending, success, failure, error)`},
		"from a non-input": {"\n      state: pending\n      from: elsewhere", `params.from: "elsewhere" is not a get among this put's inputs (commit)`},
		"from and sha":     {"\n      state: pending\n      from: commit\n      sha: " + statusSHA, "params.from and params.sha both say which commit"},
		"a short sha":      {"\n      state: pending\n      sha: abc123", `params.sha: "abc123" is not a full commit hash`},
		"a path sha":       {"\n      state: pending\n      sha: ../../pulls/1", `params.sha: "../../pulls/1" is not a full commit hash`},
		"long description": {"\n      state: pending\n      description: " + strings.Repeat("x", 141), "params.description is 141 characters; GitHub takes at most 140"},
		"not a link":       {"\n      state: pending\n      target_url: ci.example/run", `params.target_url: "ci.example/run" is not an http or https address`},
	} {
		t.Run(name, func(t *testing.T) {
			err := stepsRun(t, []string{"validate", writePipeline(t, t.TempDir(), statusPipeline(fake, "true", tc.params))})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("validate = %v, want %q", err, tc.want)
			}
		})
	}

	get := strings.Replace(statusPipeline(fake, "true", "\n      state: pending"), "  - get: commit\n", "  - get: commit\n  - get: status\n", 1)

	err := stepsRun(t, []string{"validate", writePipeline(t, t.TempDir(), get)})
	if err == nil || !strings.Contains(err.Error(), "only publishes") {
		t.Errorf("validate = %v, want a get of a github-status refused", err)
	}

	noInputs := strings.Replace(statusPipeline(fake, "true", "\n      state: pending"), "    resource: status\n    inputs: [commit]\n    params:\n      state: pending", "    resource: status\n    params:\n      state: pending", 1)

	err = stepsRun(t, []string{"validate", writePipeline(t, t.TempDir(), noInputs)})
	if err == nil || !strings.Contains(err.Error(), "no get among its inputs names the commit") {
		t.Errorf("validate = %v, want a put with nothing naming its commit refused", err)
	}

	bySHA := strings.Replace(statusPipeline(fake, "true", "\n      state: pending\n      sha: "+statusSHA), "    resource: status\n    inputs: [commit]\n    params:\n      state: pending", "    resource: status\n    params:\n      state: pending", 1)

	err = stepsRun(t, []string{"validate", writePipeline(t, t.TempDir(), bySHA)})
	if err != nil {
		t.Errorf("validate = %v, want a put naming its commit by sha to load with no inputs", err)
	}
}
