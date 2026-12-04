package resource

import (
	"context"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
)

func TestStatusPayloadLinksTheRun(t *testing.T) {
	t.Parallel()

	meta := shell.BuildMetadata{RunID: "ABCDEFGHIJKLMNOP", JobName: "test", PipelineName: "my app", URL: "https://ci.example/steps/"}
	ctx := shell.WithBuildMetadata(t.Context(), meta)

	for name, tc := range map[string]struct {
		ctx    context.Context //nolint:containedctx // a table of contexts is the subject
		params config.GitHubStatusParams
		want   map[string]any
	}{
		"the run's link and the job's name": {ctx, config.GitHubStatusParams{State: "pending"},
			map[string]any{"state": "pending", "context": "test", "target_url": "https://ci.example/steps/p/my%20app/runs/ABCDEFGHIJKLMNOP"}},
		"given ones win": {ctx, config.GitHubStatusParams{State: "success", Context: "ci/x", Description: "ok", TargetURL: "https://elsewhere.example"},
			map[string]any{"state": "success", "context": "ci/x", "description": "ok", "target_url": "https://elsewhere.example"}},
		"no STEPS_URL, no link": {shell.WithBuildMetadata(t.Context(), shell.BuildMetadata{RunID: "R", JobName: "test", PipelineName: "p"}), config.GitHubStatusParams{State: "error"},
			map[string]any{"state": "error", "context": "test"}},
	} {
		got, err := statusPayload(tc.ctx, tc.params)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		if len(got) != len(tc.want) {
			t.Errorf("%s: payload = %v, want %v", name, got, tc.want)

			continue
		}

		for key, value := range tc.want {
			if got[key] != value {
				t.Errorf("%s: payload = %v, want %v", name, got, tc.want)
			}
		}
	}

	_, err := statusPayload(t.Context(), config.GitHubStatusParams{State: "pending"})
	if err == nil || !strings.Contains(err.Error(), "params.context is required") {
		t.Errorf("outside a job: err = %v, want context required", err)
	}
}

func TestResolveCommit(t *testing.T) {
	t.Parallel()

	sha, ref := strings.Repeat("ab", 20), strings.Repeat("cd", 32)

	for name, tc := range map[string]struct {
		params   config.GitHubStatusParams
		versions map[string]map[string]any
		want     string
	}{
		"a github-prs version":     {versions: map[string]map[string]any{"pr": {"number": "42", "sha": sha}}, want: sha},
		"a git version":            {versions: map[string]map[string]any{"repo": {"ref": ref}}, want: ref},
		"a branch name is no ref":  {versions: map[string]map[string]any{"repo": {"ref": "main"}, "pr": {"sha": sha}}, want: sha},
		"a short sha is no commit": {versions: map[string]map[string]any{"pr": {"sha": "abc1234"}}, want: "error: no input names a commit"},
		"two":                      {versions: map[string]map[string]any{"pr": {"sha": sha}, "repo": {"ref": ref}}, want: "error: several inputs name a commit (pr, repo)"},
		"from picks":               {params: config.GitHubStatusParams{From: "repo"}, versions: map[string]map[string]any{"pr": {"sha": sha}, "repo": {"ref": ref}}, want: ref},
		"from names no commit":     {params: config.GitHubStatusParams{From: "other"}, versions: map[string]map[string]any{"pr": {"sha": sha}}, want: `error: params.from: "other"`},
		"sha wins":                 {params: config.GitHubStatusParams{SHA: ref}, versions: map[string]map[string]any{"pr": {"sha": sha}}, want: ref},
		"a rendered marker":        {params: config.GitHubStatusParams{SHA: "{{x}}/../pulls/1"}, want: `error: params.sha: "{{x}}/../pulls/1"`},
	} {
		got, err := resolveCommit(tc.params, PutInputs{Versions: tc.versions})

		if want, isErr := strings.CutPrefix(tc.want, "error: "); isErr {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: = %q, %v; want an error containing %q", name, got, err, want)
			}

			continue
		}

		if err != nil || got != tc.want {
			t.Errorf("%s: = %q, %v; want %q", name, got, err, tc.want)
		}
	}
}
