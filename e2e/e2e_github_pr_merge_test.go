package e2e

import (
	"strings"
	"testing"
)

// mergeSHA is the commit mergePipeline's input says was checked: reviewablePR's head.
const mergeSHA = "abc1234def5678abc1234def5678abc1234def56"

// mergePipeline merges pull request 7 from a custom type whose version carries version, so a second run replays the same version rather than finding the merged pull request gone from an open listing; params is the put's params: block.
func mergePipeline(fake *fakeGitHub, version, params string) string {
	return `
resource_types:
- name: checked
  config:
    check: echo '[` + version + `]'
    in: "true"
resources:
- name: pr
  type: checked
  source: {}
- name: merge
  type: github-pr-merge
  source:
    repo: ` + fakeRepo + `
    endpoint: ` + fake.URL() + `
jobs:
- name: merge
  plan:
  - get: pr
  - put: merge
    inputs: [pr]
    params:` + params + `
`
}

const checkedVersion = `{"number":"7","sha":"` + mergeSHA + `"}`

// TestEndToEndGitHubPRMergeMergesAtTheCheckedCommit: the put merges with the method asked at the commit its input carries, and a second run, a replay, finds the pull request merged at that commit and calls it done without asking GitHub to merge again.
func TestEndToEndGitHubPRMergeMergesAtTheCheckedCommit(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)
	fake.addPR(reviewablePR())

	path := writePipeline(t, t.TempDir(), mergePipeline(fake, checkedVersion, "\n      method: squash"))

	for range 2 {
		mustRun(t, "run", path, "--job", "merge")
	}

	merged := fake.prNamed(7)
	if merged.MergeSHA == "" || merged.MergeMethod != "squash" || !merged.Closed {
		t.Errorf("pull request = %+v, want it squash-merged and closed", merged)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.merges != 1 {
		t.Errorf("GitHub saw %d merges, want 1: the replay found its merge done", fake.merges)
	}
}

// TestEndToEndGitHubPRMergeRefusals: every way a merge does not happen fails the put, saying why: GitHub's own words for what it refuses, and the put's for what it found by reading the pull request first.
func TestEndToEndGitHubPRMergeRefusals(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		setup   func(*fakeGitHub)
		version string
		want    []string
		merges  int
	}{
		"head moved": {
			setup: func(fake *fakeGitHub) {
				fake.setPR(7, func(pr *fakePR) { pr.SHA = "9999999999999999999999999999999999999999" })
			},
			version: checkedVersion,
			want:    []string{"409", "Head branch was modified", "PUT /repos/acme/app/pulls/7/merge"},
			merges:  1,
		},
		"protection": {
			setup: func(fake *fakeGitHub) {
				fake.mu.Lock()
				fake.refuseMerge = `Required status check "test" is expected.`
				fake.mu.Unlock()
			},
			version: checkedVersion,
			want:    []string{"405", `Required status check "test" is expected.`},
			merges:  1,
		},
		"merged at another commit": {
			setup: func(fake *fakeGitHub) {
				fake.setPR(7, func(pr *fakePR) {
					pr.SHA, pr.Closed, pr.MergeSHA = "9999999999999999999999999999999999999999", true, "8888888888888888888888888888888888888888"
				})
			},
			version: checkedVersion,
			want:    []string{"#7 was already merged at 9999999999999999999999999999999999999999, not at " + mergeSHA},
		},
		"closed": {
			setup:   func(fake *fakeGitHub) { fake.setPR(7, func(pr *fakePR) { pr.Closed = true }) },
			version: checkedVersion,
			want:    []string{"#7 is closed without being merged"},
		},
		"no commit": {
			setup:   func(*fakeGitHub) {},
			version: `{"number":"7"}`,
			want:    []string{`input "pr" names pull request #7 but no commit`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeGitHub(t)
			fake.addPR(reviewablePR())
			tc.setup(fake)

			err := stepsRun(t, []string{"run", writePipeline(t, t.TempDir(), mergePipeline(fake, tc.version, "\n      method: merge")), "--job", "merge"})
			for _, want := range tc.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("run = %v, want the put failed saying %q", err, want)
				}
			}

			fake.mu.Lock()
			defer fake.mu.Unlock()

			if fake.merges != tc.merges {
				t.Errorf("GitHub saw %d merges, want %d", fake.merges, tc.merges)
			}
		})
	}
}

// TestValidateGitHubPRMergeRefusals: what is wrong with a merge put without asking GitHub is a load error, number among it: a merge needs the commit an input carries.
func TestValidateGitHubPRMergeRefusals(t *testing.T) {
	t.Parallel()

	fake := newFakeGitHub(t)

	for name, tc := range map[string]struct{ params, want string }{
		"a method GitHub lacks": {"\n      method: fast-forward", `params.method: "fast-forward" is not a merge method (merge, squash, rebase)`},
		"from a non-input":      {"\n      from: elsewhere", `params.from: "elsewhere" is not a get among this put's inputs (pr)`},
		"by number":             {"\n      number: '7'", `params: unknown key "number" (valid: method, from)`},
	} {
		t.Run(name, func(t *testing.T) {
			err := stepsRun(t, []string{"validate", writePipeline(t, t.TempDir(), mergePipeline(fake, checkedVersion, tc.params))})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("validate = %v, want %q", err, tc.want)
			}
		})
	}

	get := strings.Replace(mergePipeline(fake, checkedVersion, "\n      method: merge"), "  - put: merge\n", "  - get: merge\n  - put: merge\n", 1)

	err := stepsRun(t, []string{"validate", writePipeline(t, t.TempDir(), get)})
	if err == nil || !strings.Contains(err.Error(), "only publishes") {
		t.Errorf("validate = %v, want a get of a github-pr-merge refused", err)
	}

	noInputs := strings.Replace(mergePipeline(fake, checkedVersion, "\n      method: merge"), "    inputs: [pr]\n", "", 1)

	err = stepsRun(t, []string{"validate", writePipeline(t, t.TempDir(), noInputs)})
	if err == nil || !strings.Contains(err.Error(), "no get among its inputs names the pull request and the commit to merge") {
		t.Errorf("validate = %v, want a put with nothing naming its pull request refused", err)
	}
}
