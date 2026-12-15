package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// validateGitHubSteps checks each put's params: against the publishing type it reaches; a get's are validateNativeGets'.
func (c *Config) validateGitHubSteps() error {
	for i := range c.Jobs {
		comments := c.githubCommentGets(c.Jobs[i])
		gets := jobGets(c.Jobs[i])

		err := c.Jobs[i].visitSteps(func(label string, step *Step) error {
			return c.checkGitHubStep(label, step, comments, gets)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// githubCommentGets is the name of every get in job that fetches a
// github-comments resource, aliased or not: the names a reaction's or a
// threaded reply's inputs can carry a comment under.
func (c *Config) githubCommentGets(job Job) []string {
	var names []string

	_ = job.visitSteps(func(_ string, step *Step) error {
		if step.Get == "" {
			return nil
		}

		resource, err := c.FindResource(step.GetResourceName())
		if err == nil && c.githubKind(resource.Type) == GitHubCommentsType {
			names = append(names, step.Get)
		}

		return nil
	})

	return names
}

// jobGets is the name of every get in job: the inputs a put's version can name an issue or pull request under.
func jobGets(job Job) []string {
	var names []string

	_ = job.visitSteps(func(_ string, step *Step) error {
		if step.Get != "" {
			names = append(names, step.Get)
		}

		return nil
	})

	return names
}

// checkLabelStep refuses a label put with no get among its inputs to name the issue, unless params.number does, and a from: naming no such get. Which get's version carries a number is a run-time fact, as any type's may.
func checkLabelStep(step *Step, gets []string) error {
	params, err := ParseGitHubLabelParams(step.Params)
	if err != nil {
		return err
	}

	return checkNumberedInput(step, gets, params.From, params.Number)
}

// checkNumberedInput is checkLabelStep's rule for any put that names an issue or pull request by an input's number or params.number.
func checkNumberedInput(step *Step, gets []string, from, number string) error {
	visible := visibleGets(step, gets)

	if number == "" && len(visible) == 0 {
		return errors.New("no get among its inputs names the issue or pull request; list that get in the put's inputs, or set params.number")
	}

	if from != "" && !slices.Contains(visible, from) {
		return fmt.Errorf("params.from: %q is not a get among this put's inputs (%s)", from, strings.Join(visible, ", "))
	}

	return nil
}

// visibleGets is which of gets a put's inputs can name: all of them under inputs: all, else the ones it lists.
func visibleGets(step *Step, gets []string) []string {
	if step.InputsAll() {
		return gets
	}

	return slices.DeleteFunc(slices.Clone(step.InputNames()), func(name string) bool { return !slices.Contains(gets, name) })
}

func checkReactionStep(step *Step, comments []string) error {
	params, err := ParseGitHubReactionParams(step.Params)
	if err != nil {
		return err
	}

	return checkCommentInput(step, comments, params.From, "react to")
}

func checkPRCommentStep(step *Step, comments []string) error {
	params, err := ParseGitHubPostParams(step.Params)
	if err != nil || !params.InThread {
		return err
	}

	return checkCommentInput(step, comments, params.From, "answer")
}

// checkCommentInput refuses a put that needs a comment when no input of it
// can name one, and a from: naming one that cannot. Several candidates are
// left to the put: which of them a build has fetched by then is a run-time
// fact.
func checkCommentInput(step *Step, comments []string, from, verb string) error {
	visible := comments
	if !step.InputsAll() {
		visible = slices.DeleteFunc(slices.Clone(step.InputNames()), func(name string) bool { return !slices.Contains(comments, name) })
	}

	if len(visible) == 0 {
		return fmt.Errorf("no github-comments get among its inputs names the comment to %s; list that get in the put's inputs", verb)
	}

	if from != "" && !slices.Contains(visible, from) {
		return fmt.Errorf("params.from: %q is not a github-comments get among this put's inputs (%s)", from, strings.Join(visible, ", "))
	}

	return nil
}

// checkGitHubPut checks a put's params: against the publishing type it reaches; a find's put is refused elsewhere.
func checkGitHubPut(kind string, step *Step, comments, gets []string) error {
	switch kind {
	case GitHubPRCommentType:
		return checkPRCommentStep(step, comments)
	case GitHubPRReviewType:
		_, err := ParseGitHubReviewParams(step.Params)

		return err
	case GitHubReactionType:
		return checkReactionStep(step, comments)
	case GitHubLabelType:
		return checkLabelStep(step, gets)
	case GitHubAssigneeType:
		return checkAssigneeStep(step, gets)
	case GitHubIssueType:
		_, err := ParseGitHubIssueParams(step.Params)

		return err
	case GitHubPRType:
		_, err := ParseGitHubPRParams(step.Params)

		return err
	case GitHubStatusType:
		return checkStatusStep(step, gets)
	case GitHubPRMergeType:
		return checkPRMergeStep(step, gets)
	}

	return nil
}

func (c *Config) checkGitHubStep(label string, step *Step, comments, gets []string) error {
	name, ok := step.resourceName()
	if !ok || step.Put == "" {
		return nil
	}

	resource, err := c.FindResource(name)
	if err != nil {
		return nil //nolint:nilerr // reported by the rule that owns unknown resources
	}

	kind := c.githubKind(resource.Type)
	if kind == "" {
		return nil
	}

	err = checkGitHubPut(kind, step, comments, gets)
	if err != nil {
		return fmt.Errorf("%s: put %q: %w", label, step.Put, err)
	}

	return nil
}

// githubPutRefusal is validateResourcePut's answer for a github-* type: a
// find cannot be put to, because a put's version would land in the history
// its own get fans out over.
func githubPutRefusal(label, put, kind string) error {
	if !GitHubFinds(kind) {
		return nil
	}

	return fmt.Errorf("%s: put %q targets a %s resource, which only finds work; post with a %s, %s or %s resource instead",
		label, put, kind, GitHubPRCommentType, GitHubPRReviewType, GitHubReactionType)
}
