package e2e

import (
	"slices"
	"strings"
	"testing"
)

// assigneePipeline hands pull request 7, found by a github-prs get, to whoever the params say; params is the put's params: block.
func assigneePipeline(fake *fakeGitHub, params string) string {
	return `
resources:
- name: pr
  type: github-prs
  source:
    repo: ` + fakeRepo + `
    endpoint: ` + fake.URL() + `
    checkout: false
- name: assignee
  type: github-assignee
  source:
    repo: ` + fakeRepo + `
    endpoint: ` + fake.URL() + `
jobs:
- name: hand-back
  plan:
  - get: pr
  - put: assignee
    inputs: [pr]
    params:` + params + `
`
}

const handBack = `
      add: [author]
      remove: ["@me"]`

// TestEndToEndGitHubAssigneeHandsBackToTheAuthor: author is read from the get's pr.json and @me from GitHub, the token's user comes off, someone else assigned stays, and a second run, a replay, finds the pull request as asked.
func TestEndToEndGitHubAssigneeHandsBackToTheAuthor(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)
	pr := reviewablePR()
	pr.Assignees = []string{fake.login, "carol"}
	fake.addPR(pr)

	path := writePipeline(t, t.TempDir(), assigneePipeline(fake, handBack))

	for range 2 {
		mustRun(t, "run", path, "--job", "hand-back")

		if got, want := fake.assigneesOn(7), []string{"carol", "alice"}; !slices.Equal(got, want) {
			t.Errorf("assignees on #7 = %v, want %v", got, want)
		}
	}
}

// TestEndToEndGitHubAssigneeAuthorFromAnIssue: a github-issues get writes issue.json, which names its author the same way.
func TestEndToEndGitHubAssigneeAuthorFromAnIssue(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)
	fake.addLabeledIssue(12, "triage")

	path := writePipeline(t, t.TempDir(), `
resources:
- name: issue
  type: github-issues
  source:
    repo: `+fakeRepo+`
    endpoint: `+fake.URL()+`
    labels: [triage]
- name: assignee
  type: github-assignee
  source:
    repo: `+fakeRepo+`
    endpoint: `+fake.URL()+`
jobs:
- name: hand-back
  plan:
  - get: issue
  - put: assignee
    inputs: [issue]
    params:
      add: [author]
`)

	mustRun(t, "run", path, "--job", "hand-back")

	if got, want := fake.assigneesOn(12), []string{"alice"}; !slices.Equal(got, want) {
		t.Errorf("assignees on #12 = %v, want %v", got, want)
	}
}

// TestEndToEndGitHubAssigneeAddWinsOverRemove: on the token user's own pull request, author and @me are one person; the add wins, so the hand-back leaves them assigned rather than nobody.
func TestEndToEndGitHubAssigneeAddWinsOverRemove(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)
	pr := reviewablePR()
	pr.Author = fake.login
	pr.Assignees = []string{fake.login}
	fake.addPR(pr)

	mustRun(t, "run", writePipeline(t, t.TempDir(), assigneePipeline(fake, handBack)), "--job", "hand-back")

	if got, want := fake.assigneesOn(7), []string{fake.login}; !slices.Equal(got, want) {
		t.Errorf("assignees on #7 = %v, want %v", got, want)
	}
}

// TestEndToEndGitHubAssigneeFailsOnALoginGitHubLeftOff: GitHub answers an assignment it could not make with success and leaves the login off; the put reads the answer and fails naming the login, and the remove after it never runs.
func TestEndToEndGitHubAssigneeFailsOnALoginGitHubLeftOff(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)
	pr := reviewablePR()
	pr.Assignees = []string{fake.login}
	fake.addPR(pr)
	fake.mu.Lock()
	fake.unassignable = []string{"mallory"}
	fake.mu.Unlock()

	err := stepsRun(t, []string{"run", writePipeline(t, t.TempDir(), assigneePipeline(fake, "\n      add: [mallory]\n      remove: [\"@me\"]")), "--job", "hand-back"})
	if err == nil || !strings.Contains(err.Error(), "mallory was not assigned") {
		t.Fatalf("run = %v, want the put failed naming mallory", err)
	}

	if got, want := fake.assigneesOn(7), []string{fake.login}; !slices.Equal(got, want) {
		t.Errorf("assignees on #7 = %v, want %v: nobody taken off after a failed add", got, want)
	}
}

// TestEndToEndGitHubAssigneeAuthorNeedsAFetchedFile: an input of a type that writes no pr.json or issue.json names the number but not who opened it, so author fails the put by name rather than guessing.
func TestEndToEndGitHubAssigneeAuthorNeedsAFetchedFile(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)
	fake.addLabeledIssue(12)

	path := writePipeline(t, t.TempDir(), `
resource_types:
- name: queue
  config:
    check: echo '[{"number":"12"}]'
    in: "true"
resources:
- name: issue
  type: queue
  source: {}
- name: assignee
  type: github-assignee
  source:
    repo: `+fakeRepo+`
    endpoint: `+fake.URL()+`
jobs:
- name: hand-back
  plan:
  - get: issue
  - put: assignee
    inputs: [issue]
    params:
      add: [author]
`)

	err := stepsRun(t, []string{"run", path, "--job", "hand-back"})
	if err == nil || !strings.Contains(err.Error(), `params.add: author: input "issue" has no pr.json or issue.json`) {
		t.Fatalf("run = %v, want the put failed saying the input names no author", err)
	}

	if got := fake.assigneesOn(12); len(got) != 0 {
		t.Errorf("assignees on #12 = %v, want none", got)
	}
}

// TestValidateGitHubAssigneeRefusals: what is wrong with an assignee put without asking GitHub is a load error.
func TestValidateGitHubAssigneeRefusals(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)

	for name, tc := range map[string]struct{ params, want string }{
		"nothing to do":    {"\n      from: pr", "params.add or params.remove is required"},
		"both ways":        {"\n      add: [Alice]\n      remove: [alice]", `"Alice" is in both params.add and params.remove`},
		"not a login":      {"\n      add: [a/b]", `params.add: "a/b" is not a GitHub login, @me or author`},
		"from a non-input": {"\n      add: [x]\n      from: elsewhere", `params.from: "elsewhere" is not a get among this put's inputs (pr)`},
		"from and number":  {"\n      add: [x]\n      from: pr\n      number: '7'", "params.from and params.number both say which"},
		"author by number": {"\n      add: [author]\n      number: '7'", "params.number: author is read from the input"},
	} {
		t.Run(name, func(t *testing.T) {
			err := stepsRun(t, []string{"validate", writePipeline(t, t.TempDir(), assigneePipeline(fake, tc.params))})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("validate = %v, want %q", err, tc.want)
			}
		})
	}

	get := strings.Replace(assigneePipeline(fake, handBack), "  - put: assignee\n", "  - get: assignee\n  - put: assignee\n", 1)

	err := stepsRun(t, []string{"validate", writePipeline(t, t.TempDir(), get)})
	if err == nil || !strings.Contains(err.Error(), "only publishes") {
		t.Errorf("validate = %v, want a get of a github-assignee refused", err)
	}

	noInputs := strings.Replace(assigneePipeline(fake, "\n      add: [x]"), "    inputs: [pr]\n", "", 1)

	err = stepsRun(t, []string{"validate", writePipeline(t, t.TempDir(), noInputs)})
	if err == nil || !strings.Contains(err.Error(), "no get among its inputs names the issue or pull request") {
		t.Errorf("validate = %v, want a put with nothing naming its issue refused", err)
	}
}
