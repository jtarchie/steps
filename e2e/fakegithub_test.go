package e2e

// An in-process GitHub, for the built-in github-* resource types.
//
// It answers the REST and GraphQL calls those types make, keyed to fixture
// pull requests and comments a test declares, and records what it was sent —
// the comments and reviews a put posted, the search queries a check ran —
// because those are the effects no workspace file can show.
//
// It is deliberately a reading of GitHub's API rather than a mock of the
// client: a check that sends the wrong qualifier or asks for the wrong page
// gets the answer GitHub would give, not a canned one.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGitHubToken is what every fake answers to; anything else is a 401.
const fakeGitHubToken = "gh-test-token"

type fakeFile struct {
	Path string
	Body string
	Exec bool
	Link string // non-empty: a symlink to this target, and Body is ignored
}

type fakePR struct {
	Number    int
	SHA       string
	Title     string
	Author    string
	Base      string
	MergeBase string
	Diff      string
	Draft     bool
	Assignees []string
	Reviewers []string
	Labels    []string
	Files     []fakeFile
	// Closed hides it from an open listing.
	Closed bool
	// Head is the branch it is from; empty for a pull request a test files without caring.
	Head string
	Body string
	// Opened says a put opened it, rather than the test filing it.
	Opened bool
	// AheadBy and BehindBy are what a compare of base...SHA counts: commits since the merge base on each side.
	AheadBy, BehindBy int
	// MergeSHA is the commit a merge made, and MergeMethod how; a merged pull request is also Closed.
	MergeSHA, MergeMethod string
	// BaseTip is the commit Base points at now, answered as baseRef.target.oid; empty answers a null baseRef, as for a deleted branch.
	BaseTip string
}

// mergeBase is the test's MergeBase, or one made up from the number for a test that does not care: a check needs some commit to put in the version.
func (pr fakePR) mergeBase() string {
	if pr.MergeBase != "" {
		return pr.MergeBase
	}

	return fmt.Sprintf("%040x", pr.Number)
}

type fakeIssue struct {
	Number    int
	Title     string
	Body      string
	Author    string
	Assignees []string
	Labels    []string
	// Labeled is every LabeledEvent on it, oldest first. Taking a label off erases none: GitHub's timeline keeps them.
	Labeled []fakeLabeled
	Closed  bool
	// Opened says a put opened it, rather than the test filing it.
	Opened bool
}

type fakeLabeled struct {
	Label string
	At    time.Time
}

type fakeComment struct {
	ID        int64
	Number    int
	Kind      string // conversation, review or issue
	Author    string
	Body      string
	Updated   time.Time
	Reactions []fakeReaction
	// InReplyTo is the review thread's first comment, on a reply in one.
	InReplyTo int64
	// Association is GitHub's author_association, left off the comment when empty.
	Association string
}

// fakeReaction is one person's emoji on a comment. GitHub keeps at most one
// of each content per user per comment.
type fakeReaction struct {
	ID      int64
	User    string
	Content string
}

// fakeReactionContents is every reaction GitHub accepts on a comment.
var fakeReactionContents = []string{"+1", "-1", "laugh", "confused", "heart", "hooray", "rocket", "eyes"} //nolint:gochecknoglobals // read-only table

type fakeReview struct {
	ID       int64
	User     string
	State    string
	Body     string
	CommitID string
	Comments []fakeReviewComment
}

// fakeReviewComment is one inline comment a review was created with.
type fakeReviewComment struct {
	Path      string `json:"path"`
	Line      int    `json:"line"`
	StartLine int    `json:"start_line"`
	Side      string `json:"side"`
	StartSide string `json:"start_side"`
	Body      string `json:"body"`
}

type postedComment struct {
	Number int
	Body   string
}

type fakeGitHub struct {
	t      *testing.T
	server *httptest.Server
	repo   string
	login  string

	mu       sync.Mutex
	prs      []fakePR
	comments []fakeComment
	reviews  map[int][]fakeReview
	posted   []postedComment
	queries  []string
	// compares is each compare's base...head, in order: a check asks one per pull request for its merge base.
	compares []string
	nextID   int64
	requests int
	// inlineListings counts reads of a pull request's inline comment listing.
	inlineListings int
	// reactionLists is each comment whose reactions were listed, in order.
	reactionLists []int64
	// refuseReactions answers every new reaction as a token without write
	// access is answered.
	refuseReactions bool
	// refuseReplies does the same for every reply in a review thread.
	refuseReplies bool
	// issues are the repository's issues, kept apart from prs as search keeps them apart by is:issue and is:pr; an issue's comments are the fakeComments of kind issue on its number.
	issues []fakeIssue
	// clock is when the next label goes on, a minute after the last: GitHub stamps an event to the second, and a test that takes a label off and puts it back must see two moments.
	clock time.Time
	// refuseLabelRemoval answers every label removal as a token without write access is answered.
	refuseLabelRemoval bool
	// defaultBranch is what the repository answers for itself, "main" unless a test says otherwise.
	defaultBranch string
	// branches is each pushed branch's head commit; a pull request cannot be opened from one that is not here.
	branches map[string]string
	// patched counts PATCHes to pull requests, so a test can tell "changed nothing" from "changed it to the same".
	patched int
	// git is the repository served over smart HTTP, when a test serves one (fakegit_test.go).
	git *fakeGitRepo
	// gitRequests counts requests to it.
	gitRequests int
	// refuseSHAWants answers git as a server that serves only advertised refs.
	refuseSHAWants bool
	// releases are the repository's releases, in the order a test filed them (fakegithub_release_test.go).
	releases []fakeRelease
	// statuses are the commit statuses puts set, in order (fakegithub_status_test.go).
	statuses []fakeStatus
	// refuseMerge, when set, is the message every merge is refused with, as GitHub refuses one its branch protection holds back.
	refuseMerge string
	// merges counts merge requests, so a test can tell a replay that found its merge done from one that merged again.
	merges int
	// unassignable are logins GitHub leaves off an assignment without saying so: not collaborators on the repository.
	unassignable []string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()

	fake := &fakeGitHub{t: t, repo: fakeRepo, login: docGitHubLogin, reviews: map[int][]fakeReview{}, defaultBranch: "main", branches: map[string]string{}, nextID: 9000, clock: time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)}
	fake.server = httptest.NewServer(fake.routes())
	t.Cleanup(fake.server.Close)

	return fake
}

func (f *fakeGitHub) URL() string { return f.server.URL }

func (f *fakeGitHub) addPR(pr fakePR) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.prs = append(f.prs, pr)
}

func (f *fakeGitHub) setPR(number int, edit func(*fakePR)) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for i := range f.prs {
		if f.prs[i].Number == number {
			edit(&f.prs[i])
		}
	}
}

func (f *fakeGitHub) addComment(comment fakeComment) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.comments = append(f.comments, comment)
}

func (f *fakeGitHub) editComment(id int64, body string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for i := range f.comments {
		if f.comments[i].ID == id {
			f.comments[i].Body = body
			f.comments[i].Updated = at
		}
	}
}

// react puts user's content on a comment, as that user would by hand.
func (f *fakeGitHub) react(id int64, user, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if comment := f.comment(id); comment != nil {
		f.nextID++
		comment.Reactions = append(comment.Reactions, fakeReaction{ID: f.nextID, User: user, Content: content})
	}
}

// reactionsOn is a comment's reactions, oldest first.
func (f *fakeGitHub) reactionsOn(id int64) []fakeReaction {
	f.mu.Lock()
	defer f.mu.Unlock()

	if comment := f.comment(id); comment != nil {
		return slices.Clone(comment.Reactions)
	}

	return nil
}

// listedReactions is every comment whose reactions were asked for.
func (f *fakeGitHub) listedReactions() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.reactionLists)
}

// threadOf is every reply under a review thread's first comment, oldest first.
func (f *fakeGitHub) threadOf(top int64) []fakeComment {
	f.mu.Lock()
	defer f.mu.Unlock()

	var replies []fakeComment

	for _, comment := range f.comments {
		if comment.InReplyTo == top {
			replies = append(replies, comment)
		}
	}

	return replies
}

func (f *fakeGitHub) comment(id int64) *fakeComment {
	for i := range f.comments {
		if f.comments[i].ID == id {
			return &f.comments[i]
		}
	}

	return nil
}

func (f *fakeGitHub) addReview(number int, review fakeReview) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.reviews[number] = append(f.reviews[number], review)
}

func (f *fakeGitHub) postedComments() []postedComment {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.posted)
}

// createdIssues is every issue a put opened, in the order it opened them.
func (f *fakeGitHub) createdIssues() []fakeIssue {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.DeleteFunc(slices.Clone(f.issues), func(issue fakeIssue) bool { return !issue.Opened })
}

func (f *fakeGitHub) reviewsOn(number int) []fakeReview {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.reviews[number])
}

func (f *fakeGitHub) comparesAsked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.compares)
}

func (f *fakeGitHub) searchQueries() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.queries)
}

// routes is GitHub's API as the github-* types call it. Every route is
// behind the same token check and the same lock, and names the one
// repository the fake serves.
func (f *fakeGitHub) routes() http.Handler {
	mux := http.NewServeMux()
	repo := "/repos/{owner}/{name}"

	handle := func(pattern string, serve func(http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+fakeGitHubToken {
				respondJSON(w, http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})

				return
			}

			if owner := r.PathValue("owner"); owner != "" && owner+"/"+r.PathValue("name") != f.repo {
				respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

				return
			}

			f.mu.Lock()
			defer f.mu.Unlock()

			f.requests++
			serve(w, r)
		})
	}

	mux.Handle("/"+f.repo+".git/", f.gitHandler())
	handle("POST /graphql", f.serveGraphQL)
	handle("GET "+repo, func(w http.ResponseWriter, _ *http.Request) {
		respondJSON(w, http.StatusOK, map[string]any{"full_name": f.repo, "default_branch": f.defaultBranch})
	})
	handle("GET "+repo+"/pulls", f.listPulls)
	handle("POST "+repo+"/pulls", f.createPull)
	handle("PATCH "+repo+"/pulls/{number}", func(w http.ResponseWriter, r *http.Request) { f.patchPull(w, r, atoi(r.PathValue("number"))) })
	handle("POST "+repo+"/issues/{number}/assignees", func(w http.ResponseWriter, r *http.Request) { f.addAssignees(w, r, atoi(r.PathValue("number"))) })
	handle("DELETE "+repo+"/issues/{number}/assignees", func(w http.ResponseWriter, r *http.Request) { f.removeAssignees(w, r, atoi(r.PathValue("number"))) })
	handle("GET /user", func(w http.ResponseWriter, _ *http.Request) {
		respondJSON(w, http.StatusOK, map[string]any{"login": f.login})
	})
	handle("GET "+repo+"/pulls/{number}", func(w http.ResponseWriter, r *http.Request) { f.servePull(w, r, atoi(r.PathValue("number"))) })
	// pulls/comments/{id} and pulls/{number}/reviews overlap as patterns, so one route serves both, as GitHub's own router must.
	handle("GET "+repo+"/pulls/{number}/{sub}", f.servePullSub)
	handle("GET "+repo+"/pulls/comments", func(w http.ResponseWriter, r *http.Request) { f.serveCommentList(w, r, "review") })
	handle("POST "+repo+"/pulls/{number}/comments/{id}/replies", func(w http.ResponseWriter, r *http.Request) {
		f.replyInThread(w, r, atoi(r.PathValue("number")), int64(atoi(r.PathValue("id"))))
	})
	handle("PUT "+repo+"/pulls/{number}/merge", func(w http.ResponseWriter, r *http.Request) { f.mergePull(w, r, atoi(r.PathValue("number"))) })
	handle("POST "+repo+"/pulls/{number}/reviews", func(w http.ResponseWriter, r *http.Request) { f.createReview(w, r, atoi(r.PathValue("number"))) })
	handle("DELETE "+repo+"/pulls/{number}/reviews/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.deleteReview(w, atoi(r.PathValue("number")), int64(atoi(r.PathValue("id"))))
	})
	handle("GET "+repo+"/issues/comments", func(w http.ResponseWriter, r *http.Request) { f.serveCommentList(w, r, "conversation", "issue") })
	// issues/comments/{id} and issues/{number}/comments overlap as patterns too, so one route serves both.
	handle("GET "+repo+"/issues/{number}/{sub}", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.PathValue("number") == "comments":
			f.serveComment(w, int64(atoi(r.PathValue("sub"))), "conversation", "issue")
		case r.PathValue("sub") == "comments":
			f.serveCommentsOn(w, r, atoi(r.PathValue("number")), "conversation", "issue")
		default:
			respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		}
	})
	handle("POST "+repo+"/issues", f.createIssue)
	handle("POST "+repo+"/issues/{number}/comments", func(w http.ResponseWriter, r *http.Request) { f.postComment(w, r, atoi(r.PathValue("number"))) })
	handle("GET "+repo+"/issues/{number}", func(w http.ResponseWriter, r *http.Request) { f.serveIssue(w, atoi(r.PathValue("number"))) })
	for listing, kinds := range map[string][]string{"/issues/comments/": {"conversation", "issue"}, "/pulls/comments/": {"review"}} {
		reactions := repo + listing + "{id}/reactions"
		id := func(r *http.Request) int64 { return int64(atoi(r.PathValue("id"))) }

		handle("GET "+reactions, func(w http.ResponseWriter, r *http.Request) { f.listReactions(w, r, id(r), kinds) })
		handle("POST "+reactions, func(w http.ResponseWriter, r *http.Request) { f.createReaction(w, r, id(r), kinds) })
		handle("DELETE "+reactions+"/{reaction}", func(w http.ResponseWriter, r *http.Request) {
			f.deleteReaction(w, id(r), int64(atoi(r.PathValue("reaction"))), kinds)
		})
	}

	handle("POST "+repo+"/issues/{number}/labels", func(w http.ResponseWriter, r *http.Request) { f.addLabels(w, r, atoi(r.PathValue("number"))) })
	handle("DELETE "+repo+"/issues/{number}/labels/{label}", func(w http.ResponseWriter, r *http.Request) {
		f.removeLabel(w, atoi(r.PathValue("number")), r.PathValue("label"))
	})

	f.releaseRoutes(handle, repo)
	f.statusRoutes(handle, repo)
	handle("GET "+repo+"/compare/{basehead...}", func(w http.ResponseWriter, r *http.Request) { f.serveCompare(w, r, r.PathValue("basehead")) })
	// GitHub answers a tarball with a redirect to codeload; following one is part of the contract. Under the repo prefix, so the one auth check covers it.
	handle("GET "+repo+"/tarball/{sha}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/repos/"+f.repo+"/_codeload/"+url.PathEscape(r.PathValue("sha")), http.StatusFound)
	})
	handle("GET "+repo+"/_codeload/{sha}", func(w http.ResponseWriter, r *http.Request) { f.serveTarball(w, r.PathValue("sha")) })

	return mux
}

func (f *fakeGitHub) servePullSub(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.PathValue("number") == "comments":
		f.serveComment(w, int64(atoi(r.PathValue("sub"))), "review")
	case r.PathValue("sub") == "reviews":
		f.listReviews(w, r, atoi(r.PathValue("number")))
	case r.PathValue("sub") == "comments":
		f.inlineListings++
		f.serveCommentsOn(w, r, atoi(r.PathValue("number")), "review")
	default:
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	}
}

func (f *fakeGitHub) html(kind string, number int) string {
	return fmt.Sprintf("https://github.example/%s/%s/%d", f.repo, kind, number)
}

func (f *fakeGitHub) pr(number int) (fakePR, bool) {
	for _, pr := range f.prs {
		if pr.Number == number {
			return pr, true
		}
	}

	return fakePR{}, false
}

func (f *fakeGitHub) prBySHA(sha string) (fakePR, bool) {
	for _, pr := range f.prs {
		if pr.SHA == sha {
			return pr, true
		}
	}

	return fakePR{}, false
}

// serveSearch answers the one GraphQL query the github-prs check sends: a
// search over issues, read the way GitHub reads its qualifiers.
func (f *fakeGitHub) serveSearch(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}

	err := json.NewDecoder(r.Body).Decode(&request)
	if err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]any{"message": err.Error()})

		return
	}

	q, _ := request.Variables["q"].(string)
	f.queries = append(f.queries, q)

	// A hit is the node's fields only when the query's fragment is on its type; GraphQL answers {} for one that is not.
	asksPRs := strings.Contains(request.Query, "... on PullRequest")
	asksIssues := strings.Contains(request.Query, "... on Issue")
	nodes := []map[string]any{}

	for _, pr := range f.prs {
		if f.matches(searchedPR(pr), searchQualifiers(q)) {
			node := map[string]any{}
			if asksPRs {
				node = map[string]any{"number": pr.Number, "headRefOid": pr.SHA, "baseRefName": pr.Base, "baseRef": nil}
				if pr.BaseTip != "" && strings.Contains(request.Query, "baseRef { target { oid } }") {
					node["baseRef"] = map[string]any{"target": map[string]any{"oid": pr.BaseTip}}
				}
			}

			nodes = append(nodes, node)
		}
	}

	for _, issue := range f.issues {
		if f.matches(searchedIssue(issue), searchQualifiers(q)) {
			node := map[string]any{}
			if asksIssues {
				node = map[string]any{"number": issue.Number, "timelineItems": map[string]any{"nodes": labeledEvents(issue.Labeled)}}
			}

			nodes = append(nodes, node)
		}
	}

	respondJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"search": map[string]any{
		"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
		"nodes":    nodes,
	}}})
}

type qualifier struct{ key, value string }

// searchQualifiers splits a search string into key:value pairs, honoring
// double quotes the way GitHub does for a label with a space in it.
func searchQualifiers(q string) []qualifier {
	var (
		out     []qualifier
		current strings.Builder
		quoted  bool
	)

	flush := func() {
		key, value, _ := strings.Cut(current.String(), ":")
		out = append(out, qualifier{key: key, value: value})
		current.Reset()
	}

	for _, r := range q {
		switch {
		case r == '"':
			quoted = !quoted
		case r == ' ' && !quoted:
			if current.Len() > 0 {
				flush()
			}
		default:
			current.WriteRune(r)
		}
	}

	if current.Len() > 0 {
		flush()
	}

	return out
}

// searched is what a search qualifier reads off a pull request or an issue, which GitHub's search indexes as one kind of thing.
type searched struct {
	pr        bool
	open      bool
	author    string
	assignees []string
	reviewers []string
	labels    []string
	base      string
	draft     bool
}

func searchedPR(pr fakePR) searched {
	return searched{pr: true, open: true, author: pr.Author, assignees: pr.Assignees, reviewers: pr.Reviewers, labels: pr.Labels, base: pr.Base, draft: pr.Draft}
}

func searchedIssue(issue fakeIssue) searched {
	return searched{open: !issue.Closed, author: issue.Author, assignees: issue.Assignees, labels: issue.Labels}
}

// labeledEvents is an issue's timeline as the issue search asks for it: its last hundred LabeledEvents, oldest first.
func labeledEvents(labeled []fakeLabeled) []map[string]any {
	labeled = labeled[max(len(labeled)-100, 0):]

	out := make([]map[string]any, 0, len(labeled))
	for _, event := range labeled {
		out = append(out, map[string]any{"createdAt": event.At.UTC().Format(time.RFC3339), "label": map[string]any{"name": event.Label}})
	}

	return out
}

func (f *fakeGitHub) matches(item searched, qualifiers []qualifier) bool {
	me := func(login string) string {
		if login == "@me" {
			return f.login
		}

		return login
	}

	is := map[string]bool{"pr": item.pr, "issue": !item.pr, "open": item.open, "closed": !item.open}

	reads := map[string]func(string) bool{
		"repo":             func(v string) bool { return v == f.repo },
		"is":               func(v string) bool { return is[v] },
		"author":           func(v string) bool { return item.author == me(v) },
		"assignee":         func(v string) bool { return slices.Contains(item.assignees, me(v)) },
		"review-requested": func(v string) bool { return item.pr && slices.Contains(item.reviewers, me(v)) },
		// GitHub matches a label name without regard to case.
		"label": func(v string) bool {
			return slices.ContainsFunc(item.labels, func(have string) bool { return strings.EqualFold(have, v) })
		},
		"base":  func(v string) bool { return item.pr && item.base == v },
		"draft": func(v string) bool { return item.pr && strconv.FormatBool(item.draft) == v },
	}

	for _, q := range qualifiers {
		read, known := reads[q.key]
		if !known {
			f.t.Errorf("search sent an unknown qualifier %q", q.key+":"+q.value)

			return false
		}

		if !read(q.value) {
			return false
		}
	}

	return true
}

func (f *fakeGitHub) servePull(w http.ResponseWriter, r *http.Request, number int) {
	pr, ok := f.pr(number)
	if !ok {
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return
	}

	if r.Header.Get("Accept") == "application/vnd.github.diff" {
		_, _ = io.WriteString(w, pr.Diff)

		return
	}

	respondJSON(w, http.StatusOK, f.pullJSON(pr))
}

func (f *fakeGitHub) pullJSON(pr fakePR) map[string]any {
	state := "open"
	if pr.Closed {
		state = "closed"
	}

	var mergeSHA any
	if pr.MergeSHA != "" {
		mergeSHA = pr.MergeSHA
	}

	return map[string]any{
		"number": pr.Number, "title": pr.Title, "body": pr.Body, "draft": pr.Draft, "html_url": f.html("pull", pr.Number), "state": state,
		"merged": pr.MergeSHA != "", "merge_commit_sha": mergeSHA,
		"node_id": fmt.Sprintf("PR_node_%d", pr.Number),
		"user":    map[string]any{"login": pr.Author},
		"head":    map[string]any{"sha": pr.SHA, "ref": pr.Head, "repo": map[string]any{"full_name": f.repo}},
		"base":    map[string]any{"ref": pr.Base, "repo": map[string]any{"full_name": f.repo, "clone_url": f.cloneURL()}},
	}
}

func (f *fakeGitHub) serveCompare(w http.ResponseWriter, r *http.Request, basehead string) {
	base, head, ok := strings.Cut(basehead, "...")

	pr, found := f.prBySHA(head)
	// The base branch by name, or the merge base itself, as a get of a version naming one asks: from there the base side is empty.
	fromMergeBase := found && base == pr.mergeBase()
	if !ok || !found || (pr.Base != base && !fromMergeBase) {
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return
	}

	f.compares = append(f.compares, basehead)

	if r.Header.Get("Accept") == "application/vnd.github.diff" {
		_, _ = io.WriteString(w, pr.Diff)

		return
	}

	behind := pr.BehindBy
	if fromMergeBase {
		behind = 0
	}

	respondJSON(w, http.StatusOK, map[string]any{"merge_base_commit": map[string]any{"sha": pr.mergeBase()}, "ahead_by": pr.AheadBy, "behind_by": behind})
}

// serveTarball builds the archive GitHub would: every path under one
// top-level directory named for the repository and commit, and a pax global
// header carrying the commit, which an unpacker has to skip.
func (f *fakeGitHub) serveTarball(w http.ResponseWriter, sha string) {
	pr, ok := f.prBySHA(sha)
	if !ok {
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return
	}

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	prefix := strings.ReplaceAll(f.repo, "/", "-") + "-" + sha[:7] + "/"

	must := func(err error) {
		if err != nil {
			f.t.Errorf("building tarball: %v", err)
		}
	}

	must(tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": sha}}))
	must(tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: prefix, Mode: 0o755}))

	for _, file := range pr.Files {
		if file.Link != "" {
			must(tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: prefix + file.Path, Linkname: file.Link, Mode: 0o777}))

			continue
		}

		mode := int64(0o644)
		if file.Exec {
			mode = 0o755
		}

		must(tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: prefix + file.Path, Mode: mode, Size: int64(len(file.Body))}))
		_, err := io.WriteString(tw, file.Body)
		must(err)
	}

	must(tw.Close())
	must(gz.Close())

	w.Header().Set("Content-Type", "application/x-gzip")
	_, _ = w.Write(buf.Bytes())
}

// serveCommentList answers the repo-wide comment listings: sorted by update
// time when asked, trimmed by since:, paged, and carrying an ETag so a
// conditional request for an unchanged page is a 304.
func (f *fakeGitHub) serveCommentList(w http.ResponseWriter, r *http.Request, kinds ...string) {
	query := r.URL.Query()

	var since time.Time

	if raw := query.Get("since"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "since: " + err.Error()})

			return
		}

		since = parsed
	}

	if query.Get("sort") != "updated" {
		f.t.Errorf("a comment listing was asked for without sort=updated: %s", r.URL.RawQuery)
	}

	picked := f.listed(kinds, since, query.Get("direction") == "desc")

	perPage := max(atoi(query.Get("per_page")), 1)
	page := max(atoi(query.Get("page")), 1)
	start := min((page-1)*perPage, len(picked))
	end := min(start+perPage, len(picked))

	body := make([]map[string]any, 0, end-start)
	for _, comment := range picked[start:end] {
		body = append(body, f.commentJSON(comment))
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		respondJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error()})

		return
	}

	etag := fmt.Sprintf(`"%x"`, len(encoded)*31+int(hashBytes(encoded)))

	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)

		return
	}

	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encoded)
}

// serveCommentsOn is one pull request's or issue's comments of these kinds in GitHub's order for them: by id, which is creation order, newest last unless direction=desc asks otherwise. Paged like the repo-wide listings.
func (f *fakeGitHub) serveCommentsOn(w http.ResponseWriter, r *http.Request, number int, kinds ...string) {
	var picked []fakeComment

	for _, comment := range f.comments {
		if slices.Contains(kinds, comment.Kind) && comment.Number == number {
			picked = append(picked, comment)
		}
	}

	sort.SliceStable(picked, func(i, j int) bool { return picked[i].ID < picked[j].ID })

	query := r.URL.Query()
	if query.Get("direction") == "desc" {
		slices.Reverse(picked)
	}

	perPage := max(atoi(query.Get("per_page")), 1)
	page := max(atoi(query.Get("page")), 1)
	start := min((page-1)*perPage, len(picked))
	end := min(start+perPage, len(picked))

	body := make([]map[string]any, 0, end-start)
	for _, comment := range picked[start:end] {
		body = append(body, f.commentJSON(comment))
	}

	respondJSON(w, http.StatusOK, body)
}

// listed is the comments of these kinds written at or after since, in update order.
func (f *fakeGitHub) listed(kinds []string, since time.Time, newestFirst bool) []fakeComment {
	var picked []fakeComment

	for _, comment := range f.comments {
		if slices.Contains(kinds, comment.Kind) && !comment.Updated.Before(since) {
			picked = append(picked, comment)
		}
	}

	sort.SliceStable(picked, func(i, j int) bool {
		if newestFirst {
			return picked[i].Updated.After(picked[j].Updated)
		}

		return picked[i].Updated.Before(picked[j].Updated)
	})

	return picked
}

func hashBytes(b []byte) uint32 {
	var h uint32 = 2166136261
	for _, c := range b {
		h = (h ^ uint32(c)) * 16777619
	}

	return h
}

func (f *fakeGitHub) serveComment(w http.ResponseWriter, id int64, kinds ...string) {
	for _, comment := range f.comments {
		if comment.ID == id && slices.Contains(kinds, comment.Kind) {
			respondJSON(w, http.StatusOK, f.commentJSON(comment))

			return
		}
	}

	respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
}

func (f *fakeGitHub) commentJSON(comment fakeComment) map[string]any {
	out := map[string]any{
		"id":         comment.ID,
		"body":       comment.Body,
		"user":       map[string]any{"login": comment.Author},
		"updated_at": comment.Updated.UTC().Format(time.RFC3339),
		// No test edits a comment's creation, so it is the moment the test declared.
		"created_at": comment.Updated.UTC().Format(time.RFC3339),
		"reactions":  f.rollup(comment),
	}

	if comment.Association != "" {
		out["author_association"] = comment.Association
	}

	switch comment.Kind {
	case "review":
		out["html_url"] = f.html("pull", comment.Number) + "#discussion_r" + strconv.FormatInt(comment.ID, 10)
		out["pull_request_url"] = fmt.Sprintf("%s/repos/%s/pulls/%d", f.server.URL, f.repo, comment.Number)
		out["path"] = "main.go"

		if comment.InReplyTo != 0 {
			out["in_reply_to_id"] = comment.InReplyTo
		}
	case "conversation":
		out["html_url"] = f.html("pull", comment.Number) + "#issuecomment-" + strconv.FormatInt(comment.ID, 10)
		out["issue_url"] = fmt.Sprintf("%s/repos/%s/issues/%d", f.server.URL, f.repo, comment.Number)
	default:
		out["html_url"] = f.html("issues", comment.Number) + "#issuecomment-" + strconv.FormatInt(comment.ID, 10)
		out["issue_url"] = fmt.Sprintf("%s/repos/%s/issues/%d", f.server.URL, f.repo, comment.Number)
	}

	return out
}

// rollup is the reaction summary GitHub writes into every comment it lists:
// a count per content, and no word on whose they are.
func (f *fakeGitHub) rollup(comment fakeComment) map[string]any {
	out := map[string]any{"total_count": len(comment.Reactions)}
	for _, content := range fakeReactionContents {
		out[content] = 0
	}

	for _, reaction := range comment.Reactions {
		out[reaction.Content] = out[reaction.Content].(int) + 1 //nolint:forcetypeassert // every content was set to an int above
	}

	return out
}

// reactable is the comment id names, when it is one of kinds: an issue
// comment's id means nothing on the review comment route, and the other way.
func (f *fakeGitHub) reactable(w http.ResponseWriter, id int64, kinds []string) *fakeComment {
	comment := f.comment(id)
	if comment == nil || !slices.Contains(kinds, comment.Kind) {
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return nil
	}

	return comment
}

func (f *fakeGitHub) listReactions(w http.ResponseWriter, r *http.Request, id int64, kinds []string) {
	comment := f.reactable(w, id, kinds)
	if comment == nil {
		return
	}

	f.reactionLists = append(f.reactionLists, id)

	content := r.URL.Query().Get("content")
	out := []map[string]any{}

	for _, reaction := range comment.Reactions {
		if content == "" || reaction.Content == content {
			out = append(out, map[string]any{"id": reaction.ID, "content": reaction.Content, "user": map[string]any{"login": reaction.User}})
		}
	}

	perPage := max(atoi(r.URL.Query().Get("per_page")), 1)
	page := max(atoi(r.URL.Query().Get("page")), 1)
	start := min((page-1)*perPage, len(out))

	respondJSON(w, http.StatusOK, out[start:min(start+perPage, len(out))])
}

// createReaction answers as GitHub does: 201 for a new reaction, 200 with
// the existing one when this user already left that content.
func (f *fakeGitHub) createReaction(w http.ResponseWriter, r *http.Request, id int64, kinds []string) {
	comment := f.reactable(w, id, kinds)
	if comment == nil {
		return
	}

	if f.refuseReactions {
		respondJSON(w, http.StatusForbidden, map[string]any{"message": "Resource not accessible by personal access token"})

		return
	}

	var body struct {
		Content string `json:"content"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil || !slices.Contains(fakeReactionContents, body.Content) {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed", "errors": []map[string]any{{"code": "invalid", "field": "content"}}})

		return
	}

	for _, reaction := range comment.Reactions {
		if reaction.User == f.login && reaction.Content == body.Content {
			respondJSON(w, http.StatusOK, map[string]any{"id": reaction.ID, "content": reaction.Content})

			return
		}
	}

	f.nextID++
	comment.Reactions = append(comment.Reactions, fakeReaction{ID: f.nextID, User: f.login, Content: body.Content})

	respondJSON(w, http.StatusCreated, map[string]any{"id": f.nextID, "content": body.Content})
}

// deleteReaction removes one of the token user's own reactions. Being asked
// to delete anybody else's is a test failure, not just a refusal: the type
// must never try.
func (f *fakeGitHub) deleteReaction(w http.ResponseWriter, id, reactionID int64, kinds []string) {
	comment := f.reactable(w, id, kinds)
	if comment == nil {
		return
	}

	for i, reaction := range comment.Reactions {
		if reaction.ID != reactionID {
			continue
		}

		if reaction.User != f.login {
			f.t.Errorf("asked to delete %s's %s reaction on comment %d", reaction.User, reaction.Content, id)
			respondJSON(w, http.StatusForbidden, map[string]any{"message": "Must have admin rights to Repository."})

			return
		}

		comment.Reactions = slices.Delete(comment.Reactions, i, i+1)
		w.WriteHeader(http.StatusNoContent)

		return
	}

	respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
}

func (f *fakeGitHub) postComment(w http.ResponseWriter, r *http.Request, number int) {
	var body struct {
		Body string `json:"body"`
	}

	if _, ok := f.labels(number); !ok {
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil || body.Body == "" {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed"})

		return
	}

	f.nextID++
	f.posted = append(f.posted, postedComment{Number: number, Body: body.Body})

	respondJSON(w, http.StatusCreated, map[string]any{"id": f.nextID, "html_url": f.html("pull", number) + "#issuecomment-" + strconv.FormatInt(f.nextID, 10)})
}

// lastNumber is the highest number any pull request, issue or comment holds: GitHub numbers them from one sequence.
func (f *fakeGitHub) lastNumber() int {
	number := 0
	for _, pr := range f.prs {
		number = max(number, pr.Number)
	}

	for _, comment := range f.comments {
		number = max(number, comment.Number)
	}

	for _, filed := range f.issues {
		number = max(number, filed.Number)
	}

	return number
}

// createIssue numbers past every pull request and issue the fake knows, since GitHub numbers both from one sequence.
func (f *fakeGitHub) createIssue(w http.ResponseWriter, r *http.Request) {
	var issue struct {
		Title     string   `json:"title"`
		Body      string   `json:"body"`
		Labels    []string `json:"labels"`
		Assignees []string `json:"assignees"`
	}

	err := json.NewDecoder(r.Body).Decode(&issue)
	if err != nil || issue.Title == "" {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed", "errors": []map[string]any{{"code": "missing_field", "field": "title"}}})

		return
	}

	number := f.lastNumber()

	number++
	f.nextID++
	f.issues = append(f.issues, fakeIssue{Number: number, Title: issue.Title, Body: issue.Body, Author: f.login, Assignees: issue.Assignees, Opened: true})
	f.setLabels(number, issue.Labels)

	respondJSON(w, http.StatusCreated, map[string]any{"id": f.nextID, "number": number, "html_url": f.html("issues", number)})
}

// replyInThread answers as GitHub's reference says the route does: the id
// must be an inline comment on that pull request, and the thread's first one
// — "replies to replies are not supported" — so a put that hands it a reply
// is refused here rather than passing against a fake kinder than GitHub.
func (f *fakeGitHub) replyInThread(w http.ResponseWriter, r *http.Request, number int, id int64) {
	top := f.comment(id)
	if top == nil || top.Kind != "review" || top.Number != number {
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return
	}

	if top.InReplyTo != 0 {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed", "errors": []map[string]any{{"code": "invalid", "field": "in_reply_to"}}})

		return
	}

	if f.refuseReplies {
		respondJSON(w, http.StatusForbidden, map[string]any{"message": "Resource not accessible by personal access token"})

		return
	}

	var body struct {
		Body string `json:"body"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil || body.Body == "" {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed"})

		return
	}

	f.nextID++
	f.comments = append(f.comments, fakeComment{ID: f.nextID, Number: number, Kind: "review", Author: f.login, Body: body.Body, Updated: time.Now().UTC(), InReplyTo: id})

	respondJSON(w, http.StatusCreated, map[string]any{"id": f.nextID, "in_reply_to_id": id, "html_url": f.html("pull", number)})
}

// listReviews pages oldest first, the one order GitHub lists reviews in,
// and as GitHub does, lists a draft only to the user who wrote it.
func (f *fakeGitHub) listReviews(w http.ResponseWriter, r *http.Request, number int) {
	reviews := slices.DeleteFunc(slices.Clone(f.reviews[number]), func(review fakeReview) bool {
		return review.State == "PENDING" && review.User != f.login
	})
	perPage := max(atoi(r.URL.Query().Get("per_page")), 1)
	start := min((max(atoi(r.URL.Query().Get("page")), 1)-1)*perPage, len(reviews))
	end := min(start+perPage, len(reviews))

	out := make([]map[string]any, 0, end-start)
	for _, review := range reviews[start:end] {
		out = append(out, map[string]any{"id": review.ID, "state": review.State, "body": review.Body, "user": map[string]any{"login": review.User}})
	}

	respondJSON(w, http.StatusOK, out)
}

// reviewStates is what GitHub files a review under, by the event it was posted with; no event is a draft.
var reviewStates = map[string]string{"": "PENDING", "COMMENT": "COMMENTED", "APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED"} //nolint:gochecknoglobals // read-only table

func (f *fakeGitHub) createReview(w http.ResponseWriter, r *http.Request, number int) {
	var body struct {
		Body     string              `json:"body"`
		Event    string              `json:"event"`
		CommitID string              `json:"commit_id"`
		Comments []fakeReviewComment `json:"comments"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": err.Error()})

		return
	}

	state, known := reviewStates[body.Event]
	if !known {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "unknown event " + body.Event})

		return
	}

	// Any event, as GitHub refuses it: a user with a draft on the pull request can post no other review until it is submitted or deleted.
	if f.hasOwnDraft(number) {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "User can only have one pending review per pull request"})

		return
	}

	f.nextID++
	f.reviews[number] = append(f.reviews[number], fakeReview{ID: f.nextID, User: f.login, State: state, Body: body.Body, CommitID: body.CommitID, Comments: body.Comments})

	respondJSON(w, http.StatusOK, map[string]any{"id": f.nextID, "state": state})
}

func (f *fakeGitHub) hasOwnDraft(number int) bool {
	for _, review := range f.reviews[number] {
		if review.State == "PENDING" && review.User == f.login {
			return true
		}
	}

	return false
}

func (f *fakeGitHub) deleteReview(w http.ResponseWriter, number int, id int64) {
	kept := f.reviews[number][:0]

	for _, review := range f.reviews[number] {
		if review.ID == id {
			if review.State != "PENDING" {
				respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Can not delete a non-pending review"})

				return
			}

			continue
		}

		kept = append(kept, review)
	}

	f.reviews[number] = kept

	respondJSON(w, http.StatusOK, map[string]any{"id": id})
}

// addIssue files an issue; the labels it is filed with each get a LabeledEvent, as a person putting them on would leave.
func (f *fakeGitHub) addIssue(issue fakeIssue) {
	f.mu.Lock()
	defer f.mu.Unlock()

	labels := issue.Labels
	issue.Labels = nil
	f.issues = append(f.issues, issue)
	f.setLabels(issue.Number, labels)
}

func (f *fakeGitHub) addLabeledIssue(number int, labels ...string) {
	f.addIssue(fakeIssue{Number: number, Title: fmt.Sprintf("issue %d", number), Author: "alice", Labels: labels})
}

// relabel takes label off an issue and puts it back, as a person asking for the work again does by hand.
func (f *fakeGitHub) relabel(number int, label string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	labels, _ := f.labels(number)
	labels = slices.DeleteFunc(labels, func(have string) bool { return strings.EqualFold(have, label) })
	f.setLabels(number, labels)
	f.setLabels(number, append(slices.Clone(labels), label))
}

func (f *fakeGitHub) issue(number int) *fakeIssue {
	for i := range f.issues {
		if f.issues[i].Number == number {
			return &f.issues[i]
		}
	}

	return nil
}

// serveIssue answers as GitHub's issues route does, which also answers for a pull request, marking it as one.
func (f *fakeGitHub) serveIssue(w http.ResponseWriter, number int) {
	if pr, ok := f.pr(number); ok {
		respondJSON(w, http.StatusOK, map[string]any{
			"number": pr.Number, "title": pr.Title, "html_url": f.html("pull", pr.Number), "state": "open",
			"user": map[string]any{"login": pr.Author}, "labels": labelList(pr.Labels), "pull_request": map[string]any{"html_url": f.html("pull", pr.Number)},
		})

		return
	}

	issue := f.issue(number)
	if issue == nil {
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return
	}

	state := "open"
	if issue.Closed {
		state = "closed"
	}

	var body any
	if issue.Body != "" {
		body = issue.Body
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"number": issue.Number, "title": issue.Title, "body": body, "html_url": f.html("issues", issue.Number), "state": state,
		"user": map[string]any{"login": issue.Author}, "labels": labelList(issue.Labels),
	})
}

// labelsOn is an issue's or a pull request's labels, in the order they were put on.
func (f *fakeGitHub) labelsOn(number int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	labels, _ := f.labels(number)

	return labels
}

// labels is the label set of the issue or pull request number names, since GitHub files a pull request's labels as its issue's.
func (f *fakeGitHub) labels(number int) ([]string, bool) {
	if pr, ok := f.pr(number); ok {
		return slices.Clone(pr.Labels), true
	}

	if issue := f.issue(number); issue != nil {
		return slices.Clone(issue.Labels), true
	}

	return nil, false
}

// setLabels replaces the labels on number; on an issue each one newly on gets a LabeledEvent a tick after the last, and one already on gets none, as GitHub records only a change.
func (f *fakeGitHub) setLabels(number int, labels []string) {
	for i := range f.prs {
		if f.prs[i].Number == number {
			f.prs[i].Labels = labels

			return
		}
	}

	issue := f.issue(number)
	if issue == nil {
		return
	}

	for _, label := range labels {
		if !slices.ContainsFunc(issue.Labels, func(have string) bool { return strings.EqualFold(have, label) }) {
			f.clock = f.clock.Add(time.Minute)
			issue.Labeled = append(issue.Labeled, fakeLabeled{Label: label, At: f.clock})
		}
	}

	issue.Labels = labels
}

func labelList(labels []string) []map[string]any {
	out := make([]map[string]any, 0, len(labels))
	for _, label := range labels {
		out = append(out, map[string]any{"name": label})
	}

	return out
}

// addLabels answers as GitHub does: 200 with every label now on the issue, the new ones added to the old, a name it already carries (in any case) not added twice, and a label the repository has never had created on the way.
func (f *fakeGitHub) addLabels(w http.ResponseWriter, r *http.Request, number int) {
	labels, ok := f.labels(number)
	if !ok {
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return
	}

	var body struct {
		Labels []string `json:"labels"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil || len(body.Labels) == 0 {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed"})

		return
	}

	updated := labels

	for _, label := range body.Labels {
		if !slices.ContainsFunc(updated, func(have string) bool { return strings.EqualFold(have, label) }) {
			updated = append(updated, label)
		}
	}

	f.setLabels(number, updated)
	respondJSON(w, http.StatusOK, labelList(updated))
}

// removeLabel answers as GitHub does: 200 with the labels left, and 404 both for an issue that is not there and for a label that is not on it, told apart only by the message.
func (f *fakeGitHub) removeLabel(w http.ResponseWriter, number int, name string) {
	labels, ok := f.labels(number)
	if !ok {
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return
	}

	if f.refuseLabelRemoval {
		respondJSON(w, http.StatusForbidden, map[string]any{"message": "Resource not accessible by personal access token"})

		return
	}

	at := slices.IndexFunc(labels, func(have string) bool { return strings.EqualFold(have, name) })
	if at < 0 {
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Label does not exist"})

		return
	}

	left := slices.Delete(labels, at, at+1)
	f.setLabels(number, left)
	respondJSON(w, http.StatusOK, labelList(left))
}

func respondJSON(w http.ResponseWriter, status int, body any) {
	encoded, err := json.Marshal(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)

	return n
}

// pushBranch makes head a branch of the repository at sha, as the git put that ran before a github-pr put would have.
func (f *fakeGitHub) pushBranch(head, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.branches[head] = sha
}

// movePush moves a pushed branch to sha, and a pull request from it with it, as GitHub does.
func (f *fakeGitHub) movePush(head, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.branches[head] = sha

	for i := range f.prs {
		if f.prs[i].Head == head {
			f.prs[i].SHA = sha
		}
	}
}

// openedPRs are the pull requests a put opened, in order.
func (f *fakeGitHub) openedPRs() []fakePR {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.DeleteFunc(slices.Clone(f.prs), func(pr fakePR) bool { return !pr.Opened })
}

func (f *fakeGitHub) prNamed(number int) fakePR {
	f.mu.Lock()
	defer f.mu.Unlock()

	pr, _ := f.pr(number)

	return pr
}

func (f *fakeGitHub) patchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.patched
}

// listPulls answers as GitHub's list does: open pull requests, narrowed by head=owner:branch, which is how a branch is looked up.
func (f *fakeGitHub) listPulls(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	head := query.Get("head")
	listed := []map[string]any{}

	for _, pr := range f.prs {
		if query.Get("state") != "open" || pr.Closed {
			continue
		}

		if head != "" && head != strings.Split(f.repo, "/")[0]+":"+pr.Head {
			continue
		}

		listed = append(listed, f.pullJSON(pr))
	}

	respondJSON(w, http.StatusOK, listed)
}

func (f *fakeGitHub) createPull(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Body  string `json:"body"`
		Draft bool   `json:"draft"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil || body.Title == "" || body.Base == "" {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed", "errors": []map[string]any{{"code": "missing_field", "field": "title or base"}}})

		return
	}

	sha, pushed := f.branches[body.Head]
	if !pushed {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed", "errors": []map[string]any{{"code": "invalid", "field": "head"}}})

		return
	}

	pr := fakePR{Number: f.lastNumber() + 1, SHA: sha, Title: body.Title, Body: body.Body, Author: f.login, Base: body.Base, Head: body.Head, Draft: body.Draft, Opened: true}
	f.prs = append(f.prs, pr)
	respondJSON(w, http.StatusCreated, f.pullJSON(pr))
}

func (f *fakeGitHub) patchPull(w http.ResponseWriter, r *http.Request, number int) {
	var body struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]any{"message": err.Error()})

		return
	}

	f.patched++

	for i := range f.prs {
		if f.prs[i].Number != number {
			continue
		}

		if body.Title != nil {
			f.prs[i].Title = *body.Title
		}

		if body.Body != nil {
			f.prs[i].Body = *body.Body
		}

		respondJSON(w, http.StatusOK, f.pullJSON(f.prs[i]))

		return
	}

	respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
}

// addAssignees assigns as GitHub does: someone already on it stays once, and a login in unassignable is left off with no error, the answer's assignees being the only sign.
func (f *fakeGitHub) addAssignees(w http.ResponseWriter, r *http.Request, number int) {
	f.editAssignees(w, r, number, http.StatusCreated, func(on []string, logins []string) []string {
		for _, login := range logins {
			if !slices.Contains(f.unassignable, login) && !slices.ContainsFunc(on, func(have string) bool { return strings.EqualFold(have, login) }) {
				on = append(on, login)
			}
		}

		return on
	})
}

// removeAssignees takes logins off; one not on it is no error, as GitHub answers.
func (f *fakeGitHub) removeAssignees(w http.ResponseWriter, r *http.Request, number int) {
	f.editAssignees(w, r, number, http.StatusOK, func(on []string, logins []string) []string {
		return slices.DeleteFunc(on, func(have string) bool {
			return slices.ContainsFunc(logins, func(login string) bool { return strings.EqualFold(have, login) })
		})
	})
}

func (f *fakeGitHub) editAssignees(w http.ResponseWriter, r *http.Request, number, status int, edit func(on, logins []string) []string) {
	var body struct {
		Assignees []string `json:"assignees"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]any{"message": err.Error()})

		return
	}

	var on *[]string

	for i := range f.prs {
		if f.prs[i].Number == number {
			on = &f.prs[i].Assignees
		}
	}

	if issue := f.issue(number); on == nil && issue != nil {
		on = &issue.Assignees
	}

	if on == nil {
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return
	}

	*on = edit(*on, body.Assignees)

	assignees := make([]map[string]any, 0, len(*on))
	for _, login := range *on {
		assignees = append(assignees, map[string]any{"login": login})
	}

	respondJSON(w, status, map[string]any{"number": number, "assignees": assignees})
}

// assigneesOn is who an issue or pull request is assigned to, in the order they went on.
func (f *fakeGitHub) assigneesOn(number int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	if pr, ok := f.pr(number); ok {
		return slices.Clone(pr.Assignees)
	}

	if issue := f.issue(number); issue != nil {
		return slices.Clone(issue.Assignees)
	}

	return nil
}

// mergePull merges as GitHub's merge route does: only an open pull request, only at the head the request names, and 409 when the head moved.
func (f *fakeGitHub) mergePull(w http.ResponseWriter, r *http.Request, number int) {
	f.merges++

	var body struct {
		SHA         string `json:"sha"`
		MergeMethod string `json:"merge_method"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]any{"message": err.Error()})

		return
	}

	i := slices.IndexFunc(f.prs, func(pr fakePR) bool { return pr.Number == number })

	switch {
	case i < 0:
		respondJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	case f.prs[i].Closed:
		respondJSON(w, http.StatusMethodNotAllowed, map[string]any{"message": "Pull Request is not mergeable"})
	case f.refuseMerge != "":
		respondJSON(w, http.StatusMethodNotAllowed, map[string]any{"message": f.refuseMerge})
	case body.SHA != "" && body.SHA != f.prs[i].SHA:
		respondJSON(w, http.StatusConflict, map[string]any{"message": "Head branch was modified. Review and try the merge again."})
	default:
		f.prs[i].Closed = true
		f.prs[i].MergeMethod = body.MergeMethod
		f.prs[i].MergeSHA = fmt.Sprintf("%040x", 0xfeed0000+number)
		respondJSON(w, http.StatusOK, map[string]any{"sha": f.prs[i].MergeSHA, "merged": true, "message": "Pull Request successfully merged"})
	}
}

// serveGraphQL is the search github-prs sends, or the one mutation a github-pr put sends.
func (f *fakeGitHub) serveGraphQL(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]any{"message": err.Error()})

		return
	}

	r.Body = io.NopCloser(bytes.NewReader(raw))

	var request struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}

	_ = json.Unmarshal(raw, &request)

	if !strings.Contains(request.Query, "markPullRequestReadyForReview") {
		f.serveSearch(w, r)

		return
	}

	id, _ := request.Variables["id"].(string)

	for i := range f.prs {
		if id == fmt.Sprintf("PR_node_%d", f.prs[i].Number) {
			f.prs[i].Draft = false
			respondJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"markPullRequestReadyForReview": map[string]any{"pullRequest": map[string]any{"number": f.prs[i].Number, "isDraft": false}}}})

			return
		}
	}

	respondJSON(w, http.StatusOK, map[string]any{"errors": []map[string]any{{"message": "Could not resolve to a node with the global id of '" + id + "'"}}})
}
