package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// GitHubPRMergeType merges a pull request at the commit its input fetched.
const GitHubPRMergeType = "github-pr-merge"

// GitHubPRMergeParams is a github-pr-merge put's params:. No number: a merge needs the commit that was checked, and only an input's version carries one.
type GitHubPRMergeParams struct {
	// Method is merge (the default), squash or rebase, as GitHub names them.
	Method string `yaml:"method,omitempty"`
	// From names the get input whose version carries the pull request and its commit, when more than one input carries one.
	From string `yaml:"from,omitempty"`
}

// GitHubMergeMethods are the ways GitHub merges, the default first.
var GitHubMergeMethods = []string{"merge", "squash", "rebase"} //nolint:gochecknoglobals // read-only table

// MergeMethod is Method with its default filled in.
func (p GitHubPRMergeParams) MergeMethod() string {
	if p.Method == "" {
		return GitHubMergeMethods[0]
	}

	return p.Method
}

// ParseGitHubPRMergeParams decodes a github-pr-merge put's params:.
func ParseGitHubPRMergeParams(raw map[string]any) (GitHubPRMergeParams, error) {
	var params GitHubPRMergeParams

	err := decodeParams(raw, &params)
	if err != nil {
		return params, err
	}

	if params.Method != "" && !slices.Contains(GitHubMergeMethods, params.Method) {
		return params, fmt.Errorf("params.method: %q is not a merge method (%s)", params.Method, strings.Join(GitHubMergeMethods, ", "))
	}

	return params, nil
}

// checkPRMergeStep refuses a merge put with no get among its inputs to name the pull request and its commit, and a from: naming no such get.
func checkPRMergeStep(step *Step, gets []string) error {
	params, err := ParseGitHubPRMergeParams(step.Params)
	if err != nil {
		return err
	}

	visible := visibleGets(step, gets)

	if len(visible) == 0 {
		return errors.New("no get among its inputs names the pull request and the commit to merge; list its github-prs or github-comments get in the put's inputs")
	}

	if params.From != "" && !slices.Contains(visible, params.From) {
		return fmt.Errorf("params.from: %q is not a get among this put's inputs (%s)", params.From, strings.Join(visible, ", "))
	}

	return nil
}
