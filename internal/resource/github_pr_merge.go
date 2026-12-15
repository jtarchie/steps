package resource

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
)

// githubPRMergeOut merges a pull request at the commit its input fetched. The sha goes with the merge, so GitHub refuses it if the head moved since: merging code nobody checked is what this put exists not to do.
func githubPRMergeOut(ctx context.Context, raw, rawParams map[string]any, inputs PutInputs, _ string) (map[string]any, error) {
	source, err := config.ParseGitHubPostSource(raw)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	params, err := config.ParseGitHubPRMergeParams(rawParams)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	target, err := resolvePullRequest(config.GitHubPostParams{From: params.From}, inputs)
	if err != nil {
		return nil, err
	}

	if !config.GitHubCommitPattern.MatchString(target.sha) {
		return nil, fmt.Errorf("input %q names pull request #%s but no commit, and a merge goes only at the commit that was checked; hand the put its github-prs or github-comments get", target.input, target.number)
	}

	client, err := newGitHubClient(ctx, source.Connection())
	if err != nil {
		return nil, err
	}

	pull := "/repos/" + source.Repo + "/pulls/" + target.number

	// Read first, so a replay or a resume finds its own merge done rather than reading GitHub's refusal to merge it twice.
	var state githubPRState

	_, err = client.getJSON(ctx, pull, &state)
	if err != nil {
		return nil, err
	}

	done, err := state.mergedAt(target)
	if err != nil {
		return nil, err
	}

	if done {
		return mergedVersion(ctx, target.number, state.HTMLURL, state.MergeCommitSHA), nil
	}

	sha, err := mergeAt(ctx, client, pull, target.sha, params.MergeMethod())
	if err != nil {
		return nil, err
	}

	return mergedVersion(ctx, target.number, state.HTMLURL, sha), nil
}

// githubPRState is what a merge put reads of a pull request before merging it.
type githubPRState struct {
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	HTMLURL        string `json:"html_url"`
	Head           struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

// mergedAt reports whether the pull request is already merged at the commit target checked, and fails when it was merged at another or closed without one.
func (s githubPRState) mergedAt(target pullRequestTarget) (bool, error) {
	switch {
	case s.Merged && s.Head.SHA == target.sha:
		return true, nil
	case s.Merged:
		return false, fmt.Errorf("#%s was already merged at %s, not at %s, which this build checked", target.number, s.Head.SHA, target.sha)
	case s.State == "closed":
		return false, fmt.Errorf("#%s is closed without being merged", target.number)
	}

	return false, nil
}

// mergeAt asks GitHub to merge at sha, and answers the merge commit it made. Any refusal is GitHub's to word: checks pending, a review required, a conflict, or a head that moved since the fetch.
func mergeAt(ctx context.Context, client *githubClient, pull, sha, method string) (string, error) {
	reply, err := client.send(ctx, http.MethodPut, client.api+pull+"/merge", githubJSON, map[string]any{"sha": sha, "merge_method": method})
	if err != nil {
		return "", err
	}

	if reply.status != http.StatusOK {
		return "", githubFailure(http.MethodPut, pull+"/merge", reply)
	}

	var merged struct {
		SHA string `json:"sha"`
	}

	err = json.Unmarshal(reply.body, &merged)
	if err != nil {
		return "", fmt.Errorf("github: PUT %s/merge: %w", pull, err)
	}

	return merged.SHA, nil
}

func mergedVersion(ctx context.Context, number, link, sha string) map[string]any {
	reportFacts(ctx, []events.Fact{{Name: "url", Value: link}, {Name: "merge_sha", Value: sha}})

	return map[string]any{"number": number, "sha": sha}
}
