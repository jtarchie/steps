package config

import (
	"strings"
	"testing"
)

// TestGitHubStatusLoadRules: a github-status put's params are checked at load, a value a template has yet to fill is left to the put, and a get of one is refused like any publisher's.
func TestGitHubStatusLoadRules(t *testing.T) {
	t.Parallel()

	sha := strings.Repeat("ab", 20)

	for name, tc := range map[string]struct{ plan, want string }{
		"loads":             {plan: "\n  - put: status\n    inputs: [commit]\n    params: {state: pending, context: ci/test, description: running, target_url: 'https://ci.example/run'}", want: ""},
		"by sha":            {plan: "\n  - put: status\n    params: {state: success, sha: " + sha + "}", want: ""},
		"sha-256":           {plan: "\n  - put: status\n    params: {state: success, sha: " + strings.Repeat("ab", 32) + "}", want: ""},
		"templated sha":     {plan: "\n  - across:\n    - var: s\n      values: [x]\n    put: status\n    params: {state: success, sha: '{{ .vars.s }}'}", want: ""},
		"inputs all":        {plan: "\n  - put: status\n    inputs: all\n    params: {state: error}", want: ""},
		"get of a status":   {plan: "\n  - get: status", want: "only publishes"},
		"no state":          {plan: "\n  - put: status\n    inputs: [commit]\n    params: {context: x}", want: "params.state is required"},
		"unknown state":     {plan: "\n  - put: status\n    inputs: [commit]\n    params: {state: Success}", want: `params.state: "Success" is not`},
		"from and sha":      {plan: "\n  - put: status\n    inputs: [commit]\n    params: {state: success, from: commit, sha: " + sha + "}", want: "params.from and params.sha"},
		"uppercase sha":     {plan: "\n  - put: status\n    params: {state: success, sha: " + strings.ToUpper(sha) + "}", want: "is not a full commit hash"},
		"no commit":         {plan: "\n  - put: status\n    params: {state: success}", want: "no get among its inputs names the commit"},
		"input not a get":   {plan: "\n  - task: t\n    outputs: [o]\n    run: 'true'\n  - put: status\n    inputs: [o]\n    params: {state: success}", want: "no get among its inputs names the commit"},
		"from not an input": {plan: "\n  - put: status\n    inputs: [commit]\n    params: {state: success, from: other}", want: `params.from: "other" is not a get among this put's inputs (commit)`},
		"140 is fine":       {plan: "\n  - put: status\n    inputs: [commit]\n    params: {state: success, description: " + strings.Repeat("é", 140) + "}", want: ""},
		"141 is not":        {plan: "\n  - put: status\n    inputs: [commit]\n    params: {state: success, description: " + strings.Repeat("x", 141) + "}", want: "params.description is 141 characters"},
		"relative link":     {plan: "\n  - put: status\n    inputs: [commit]\n    params: {state: success, target_url: /runs/1}", want: "params.target_url"},
		"javascript link":   {plan: "\n  - put: status\n    inputs: [commit]\n    params: {state: success, target_url: 'javascript:alert(1)'}", want: "params.target_url"},
		"unknown param":     {plan: "\n  - put: status\n    inputs: [commit]\n    params: {state: success, commit: x}", want: "commit"},
	} {
		_, err := LoadConfig(writeConfig(t, `
resource_types:
- name: commits
  config:
    check: echo '[]'
    in: "true"
resources:
- name: commit
  type: commits
  source: {}
- name: status
  type: github-status
  source: {repo: acme/app}
jobs:
- name: build
  plan:
  - get: commit`+tc.plan+`
`))

		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: err = %v, want it to load", name, err)
			}

			continue
		}

		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
