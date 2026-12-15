package resource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/jtarchie/steps/internal/config"
)

func githubAssigneeOut(ctx context.Context, raw, rawParams map[string]any, inputs PutInputs, srcDir string) (map[string]any, error) {
	source, err := config.ParseGitHubPostSource(raw)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	params, err := config.ParseGitHubAssigneeParams(rawParams)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	target, err := resolvePullRequest(params.Post(), inputs)
	if err != nil {
		return nil, err
	}

	client, err := newGitHubClient(ctx, source.Connection())
	if err != nil {
		return nil, err
	}

	resolver := assigneeResolver{client: client, srcDir: srcDir, input: target.input}

	add, remove, err := resolver.both(ctx, params)
	if err != nil {
		return nil, err
	}

	assignees := "/repos/" + source.Repo + "/issues/" + target.number + "/assignees"
	version := map[string]any{"number": target.number}

	// Add first, as github-label does: a hand-back that fails halfway leaves both people on it rather than nobody.
	if len(add) > 0 {
		err = addAssignees(ctx, client, assignees, add)
		if err != nil {
			return nil, err
		}

		version["add"] = strings.Join(add, ", ")
	}

	if len(remove) > 0 {
		err = removeAssignees(ctx, client, assignees, remove)
		if err != nil {
			return nil, err
		}

		version["remove"] = strings.Join(remove, ", ")
	}

	return version, nil
}

// removeAssignees takes logins off. Someone not assigned is no error to GitHub: the world as asked, which a replay always finds.
func removeAssignees(ctx context.Context, client *githubClient, path string, logins []string) error {
	reply, err := client.send(ctx, http.MethodDelete, client.api+path, githubJSON, map[string]any{"assignees": logins})
	if err != nil {
		return err
	}

	if reply.status != http.StatusOK {
		return githubFailure(http.MethodDelete, path, reply)
	}

	return nil
}

// addAssignees assigns logins beside whoever is already on it. GitHub answers 201 whether or not it could assign each one, and silently leaves off a login that cannot be assigned (not a collaborator, no such user), so the answer's assignees are checked: a hand-back that went nowhere is a failure, not a green put.
func addAssignees(ctx context.Context, client *githubClient, path string, logins []string) error {
	reply, err := client.send(ctx, http.MethodPost, client.api+path, githubJSON, map[string]any{"assignees": logins})
	if err != nil {
		return err
	}

	if reply.status != http.StatusCreated {
		return githubFailure(http.MethodPost, path, reply)
	}

	var issue struct {
		Assignees []githubLogin `json:"assignees"`
	}

	err = json.Unmarshal(reply.body, &issue)
	if err != nil {
		return fmt.Errorf("github: POST %s: %w", path, err)
	}

	for _, login := range logins {
		if !slices.ContainsFunc(issue.Assignees, func(on githubLogin) bool { return strings.EqualFold(on.Login, login) }) {
			return fmt.Errorf("github: POST %s: %s was not assigned; GitHub leaves off a login that cannot be assigned to this repository's issues", path, login)
		}
	}

	return nil
}

// githubLogin is a user as GitHub answers one, by the one field a put reads.
type githubLogin struct {
	Login string `json:"login"`
}

// assigneeResolver turns @me and author into logins, each asked for at most once.
type assigneeResolver struct {
	client *githubClient
	srcDir string
	input  string
	me     string
	author string
}

// both resolves add and remove. Add wins: handing back to an author who is also the token's user leaves them on it, which is what add asked.
func (r *assigneeResolver) both(ctx context.Context, params config.GitHubAssigneeParams) ([]string, []string, error) {
	add, err := r.all(ctx, "params.add", params.Add)
	if err != nil {
		return nil, nil, err
	}

	remove, err := r.all(ctx, "params.remove", params.Remove)
	if err != nil {
		return nil, nil, err
	}

	remove = slices.DeleteFunc(remove, func(login string) bool {
		return slices.ContainsFunc(add, func(added string) bool { return strings.EqualFold(added, login) })
	})

	return add, remove, nil
}

func (r *assigneeResolver) all(ctx context.Context, field string, logins []string) ([]string, error) {
	resolved := make([]string, 0, len(logins))

	for _, login := range logins {
		// Checked again here: load skipped a login a template had yet to fill.
		if !config.ValidAssignee(login) {
			return nil, fmt.Errorf("%s: %q is not a GitHub login, @me or %s", field, login, config.GitHubAssigneeAuthor)
		}

		one, err := r.one(ctx, field, login)
		if err != nil {
			return nil, err
		}

		if !slices.ContainsFunc(resolved, func(have string) bool { return strings.EqualFold(have, one) }) {
			resolved = append(resolved, one)
		}
	}

	return resolved, nil
}

func (r *assigneeResolver) one(ctx context.Context, field, login string) (string, error) {
	var err error

	switch login {
	case "@me":
		if r.me == "" {
			r.me, err = r.client.login(ctx)
		}

		return r.me, err
	case config.GitHubAssigneeAuthor:
		if r.author == "" {
			r.author, err = inputAuthor(r.srcDir, r.input)
			if err != nil {
				return "", fmt.Errorf("%s: %w", field, err)
			}
		}

		return r.author, nil
	default:
		return login, nil
	}
}

// inputAuthor is who opened the issue or pull request input names, from the pr.json or issue.json its get wrote: github-prs, github-comments, github-issues, and a get after a github-pr or github-issue put all write one, so this costs no request.
func inputAuthor(srcDir, input string) (string, error) {
	if input == "" {
		return "", fmt.Errorf("%s is read from the input that names the issue or pull request, and this put has none", config.GitHubAssigneeAuthor)
	}

	for _, name := range []string{prJSONFile, issueJSONFile} {
		raw, err := readPutFile(srcDir, "author", path.Join(input, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return "", err
		}

		var opened struct {
			User githubLogin `json:"user"`
		}

		err = json.Unmarshal(raw, &opened)
		if err != nil || opened.User.Login == "" {
			return "", fmt.Errorf("%s/%s names no user.login to read the author from", input, name)
		}

		return opened.User.Login, nil
	}

	return "", fmt.Errorf("%s: input %q has no %s or %s to read who opened it; hand the put a github-prs, github-comments or github-issues get, or name the login", config.GitHubAssigneeAuthor, input, prJSONFile, issueJSONFile)
}
