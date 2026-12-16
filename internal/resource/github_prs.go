package resource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
)

// The one query github-prs sends. A search rather than the pulls listing,
// because the listing filters on nothing a pipeline asks about — author,
// assignee, requested reviewer and label are all search qualifiers only —
// and GraphQL rather than REST search because REST answers with issues,
// which carry no head commit, and the version needs one.
const githubPRSearch = `query($q: String!, $after: String) {
  search(query: $q, type: ISSUE, first: 100, after: $after) {
    pageInfo { hasNextPage endCursor }
    nodes { ... on PullRequest { number headRefOid baseRefName baseRef { target { oid } } } }
  }
}`

// githubPRsQuery is the search string for a source: every filter a qualifier, each value already held by ParseGitHubPRsSource to a shape that stays one qualifier.
func githubPRsQuery(source config.GitHubPRsSource) string {
	qualifiers := map[string]string{"author": source.Author, "assignee": source.Assignee, "review-requested": source.ReviewRequested, "base": source.Base}
	if source.Draft != nil {
		qualifiers["draft"] = strconv.FormatBool(*source.Draft)
	}

	return githubSearchQuery("repo:"+source.Repo+" is:pr is:open", qualifiers, source.Labels)
}

// githubSearchQuery is head, then each set qualifier and a quoted label: for each label.
func githubSearchQuery(head string, qualifiers map[string]string, labels []string) string {
	var parts []string

	for qualifier, value := range qualifiers {
		if value != "" {
			parts = append(parts, qualifier+":"+value)
		}
	}

	for _, label := range labels {
		parts = append(parts, `label:"`+label+`"`)
	}

	// The map above iterates in no order; a stable query keeps the fixture tests and GitHub's own caching honest.
	sort.Strings(parts)

	return strings.Join(append([]string{head}, parts...), " ")
}

func githubPRsCheck(ctx context.Context, raw map[string]any) ([]map[string]any, error) {
	source, err := config.ParseGitHubPRsSource(raw)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	client, err := newGitHubClient(ctx, source.Connection())
	if err != nil {
		return nil, err
	}

	query := githubPRsQuery(source)

	found, err := client.collectPRs(ctx, query)
	if err != nil {
		return nil, err
	}

	memo := mergeBasesFor(ctx)
	memoKey := client.api + "\x00" + client.cacheKey + "\x00" + query
	known := memo.recall(memoKey)

	// The merge base is part of what a version names, because it is half of
	// what the change IS: pr.diff runs from it to the head. Without it, a base
	// branch that moves under an unchanged head (a stacked pull request whose
	// parent branch is pushed, or a retarget) is the same version, so nothing
	// re-runs, and a get made before the move hands the job a diff GitHub no
	// longer shows. BackerKit #23678: the parent branch was pushed between the
	// get and the review's put, the review covered 50 files where the pull
	// request now had 9, and GitHub refused the whole review (422, "Path could
	// not be resolved") over one comment on a file only the parent changed.
	// The base branch's tip would be cheaper (it is in the search) and wrong:
	// it moves on every merge to it, and every open pull request would re-run
	// each time. The merge base moves only when the change itself does.
	err = fillMergeBases(ctx, client, source.Repo, found, known)
	if err != nil {
		return nil, err
	}

	memo.remember(memoKey, found)

	numbers := make([]int, 0, len(found))
	for number := range found {
		numbers = append(numbers, number)
	}

	// Oldest first, by number: a push mints {number, new sha}, which history
	// records as newly seen, so the order a check reports never has to move.
	slices.Sort(numbers)

	versions := make([]map[string]any, 0, len(numbers))
	for _, number := range numbers {
		versions = append(versions, map[string]any{"number": strconv.Itoa(number), "sha": found[number].sha, "base": found[number].mergeBase})
	}

	return versions, nil
}

// fillMergeBases sets each pull request's merge base, from known where its head and base tip are what they were.
func fillMergeBases(ctx context.Context, client *githubClient, repo string, found, known map[int]searchedPR) error {
	for number, pr := range found {
		if prior, ok := known[number]; ok && pr.baseTip != "" && prior.sha == pr.sha && prior.baseTip == pr.baseTip {
			pr.mergeBase = prior.mergeBase
			found[number] = pr

			continue
		}

		comparison, err := compareBase(ctx, client, repo, pr.base, pr.sha)
		if err != nil {
			return fmt.Errorf("pull request #%d: %w", number, err)
		}

		if !config.GitHubCommitPattern.MatchString(comparison.MergeBase.SHA) {
			return fmt.Errorf("pull request #%d: github named no merge base of %s and %s", number, pr.base, pr.sha)
		}

		pr.mergeBase = comparison.MergeBase.SHA
		found[number] = pr
	}

	return nil
}

// searchedPR is one pull request a search found: its head commit, the branch it is into and that branch's tip, and the merge base of head and branch once the check has asked.
type searchedPR struct {
	sha, base, baseTip, mergeBase string
}

// mergeBases is what one process's polls last learned of each search's pull requests. A merge base is a function of the head and the base branch's tip alone, so a pull request whose two are what they were needs no compare (#402); the version cannot hold the tip, which moves on every merge to the branch.
type mergeBases struct {
	mu   sync.Mutex
	seen map[string]map[int]searchedPR
}

// mergeBasesFor is the memo the polls under ctx share, or nil: a build checks for itself, and a nil memo recalls nothing.
func mergeBasesFor(ctx context.Context) *mergeBases {
	share, _ := ctx.Value(checkShareKey{}).(*CheckShare)
	if share == nil {
		return nil
	}

	return &share.mergeBases
}

func (m *mergeBases) recall(key string) map[int]searchedPR {
	if m == nil {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	return m.seen[key]
}

// remember replaces what key's search last found, so the memo holds only pull requests still open.
func (m *mergeBases) remember(key string, found map[int]searchedPR) {
	if m == nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.seen == nil {
		m.seen = map[string]map[int]searchedPR{}
	}

	m.seen[key] = maps.Clone(found)
}

// collectPRs pages through one search, number to head commit and base branch.
func (c *githubClient) collectPRs(ctx context.Context, query string) (map[int]searchedPR, error) {
	nodes, err := c.searchAll(ctx, githubPRSearch, query)
	if err != nil {
		return nil, err
	}

	found := map[int]searchedPR{}

	for _, node := range nodes {
		if node.Number > 0 && node.HeadRefOid != "" && node.BaseRefName != "" {
			found[node.Number] = searchedPR{sha: node.HeadRefOid, base: node.BaseRefName, baseTip: node.BaseRef.Target.OID}
		}
	}

	return found, nil
}

// searchAll pages through one search with the GraphQL document given, which picks which of a node's fields come back.
func (c *githubClient) searchAll(ctx context.Context, document, query string) ([]githubSearchNode, error) {
	var (
		nodes []githubSearchNode
		after any
	)

	for range githubPageLimit {
		page, err := c.search(ctx, document, query, after)
		if err != nil {
			return nil, err
		}

		nodes = append(nodes, page.Nodes...)

		if !page.PageInfo.HasNextPage {
			break
		}

		after = page.PageInfo.EndCursor
	}

	return nodes, nil
}

type githubSearchPage struct {
	PageInfo struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
	Nodes []githubSearchNode `json:"nodes"`
}

// githubSearchNode is a hit with what either search document asks for: a pull request's head commit, or an issue's label events. A hit of the type the document does not ask about comes back empty.
type githubSearchNode struct {
	Number      int    `json:"number"`
	HeadRefOid  string `json:"headRefOid"`
	BaseRefName string `json:"baseRefName"`
	// BaseRef is the base branch as it is now; baseRefOid is not (measured 2026-12-16 on golang/go's open pull requests: each named an older commit than the branch's).
	BaseRef struct {
		Target struct {
			OID string `json:"oid"`
		} `json:"target"`
	} `json:"baseRef"`
	TimelineItems struct {
		Nodes []githubLabeledEvent `json:"nodes"`
	} `json:"timelineItems"`
}

type githubLabeledEvent struct {
	CreatedAt string `json:"createdAt"`
	Label     struct {
		Name string `json:"name"`
	} `json:"label"`
}

func (c *githubClient) search(ctx context.Context, document, query string, after any) (githubSearchPage, error) {
	reply, err := c.send(ctx, http.MethodPost, c.graphql, githubJSON, map[string]any{
		"query":     document,
		"variables": map[string]any{"q": query, "after": after},
	})
	if err != nil {
		return githubSearchPage{}, err
	}

	if reply.status != http.StatusOK {
		return githubSearchPage{}, githubFailure(http.MethodPost, "/graphql", reply)
	}

	var answer struct {
		Data struct {
			Search githubSearchPage `json:"search"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	err = json.Unmarshal(reply.body, &answer)
	if err != nil {
		return githubSearchPage{}, fmt.Errorf("github: search: %w", err)
	}

	// GraphQL answers 200 with errors beside, or instead of, data. Half an
	// answer is refused whole: reading it as the whole answer would quietly
	// drop pull requests from the version list.
	if len(answer.Errors) > 0 {
		messages := make([]string, 0, len(answer.Errors))
		for _, e := range answer.Errors {
			messages = append(messages, e.Message)
		}

		return githubSearchPage{}, fmt.Errorf("github: search %q: %s", query, strings.Join(messages, "; "))
	}

	return answer.Data.Search, nil
}

func githubPRsIn(ctx context.Context, raw, version map[string]any, destDir string) error {
	source, err := config.ParseGitHubPRsSource(raw)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	number, sha := versionNumber(version, "number"), versionField(version, "sha")
	if number == "" || sha == "" {
		return fmt.Errorf("version %v names no pull request number and commit", version)
	}

	client, err := newGitHubClient(ctx, source.Connection())
	if err != nil {
		return err
	}

	var extra map[string][]byte

	if source.Includes(config.GitHubIncludeReviews) {
		extra, err = pullRequestReviews(ctx, client, source.Repo, number)
		if err != nil {
			return err
		}
	}

	// A version from before the merge base was part of one has none, and is fetched against the base branch as it is now, as it always was.
	mergeBase := versionField(version, "base")
	if mergeBase != "" && !config.GitHubCommitPattern.MatchString(mergeBase) {
		return fmt.Errorf("version %v: base %q is not a commit id", version, mergeBase)
	}

	return fetchPullRequestAt(ctx, client, source.Repo, number, sha, mergeBase, source.Checkout, extra, destDir)
}

// pullRequestReviews is a pull request's reviews as the files a get writes:
// the submitted ones, and the token user's own draft apart from them. Apart,
// because a step that hands pr.reviews.json to anything public must never
// publish a review its author has not sent, and a step deciding whether a
// draft is already waiting needs to see that one. GitHub lists a draft to
// its author alone, so the login check is belt and braces, and costs a
// request only when a draft is listed at all.
func pullRequestReviews(ctx context.Context, client *githubClient, repo, number string) (map[string][]byte, error) {
	listing := "/repos/" + repo + "/pulls/" + url.PathEscape(number) + "/reviews"

	listed, err := listAll(ctx, client, listing, url.Values{})
	if err != nil {
		return nil, err
	}

	sent, err := submitted(listed)
	if err != nil {
		return nil, fmt.Errorf("github: GET %s: %w", listing, err)
	}

	encoded, err := json.Marshal(sent)
	if err != nil {
		return nil, fmt.Errorf("github: reviews: %w", err)
	}

	files := map[string][]byte{prReviewsFile: encoded}

	if len(sent) == len(listed) {
		return files, nil
	}

	login, err := client.login(ctx)
	if err != nil {
		return nil, err
	}

	for _, raw := range listed {
		var review struct {
			State string `json:"state"`
			User  struct {
				Login string `json:"login"`
			} `json:"user"`
		}

		err = json.Unmarshal(raw, &review)
		if err != nil {
			return nil, fmt.Errorf("github: GET %s: %w", listing, err)
		}

		if review.State == "PENDING" && strings.EqualFold(review.User.Login, login) {
			files[prPendingReviewFile] = raw

			break
		}
	}

	return files, nil
}

// fetchPullRequest lays down one pull request at one commit: the tree first,
// when asked for, then the metadata beside it, extra included — written so a
// repository file of the same name is a loud collision rather than a silent
// overwrite.
func fetchPullRequest(ctx context.Context, client *githubClient, repo, number, sha string, checkout config.GitHubCheckout, extra map[string][]byte, destDir string) error {
	return fetchPullRequestAt(ctx, client, repo, number, sha, "", checkout, extra, destDir)
}

// fetchPullRequestAt is fetchPullRequest with the diff taken from mergeBase, the one the version names, rather than from wherever the base branch is now; "" is now.
func fetchPullRequestAt(ctx context.Context, client *githubClient, repo, number, sha, mergeBase string, checkout config.GitHubCheckout, extra map[string][]byte, destDir string) error {
	// The commit is spliced into the tarball and compare routes, so one spelled with a slash would steer a request carrying the token at another endpoint.
	if !config.GitHubCommitPattern.MatchString(sha) {
		return fmt.Errorf("github: %q is not a commit id", sha)
	}

	if checkout == config.GitHubCheckoutTree {
		err := fetchTree(ctx, client, repo, sha, destDir)
		if err != nil {
			return err
		}
	}

	var pull struct {
		HTMLURL string `json:"html_url"`
		Title   string `json:"title"`
		User    struct {
			Login string `json:"login"`
		} `json:"user"`
		Base struct {
			Ref  string `json:"ref"`
			Repo struct {
				CloneURL string `json:"clone_url"`
			} `json:"repo"`
		} `json:"base"`
	}

	pullJSON, err := client.getJSON(ctx, "/repos/"+repo+"/pulls/"+number, &pull)
	if err != nil {
		return err
	}

	comparison, depths, diff, err := compareForGet(ctx, client, repo, pull.Base.Ref, mergeBase, sha, checkout)
	if err != nil {
		return err
	}

	files := map[string][]byte{
		prJSONFile:      pullJSON,
		prDiffFile:      diff,
		prNumberFile:    []byte(number),
		prSHAFile:       []byte(sha),
		prMergeBaseFile: []byte(comparison.MergeBase.SHA),
		prURLFile:       []byte(pull.HTMLURL),
	}
	maps.Copy(files, extra)

	if checkout == config.GitHubCheckoutGit {
		err = checkoutGit(ctx, gitClone{
			url: pull.Base.Repo.CloneURL, token: client.token, number: number, sha: sha, base: pull.Base.Ref,
			ahead: depths.AheadBy, behind: depths.BehindBy, dir: destDir, files: files,
		})
		if err != nil {
			return err
		}
	}

	reportFacts(ctx, []events.Fact{{Name: "url", Value: pull.HTMLURL}, {Name: "title", Value: pull.Title}, {Name: "author", Value: pull.User.Login}})

	if checkout == config.GitHubCheckoutGit {
		return nil
	}

	return writeGetFiles(destDir, files, checkout)
}

type baseComparison struct {
	MergeBase struct {
		SHA string `json:"sha"`
	} `json:"merge_base_commit"`
	AheadBy  int `json:"ahead_by"`
	BehindBy int `json:"behind_by"`
}

// compareWithBase is the diff and the merge base from comparing the base BRANCH with the version's commit, not from the pull request: its own diff is of its CURRENT head, and a pinned or replayed version must see the change as it was at that commit.
func compareWithBase(ctx context.Context, client *githubClient, repo, base, sha string) (baseComparison, []byte, error) {
	compare := "/repos/" + repo + "/compare/" + escapeRef(base) + "..." + sha

	comparison, err := compareBase(ctx, client, repo, base, sha)
	if err != nil {
		return comparison, nil, err
	}

	diff, err := client.get(ctx, compare, githubDiff)
	if err != nil {
		return comparison, nil, err
	}

	if diff.status != http.StatusOK {
		return comparison, nil, githubFailure(http.MethodGet, compare, diff)
	}

	return comparison, diff.body, nil
}

// compareForGet is the diff from the merge base the version names, so a get made after the base branch moved (a replay, a pin, a build that waited) sees the change the version was minted for; with none, from the base branch as it is now. depths are what checkout: git fetches by: it fetches the base branch as it is now, so they come from a compare against that branch, not against a commit that may have left it.
func compareForGet(ctx context.Context, client *githubClient, repo, base, mergeBase, sha string, checkout config.GitHubCheckout) (baseComparison, baseComparison, []byte, error) {
	if mergeBase == "" {
		comparison, diff, err := compareWithBase(ctx, client, repo, base, sha)

		return comparison, comparison, diff, err
	}

	comparison, diff, err := compareWithBase(ctx, client, repo, mergeBase, sha)
	if err != nil || checkout != config.GitHubCheckoutGit {
		return comparison, comparison, diff, err
	}

	depths, err := compareBase(ctx, client, repo, base, sha)

	return comparison, depths, diff, err
}

// compareBase is the merge base and the counts on each side, without the diff. per_page=1: the answer lists the commits between too, and only the counts are read.
func compareBase(ctx context.Context, client *githubClient, repo, base, sha string) (baseComparison, error) {
	if !config.GitHubCommitPattern.MatchString(sha) {
		return baseComparison{}, fmt.Errorf("github: %q is not a commit id", sha)
	}

	var comparison baseComparison

	_, err := client.getJSON(ctx, "/repos/"+repo+"/compare/"+escapeRef(base)+"..."+sha+"?per_page=1", &comparison)

	return comparison, err
}

// escapeRef keeps a branch's slashes, which the compare route reads as part
// of the ref, and escapes everything else in each segment.
func escapeRef(ref string) string {
	segments := strings.Split(ref, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}

	return strings.Join(segments, "/")
}

func fetchTree(ctx context.Context, client *githubClient, repo, sha string, destDir string) error {
	archive, cancel, err := client.download(ctx, "/repos/"+repo+"/tarball/"+url.PathEscape(sha))
	if err != nil {
		return err
	}

	defer cancel()
	defer func() { _ = archive.Close() }()

	return unpackTarball(archive, destDir)
}

// collision is a metadata file the tree already has.
func collision(name string) error {
	return fmt.Errorf("the tree already has a %s at its root, which is where this resource writes its own; set source.checkout: false and fetch the tree with a git resource instead", name)
}

func writeMetadata(destDir string, files map[string][]byte) error {
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	defer func() { _ = root.Close() }()

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			return collision(name)
		}

		if err != nil {
			return fmt.Errorf("%w", err)
		}

		_, err = file.Write(files[name])
		if err != nil {
			_ = file.Close()

			return fmt.Errorf("%w", err)
		}

		err = file.Close()
		if err != nil {
			return fmt.Errorf("%w", err)
		}
	}

	return nil
}
