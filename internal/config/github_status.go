package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// GitHubStatusType sets a commit status: the mark GitHub shows beside a commit, which branch protection can require. The Statuses API, not check runs, because a plain token can call it.
const GitHubStatusType = "github-status"

// GitHubStatusParams is a github-status put's params:. The names are Concourse's github-status resources' (cogito's state and context, and the older resources' description and target_url).
type GitHubStatusParams struct {
	// State is pending, success, failure or error.
	State string `yaml:"state"`
	// Context is the status's name; default the job's.
	Context string `yaml:"context,omitempty"`
	// Description is the line shown beside it.
	Description string `yaml:"description,omitempty"`
	// TargetURL is where it links; default the run's page, when steps knows its own address.
	TargetURL string `yaml:"target_url,omitempty"`
	// From names the get input whose version carries the commit, when more than one input carries one.
	From string `yaml:"from,omitempty"`
	// SHA is the commit, for a put with no input naming it.
	SHA string `yaml:"sha,omitempty"`
}

// GitHubStatusStates are the states GitHub accepts, in the order the docs list them.
var GitHubStatusStates = []string{"pending", "success", "failure", "error"} //nolint:gochecknoglobals // read-only table

// githubStatusDescriptionLimit is GitHub's: a longer description is a 422.
const githubStatusDescriptionLimit = 140

// GitHubCommitPattern is a full commit hash, SHA-1 or SHA-256. Short hashes are refused: the value lands in the route, and GitHub resolves only full ones there.
var GitHubCommitPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`) //nolint:gochecknoglobals // compiled once, read-only

// ParseGitHubStatusParams decodes a github-status put's params:.
func ParseGitHubStatusParams(raw map[string]any) (GitHubStatusParams, error) {
	var params GitHubStatusParams

	err := decodeParams(raw, &params)
	if err != nil {
		return params, err
	}

	switch {
	case params.State == "":
		return params, fmt.Errorf("params.state is required: one of %s", strings.Join(GitHubStatusStates, ", "))
	case !slices.Contains(GitHubStatusStates, params.State):
		return params, fmt.Errorf("params.state: %q is not a commit status state (%s)", params.State, strings.Join(GitHubStatusStates, ", "))
	case params.From != "" && params.SHA != "":
		return params, errors.New("params.from and params.sha both say which commit; name one")
	}

	return params, validateGitHubStatusValues(params)
}

// validateGitHubStatusValues checks what a template may still fill: a value carrying {{ or (( is checked by the put once rendered, which parses again.
func validateGitHubStatusValues(params GitHubStatusParams) error {
	if params.SHA != "" && !unrendered(params.SHA) && !GitHubCommitPattern.MatchString(params.SHA) {
		return fmt.Errorf("params.sha: %q is not a full commit hash (40 or 64 lowercase hex characters)", params.SHA)
	}

	if n := utf8.RuneCountInString(params.Description); n > githubStatusDescriptionLimit && !unrendered(params.Description) {
		return fmt.Errorf("params.description is %d characters; GitHub takes at most %d", n, githubStatusDescriptionLimit)
	}

	return validateStatusLink(params.TargetURL)
}

func validateStatusLink(link string) error {
	if link == "" || unrendered(link) {
		return nil
	}

	parsed, err := url.Parse(link)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("params.target_url: %q is not an http or https address", link)
	}

	return nil
}

func unrendered(value string) bool {
	return strings.Contains(value, "{{") || strings.Contains(value, "((")
}

// checkStatusStep refuses a status put with no get among its inputs to name the commit, unless params.sha does, and a from: naming no such get.
func checkStatusStep(step *Step, gets []string) error {
	params, err := ParseGitHubStatusParams(step.Params)
	if err != nil {
		return err
	}

	visible := visibleGets(step, gets)

	if params.SHA == "" && len(visible) == 0 {
		return errors.New("no get among its inputs names the commit; list that get in the put's inputs, or set params.sha")
	}

	if params.From != "" && !slices.Contains(visible, params.From) {
		return fmt.Errorf("params.from: %q is not a get among this put's inputs (%s)", params.From, strings.Join(visible, ", "))
	}

	return nil
}
