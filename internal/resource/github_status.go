package resource

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/shell"
)

// githubStatusOut sets one commit status. Idempotent as GitHub keeps it: a repeat with the same context replaces what the commit shows, so a replay or a resume does no harm.
func githubStatusOut(ctx context.Context, raw, rawParams map[string]any, inputs PutInputs, _ string) (map[string]any, error) {
	source, err := config.ParseGitHubPostSource(raw)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	params, err := config.ParseGitHubStatusParams(rawParams)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	sha, err := resolveCommit(params, inputs)
	if err != nil {
		return nil, err
	}

	payload, err := statusPayload(ctx, params)
	if err != nil {
		return nil, err
	}

	client, err := newGitHubClient(ctx, source.Connection())
	if err != nil {
		return nil, err
	}

	path := "/repos/" + source.Repo + "/statuses/" + sha

	reply, err := client.send(ctx, http.MethodPost, client.api+path, githubJSON, payload)
	if err != nil {
		return nil, err
	}

	if reply.status != http.StatusCreated {
		return nil, githubFailure(http.MethodPost, path, reply)
	}

	var created struct {
		ID      int64  `json:"id"`
		State   string `json:"state"`
		Context string `json:"context"`
	}

	err = json.Unmarshal(reply.body, &created)
	if err != nil {
		return nil, fmt.Errorf("github: POST %s: %w", path, err)
	}

	reportFacts(ctx, []events.Fact{{Name: "state", Value: created.State}, {Name: "context", Value: created.Context}})

	return map[string]any{"id": strconv.FormatInt(created.ID, 10), "sha": sha, "context": created.Context, "state": created.State}, nil
}

// statusPayload fills in the job's name and the run's link, which only the running build knows. No STEPS_URL means no link rather than an empty or local one: GitHub would show a dead link to everyone.
func statusPayload(ctx context.Context, params config.GitHubStatusParams) (map[string]any, error) {
	meta := shell.MetadataFrom(ctx)

	statusContext := cmp.Or(params.Context, meta.JobName)
	if statusContext == "" {
		return nil, errors.New("params.context is required outside a job, which has no name to default it to")
	}

	payload := map[string]any{"state": params.State, "context": statusContext}

	if params.Description != "" {
		payload["description"] = params.Description
	}

	link := params.TargetURL
	if base := strings.TrimRight(meta.URL, "/"); link == "" && base != "" && meta.PipelineName != "" && meta.RunID != "" {
		link = base + "/p/" + url.PathEscape(meta.PipelineName) + "/runs/" + url.PathEscape(meta.RunID)
	}

	if link != "" {
		payload["target_url"] = link
	}

	return payload, nil
}

// resolveCommit finds which commit a status goes on: params.sha when it says, else the version of the input params.from names, else the one input whose version carries one.
func resolveCommit(params config.GitHubStatusParams, inputs PutInputs) (string, error) {
	if params.SHA != "" {
		// Checked again here: load skipped a value a template had yet to fill, and it lands in the route.
		if !config.GitHubCommitPattern.MatchString(params.SHA) {
			return "", fmt.Errorf("params.sha: %q is not a full commit hash (40 or 64 lowercase hex characters)", params.SHA)
		}

		return params.SHA, nil
	}

	if params.From != "" {
		sha := versionCommit(inputs.Versions[params.From])
		if sha == "" {
			return "", fmt.Errorf("params.from: %q is not an input of this put whose version names a commit (inputs: %s)",
				params.From, strings.Join(inputs.Names, ", "))
		}

		return sha, nil
	}

	var carrying []string

	for name, version := range inputs.Versions {
		if versionCommit(version) != "" {
			carrying = append(carrying, name)
		}
	}

	slices.Sort(carrying)

	switch len(carrying) {
	case 1:
		return versionCommit(inputs.Versions[carrying[0]]), nil
	case 0:
		return "", errors.New("no input names a commit: give this put a get whose version carries a sha or ref (github-prs, github-comments, git), or set params.sha")
	default:
		return "", fmt.Errorf("several inputs name a commit (%s): set params.from to the one this status is about", strings.Join(carrying, ", "))
	}
}

// versionCommit is the full commit hash a version carries: github-prs' and github-comments' sha, or the git type's ref. Anything else, a branch name in a ref, names no commit.
func versionCommit(version map[string]any) string {
	for _, key := range []string{"sha", "ref"} {
		if value := versionField(version, key); config.GitHubCommitPattern.MatchString(value) {
			return value
		}
	}

	return ""
}
