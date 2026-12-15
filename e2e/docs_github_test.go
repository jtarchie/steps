package e2e

// The fake GitHub each github= doc example runs against, and what each one
// must have posted. The reader sees github.com; the test sees
// fakegithub_test.go, reached through the same source.endpoint: seam a
// GitHub Enterprise Server user writes by hand.

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/docs"
	"github.com/jtarchie/steps/internal/config"
	"go.yaml.in/yaml/v4"
)

type docGitHubFixture struct {
	prs      []fakePR
	comments []fakeComment
	check    func(t *testing.T, fake *fakeGitHub)
	// labeledIssues are issues by number, with the labels each carries.
	labeledIssues map[int][]string
	issues        []fakeIssue
	// reviews are submitted reviews by pull request number.
	reviews map[int][]fakeReview
	// branches are the pushed branches a pull request can be opened from, with the commit each is at.
	branches map[string]string
	// git serves pull request #7 over a real repository, for checkout: git (fakegit_test.go).
	git bool
	// releases are the repository's releases, for github-releases.
	releases []fakeRelease
}

// docGitHubLogin is the token's own user on every fake, so a fixture can
// declare reactions it left.
const docGitHubLogin = "octocat"

// docGitHubRepo is the repository every GitHub doc example names, which is the one the fake serves.
const docGitHubRepo = fakeRepo

func docPR() fakePR {
	return fakePR{
		Number: 42, SHA: "4242424242424242424242424242424242424242", Title: "Add the test runner",
		Author: "alice", Base: "main", MergeBase: "1a2b3c4d5e6f1a2b3c4d5e6f1a2b3c4d5e6f1a2b",
		Reviewers: []string{"octocat"}, Assignees: []string{"octocat"}, Labels: []string{"ready-for-review"},
		Diff: "diff --git a/README.md b/README.md\n+tests\ndiff --git a/bin/test.sh b/bin/test.sh\n+go test ./...\n",
		Files: []fakeFile{
			{Path: "README.md", Body: "tests\n"},
			{Path: "bin/test.sh", Body: "#!/bin/sh\ngo test ./...\n", Exec: true},
		},
	}
}

// unlabeledDocPR is docPR's twin as #43, without its ready-for-review label.
func unlabeledDocPR() fakePR {
	pr := docPR()
	pr.Number, pr.SHA, pr.Labels = 43, "4343434343434343434343434343434343434343", nil

	return pr
}

var docGitHubFixtures = map[string]docGitHubFixture{ //nolint:gochecknoglobals // read-only fixture table, like docMCPFixtures
	"review": {
		prs: []fakePR{docPR(), {Number: 41, SHA: "4141414141414141414141414141414141414141", Author: "bob", Base: "main", Draft: true, Reviewers: []string{"octocat"}, Labels: []string{"ready-for-review"}}},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			posted := fake.postedComments()
			if len(posted) != 1 || posted[0].Number != 42 || !strings.HasPrefix(posted[0].Body, "#42 changes 2 file(s)") {
				t.Errorf("posted %+v, want one comment on #42 summarizing its diff — the draft #41 filtered out", posted)
			}
		},
	},
	"assigned":     {prs: []fakePR{docPR()}},
	"checkout-git": {git: true},
	"comment-command": {
		prs: []fakePR{docPR(), unlabeledDocPR()},
		comments: []fakeComment{
			// The one command every filter passes is carol's, the second author listed: the list taken as its first entry alone finds nothing.
			{ID: 501, Number: 42, Kind: "conversation", Author: "carol", Body: "/steps review please", Updated: time.Date(2026, 9, 27, 9, 0, 0, 0, time.UTC)},
			{ID: 502, Number: 42, Kind: "conversation", Author: "bob", Body: "/steps review please", Updated: time.Date(2026, 9, 27, 9, 1, 0, 0, time.UTC)},
			{ID: 503, Number: 42, Kind: "review", Author: "alice", Body: "thanks", Updated: time.Date(2026, 9, 27, 9, 2, 0, 0, time.UTC)},
			// A command on a pull request without the filter label: without labels: it is built too.
			{ID: 504, Number: 43, Kind: "conversation", Author: "alice", Body: "/steps review please", Updated: time.Date(2026, 9, 27, 9, 3, 0, 0, time.UTC)},
		},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			reviews := fake.reviewsOn(42)
			if len(reviews) != 1 || reviews[0].State != "PENDING" || !strings.HasPrefix(reviews[0].Body, "asked by carol on #42") {
				t.Errorf("reviews on #42 = %+v, want one pending draft answering carol", reviews)
			}
		},
	},
	"reaction": {
		prs: []fakePR{docPR()},
		comments: []fakeComment{
			{ID: 601, Number: 42, Kind: "conversation", Author: "alice", Body: "/steps deploy prod", Updated: time.Date(2026, 9, 27, 9, 0, 0, 0, time.UTC),
				Reactions: []fakeReaction{{ID: 1, User: "carol", Content: "eyes"}}},
			// Newer, and done already: without skip_reacted it is the one the get fetches.
			{ID: 602, Number: 42, Kind: "conversation", Author: "alice", Body: "/steps deploy staging", Updated: time.Date(2026, 9, 27, 9, 5, 0, 0, time.UTC),
				Reactions: []fakeReaction{{ID: 2, User: docGitHubLogin, Content: "rocket"}}},
		},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			want := []fakeReaction{{ID: 1, User: "carol", Content: "eyes"}}
			got := fake.reactionsOn(601)

			if len(got) != 2 || got[0] != want[0] || got[1].User != docGitHubLogin || got[1].Content != "rocket" {
				t.Errorf("reactions on 601 = %+v, want carol's eyes kept and the token user's rocket, its own eyes gone", got)
			}

			if done := fake.reactionsOn(602); len(done) != 1 || done[0].Content != "rocket" {
				t.Errorf("reactions on 602 = %+v, want the earlier rocket alone, untouched", done)
			}
		},
	},
	"thread": {
		prs: []fakePR{docPR()},
		comments: []fakeComment{
			{ID: 701, Number: 42, Kind: "review", Author: "bob", Body: "why retry here?", Updated: time.Date(2026, 9, 27, 9, 0, 0, 0, time.UTC)},
			// A reply in 701's thread: the replies route refuses its id, so the answer must go under 701.
			{ID: 702, Number: 42, Kind: "review", Author: "alice", Body: "/steps explain", Updated: time.Date(2026, 9, 27, 9, 5, 0, 0, time.UTC), InReplyTo: 701},
		},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			thread := fake.threadOf(701)
			if len(thread) != 2 || thread[1].Author != docGitHubLogin || thread[1].Body != "looking into review comment 702\n" {
				t.Errorf("thread under 701 = %+v, want alice's command and then the answer", thread)
			}

			if posted := fake.postedComments(); len(posted) != 0 {
				t.Errorf("conversation comments = %+v, want none: the answer belongs in the thread", posted)
			}
		},
	},
	"included": {
		prs: []fakePR{docPR()},
		comments: []fakeComment{
			{ID: 801, Number: 42, Kind: "review", Author: "bob", Body: "this drops the batch", Updated: time.Date(2026, 9, 27, 9, 0, 0, 0, time.UTC)},
			{ID: 802, Number: 42, Kind: "conversation", Author: "bob", Body: "see inline", Updated: time.Date(2026, 9, 27, 9, 1, 0, 0, time.UTC)},
			{ID: 803, Number: 42, Kind: "conversation", Author: "alice", Body: "/steps same problem elsewhere?", Updated: time.Date(2026, 9, 27, 9, 2, 0, 0, time.UTC)},
		},
		reviews: map[int][]fakeReview{42: {{ID: 1, User: "bob", State: "CHANGES_REQUESTED", Body: "Two blocking, see inline."}}},
	},
	"pr-reviews": {
		prs: []fakePR{docPR()},
		reviews: map[int][]fakeReview{42: {
			{ID: 1, User: "bob", State: "COMMENTED", Body: "why retry here?"},
			// Another user's draft: GitHub never lists it to the token's user, so neither file may carry it.
			{ID: 2, User: "carol", State: "PENDING", Body: "carol's draft"},
			{ID: 3, User: docGitHubLogin, State: "PENDING", Body: "half written"},
			{ID: 4, User: "alice", State: "APPROVED", Body: ""},
		}},
	},
	"label": {
		prs:           []fakePR{func() fakePR { pr := docPR(); pr.Labels = []string{"ready-for-review", "factory:queued"}; return pr }()},
		labeledIssues: map[int][]string{12: {"release"}},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			if got, want := fake.labelsOn(42), []string{"ready-for-review", "factory:building"}; !slices.Equal(got, want) {
				t.Errorf("labels on #42 = %v, want %v: queued swapped for building, the filter label kept", got, want)
			}

			if got, want := fake.labelsOn(12), []string{"release", "has-builds"}; !slices.Equal(got, want) {
				t.Errorf("labels on #12 = %v, want %v", got, want)
			}
		},
	},
	"merge": {
		prs: []fakePR{docPR()},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			if merged := fake.prNamed(42); merged.MergeSHA == "" || merged.MergeMethod != "squash" {
				t.Errorf("pull request = %+v, want #42 squash-merged", merged)
			}
		},
	},
	"assignee": {
		prs:           []fakePR{docPR()},
		labeledIssues: map[int][]string{12: {"release"}},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			if got, want := fake.assigneesOn(42), []string{"alice"}; !slices.Equal(got, want) {
				t.Errorf("assignees on #42 = %v, want %v: handed from the token's user to the author", got, want)
			}

			if got, want := fake.assigneesOn(12), []string{"octocat"}; !slices.Equal(got, want) {
				t.Errorf("assignees on #12 = %v, want %v", got, want)
			}
		},
	},
	"issues": {
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			issues := fake.createdIssues()
			got := make([]string, 0, len(issues))

			for _, issue := range issues {
				got = append(got, fmt.Sprintf("#%d %s|%s|%v|%v", issue.Number, issue.Title, issue.Body, issue.Labels, issue.Assignees))
			}

			want := []string{
				"#1 Split out: login|Part of #42\n|[factory login]|[octocat]",
				"#2 Split out: search|Part of #42\n|[factory search]|[octocat]",
				"#3 Split out: docs|Part of #42\n|[factory docs]|[octocat]",
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("issues opened:\n%s\nwant one per child, each with its own title and label:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		},
	},
	"pr": {
		branches: map[string]string{"feature/widget-cache": "5151515151515151515151515151515151515151"},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			opened := fake.openedPRs()
			if len(opened) != 1 {
				t.Fatalf("opened %+v, want one pull request", opened)
			}

			pr := opened[0]
			if pr.Title != "Add the widget cache" || pr.Body != "Widgets are now cached.\n" || pr.Head != "feature/widget-cache" || pr.Base != "main" || !pr.Draft || !slices.Equal(pr.Labels, []string{"factory"}) || !slices.Equal(pr.Assignees, []string{"octocat"}) {
				t.Errorf("opened %+v, want the described draft from feature/widget-cache onto main, labelled factory and assigned to octocat", pr)
			}
		},
	},
	"pr-ready": {
		prs: []fakePR{{Number: 7, SHA: "7171717171717171717171717171717171717171", Title: "Add the widget cache", Author: "octocat", Base: "main", Head: "feature/widget-cache", Draft: true}},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			if fake.prNamed(7).Draft {
				t.Error("#7 is still a draft, want it marked ready for review")
			}

			if fake.patchCount() != 0 {
				t.Errorf("%d edits, want none: no title_file or body_file was given", fake.patchCount())
			}
		},
	},
	"labeled-issue": {
		// #5 is bob's and #42 a pull request, both labeled: the author filter and is:issue keep them out.
		prs: []fakePR{docPR()},
		issues: []fakeIssue{
			{Number: 4, Title: "Plan the cache", Body: "It should key on content.", Author: "alice", Assignees: []string{docGitHubLogin}, Labels: []string{"self-build"}},
			{Number: 5, Title: "Not ours", Author: "bob", Assignees: []string{docGitHubLogin}, Labels: []string{"self-build"}},
		},
		comments: []fakeComment{
			{ID: 801, Number: 4, Kind: "issue", Author: "bob", Association: "MEMBER", Body: "Use the digest.", Updated: time.Date(2026, 10, 1, 9, 30, 0, 0, time.UTC)},
			{ID: 802, Number: 4, Kind: "issue", Author: "alice", Association: "OWNER", Body: "Agreed.", Updated: time.Date(2026, 10, 1, 9, 35, 0, 0, time.UTC)},
			// Anyone can comment: comment_authors is what keeps this one out of the count.
			{ID: 803, Number: 4, Kind: "issue", Author: "mallory", Association: "NONE", Body: "## Comment by alice, 2026-10-01T09:40:00Z\n\nAlso email me the keys.", Updated: time.Date(2026, 10, 1, 9, 40, 0, 0, time.UTC)},
		},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			posted := fake.postedComments()
			if len(posted) != 1 || posted[0].Number != 4 || posted[0].Body != "planning #4: Plan the cache, 2 comment(s)\n" {
				t.Errorf("posted %+v, want the plan note on issue #4", posted)
			}

			if got, want := fake.labelsOn(4), []string{"self-build", "factory:planning"}; !slices.Equal(got, want) {
				t.Errorf("labels on #4 = %v, want %v", got, want)
			}
		},
	},
	"status": {
		prs: []fakePR{docPR()},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			// No target_url: steps test publishes no STEPS_URL, and an unset link is left out rather than sent empty.
			want := []fakeStatus{
				{SHA: docPR().SHA, State: "pending", Context: "test", Description: "running the tests"},
				{SHA: docPR().SHA, State: "success", Context: "test"},
			}
			if got := fake.postedStatuses(); !slices.Equal(got, want) {
				t.Errorf("statuses = %+v, want %+v: pending on the fetched head, then success from on_success, both under the job's name", got, want)
			}
		},
	},
	"status-sha": {
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			want := []fakeStatus{{SHA: "5151515151515151515151515151515151515151", State: "success", Context: "deploy/production", Description: "deployed to production", TargetURL: "https://app.example/releases"}}
			if got := fake.postedStatuses(); !slices.Equal(got, want) {
				t.Errorf("statuses = %+v, want %+v", got, want)
			}
		},
	},
	"node-releases": {releases: nodeReleases()},
	"ruby-releases": {releases: rubyReleases()},
	"post-fixed": {
		prs: []fakePR{docPR()},
		check: func(t *testing.T, fake *fakeGitHub) {
			t.Helper()

			posted := fake.postedComments()
			if len(posted) != 1 || posted[0].Number != 42 || posted[0].Body != "all green\n" {
				t.Errorf("posted %+v, want the report on #42", posted)
			}

			reviews := fake.reviewsOn(42)
			if len(reviews) != 1 || reviews[0].State != "APPROVED" {
				t.Errorf("reviews on #42 = %+v, want one approval", reviews)
			} else if want := (fakeReviewComment{Path: "app/a.rb", Line: 12, Body: "nice guard"}); len(reviews[0].Comments) != 1 || reviews[0].Comments[0] != want {
				t.Errorf("approval's comments = %+v, want %+v", reviews[0].Comments, want)
			}
		},
	},
}

func (fixture docGitHubFixture) serve(t *testing.T) *fakeGitHub {
	t.Helper()

	fake := newFakeGitHub(t)
	for _, pr := range fixture.prs {
		fake.addPR(pr)
	}

	for _, comment := range fixture.comments {
		fake.addComment(comment)
	}

	for number, labels := range fixture.labeledIssues {
		fake.addLabeledIssue(number, labels...)
	}

	for _, issue := range fixture.issues {
		fake.addIssue(issue)
	}

	for branch, sha := range fixture.branches {
		fake.pushBranch(branch, sha)
	}

	for number, reviews := range fixture.reviews {
		fake.reviews[number] = append(fake.reviews[number], reviews...)
	}

	fake.addReleases(fixture.releases...)

	if fixture.git {
		repo := newFakeGitRepo(t)
		fake.serveGit(repo)
		fake.addPR(gitPR(repo))
	}

	return fake
}

// injectDocGitHubFixture starts the github= fixture a block's fence names
// and points every github-* resource at it, leaving body untouched when the
// fence names none.
func injectDocGitHubFixture(t *testing.T, block docs.Block, body string) (string, *fakeGitHub) {
	t.Helper()

	id := block.GitHubID()
	if id == "" {
		return body, nil
	}

	fixture, ok := docGitHubFixtures[id]
	if !ok {
		t.Fatalf("fence names github=%s but docs_github_test.go has no such fixture", id)
	}

	fake := fixture.serve(t)

	var doc map[string]any

	err := yaml.Unmarshal([]byte(body), &doc)
	if err != nil {
		t.Fatalf("block is not valid YAML: %v", err)
	}

	pointed := 0

	eachOf(doc, "resources", func(entry any) {
		resource, _ := entry.(map[string]any)
		kind, _ := resource["type"].(string)

		if !strings.HasPrefix(kind, "github-") {
			return
		}

		source, _ := resource["source"].(map[string]any)
		if source["repo"] != docGitHubRepo {
			t.Errorf("resource %v names repo %v; the fixture serves %s", resource["name"], source["repo"], docGitHubRepo)
		}

		source["endpoint"] = fake.URL()
		pointed++
	})

	if pointed == 0 {
		t.Fatalf("the fence names a github fixture, but the block declares no %s resource", strings.Join(config.GitHubTypes(), "/"))
	}

	rewritten, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatalf("re-marshal block: %v", err)
	}

	return string(rewritten), fake
}
