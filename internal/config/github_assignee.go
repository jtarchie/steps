package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// GitHubAssigneeType assigns an issue or pull request, or takes an assignee off it: the hand-back that says whose move it is now.
const GitHubAssigneeType = "github-assignee"

// GitHubAssigneeAuthor stands for whoever opened the issue or pull request, read from the input that names it.
const GitHubAssigneeAuthor = "author"

// GitHubAssigneeParams is a github-assignee put's params:, shaped as github-label's.
type GitHubAssigneeParams struct {
	// Add are logins to assign it to; @me is the token's user, author whoever opened it.
	Add []string `yaml:"add,omitempty"`
	// Remove are logins to take off it, after Add is on, so a hand-back that fails halfway leaves both people on it rather than nobody.
	Remove []string `yaml:"remove,omitempty"`
	// From names the get input whose version carries the number, when more than one input carries one.
	From string `yaml:"from,omitempty"`
	// Number is the issue or pull request, for a put with no input naming it.
	Number string `yaml:"number,omitempty"`
}

// Post is the part of an assignee put's params: that says which issue.
func (p GitHubAssigneeParams) Post() GitHubPostParams {
	return GitHubPostParams{From: p.From, Number: p.Number}
}

// ParseGitHubAssigneeParams decodes a github-assignee put's params:.
func ParseGitHubAssigneeParams(raw map[string]any) (GitHubAssigneeParams, error) {
	var params GitHubAssigneeParams

	err := decodeParams(raw, &params)
	if err != nil {
		return params, err
	}

	err = validateAssigneeLogins(params)
	if err != nil {
		return params, err
	}

	switch {
	case params.From != "" && params.Number != "":
		return params, errors.New("params.from and params.number both say which issue or pull request; name one")
	case params.Number != "" && !unrendered(params.Number) && strings.Trim(params.Number, "0123456789") != "":
		return params, fmt.Errorf("params.number: %q is not an issue or pull request number", params.Number)
	case params.Number != "" && params.names(GitHubAssigneeAuthor):
		return params, fmt.Errorf("params.number: %s is read from the input that names the issue or pull request, and a put by number has none; name the login, or hand the put that get", GitHubAssigneeAuthor)
	}

	return params, nil
}

func validateAssigneeLogins(params GitHubAssigneeParams) error {
	if len(params.Add) == 0 && len(params.Remove) == 0 {
		return errors.New("params.add or params.remove is required: the logins to assign, or the ones to take off")
	}

	for field, logins := range map[string][]string{"params.add": params.Add, "params.remove": params.Remove} {
		for _, login := range logins {
			// An across: cell renders its params after load; the put checks the login it rendered to.
			if !unrendered(login) && !ValidAssignee(login) {
				return fmt.Errorf("%s: %q is not a GitHub login, @me or %s", field, login, GitHubAssigneeAuthor)
			}
		}
	}

	// GitHub compares logins without regard to case, so the remove would take the add straight back off.
	for _, added := range params.Add {
		if slices.ContainsFunc(params.Remove, func(removed string) bool { return strings.EqualFold(added, removed) }) {
			return fmt.Errorf("%q is in both params.add and params.remove; the remove would undo the add", added)
		}
	}

	return nil
}

// ValidAssignee reports whether login is one a put can resolve: a GitHub login, @me or author.
func ValidAssignee(login string) bool {
	return login == GitHubAssigneeAuthor || githubLoginPattern.MatchString(login)
}

func (p GitHubAssigneeParams) names(login string) bool {
	return slices.Contains(p.Add, login) || slices.Contains(p.Remove, login)
}

// checkAssigneeStep refuses an assignee put with no get among its inputs to name the issue, unless params.number does, and a from: naming no such get.
func checkAssigneeStep(step *Step, gets []string) error {
	params, err := ParseGitHubAssigneeParams(step.Params)
	if err != nil {
		return err
	}

	return checkNumberedInput(step, gets, params.From, params.Number)
}
