package config

// The built-in github-* resource types: their names, the shape of each one's source: and put params:, and the load-time rules that need no network.

// Several types rather than one, split by what they do, the way the Slack built-ins are: four that FIND work (a pull request, an issue, a comment, a release) and have no out, and the rest PUBLISH (a comment, a review, a reaction, a label, an issue, a pull request, a commit status) and have no check. A put records its version in the resource's own history (recordPutOrder), so a type that both watched and posted would mint a comment-shaped version into the history it fans out over — and under trigger: true, a post would trigger the build that posts again.

// All of them are Go rather than YAML: steps calls GitHub itself and unpacks the tree itself, so nothing needs gh, git or curl on any machine, and a fetched tree is an ordinary artifact on this one — placed and containerized steps read it the way they read any other.

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// The built-in GitHub type names.
const (
	GitHubPRsType       = "github-prs"
	GitHubCommentsType  = "github-comments"
	GitHubPRCommentType = "github-pr-comment"
	GitHubPRReviewType  = "github-pr-review"
	GitHubReactionType  = "github-reaction"
	GitHubLabelType     = "github-label"
	GitHubIssuesType    = "github-issues"
)

// GitHubTypes is every github-* type, in the order the docs list them.
func GitHubTypes() []string {
	return []string{GitHubPRsType, GitHubCommentsType, GitHubIssuesType, GitHubReleaseType, GitHubPRCommentType, GitHubPRReviewType, GitHubReactionType, GitHubLabelType, GitHubIssueType, GitHubPRType, GitHubStatusType}
}

// GitHubFinds reports whether kind is one of the types a get reads.
func GitHubFinds(kind string) bool {
	return kind == GitHubPRsType || kind == GitHubCommentsType || kind == GitHubIssuesType || kind == GitHubReleaseType
}

// GitHubFetches reports whether a github-* type has an in: — every finder, and
// the publishers whose put leaves something to read back (a pull request or an
// issue), which a get after the put fetches.
func GitHubFetches(kind string) bool {
	return GitHubFinds(kind) || kind == GitHubPRType || kind == GitHubIssueType
}

// DefaultGitHubTokenEnv is the variable a github-* resource reads its token
// from when source.token_env does not name another — the one gh itself reads
// first, so `export GH_TOKEN=$(gh auth token)` is the whole setup.
const DefaultGitHubTokenEnv = "GH_TOKEN"

// DefaultGitHubEndpoint is the REST API of github.com. A GitHub Enterprise
// Server's is https://<host>/api/v3.
const DefaultGitHubEndpoint = "https://api.github.com"

// The comment kinds github-comments can watch, as GitHub files them.
const (
	GitHubCommentConversation = "conversation"
	GitHubCommentReview       = "review"
	GitHubCommentIssue        = "issue"

	// What a github-comments get may include besides the comment, each its own file.
	GitHubIncludeConversation   = "conversation"
	GitHubIncludeReviewComments = "review_comments"
	GitHubIncludeReviews        = "reviews"
)

// GitHubConnection is where a github-* resource talks to and as whom, common
// to every source: shape.
type GitHubConnection struct {
	Repo     string
	TokenEnv string
	Endpoint string
}

// Token is the variable name the resource reads.
func (c GitHubConnection) Token() string {
	if c.TokenEnv == "" {
		return DefaultGitHubTokenEnv
	}

	return c.TokenEnv
}

// API is the REST base, without a trailing slash.
func (c GitHubConnection) API() string {
	if c.Endpoint == "" {
		return DefaultGitHubEndpoint
	}

	return strings.TrimSuffix(c.Endpoint, "/")
}

// GitHubPRsSource is a github-prs resource's source:. Every filter narrows:
// a pull request is a version only while it is open and matches all of them.
type GitHubPRsSource struct {
	Repo     string `yaml:"repo"`
	TokenEnv string `yaml:"token_env,omitempty"`
	Endpoint string `yaml:"endpoint,omitempty"`
	// Author is who opened it. "@me" is the token's own user.
	Author string `yaml:"author,omitempty"`
	// Assignee is someone it is assigned to. "@me" is the token's own user.
	Assignee string `yaml:"assignee,omitempty"`
	// ReviewRequested is someone whose review it directly requests; GitHub
	// clears the request once they submit one. "@me" is the token's own user.
	ReviewRequested string `yaml:"review_requested,omitempty"`
	// Labels must all be on it.
	Labels []string `yaml:"labels,omitempty"`
	// Base is the branch it would merge into.
	Base string `yaml:"base,omitempty"`
	// Draft, when set, keeps only drafts (true) or only ready ones (false).
	Draft *bool `yaml:"draft,omitempty"`
	// Checkout is what the get lays beside the metadata files: the tree at the version's commit (true, the default), nothing (false), or a git repository at it (git).
	Checkout GitHubCheckout `yaml:"checkout,omitempty"`
	// Include opts a get into what has been said about the pull request, as
	// of the get: reviews (the submitted ones, and apart from them the token
	// user's own draft). Nothing unasked, since each is pages of requests.
	Include []string `yaml:"include,omitempty"`
}

// Includes reports whether a get was asked to include what.
func (s GitHubPRsSource) Includes(what string) bool { return slices.Contains(s.Include, what) }

// Connection is where this resource talks to.
func (s GitHubPRsSource) Connection() GitHubConnection {
	return GitHubConnection{Repo: s.Repo, TokenEnv: s.TokenEnv, Endpoint: s.Endpoint}
}

// GitHubCheckout is how a get lays down a pull request: the tree GitHub
// archives (unset, or true), nothing (false), or a git repository (git).
type GitHubCheckout string

// The ways a get lays down a pull request; the zero value is the tree.
const (
	GitHubCheckoutTree GitHubCheckout = ""
	GitHubCheckoutNone GitHubCheckout = "none"
	GitHubCheckoutGit  GitHubCheckout = "git"
)

// UnmarshalYAML takes the boolean the field was before git joined it, or the word git. A quoted "true" is refused: it would read as true to a person and as a string to YAML.
func (c *GitHubCheckout) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!bool" {
		var tree bool

		err := node.Decode(&tree)
		if err != nil {
			return fmt.Errorf("checkout: %w", err)
		}

		*c = GitHubCheckoutTree
		if !tree {
			*c = GitHubCheckoutNone
		}

		return nil
	}

	if node.Kind == yaml.ScalarNode && node.Value == string(GitHubCheckoutGit) {
		*c = GitHubCheckoutGit

		return nil
	}

	return fmt.Errorf("checkout at line %d must be true (the tree), false (no tree) or git (a git repository), not %q", node.Line, node.Value)
}

// GitHubIssuesSource is a github-issues resource's source:. Every filter narrows: an issue is a version only while it is open and matches all of them.
type GitHubIssuesSource struct {
	Repo     string `yaml:"repo"`
	TokenEnv string `yaml:"token_env,omitempty"`
	Endpoint string `yaml:"endpoint,omitempty"`
	// Author is who opened it. "@me" is the token's own user.
	Author string `yaml:"author,omitempty"`
	// Assignee is someone it is assigned to. "@me" is the token's own user.
	Assignee string `yaml:"assignee,omitempty"`
	// Labels must all be on it. Set, they also put the moment the last of them went on into the version, so taking one off and putting it back asks for the work again.
	Labels []string `yaml:"labels,omitempty"`
	// CommentAuthors is whose comments a get keeps: unset, anyone's; collaborators, only those GitHub says the repository's owner, a member of its organization or a collaborator wrote. The issue's own body is kept either way.
	CommentAuthors string `yaml:"comment_authors,omitempty"`
}

// GitHubCommentAuthorsCollaborators is the one value comment_authors takes.
const GitHubCommentAuthorsCollaborators = "collaborators"

// Connection is where this resource talks to.
func (s GitHubIssuesSource) Connection() GitHubConnection {
	return GitHubConnection{Repo: s.Repo, TokenEnv: s.TokenEnv, Endpoint: s.Endpoint}
}

// GitHubCommentsSource is a github-comments resource's source:.
type GitHubCommentsSource struct {
	Repo     string `yaml:"repo"`
	TokenEnv string `yaml:"token_env,omitempty"`
	Endpoint string `yaml:"endpoint,omitempty"`
	// Author is who may have written the comment, any of them, compared without regard to case, as GitHub compares logins. "@me" is the token's own user.
	Author GitHubLogins `yaml:"author,omitempty"`
	// Body is an RE2 pattern the comment's text must contain a match for;
	// anchor it with ^ to mean "starts with".
	Body string `yaml:"body,omitempty"`
	// Kinds are which comments to watch: conversation (a pull request's
	// timeline), review (inline, on a line of its diff), issue (an issue's
	// timeline). Default conversation and review.
	Kinds []string `yaml:"kinds,omitempty"`
	// Checkout is what a get lays down of the pull request a comment sits on, as github-prs' checkout. An issue has no tree.
	Checkout GitHubCheckout `yaml:"checkout,omitempty"`
	// SkipReacted is a reaction that, left by the token's own user, marks a
	// comment done: check does not report it. The mark lives on GitHub, so
	// it outlasts a wiped state database, whose first check would otherwise
	// report a page of commands already answered.
	SkipReacted string `yaml:"skip_reacted,omitempty"`
	// Labels must all be on the issue or pull request a comment sits on, compared without regard to case as GitHub compares label names.
	Labels []string `yaml:"labels,omitempty"`
	// Include opts a get into what surrounds the comment, as of the get:
	// conversation (the timeline it sits in), review_comments (every inline
	// comment) and reviews (the summaries reviewers submitted). An issue has
	// only a conversation. Nothing unasked, since each is pages of requests.
	Include []string `yaml:"include,omitempty"`
}

// Includes reports whether a get was asked to include what.
func (s GitHubCommentsSource) Includes(what string) bool { return slices.Contains(s.Include, what) }

// GitHubLogins is one login or a list of them: `author: alice` predates the list form and still loads.
type GitHubLogins []string

// UnmarshalYAML takes a scalar as a list of one. A sequence of strings has no keys, so rejectUnknownKeys has nothing to check.
func (l *GitHubLogins) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind { //nolint:exhaustive // a mapping, document or alias is the default's error
	case yaml.ScalarNode:
		var login string

		err := node.Decode(&login)
		if err != nil {
			return fmt.Errorf("author: %w", err)
		}

		if login != "" {
			*l = GitHubLogins{login}
		}

		return nil
	case yaml.SequenceNode:
		logins := []string{}

		err := node.Decode(&logins)
		if err != nil {
			return fmt.Errorf("author: %w", err)
		}

		*l = logins

		return nil
	default:
		return fmt.Errorf("author at line %d must be a login or a list of logins", node.Line)
	}
}

// validateGitHubLogins refuses an empty list, which would match nobody, and checks each entry as a lone author: is checked.
func validateGitHubLogins(logins GitHubLogins) error {
	if logins != nil && len(logins) == 0 {
		return errors.New("source.author: an empty list matches nobody; remove author to take a comment from anyone")
	}

	for _, login := range logins {
		if login == "" {
			return errors.New(`source.author: "" is not a GitHub login (or @me)`)
		}

		err := validateGitHubLogin("author", login)
		if err != nil {
			return err
		}
	}

	return nil
}

// Connection is where this resource talks to.
func (s GitHubCommentsSource) Connection() GitHubConnection {
	return GitHubConnection{Repo: s.Repo, TokenEnv: s.TokenEnv, Endpoint: s.Endpoint}
}

// WatchedKinds is Kinds with its default filled in.
func (s GitHubCommentsSource) WatchedKinds() []string {
	if len(s.Kinds) == 0 {
		return []string{GitHubCommentConversation, GitHubCommentReview}
	}

	return s.Kinds
}

// GitHubPostSource is the source: of every put-only type: where to post, and
// as whom.
type GitHubPostSource struct {
	Repo     string `yaml:"repo"`
	TokenEnv string `yaml:"token_env,omitempty"`
	Endpoint string `yaml:"endpoint,omitempty"`
}

// Connection is where this resource talks to.
func (s GitHubPostSource) Connection() GitHubConnection {
	return GitHubConnection(s)
}

// GitHubPostParams is a github-pr-comment put's params:, and the part of a
// github-pr-review put's params: they share.
type GitHubPostParams struct {
	// BodyFile is the text to post, a path inside the put's inputs.
	BodyFile string `yaml:"body_file"`
	// From names the get input whose version carries the pull request's
	// number. Needed only when more than one input carries one.
	From string `yaml:"from,omitempty"`
	// Number is the pull request, for a put with no input that names one.
	Number string `yaml:"number,omitempty"`
	// InThread answers the comment a github-comments get fetched where it was
	// written: an inline review comment in its thread, any other kind in the
	// conversation, which has no threads — so a pipeline watching both kinds
	// sets it once. From then names that get.
	InThread bool `yaml:"in_thread,omitempty"`
}

// GitHubReviewParams is a github-pr-review put's params:.
type GitHubReviewParams struct {
	BodyFile string `yaml:"body_file"`
	From     string `yaml:"from,omitempty"`
	Number   string `yaml:"number,omitempty"`
	// Event is comment (the default), approve, request_changes, or pending:
	// a draft only the token's user can see until they submit it, which
	// replaces that user's own earlier draft.
	Event string `yaml:"event,omitempty"`
	// CommentsFile is a JSON array of comments on lines of the diff, posted
	// as part of the same review: [{path, line, body}], with start_line for
	// a range and side LEFT for a removed line. A path inside the put's
	// inputs, like body_file. An empty array posts the body alone.
	CommentsFile string `yaml:"comments_file,omitempty"`
}

// Post is the part of a review's params: every put shares.
func (p GitHubReviewParams) Post() GitHubPostParams {
	return GitHubPostParams{BodyFile: p.BodyFile, From: p.From, Number: p.Number}
}

// GitHubReactionParams is a github-reaction put's params:. The comment is
// always a github-comments get's: a reaction marks a command, and only that
// type's version names one.
type GitHubReactionParams struct {
	// Add is the reaction to put on the comment.
	Add string `yaml:"add,omitempty"`
	// Remove is a reaction of the token's own user to take off it, after Add
	// is on, so the comment is never without a mark. Anybody else's stays.
	Remove string `yaml:"remove,omitempty"`
	// From names the github-comments get whose comment this marks. Needed
	// only when more than one input carries one.
	From string `yaml:"from,omitempty"`
}

// GitHubLabelParams is a github-label put's params:. Lists, not one name as a reaction is: a state change can take off more than one label.
type GitHubLabelParams struct {
	// Add are labels to put on the issue or pull request; GitHub creates one the repository does not have yet.
	Add []string `yaml:"add,omitempty"`
	// Remove are labels to take off it, after Add is on, so a swap that fails halfway leaves both states rather than neither.
	Remove []string `yaml:"remove,omitempty"`
	// From names the get input whose version carries the number, when more than one input carries one.
	From string `yaml:"from,omitempty"`
	// Number is the issue or pull request, for a put with no input naming it.
	Number string `yaml:"number,omitempty"`
}

// Post is the part of a label put's params: that says which issue, in the shape every post resolves its target from.
func (p GitHubLabelParams) Post() GitHubPostParams {
	return GitHubPostParams{From: p.From, Number: p.Number}
}

// githubReactions is every reaction GitHub takes on a comment. Its names,
// not Slack's: there is no white_check_mark.
var githubReactions = []string{"+1", "-1", "laugh", "confused", "heart", "hooray", "rocket", "eyes"} //nolint:gochecknoglobals // read-only table

// The review events a put may name, as the params: spell them.
var githubReviewEvents = []string{"comment", "approve", "request_changes", "pending"} //nolint:gochecknoglobals // read-only table

// ParseGitHubIssuesSource decodes a github-issues source: strictly and checks it.
func ParseGitHubIssuesSource(raw map[string]any) (GitHubIssuesSource, error) {
	var source GitHubIssuesSource

	err := decodeSource(raw, &source)
	if err != nil {
		return source, err
	}

	err = validateGitHubConnection(source.Connection())
	if err != nil {
		return source, err
	}

	for field, login := range map[string]string{"author": source.Author, "assignee": source.Assignee} {
		err = validateGitHubLogin(field, login)
		if err != nil {
			return source, err
		}
	}

	if source.CommentAuthors != "" && source.CommentAuthors != GitHubCommentAuthorsCollaborators {
		return source, fmt.Errorf("source.comment_authors: %q is not %s; remove it to keep a comment by anyone", source.CommentAuthors, GitHubCommentAuthorsCollaborators)
	}

	return source, validateGitHubLabelFilter(source.Labels)
}

// validateGitHubLabelFilter keeps each label one quoted search qualifier.
func validateGitHubLabelFilter(labels []string) error {
	for _, label := range labels {
		if strings.TrimSpace(label) == "" || strings.ContainsAny(label, "\"\n") {
			return fmt.Errorf("source.labels: %q is not a label name GitHub search can quote", label)
		}
	}

	return nil
}

// ParseGitHubPRsSource decodes a github-prs source: strictly and checks it.
func ParseGitHubPRsSource(raw map[string]any) (GitHubPRsSource, error) {
	var source GitHubPRsSource

	err := decodeSource(raw, &source)
	if err != nil {
		return source, err
	}

	err = validateGitHubConnection(source.Connection())
	if err != nil {
		return source, err
	}

	for field, login := range map[string]string{"author": source.Author, "assignee": source.Assignee, "review_requested": source.ReviewRequested} {
		err = validateGitHubLogin(field, login)
		if err != nil {
			return source, err
		}
	}

	err = validateGitHubLabelFilter(source.Labels)
	if err != nil {
		return source, err
	}

	if source.Base != "" && strings.ContainsAny(source.Base, " \t\n\"") {
		return source, fmt.Errorf("source.base: %q is not a branch name", source.Base)
	}

	err = oneOfEach("source.include", "something a pull request can include", source.Include, GitHubIncludeReviews)
	if err != nil {
		return source, err
	}

	return source, nil
}

// ParseGitHubCommentsSource decodes a github-comments source: strictly and
// checks it, compiling body: so a bad pattern is a load error.
func ParseGitHubCommentsSource(raw map[string]any) (GitHubCommentsSource, *regexp.Regexp, error) {
	var source GitHubCommentsSource

	err := unquotedReaction(raw, "source", "skip_reacted")
	if err != nil {
		return source, nil, err
	}

	err = decodeSource(raw, &source)
	if err != nil {
		return source, nil, err
	}

	err = validateGitHubConnection(source.Connection())
	if err != nil {
		return source, nil, err
	}

	err = validateGitHubLogins(source.Author)
	if err != nil {
		return source, nil, err
	}

	err = oneOfEach("source.kinds", "a comment kind", source.Kinds, GitHubCommentConversation, GitHubCommentReview, GitHubCommentIssue)
	if err != nil {
		return source, nil, err
	}

	err = oneOfEach("source.include", "something a comment can include", source.Include, GitHubIncludeConversation, GitHubIncludeReviewComments, GitHubIncludeReviews)
	if err != nil {
		return source, nil, err
	}

	pattern, err := regexp.Compile(source.Body)
	if err != nil {
		return source, nil, fmt.Errorf("source.body: %w", err)
	}

	if slices.ContainsFunc(source.Labels, func(label string) bool { return strings.TrimSpace(label) == "" }) {
		return source, nil, errors.New("source.labels: a blank label is on no issue, so nothing would match; remove it")
	}

	return source, pattern, validateGitHubReaction("source.skip_reacted", source.SkipReacted)
}

// oneOfEach refuses the first of values that is not among known.
func oneOfEach(field, noun string, values []string, known ...string) error {
	for _, value := range values {
		if !slices.Contains(known, value) {
			return fmt.Errorf("%s: %q is not %s (%s)", field, value, noun, strings.Join(known, ", "))
		}
	}

	return nil
}

// unquotedReaction refuses a reaction YAML has already read as a number:
// +1 and -1 unquoted are integers, and +1 comes back as "1", which is no
// reaction at all and would be reported as one with no hint why.
func unquotedReaction(raw map[string]any, section string, fields ...string) error {
	for _, field := range fields {
		if value, ok := raw[field]; ok && value != nil {
			if _, isString := value.(string); !isString {
				return fmt.Errorf(`%s.%s: %v is a number to YAML, not a reaction; quote it: "+1"`, section, field, value)
			}
		}
	}

	return nil
}

func validateGitHubReaction(field, reaction string) error {
	if reaction == "" || slices.Contains(githubReactions, reaction) {
		return nil
	}

	return fmt.Errorf("%s: %q is not a GitHub reaction (%s)", field, reaction, strings.Join(githubReactions, ", "))
}

// ParseGitHubPostSource decodes a put-only type's source: strictly and
// checks it.
func ParseGitHubPostSource(raw map[string]any) (GitHubPostSource, error) {
	var source GitHubPostSource

	err := decodeSource(raw, &source)
	if err != nil {
		return source, err
	}

	return source, validateGitHubConnection(source.Connection())
}

// ParseGitHubPostParams decodes a github-pr-comment put's params:.
func ParseGitHubPostParams(raw map[string]any) (GitHubPostParams, error) {
	var params GitHubPostParams

	err := decodeParams(raw, &params)
	if err != nil {
		return params, err
	}

	return params, validateGitHubPost(params)
}

// ParseGitHubReviewParams decodes a github-pr-review put's params:.
func ParseGitHubReviewParams(raw map[string]any) (GitHubReviewParams, error) {
	var params GitHubReviewParams

	err := decodeParams(raw, &params)
	if err != nil {
		return params, err
	}

	if params.Event != "" && !slices.Contains(githubReviewEvents, params.Event) {
		return params, fmt.Errorf("params.event: %q is not a review event (%s)", params.Event, strings.Join(githubReviewEvents, ", "))
	}

	return params, validateGitHubPost(params.Post())
}

// ParseGitHubReactionParams decodes a github-reaction put's params:.
func ParseGitHubReactionParams(raw map[string]any) (GitHubReactionParams, error) {
	var params GitHubReactionParams

	err := unquotedReaction(raw, "params", "add", "remove")
	if err != nil {
		return params, err
	}

	err = decodeParams(raw, &params)
	if err != nil {
		return params, err
	}

	switch {
	case params.Add == "" && params.Remove == "":
		return params, errors.New("params.add or params.remove is required: the reaction to put on the comment, or the token user's own one to take off")
	case params.Add == params.Remove:
		return params, fmt.Errorf("params.add and params.remove name the same reaction, %q; the remove would undo the add", params.Add)
	}

	err = validateGitHubReaction("params.add", params.Add)
	if err != nil {
		return params, err
	}

	return params, validateGitHubReaction("params.remove", params.Remove)
}

// ParseGitHubLabelParams decodes a github-label put's params:.
func ParseGitHubLabelParams(raw map[string]any) (GitHubLabelParams, error) {
	var params GitHubLabelParams

	err := decodeParams(raw, &params)
	if err != nil {
		return params, err
	}

	err = validateGitHubLabels(params)
	if err != nil {
		return params, err
	}

	if params.From != "" && params.Number != "" {
		return params, errors.New("params.from and params.number both say which issue or pull request; name one")
	}

	// An across: cell renders its params after load; the put checks the number it rendered to.
	if params.Number != "" && !strings.Contains(params.Number, "{{") && strings.Trim(params.Number, "0123456789") != "" {
		return params, fmt.Errorf("params.number: %q is not an issue or pull request number", params.Number)
	}

	return params, nil
}

func validateGitHubLabels(params GitHubLabelParams) error {
	if len(params.Add) == 0 && len(params.Remove) == 0 {
		return errors.New("params.add or params.remove is required: the labels to put on, or the ones to take off")
	}

	for field, labels := range map[string][]string{"params.add": params.Add, "params.remove": params.Remove} {
		if slices.ContainsFunc(labels, func(label string) bool { return strings.TrimSpace(label) == "" }) {
			return fmt.Errorf("%s: a label name cannot be empty", field)
		}
	}

	// GitHub compares label names without regard to case, so Bug and bug are one label, which the remove would take off again.
	for _, added := range params.Add {
		if slices.ContainsFunc(params.Remove, func(removed string) bool { return strings.EqualFold(added, removed) }) {
			return fmt.Errorf("%q is in both params.add and params.remove; the remove would undo the add", strings.ToLower(added))
		}
	}

	return nil
}

func validateGitHubPost(params GitHubPostParams) error {
	if params.BodyFile == "" {
		return errors.New("params.body_file is required: the file, inside the put's inputs, whose text is posted")
	}

	if params.From != "" && params.Number != "" {
		return errors.New("params.from and params.number both say which pull request; name one")
	}

	if params.InThread && params.Number != "" {
		return errors.New("params.in_thread answers a comment a github-comments get fetched, and params.number names a pull request with no comment to answer; drop one")
	}

	return nil
}

// githubRepoPattern is owner/name as GitHub allows them.
var githubRepoPattern = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`) //nolint:gochecknoglobals // compiled once, read-only

// githubLoginPattern is a GitHub login, a bot's included, or @me.
var githubLoginPattern = regexp.MustCompile(`^(@me|[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})(\[bot\])?)$`) //nolint:gochecknoglobals // compiled once, read-only

func validateGitHubConnection(connection GitHubConnection) error {
	if !githubRepoPattern.MatchString(connection.Repo) {
		return fmt.Errorf("source.repo must be owner/name, not %q", connection.Repo)
	}

	if connection.TokenEnv != "" && !envVarPattern.MatchString(connection.TokenEnv) {
		return fmt.Errorf("source.token_env must be the NAME of an environment variable holding the token, not %q — a literal would be hashed into state.db in cleartext", connection.TokenEnv)
	}

	return validateGitHubEndpoint(connection.Endpoint)
}

func validateGitHubEndpoint(endpoint string) error {
	return validateEndpoint(endpoint, DefaultGitHubEndpoint)
}

// validateEndpoint refuses a source.endpoint that is not an http(s) URL, and plain http to anything but a loopback host, so a credential never travels in cleartext. example is the default the message points at.
func validateEndpoint(endpoint, example string) error {
	if endpoint != "" {
		parsed, err := url.Parse(endpoint)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			return fmt.Errorf("source.endpoint must be an http(s) URL such as %s, not %q", example, endpoint)
		}

		if parsed.Scheme == "http" && !IsLoopbackHost(parsed.Hostname()) {
			return fmt.Errorf("source.endpoint: http is only accepted for a loopback host, and %q is not one — the token (token_env) would travel in cleartext; use an https URL", endpoint)
		}
	}

	return nil
}

// IsLoopbackHost is true for localhost and any 127.0.0.0/8 or ::1 literal; url.Hostname() has already stripped brackets, port and userinfo.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// validateGitHubLogin is what keeps a filter one search qualifier: a value
// with a space in it would be read by GitHub as a second one.
func validateGitHubLogin(field, login string) error {
	if login == "" || githubLoginPattern.MatchString(login) {
		return nil
	}

	return fmt.Errorf("source.%s: %q is not a GitHub login (or @me)", field, login)
}

// validateGitHubResources refuses a github-* resource whose source: is wrong
// and a put whose params: are. A pipeline's own type under a github-* name
// replaces the built-in, and githubKind then answers "" for its resources.
func (c *Config) validateGitHubResources() error {
	for _, resource := range c.Resources {
		err := c.validateGitHubResource(resource)
		if err != nil {
			return err
		}
	}

	return c.validateGitHubSteps()
}

func (c *Config) validateGitHubResource(resource Resource) error {
	kind := c.githubKind(resource.Type)
	if kind == "" {
		return nil
	}

	if len(resource.Env) > 0 {
		return fmt.Errorf("resource %q: env: has no effect on a %s resource — it reads exactly one variable, the one source.token_env names; drop env: here", resource.Name, kind)
	}

	var err error

	switch kind {
	case GitHubPRsType:
		_, err = ParseGitHubPRsSource(resource.Source)
	case GitHubCommentsType:
		_, _, err = ParseGitHubCommentsSource(resource.Source)
	case GitHubIssuesType:
		_, err = ParseGitHubIssuesSource(resource.Source)
	case GitHubReleaseType:
		_, _, err = ParseGitHubReleaseSource(resource.Source)
	default:
		_, err = ParseGitHubPostSource(resource.Source)
	}

	if err != nil {
		return fmt.Errorf("resource %q (%s): %w", resource.Name, kind, err)
	}

	return nil
}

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

	visible := visibleGets(step, gets)

	if params.Number == "" && len(visible) == 0 {
		return errors.New("no get among its inputs names the issue or pull request; list that get in the put's inputs, or set params.number")
	}

	if params.From != "" && !slices.Contains(visible, params.From) {
		return fmt.Errorf("params.from: %q is not a get among this put's inputs (%s)", params.From, strings.Join(visible, ", "))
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
	case GitHubIssueType:
		_, err := ParseGitHubIssueParams(step.Params)

		return err
	case GitHubPRType:
		_, err := ParseGitHubPRParams(step.Params)

		return err
	case GitHubStatusType:
		return checkStatusStep(step, gets)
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

// githubKind is the github-* type typeName resolves to, "" for any other.
func (c *Config) githubKind(typeName string) string {
	resourceType, err := c.FindResourceType(typeName)
	if err != nil {
		return ""
	}

	return resourceType.Config.GitHub
}

// GitHubConnectionOf is where a github-* resource talks to, read from its
// source: without the rest of the checks — for a caller that has already
// loaded the pipeline and wants only the token's name.
func GitHubConnectionOf(raw map[string]any) GitHubConnection {
	repo, _ := raw["repo"].(string)
	tokenEnv, _ := raw["token_env"].(string)
	endpoint, _ := raw["endpoint"].(string)

	return GitHubConnection{Repo: repo, TokenEnv: tokenEnv, Endpoint: endpoint}
}
