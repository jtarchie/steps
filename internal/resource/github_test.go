package resource

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
)

type tarEntry struct {
	header tar.Header
	body   string
}

func tarball(t *testing.T, entries ...tarEntry) *bytes.Buffer {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for _, entry := range entries {
		header := entry.header
		if header.Typeflag == tar.TypeReg {
			header.Size = int64(len(entry.body))
		}

		err := tw.WriteHeader(&header)
		if err != nil {
			t.Fatal(err)
		}

		_, err = tw.Write([]byte(entry.body))
		if err != nil {
			t.Fatal(err)
		}
	}

	err := tw.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = gz.Close()
	if err != nil {
		t.Fatal(err)
	}

	return &buf
}

func file(name, body string, mode int64) tarEntry {
	return tarEntry{header: tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: mode}, body: body}
}

func link(name, target string) tarEntry {
	return tarEntry{header: tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target}}
}

// TestUnpackTarballKeepsWhatTheDigestSees: the wrapper directory goes, the
// pax header is skipped, the exec bit and the link text survive.
func TestUnpackTarballKeepsWhatTheDigestSees(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := unpackTarball(tarball(t,
		tarEntry{header: tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": "abc"}}},
		tarEntry{header: tar.Header{Typeflag: tar.TypeDir, Name: "acme-app-abc1234/", Mode: 0o755}},
		file("acme-app-abc1234/README.md", "hi\n", 0o644),
		file("acme-app-abc1234/bin/run.sh", "#!/bin/sh\n", 0o755),
		link("acme-app-abc1234/docs/readme", "../README.md"),
		link("acme-app-abc1234/outside", "/etc/passwd"),
	), dir)
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}

	info, err := os.Stat(filepath.Join(dir, "bin/run.sh"))
	if err != nil || info.Mode()&0o111 == 0 {
		t.Errorf("bin/run.sh = %v, %v; want it executable", info, err)
	}

	info, err = os.Stat(filepath.Join(dir, "README.md"))
	if err != nil || info.Mode()&0o111 != 0 {
		t.Errorf("README.md = %v, %v; want it not executable", info, err)
	}

	for name, want := range map[string]string{"docs/readme": "../README.md", "outside": "/etc/passwd"} {
		got, err := os.Readlink(filepath.Join(dir, name))
		if err != nil || got != want {
			t.Errorf("%s -> %q (%v), want the link's own text %q", name, got, err, want)
		}
	}

	_, err = os.Stat(filepath.Join(dir, "pax_global_header"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pax_global_header was written as a file: %v", err)
	}
}

// TestUnpackTarballStaysInside: an entry naming a path outside the artifact,
// directly or through a link an earlier entry made, is refused rather than
// written.
func TestUnpackTarballStaysInside(t *testing.T) {
	t.Parallel()

	for name, entries := range map[string][]tarEntry{
		"dot-dot":          {file("acme-app-abc/../../escaped", "x", 0o644)},
		"through a link":   {link("acme-app-abc/out", "../../"), file("acme-app-abc/out/escaped", "x", 0o644)},
		"absolute link in": {link("acme-app-abc/etc", "/tmp"), file("acme-app-abc/etc/escaped", "x", 0o644)},
	} {
		parent := t.TempDir()
		dir := filepath.Join(parent, "a", "b")

		err := os.MkdirAll(dir, 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = unpackTarball(tarball(t, entries...), dir)
		if err == nil {
			t.Errorf("%s: unpacked, want it refused", name)
		}

		for _, escaped := range []string{filepath.Join(parent, "escaped"), filepath.Join(parent, "a", "escaped"), "/tmp/escaped"} {
			_, statErr := os.Lstat(escaped)
			if statErr == nil {
				t.Errorf("%s: wrote %s outside the artifact", name, escaped)
			}
		}
	}
}

func TestUnpackTarballIsBounded(t *testing.T) {
	t.Parallel()

	err := unpackTarballWithin(tarball(t, file("r/a", strings.Repeat("x", 10), 0o644), file("r/b", strings.Repeat("x", 10), 0o644)), t.TempDir(), 15)
	if !errors.Is(err, errTreeTooLarge) {
		t.Errorf("err = %v, want the unpack limit", err)
	}
}

func TestUnpackTarballFitsExactlyItsLimit(t *testing.T) {
	t.Parallel()

	err := unpackTarballWithin(tarball(t, file("r/a", strings.Repeat("x", 10), 0o644), file("r/b", strings.Repeat("x", 10), 0o644)), t.TempDir(), 20)
	if err != nil {
		t.Errorf("a 20-byte tree under a 20-byte limit: %v", err)
	}
}

func TestReviewPayloadSendsNoCommentsKeyWithoutComments(t *testing.T) {
	t.Parallel()

	src := t.TempDir()

	err := os.WriteFile(filepath.Join(src, "review.md"), []byte("looks fine"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	payload, err := reviewPayload(src, config.GitHubReviewParams{BodyFile: "review.md"})
	if _, sent := payload["comments"]; err != nil || sent {
		t.Errorf("payload = %v, %v; want a body and no comments key", payload, err)
	}
}

// TestReadReviewCommentsNamesTheFieldWhenTheFileIsNotAnInput: the file is read through readPutFile, so a missing or climbing path fails naming params.comments_file and the likely cause.
func TestReadReviewCommentsNamesTheFieldWhenTheFileIsNotAnInput(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"absent.json", "../escape.json"} {
		_, err := readReviewComments(t.TempDir(), name)
		if err == nil || !strings.Contains(err.Error(), "params.comments_file") || !strings.Contains(err.Error(), "one of this put's inputs") {
			t.Errorf("%s: err = %v; want it to name params.comments_file and the inputs hint", name, err)
		}
	}
}

func TestWriteMetadataRefusesACollision(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := os.WriteFile(filepath.Join(dir, "pr.json"), []byte("a repository file"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = writeMetadata(dir, map[string][]byte{"pr.json": []byte("{}")})
	if err == nil || !strings.Contains(err.Error(), "already has a pr.json") {
		t.Errorf("err = %v, want the collision named", err)
	}

	body, _ := os.ReadFile(filepath.Join(dir, "pr.json")) //nolint:gosec // the test's own temp directory
	if string(body) != "a repository file" {
		t.Errorf("pr.json = %q, want the repository's file untouched", body)
	}
}

func githubServer(t *testing.T, handler http.HandlerFunc) config.GitHubConnection {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	t.Setenv("RESOURCE_TEST_GH_TOKEN", "t0ken")

	return config.GitHubConnection{Repo: "acme/app", TokenEnv: "RESOURCE_TEST_GH_TOKEN", Endpoint: server.URL}
}

func noBackoff(t *testing.T) {
	t.Helper()

	previous := attemptBackoff
	attemptBackoff = 0

	t.Cleanup(func() { attemptBackoff = previous })
}

func TestGitHubClientRetriesAGet(t *testing.T) {
	noBackoff(t)

	var gets atomic.Int32

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer t0ken" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		if gets.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}

		_, _ = w.Write([]byte(`{"login":"octocat"}`))
	})

	client, err := newGitHubClient(t.Context(), connection)
	if err != nil {
		t.Fatal(err)
	}

	login, err := client.login(context.Background())
	if err != nil || login != "octocat" || gets.Load() != 3 {
		t.Errorf("login = %q, %v after %d gets; want octocat on the third", login, err, gets.Load())
	}
}

// TestGitHubClientDoesNotRetryAPost: a comment accepted before a 502 would
// post twice.
func TestGitHubClientDoesNotRetryAPost(t *testing.T) {
	noBackoff(t)

	var posts atomic.Int32

	connection := githubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	})

	client, err := newGitHubClient(t.Context(), connection)
	if err != nil {
		t.Fatal(err)
	}

	reply, err := client.send(context.Background(), http.MethodPost, client.api+"/x", "", map[string]any{"body": "hi"})
	if err != nil || reply.status != http.StatusBadGateway || posts.Load() != 1 {
		t.Errorf("post = %d, %v after %d sends; want one 502 and no retry", reply.status, err, posts.Load())
	}
}

// TestGitHubClientDoesNotSitOutARateLimit: a Retry-After longer than a stage
// should wait is the answer, not a pause.
func TestGitHubClientDoesNotSitOutARateLimit(t *testing.T) {
	var sent atomic.Int32

	connection := githubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		sent.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	})

	client, err := newGitHubClient(t.Context(), connection)
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.getJSON(context.Background(), "/user", nil)
	if err == nil || !strings.Contains(err.Error(), "API rate limit exceeded") || sent.Load() != 1 {
		t.Errorf("err = %v after %d sends; want GitHub's words after one", err, sent.Load())
	}
}

// TestGitHubClientAsksConditionally: an unchanged answer is a 304 served from
// the last body, which is what makes an idle repository free to poll.
func TestGitHubClientAsksConditionally(t *testing.T) {
	var conditional atomic.Int32

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			conditional.Add(1)
			w.WriteHeader(http.StatusNotModified)

			return
		}

		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(`{"login":"octocat"}`))
	})

	client, err := newGitHubClient(t.Context(), connection)
	if err != nil {
		t.Fatal(err)
	}

	for range 2 {
		login, err := client.login(context.Background())
		if err != nil || login != "octocat" {
			t.Fatalf("login = %q, %v", login, err)
		}
	}

	if conditional.Load() != 1 {
		t.Errorf("conditional requests = %d, want the second ask to be one", conditional.Load())
	}
}

func TestGitHubClientNeedsItsToken(t *testing.T) {
	t.Setenv("RESOURCE_TEST_MISSING_TOKEN", "")

	_, err := newGitHubClient(t.Context(), config.GitHubConnection{Repo: "acme/app", TokenEnv: "RESOURCE_TEST_MISSING_TOKEN"})
	if !errors.Is(err, errGitHubToken) || !strings.Contains(err.Error(), "$RESOURCE_TEST_MISSING_TOKEN") {
		t.Errorf("err = %v, want the missing variable named", err)
	}
}

func TestGitHubClientGivesUpAfterItsRetries(t *testing.T) {
	noBackoff(t)

	var gets atomic.Int32

	connection := githubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		// Answers eventually, so a client that never stops retrying fails on the count instead of hanging.
		if gets.Add(1) > apiRetries+2 {
			_, _ = w.Write([]byte(`{}`))

			return
		}

		w.WriteHeader(http.StatusServiceUnavailable)
	})

	client, err := newGitHubClient(t.Context(), connection)
	if err != nil {
		t.Fatal(err)
	}

	reply, err := client.get(context.Background(), "/user", "")
	if err != nil || reply.status != http.StatusServiceUnavailable || gets.Load() != apiRetries+1 {
		t.Errorf("get = %d, %v after %d sends; want the 503 after the first send and %d retries", reply.status, err, gets.Load(), apiRetries)
	}
}

func TestGitHubClientTypesOnlyABody(t *testing.T) {
	var (
		mu    sync.Mutex
		types []string
	)

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		types = append(types, r.Method+" "+r.Header.Get("Content-Type"))
		_, _ = w.Write([]byte(`{}`))
	})

	client, err := newGitHubClient(t.Context(), connection)
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.send(context.Background(), http.MethodPost, client.api+"/x", "", map[string]any{"body": "hi"})
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.get(context.Background(), "/y", "")
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()

	if !slices.Equal(types, []string{"POST application/json", "GET "}) {
		t.Errorf("content types %q, want JSON on the post and none on the get", types)
	}
}

func TestRetryDelayHonorsUpToTheLongestWait(t *testing.T) {
	t.Parallel()

	for after, want := range map[string]time.Duration{
		"":                                      time.Second,
		"soon":                                  time.Second,
		"5":                                     5 * time.Second,
		strconv.Itoa(int(apiMaxWait.Seconds())): apiMaxWait,
		strconv.Itoa(int(apiMaxWait.Seconds()) + 1): -1,
	} {
		header := http.Header{}
		if after != "" {
			header.Set("Retry-After", after)
		}

		if got := retryDelay(header, time.Second); got != want {
			t.Errorf("Retry-After %q: %s, want %s", after, got, want)
		}
	}
}

// TestGitHubClientRefusesAnOversizedAnswer: an answer cut short at the bound would be a truncated document read as a whole one.
func TestGitHubClientRefusesAnOversizedAnswer(t *testing.T) {
	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		size, _ := strconv.ParseInt(r.URL.Query().Get("size"), 10, 64)
		_, _ = io.CopyN(w, zeros{}, size)
	})

	client, err := newGitHubClient(t.Context(), connection)
	if err != nil {
		t.Fatal(err)
	}

	reply, err := client.get(context.Background(), "/x?size="+strconv.Itoa(apiMaxBody), githubDiff)
	if err != nil || len(reply.body) != apiMaxBody {
		t.Errorf("an answer of exactly %d bytes: %d bytes, %v; want all of it", apiMaxBody, len(reply.body), err)
	}

	_, err = client.get(context.Background(), "/x?size="+strconv.Itoa(apiMaxBody+1), githubDiff)
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("an answer one byte over: %v, want it refused", err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)

	return len(p), nil
}

func TestGitHubFailureTrimsOnlyALongMessage(t *testing.T) {
	t.Parallel()

	exact := strings.Repeat("x", 500)

	err := githubFailure(http.MethodGet, "/x", apiReply{status: http.StatusForbidden, body: []byte(exact)})
	if !strings.HasSuffix(err.Error(), ": "+exact) {
		t.Errorf("err = %v, want a 500-byte message whole", err)
	}

	err = githubFailure(http.MethodGet, "/x", apiReply{status: http.StatusForbidden, body: []byte(exact + "y")})
	if !strings.HasSuffix(err.Error(), ": "+exact+"…") {
		t.Errorf("err = %v, want a 501-byte message cut at 500", err)
	}
}

// TestETagCacheDropsWholeOnlyWhenFull: a miss costs a request, so nothing is dropped before the limit.
func TestGitHubFailureCutsOnARuneBoundary(t *testing.T) {
	t.Parallel()

	body := "x" + strings.Repeat("€", 300)
	err := githubFailure(http.MethodGet, "/x", apiReply{status: http.StatusForbidden, body: []byte(body)})

	if !utf8.ValidString(err.Error()) || !strings.HasSuffix(err.Error(), "…") {
		t.Fatalf("error = %q, want valid UTF-8 ending in an ellipsis", err.Error())
	}
}

func TestETagCacheDropsWholeOnlyWhenFull(t *testing.T) {
	t.Parallel()

	cache := &etagCache{entries: map[string]etagEntry{}}

	for i := range etagCacheLimit {
		cache.store(strconv.Itoa(i), etagEntry{etag: strconv.Itoa(i)})
	}

	for i := range etagCacheLimit {
		if _, ok := cache.lookup(strconv.Itoa(i)); !ok {
			t.Fatalf("entry %d of %d gone before the cache was full", i, etagCacheLimit)
		}
	}

	cache.store("next", etagEntry{etag: "next"})

	if _, ok := cache.lookup("0"); ok {
		t.Error("a full cache kept its old entries when another arrived")
	}

	if _, ok := cache.lookup("next"); !ok {
		t.Error("the entry that overflowed the cache was not kept")
	}
}

func TestGitHubListingsStopAtThePageLimit(t *testing.T) {
	noBackoff(t)

	item := `{"id":1,"state":"APPROVED","body":"x","updated_at":"2026-09-27T00:00:00Z","user":{"login":"someone"},"html_url":"https://x/pull/7#c","issue_url":"https://x/issues/7"}`
	full := "[" + strings.Repeat(item+",", githubPageSize-1) + item + "]"

	want := make([]string, githubPageLimit)
	for i := range want {
		want[i] = strconv.Itoa(i + 1)
	}

	for name, list := range map[string]func(*githubClient, config.GitHubConnection) error{
		"comments": func(_ *githubClient, connection config.GitHubConnection) error {
			_, err := githubCommentsCheck(context.Background(), map[string]any{
				"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "kinds": []any{"conversation"},
			}, map[string]any{"updated": "2026-09-26T00:00:00Z"}, nil)

			return err
		},
		"reactions": func(client *githubClient, _ config.GitHubConnection) error {
			_, _, err := findOwnReaction(context.Background(), client, "/repos/acme/app/issues/comments/11/reactions", "eyes", "octocat")

			return err
		},
		"pending reviews": func(client *githubClient, _ config.GitHubConnection) error {
			return discardOwnPendingReview(context.Background(), client, "/repos/acme/app/pulls/7/reviews")
		},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				mu    sync.Mutex
				pages []string
			)

			connection := githubServer(t, withPullHeads(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/user" {
					_, _ = w.Write([]byte(`{"login":"octocat"}`))

					return
				}

				mu.Lock()
				defer mu.Unlock()

				pages = append(pages, r.URL.Query().Get("page"))
				if len(pages) > 2*githubPageLimit {
					w.WriteHeader(http.StatusTeapot)

					return
				}

				_, _ = w.Write([]byte(full))
			}))

			client, err := newGitHubClient(t.Context(), connection)
			if err != nil {
				t.Fatal(err)
			}

			err = list(client, connection)

			mu.Lock()
			defer mu.Unlock()

			if err != nil || !slices.Equal(pages, want) {
				t.Errorf("pages %v, %v; want %v", pages, err, want)
			}
		})
	}
}

func TestSortCommentVersionsIsByUpdatedThenID(t *testing.T) {
	t.Parallel()

	versions := []map[string]any{
		{"id": "1", "updated": "2026-09-27T00:00:02Z"},
		{"id": "3", "updated": "2026-09-27T00:00:01Z"},
		{"id": "2", "updated": "2026-09-27T00:00:01Z"},
	}

	sortCommentVersions(versions)

	ids := make([]string, 0, len(versions))
	for _, version := range versions {
		ids = append(ids, versionField(version, "id"))
	}

	if strings.Join(ids, ",") != "2,3,1" {
		t.Errorf("order %v, want 2,3 (one second, by id) then 1 (the newest)", ids)
	}
}

func TestGitHubEnterpriseGraphQLSitsBesideREST(t *testing.T) {
	t.Setenv("RESOURCE_TEST_GH_TOKEN", "t")

	client, err := newGitHubClient(t.Context(), config.GitHubConnection{TokenEnv: "RESOURCE_TEST_GH_TOKEN", Endpoint: "https://ghe.example/api/v3/"})
	if err != nil {
		t.Fatal(err)
	}

	if client.api != "https://ghe.example/api/v3" || client.graphql != "https://ghe.example/api/graphql" {
		t.Errorf("api %q graphql %q", client.api, client.graphql)
	}
}

// TestGitHubSearchRefusesHalfAnAnswer: GraphQL's 200 with errors is not a
// short list of pull requests.
func TestGitHubSearchRefusesHalfAnAnswer(t *testing.T) {
	connection := githubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"search":{"nodes":[{"number":1,"headRefOid":"a"}]}},"errors":[{"message":"timeout"}]}`))
	})

	_, err := githubPRsCheck(context.Background(), map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint})
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Errorf("err = %v, want the GraphQL error", err)
	}
}

func TestGitHubPRsQueryIsStableAndQuoted(t *testing.T) {
	t.Parallel()

	draft := false
	source := config.GitHubPRsSource{Repo: "acme/app", Author: "alice", Assignee: "@me", ReviewRequested: "bob", Base: "main", Labels: []string{"needs review"}, Draft: &draft}

	want := `repo:acme/app is:pr is:open assignee:@me author:alice base:main draft:false label:"needs review" review-requested:bob`

	for range 5 {
		if got := githubPRsQuery(source); got != want {
			t.Fatalf("query = %q, want %q", got, want)
		}
	}
}

// commentListing serves one full page of alice's conversation comments on
// #7, then a short page holding one issue comment, recording how many pages
// were asked for and the since: of the last ask.
func commentListing(t *testing.T) (map[string]any, *atomic.Int32, *atomic.Value) {
	t.Helper()

	var (
		pages atomic.Int32
		since atomic.Value
	)

	full := make([]string, githubPageSize)
	for i := range full {
		full[i] = `{"id":` + strconv.Itoa(i+1) + `,"body":"/go","updated_at":"2026-09-27T00:00:00Z","user":{"login":"Alice"},"html_url":"https://x/pull/7#c","issue_url":"https://x/issues/7"}`
	}

	connection := githubServer(t, withPullHeads(func(w http.ResponseWriter, r *http.Request) {
		pages.Add(1)
		since.Store(r.URL.Query().Get("since"))

		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte("[" + strings.Join(full, ",") + "]"))

			return
		}

		_, _ = w.Write([]byte(`[{"id":999,"body":"/go","updated_at":"2026-09-27T00:00:01Z","user":{"login":"alice"},"html_url":"https://x/issues/9#c","issue_url":"https://x/issues/9"}]`))
	}))

	source := map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "author": "alice", "body": "^/go", "kinds": []any{"conversation"}}

	return source, &pages, &since
}

// TestGitHubCommentsFirstCheckReadsOnePage: with no cursor a check is a look
// at what is recent, not a walk through the repository's history.
func TestGitHubCommentsFirstCheckReadsOnePage(t *testing.T) {
	source, pages, _ := commentListing(t)

	versions, err := githubCommentsCheck(context.Background(), source, nil, nil)
	if err != nil || pages.Load() != 1 || len(versions) != githubPageSize {
		t.Fatalf("%d versions, %v, %d pages; want one full page and no more", len(versions), err, pages.Load())
	}
}

// TestGitHubCommentsCheckReadsBackToTheCursor: a cursor is since:, paged
// until GitHub runs out, and only the watched kinds become versions.
func TestGitHubCommentsCheckReadsBackToTheCursor(t *testing.T) {
	source, pages, since := commentListing(t)

	versions, err := githubCommentsCheck(context.Background(), source, map[string]any{"updated": "2026-09-26T00:00:00Z"}, nil)
	if err != nil || pages.Load() != 2 || since.Load() != "2026-09-25T23:55:00Z" {
		t.Fatalf("%v, %d pages, since %v; want two pages asked since five minutes before the cursor", err, pages.Load(), since.Load())
	}

	// 999 is on an issue, and only conversation comments are watched.
	for _, version := range versions {
		if version["id"] == "999" || version["kind"] != config.GitHubCommentConversation || version["number"] != "7" {
			t.Errorf("version %v, want only conversation comments on #7", version)
		}
	}
}

func TestResolvePullRequest(t *testing.T) {
	t.Parallel()

	pr := map[string]any{"number": "7", "sha": "abc"}
	comment := map[string]any{"id": "1", "kind": "conversation", "number": "8", "updated": "t"}

	for name, tc := range map[string]struct {
		params config.GitHubPostParams
		inputs PutInputs
		want   pullRequestTarget
		err    string
	}{
		"the one input":             {inputs: PutInputs{Names: []string{"pr", "notes"}, Versions: map[string]map[string]any{"pr": pr}}, want: pullRequestTarget{number: "7", sha: "abc", input: "pr"}},
		"a comment's has no commit": {inputs: PutInputs{Versions: map[string]map[string]any{"said": comment}}, want: pullRequestTarget{number: "8", input: "said"}},
		"from picks":                {params: config.GitHubPostParams{From: "said"}, inputs: PutInputs{Versions: map[string]map[string]any{"pr": pr, "said": comment}}, want: pullRequestTarget{number: "8", input: "said"}},
		"number wins":               {params: config.GitHubPostParams{Number: "12"}, inputs: PutInputs{Versions: map[string]map[string]any{"pr": pr}}, want: pullRequestTarget{number: "12"}},
		"a number that is a path":   {params: config.GitHubPostParams{Number: "12/../13"}, err: `params.number: "12/../13" is not`},
		"none":                      {inputs: PutInputs{Names: []string{"notes"}}, err: "github-prs, github-issues or github-comments get"},
		"two":                       {inputs: PutInputs{Versions: map[string]map[string]any{"pr": pr, "said": comment}}, err: "several inputs name a pull request (pr, said)"},
		"from names nothing":        {params: config.GitHubPostParams{From: "gone"}, inputs: PutInputs{Names: []string{"pr"}, Versions: map[string]map[string]any{"pr": pr}}, err: `params.from: "gone"`},
	} {
		got, err := resolvePullRequest(tc.params, tc.inputs)

		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err = %v, want %q", name, err, tc.err)
			}

			continue
		}

		if err != nil || got != tc.want {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, tc.want)
		}
	}
}

func TestReadPostBodyRefusesEmptyAndOutside(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := os.WriteFile(filepath.Join(dir, "blank.md"), []byte(" \n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct{ path, want string }{
		"empty":   {"blank.md", "is empty"},
		"missing": {"none.md", "params.body_file"},
		"outside": {"../../etc/passwd", "params.body_file"},
	} {
		_, err := readPostBody(dir, tc.path)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

const (
	prHead      = "b000000000000000000000000000000000000000"
	prMergeBase = "ba5e000000000000000000000000000000000000"
)

// prsServer answers a search with nodes and each compare with mergeBase, recording the compares asked.
func prsServer(t *testing.T, nodes, mergeBase string, compares *[]string) config.GitHubConnection {
	t.Helper()

	return githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			_, _ = w.Write([]byte(`{"data":{"search":{"nodes":` + nodes + `}}}`))

			return
		}

		*compares = append(*compares, r.URL.Path+"?"+r.URL.RawQuery)

		if mergeBase == "" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))

			return
		}

		_, _ = w.Write([]byte(`{"merge_base_commit":{"sha":"` + mergeBase + `"},"ahead_by":1,"behind_by":0}`))
	})
}

// TestGitHubPRsCheckSkipsANodeWithoutBoth: a search hit that is not a pull request comes back as an empty node, and a version with no commit could never be fetched.
func TestGitHubPRsCheckSkipsANodeWithoutBoth(t *testing.T) {
	var compares []string

	connection := prsServer(t, `[{},{"number":3},{"headRefOid":"c"},{"number":2,"headRefOid":"`+prHead+`","baseRefName":"main"}]`, prMergeBase, &compares)

	versions, err := githubPRsCheck(context.Background(), map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint})
	if err != nil {
		t.Fatal(err)
	}

	if len(versions) != 1 || versions[0]["number"] != "2" || versions[0]["sha"] != prHead {
		t.Errorf("versions = %v, want only #2 at %s", versions, prHead)
	}
}

// TestGitHubPRsCheckNamesTheMergeBase: the merge base is in the version, so a base branch that moves under an unchanged head (a stacked pull request's parent pushed) is a new version, and a get of the old one still sees the old diff. BackerKit #23678 reviewed 50 files where GitHub then showed 9.
func TestGitHubPRsCheckNamesTheMergeBase(t *testing.T) {
	var compares []string

	connection := prsServer(t, `[{"number":2,"headRefOid":"`+prHead+`","baseRefName":"stack/parent"}]`, prMergeBase, &compares)

	versions, err := githubPRsCheck(context.Background(), map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint})
	if err != nil {
		t.Fatal(err)
	}

	if len(versions) != 1 || versions[0]["base"] != prMergeBase {
		t.Errorf("versions = %v, want #2 with base %s", versions, prMergeBase)
	}

	if want := []string{"/repos/acme/app/compare/stack/parent..." + prHead + "?per_page=1"}; !slices.Equal(compares, want) {
		t.Errorf("compares = %v, want %v", compares, want)
	}
}

// TestGitHubPRsCheckComparesOnlyWhatMoved: polls sharing a CheckShare, and a daemon's builds handed its memo, ask for a merge base once per head and base tip, a null baseRef always asks, and a check with no memo (`steps run`) always asks (#402).
func TestGitHubPRsCheckComparesOnlyWhatMoved(t *testing.T) {
	var (
		compares []string
		node     string
	)

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			_, _ = w.Write([]byte(`{"data":{"search":{"nodes":[` + node + `]}}}`))

			return
		}

		compares = append(compares, r.URL.Path)
		_, _ = w.Write([]byte(`{"merge_base_commit":{"sha":"` + prMergeBase + `"}}`))
	})

	source := map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint}
	share := NewCheckShare(time.Minute)
	polls := WithCheckShare(context.Background(), share)
	builds := WithMergeBases(context.Background(), share)
	otherHead := strings.Repeat("c", 40)

	for _, tc := range []struct {
		name      string
		ctx       context.Context //nolint:containedctx // which caller is checking is the case
		head, tip string
		want      int
	}{
		{"first poll", polls, prHead, `{"target":{"oid":"` + strings.Repeat("1", 40) + `"}}`, 1},
		{"nothing moved", polls, prHead, `{"target":{"oid":"` + strings.Repeat("1", 40) + `"}}`, 1},
		{"base moved", polls, prHead, `{"target":{"oid":"` + strings.Repeat("2", 40) + `"}}`, 2},
		{"head moved", polls, otherHead, `{"target":{"oid":"` + strings.Repeat("2", 40) + `"}}`, 3},
		{"a daemon build after an unchanged poll", builds, otherHead, `{"target":{"oid":"` + strings.Repeat("2", 40) + `"}}`, 3},
		{"a steps run check", context.Background(), otherHead, `{"target":{"oid":"` + strings.Repeat("2", 40) + `"}}`, 4},
		{"no base ref", polls, otherHead, "null", 5},
		{"still no base ref", polls, otherHead, "null", 6},
	} {
		node = `{"number":2,"headRefOid":"` + tc.head + `","baseRefName":"main","baseRef":` + tc.tip + `}`

		versions, err := githubPRsCheck(tc.ctx, source)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}

		if len(versions) != 1 || versions[0]["base"] != prMergeBase || versions[0]["sha"] != tc.head {
			t.Errorf("%s: versions = %v, want #2 at %s from %s", tc.name, versions, tc.head, prMergeBase)
		}

		if len(compares) != tc.want {
			t.Errorf("%s: compares = %v, want %d", tc.name, compares, tc.want)
		}
	}
}

// TestGitHubPRsCheckFailsOnAFailedCompare: a pull request whose merge base GitHub would not give is a failed check, never a version without one or a pull request quietly left out.
func TestGitHubPRsCheckFailsOnAFailedCompare(t *testing.T) {
	noBackoff(t)

	var compares []string

	connection := prsServer(t, `[{"number":2,"headRefOid":"`+prHead+`","baseRefName":"main"}]`, "", &compares)

	versions, err := githubPRsCheck(context.Background(), map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint})
	if err == nil || !strings.Contains(err.Error(), "#2") {
		t.Errorf("versions = %v, err = %v; want the check failed naming #2", versions, err)
	}
}

func readGot(t *testing.T, dir, name string) string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // a t.TempDir() file the get under test wrote
	if err != nil {
		t.Fatal(err)
	}

	return string(body)
}

// TestGitHubPRsGetDiffsFromTheVersionsMergeBase: a version naming a merge base is fetched from it, not from wherever the base branch has gone since, and pr.mergebase says so. One without (minted before the field existed) still compares against the branch.
func TestGitHubPRsGetDiffsFromTheVersionsMergeBase(t *testing.T) {
	var compares []string

	connection := githubServer(t, stackedPR(&compares))

	source := map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "checkout": false}

	dir := t.TempDir()

	err := githubPRsIn(context.Background(), source, map[string]any{"number": "2", "sha": prHead, "base": prMergeBase}, dir)
	if err != nil {
		t.Fatal(err)
	}

	if got := readGot(t, dir, "pr.diff"); got != "diff from "+prMergeBase+"\n" {
		t.Errorf("pr.diff = %q, want the diff from the version's merge base", got)
	}

	if got := readGot(t, dir, "pr.mergebase"); got != prMergeBase {
		t.Errorf("pr.mergebase = %q, want %s", got, prMergeBase)
	}

	compares = nil
	old := t.TempDir()

	err = githubPRsIn(context.Background(), source, map[string]any{"number": "2", "sha": prHead}, old)
	if err != nil {
		t.Fatal(err)
	}

	if len(compares) == 0 || compares[0] != "stack/parent" {
		t.Errorf("compares = %v, want the base branch for a version naming no merge base", compares)
	}
}

// TestGitHubPRsGetRefusesABaseThatIsNoCommit: the merge base is spliced into the compare route, so one spelled as a path is refused before GitHub is asked.
func TestGitHubPRsGetRefusesABaseThatIsNoCommit(t *testing.T) {
	var compares []string

	connection := githubServer(t, stackedPR(&compares))
	source := map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "checkout": false}

	err := githubPRsIn(context.Background(), source, map[string]any{"number": "2", "sha": prHead, "base": "../../x"}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "not a commit id") || len(compares) != 0 {
		t.Errorf("err = %v, compares = %v; want a base that is no commit refused unasked", err, compares)
	}
}

// stackedPR serves #2, into stack/parent, whose merge base with that branch is now 01d0... but was prMergeBase when its version was minted; each compare's from side is recorded.
func stackedPR(compares *[]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pulls/2") {
			_, _ = w.Write([]byte(`{"html_url":"https://github.com/acme/app/pull/2","base":{"ref":"stack/parent"}}`))

			return
		}

		from, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/repos/acme/app/compare/"), "...")
		*compares = append(*compares, from)

		if r.Header.Get("Accept") == "application/vnd.github.diff" {
			_, _ = w.Write([]byte("diff from " + from + "\n")) //nolint:gosec // a test server answering its own client, never a browser

			return
		}

		mergeBase := prMergeBase
		if from == "stack/parent" {
			mergeBase = "01d0000000000000000000000000000000000000"
		}

		_, _ = w.Write([]byte(`{"merge_base_commit":{"sha":"` + mergeBase + `"}}`))
	}
}

// TestGitHubGetRefusesAVersionMissingAField: a get names one thing by every field of its version, and one missing is refused before GitHub is asked anything.
func TestGitHubGetRefusesAVersionMissingAField(t *testing.T) {
	var asked atomic.Int32

	connection := githubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})

	source := map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint}

	for name, tc := range map[string]struct {
		get     func(context.Context, map[string]any, map[string]any, string) error
		version map[string]any
		want    string
	}{
		"pr without sha":         {githubPRsIn, map[string]any{"number": "7"}, "names no pull request number and commit"},
		"pr without number":      {githubPRsIn, map[string]any{"sha": "abc"}, "names no pull request number and commit"},
		"comment without id":     {githubCommentsIn, map[string]any{"kind": "conversation", "number": "7"}, "names no comment"},
		"comment without kind":   {githubCommentsIn, map[string]any{"id": "1", "number": "7"}, "names no comment"},
		"comment without number": {githubCommentsIn, map[string]any{"id": "1", "kind": "conversation"}, "names no comment"},
		"issue without number":   {githubIssuesIn, map[string]any{"labeled_at": "2026-10-01T09:00:00Z"}, "names no issue number"},
	} {
		err := tc.get(context.Background(), source, tc.version, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}

	if asked.Load() != 0 {
		t.Errorf("GitHub was asked %d times about versions that name nothing", asked.Load())
	}
}

// TestGitHubPendingReviewReplacesOnlyYourOwnDraft: the token user's draft is found on whichever page it sits, is the only one deleted, and a refused delete stops the review rather than posting a second draft beside it.
func TestGitHubPendingReviewReplacesOnlyYourOwnDraft(t *testing.T) {
	t.Run("deleted", func(t *testing.T) {
		got := pendingReview(t, http.StatusOK)
		if got.deleted != "500" || got.err != nil || got.version["id"] != "900" || got.version["number"] != "7" || got.posted != 1 {
			t.Errorf("%+v; want draft 500 deleted and the new review on #7", got)
		}
	})

	t.Run("refused", func(t *testing.T) {
		got := pendingReview(t, http.StatusUnprocessableEntity)
		if got.deleted != "500" || got.err == nil || !strings.Contains(got.err.Error(), "DELETE") || got.posted != 0 {
			t.Errorf("%+v; want the refused delete of 500 and nothing posted", got)
		}
	})
}

type pendingReviewResult struct {
	version map[string]any
	err     error
	deleted string
	posted  int
}

// pendingReview posts a pending review on #7, whose reviews are a full page of somebody else's drafts and then the token user's own draft (500) beside an approval, answering the delete with deleteStatus.
func pendingReview(t *testing.T, deleteStatus int) pendingReviewResult {
	t.Helper()
	noBackoff(t)

	others := make([]string, githubPageSize)
	for i := range others {
		others[i] = `{"id":` + strconv.Itoa(i+1) + `,"state":"PENDING","user":{"login":"someone"}}`
	}

	pages := map[string]string{
		"1": "[" + strings.Join(others, ",") + "]",
		"2": `[{"id":500,"state":"PENDING","user":{"login":"octocat"}},{"id":501,"state":"APPROVED","user":{"login":"octocat"}}]`,
	}

	var (
		mu     sync.Mutex
		result pendingReviewResult
	)

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"OctoCat"}`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(cmpOr(pages[r.URL.Query().Get("page")], "[]")))
		case r.Method == http.MethodDelete:
			result.deleted += strings.TrimPrefix(r.URL.Path, "/repos/acme/app/pulls/7/reviews/")
			w.WriteHeader(deleteStatus)
		default:
			result.posted++
			_, _ = w.Write([]byte(`{"id":900}`))
		}
	})

	src := t.TempDir()

	err := os.WriteFile(filepath.Join(src, "review.md"), []byte("looks fine"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	version, err := githubReviewOut(context.Background(),
		map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint},
		map[string]any{"body_file": "review.md", "event": "pending"},
		PutInputs{Names: []string{"pr"}, Versions: map[string]map[string]any{"pr": {"number": "7", "sha": "abc"}}},
		src)

	mu.Lock()
	defer mu.Unlock()

	result.version, result.err = version, err

	return result
}

func TestResolveComment(t *testing.T) {
	t.Parallel()

	pr := map[string]any{"number": "7", "sha": "abc"}
	said := map[string]any{"id": "11", "kind": "conversation", "number": "7", "updated": "t"}
	inline := map[string]any{"id": "12", "kind": "review", "number": "7", "updated": "t"}

	for name, tc := range map[string]struct {
		from   string
		inputs PutInputs
		want   commentTarget
		err    string
	}{
		"the one comment":    {inputs: PutInputs{Versions: map[string]map[string]any{"pr": pr, "said": said}}, want: commentTarget{id: "11", kind: "conversation", number: "7"}},
		"from picks":         {from: "inline", inputs: PutInputs{Versions: map[string]map[string]any{"said": said, "inline": inline}}, want: commentTarget{id: "12", kind: "review", number: "7"}},
		"none":               {inputs: PutInputs{Names: []string{"pr"}, Versions: map[string]map[string]any{"pr": pr}}, err: "no input names a comment"},
		"two":                {inputs: PutInputs{Versions: map[string]map[string]any{"said": said, "inline": inline}}, err: "several inputs name a comment (inline, said)"},
		"from a pr":          {from: "pr", inputs: PutInputs{Names: []string{"pr", "said"}, Versions: map[string]map[string]any{"pr": pr, "said": said}}, err: `params.from: "pr"`},
		"from never fetched": {from: "said", inputs: PutInputs{Names: []string{"said"}}, err: `params.from: "said"`},
		"an unknown kind":    {inputs: PutInputs{Versions: map[string]map[string]any{"said": {"id": "1", "kind": "commit"}}}, err: `kind "commit"`},
	} {
		got, err := resolveComment(tc.from, tc.inputs)

		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err = %v, want %q", name, err, tc.err)
			}

			continue
		}

		if err != nil || got != tc.want {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, tc.want)
		}
	}
}

// reactionServer is GitHub's reactions routes for comment 11, as a
// conversation comment: the token user is octocat, the listing is a full
// page of other people's reactions before octocat's own eyes (id 500), and
// add and delete answer with the given statuses.
type reactionServer struct {
	mu      sync.Mutex
	added   []string
	deleted []string
	listed  []string
}

func reactionPut(t *testing.T, params map[string]any, addStatus, deleteStatus int) (*reactionServer, map[string]any, error) {
	t.Helper()
	noBackoff(t)

	others := make([]string, githubPageSize)
	for i := range others {
		others[i] = `{"id":` + strconv.Itoa(i+1) + `,"content":"eyes","user":{"login":"someone"}}`
	}

	pages := map[string]string{
		"1": "[" + strings.Join(others, ",") + "]",
		"2": `[{"id":500,"content":"eyes","user":{"login":"octocat"}}]`,
	}

	recorded := &reactionServer{}

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		recorded.mu.Lock()
		defer recorded.mu.Unlock()

		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"OctoCat"}`))
		case r.URL.Path != "/repos/acme/app/issues/comments/11/reactions" && r.Method != http.MethodDelete:
			t.Errorf("%s %s, want the conversation comment's reactions", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet:
			recorded.listed = append(recorded.listed, r.URL.Query().Get("content")+"@"+r.URL.Query().Get("page"))
			_, _ = w.Write([]byte(cmpOr(pages[r.URL.Query().Get("page")], "[]")))
		case r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			recorded.added = append(recorded.added, string(body))
			w.WriteHeader(addStatus)
			_, _ = w.Write([]byte(`{"id":900,"message":"refused"}`))
		case r.Method == http.MethodDelete:
			recorded.deleted = append(recorded.deleted, r.URL.Path)
			w.WriteHeader(deleteStatus)
		}
	})

	version, err := githubReactionOut(context.Background(),
		map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint},
		params,
		PutInputs{Names: []string{"said"}, Versions: map[string]map[string]any{"said": {"id": "11", "kind": "conversation", "number": "7", "updated": "t"}}},
		t.TempDir())

	recorded.mu.Lock()
	defer recorded.mu.Unlock()

	return recorded, version, err
}

// TestGitHubReactionAddsThenRemovesOnlyItsOwn: the add goes first, so the
// comment never sits with no mark; the remove finds the token user's own
// reaction on whichever page it is and deletes that one, by id.
func TestGitHubReactionAddsThenRemovesOnlyItsOwn(t *testing.T) {
	recorded, version, err := reactionPut(t, map[string]any{"add": "rocket", "remove": "eyes"}, http.StatusCreated, http.StatusNoContent)
	if err != nil {
		t.Fatal(err)
	}

	for what, tc := range map[string]struct{ got, want []string }{
		"added":   {recorded.added, []string{`{"content":"rocket"}`}},
		"deleted": {recorded.deleted, []string{"/repos/acme/app/issues/comments/11/reactions/500"}},
		"listed":  {recorded.listed, []string{"eyes@1", "eyes@2"}},
	} {
		if !slices.Equal(tc.got, tc.want) {
			t.Errorf("%s %v, want %v: one rocket, and only octocat's own eyes found across two pages and deleted", what, tc.got, tc.want)
		}
	}

	if version["comment"] != "11" || version["add"] != "rocket" || version["remove"] != "eyes" {
		t.Errorf("version = %v, want the comment and both reactions", version)
	}
}

// TestGitHubReactionIsIdempotent: already there and already gone are the
// world in the state asked for, which a replay or a resume always finds.
func TestGitHubReactionIsIdempotent(t *testing.T) {
	_, _, err := reactionPut(t, map[string]any{"add": "rocket", "remove": "eyes"}, http.StatusOK, http.StatusNotFound)
	if err != nil {
		t.Errorf("200 on add and 404 on delete: %v, want success", err)
	}
}

func TestGitHubReactionFailsOnAnyOtherAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		add, remove int
		want        string
	}{
		"add refused":    {http.StatusForbidden, http.StatusNoContent, "POST /repos/acme/app/issues/comments/11/reactions: 403"},
		"delete refused": {http.StatusCreated, http.StatusForbidden, "DELETE /repos/acme/app/issues/comments/11/reactions/500: 403"},
	} {
		t.Run(name, func(t *testing.T) {
			recorded, _, err := reactionPut(t, map[string]any{"add": "rocket", "remove": "eyes"}, tc.add, tc.remove)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}

			if tc.add != http.StatusCreated && len(recorded.deleted) != 0 {
				t.Errorf("deleted %v after the add failed, want the old mark left in place", recorded.deleted)
			}
		})
	}
}

// TestGitHubCommentsSkipReactedAsksOnlyWhenItMatters: a comment whose summary
// counts none of the reaction costs no request; one that counts some is
// asked whose they are, and only the token user's own skip it.
func TestGitHubCommentsSkipReactedAsksOnlyWhenItMatters(t *testing.T) {
	var (
		mu     sync.Mutex
		listed []string
	)

	comment := func(id int, rockets int) string {
		return `{"id":` + strconv.Itoa(id) + `,"body":"/go","updated_at":"2026-09-27T00:00:0` + strconv.Itoa(id) + `Z","user":{"login":"alice"},"html_url":"https://x/pull/7#c","issue_url":"https://x/issues/7","reactions":{"total_count":` + strconv.Itoa(rockets) + `,"rocket":` + strconv.Itoa(rockets) + `,"eyes":0}}`
	}

	connection := githubServer(t, withPullHeads(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"octocat"}`))
		case "/repos/acme/app/issues/comments":
			// 4 carries no summary at all, as an older GitHub Enterprise may answer.
			_, _ = w.Write([]byte("[" + comment(1, 0) + "," + comment(2, 1) + "," + comment(3, 1) + `,{"id":4,"body":"/go","updated_at":"2026-09-27T00:00:04Z","user":{"login":"alice"},"html_url":"https://x/pull/7#c","issue_url":"https://x/issues/7"}]`))
		case "/repos/acme/app/issues/comments/2/reactions", "/repos/acme/app/issues/comments/4/reactions":
			listed = append(listed, r.URL.Path+"?"+r.URL.Query().Get("content"))
			_, _ = w.Write([]byte(`[{"id":1,"content":"rocket","user":{"login":"OctoCat"}}]`))
		case "/repos/acme/app/issues/comments/3/reactions":
			listed = append(listed, r.URL.Path+"?"+r.URL.Query().Get("content"))
			_, _ = w.Write([]byte(`[{"id":2,"content":"rocket","user":{"login":"carol"}}]`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	versions, err := githubCommentsCheck(context.Background(), map[string]any{
		"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint,
		"kinds": []any{"conversation"}, "skip_reacted": "rocket",
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	ids := make([]string, 0, len(versions))
	for _, version := range versions {
		ids = append(ids, versionField(version, "id"))
	}

	if strings.Join(ids, ",") != "1,3" {
		t.Errorf("reported %v, want 1 (no rocket) and 3 (carol's rocket), not 2 and 4 (the token user's own)", ids)
	}

	mu.Lock()
	defer mu.Unlock()

	slices.Sort(listed)

	if strings.Join(listed, " ") != "/repos/acme/app/issues/comments/2/reactions?rocket /repos/acme/app/issues/comments/3/reactions?rocket /repos/acme/app/issues/comments/4/reactions?rocket" {
		t.Errorf("listed %v, want 2, 3 and 4 asked about rockets alone, and 1 not asked", listed)
	}
}

// TestGitHubCommentsSkipReactedRefusesHalfAnAnswer: a lookup that fails
// fails the check, because reporting a done comment as new re-runs work
// with side effects.
func TestGitHubCommentsSkipReactedRefusesHalfAnAnswer(t *testing.T) {
	noBackoff(t)

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"octocat"}`))
		case "/repos/acme/app/issues/comments":
			_, _ = w.Write([]byte(`[{"id":2,"body":"/go","updated_at":"2026-09-27T00:00:02Z","user":{"login":"alice"},"html_url":"https://x/pull/7#c","issue_url":"https://x/issues/7","reactions":{"rocket":1}}]`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	_, err := githubCommentsCheck(context.Background(), map[string]any{
		"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "kinds": []any{"conversation"}, "skip_reacted": "rocket",
	}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "/issues/comments/2/reactions") {
		t.Errorf("err = %v, want the failed lookup named", err)
	}
}

// TestGitHubCommentsLabelsReadEachParentOnce: a comment is reported only when its issue or pull request carries every filter label, in any case; each parent is read once a check, and only for a comment author and body already passed; a comment the labels refuse has no reactions listed.
func TestGitHubCommentsLabelsReadEachParentOnce(t *testing.T) {
	var (
		mu   sync.Mutex
		read []string
	)

	comment := func(id, number int, author string) string {
		return `{"id":` + strconv.Itoa(id) + `,"body":"/go","updated_at":"2026-09-27T00:00:0` + strconv.Itoa(id) + `Z","user":{"login":"` + author + `"},"html_url":"https://x/pull/` + strconv.Itoa(number) + `#c","issue_url":"https://x/issues/` + strconv.Itoa(number) + `","reactions":{"rocket":1}}`
	}

	parents := map[string]string{
		"/repos/acme/app/issues/7": `{"labels":[{"name":"Factory"},{"name":"approved"}]}`,
		"/repos/acme/app/issues/8": `{"labels":[{"name":"factory"}]}`,
	}

	connection := githubServer(t, withPullHeads(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if parent, ok := parents[r.URL.Path]; ok {
			read = append(read, r.URL.Path)
			_, _ = w.Write([]byte(parent))

			return
		}

		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"octocat"}`))
		case "/repos/acme/app/issues/comments":
			_, _ = w.Write([]byte("[" + comment(1, 7, "alice") + "," + comment(2, 7, "alice") + "," + comment(3, 8, "alice") + "," + comment(4, 9, "bob") + "]"))
		case "/repos/acme/app/issues/comments/1/reactions", "/repos/acme/app/issues/comments/2/reactions":
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	versions, err := githubCommentsCheck(context.Background(), map[string]any{
		"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint,
		"author": "alice", "kinds": []any{"conversation"}, "labels": []any{"factory", "Approved"}, "skip_reacted": "rocket",
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	ids := make([]string, 0, len(versions))
	for _, version := range versions {
		ids = append(ids, versionField(version, "id"))
	}

	if strings.Join(ids, ",") != "1,2" {
		t.Errorf("reported %v, want 1 and 2 on #7, which carries both labels; not 3 on #8, which carries one", ids)
	}

	mu.Lock()
	defer mu.Unlock()

	slices.Sort(read)

	if strings.Join(read, " ") != "/repos/acme/app/issues/7 /repos/acme/app/issues/8" {
		t.Errorf("read %v, want #7 and #8 once each, and bob's #9 never", read)
	}
}

// TestGitHubCommentsLabelsRefuseHalfAnAnswer: a parent read that fails fails the check, since reporting a comment the filter would have refused starts work nobody asked for.
func TestGitHubCommentsLabelsRefuseHalfAnAnswer(t *testing.T) {
	noBackoff(t)

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/app/issues/comments" {
			_, _ = w.Write([]byte(`[{"id":2,"body":"/go","updated_at":"2026-09-27T00:00:02Z","user":{"login":"alice"},"html_url":"https://x/pull/7#c","issue_url":"https://x/issues/7"}]`))

			return
		}

		w.WriteHeader(http.StatusInternalServerError)
	})

	versions, err := githubCommentsCheck(context.Background(), map[string]any{
		"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "kinds": []any{"conversation"}, "labels": []any{"factory"},
	}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "/issues/7") {
		t.Errorf("versions %v, err = %v; want the failed read of #7 named", versions, err)
	}
}

// TestGitHubCommentsAuthorMeIsTheTokensUser: @me is resolved once, to the
// login the token answers to, whether or not skip_reacted needed it too.
func TestGitHubCommentsAuthorMeIsTheTokensUser(t *testing.T) {
	connection := githubServer(t, withPullHeads(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			_, _ = w.Write([]byte(`{"login":"octocat"}`))

			return
		}

		_, _ = w.Write([]byte(`[{"id":1,"body":"/go","updated_at":"2026-09-27T00:00:01Z","user":{"login":"alice"},"html_url":"https://x/pull/7#c","issue_url":"https://x/issues/7","reactions":{"rocket":0}},` +
			`{"id":2,"body":"/go","updated_at":"2026-09-27T00:00:02Z","user":{"login":"OctoCat"},"html_url":"https://x/pull/7#c","issue_url":"https://x/issues/7","reactions":{"rocket":0}}]`))
	}))

	for _, skip := range []string{"", "rocket"} {
		source := map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "author": "@me", "kinds": []any{"conversation"}}
		if skip != "" {
			source["skip_reacted"] = skip
		}

		versions, err := githubCommentsCheck(context.Background(), source, nil, nil)
		if err != nil || len(versions) != 1 || versions[0]["id"] != "2" {
			t.Errorf("skip_reacted %q: %v, %v; want only octocat's comment", skip, versions, err)
		}
	}

	versions, err := githubCommentsCheck(context.Background(), map[string]any{
		"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "author": []any{"bob", "@me"}, "kinds": []any{"conversation"},
	}, nil, nil)
	if err != nil || len(versions) != 1 || versions[0]["id"] != "2" {
		t.Errorf("author [bob, @me]: %v, %v; want octocat's comment, @me resolved inside the list", versions, err)
	}
}

// commentPut runs a github-pr-comment put whose input is a comment of kind
// on #7, with comment 12 a reply under 11, and records every request: method,
// path and body. A params.from brings a second comment input, on #9, for it
// to pick past.
func commentPut(t *testing.T, params map[string]any, kind, id string, replyStatus int) ([]string, map[string]any, error) {
	t.Helper()
	noBackoff(t)

	var (
		mu   sync.Mutex
		sent []string
	)

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		mu.Lock()
		sent = append(sent, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(body)))
		mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/comments/12":
			_, _ = w.Write([]byte(`{"id":12,"in_reply_to_id":11}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/comments/11":
			_, _ = w.Write([]byte(`{"id":11}`))
		case strings.HasSuffix(r.URL.Path, "/replies"):
			w.WriteHeader(replyStatus)
			_, _ = w.Write([]byte(`{"id":901,"message":"Validation Failed"}`))
		case r.URL.Path == "/repos/acme/app/issues/7/comments":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":902}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}
	})

	dir := t.TempDir()

	err := os.WriteFile(filepath.Join(dir, "body.md"), []byte("on it"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	params["body_file"] = "body.md"

	inputs := PutInputs{Names: []string{"said"}, Versions: map[string]map[string]any{"said": {"id": id, "kind": kind, "number": "7", "updated": "t"}}}
	if params["from"] != nil {
		inputs.Names = append(inputs.Names, "other")
		inputs.Versions["other"] = map[string]any{"id": "99", "kind": "review", "number": "9", "updated": "t"}
	}

	version, err := githubCommentOut(context.Background(),
		map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint},
		params, inputs, dir)

	mu.Lock()
	defer mu.Unlock()

	return slices.Clone(sent), version, err
}

// TestGitHubCommentRoutes: in_thread answers an inline comment under its
// thread's first comment, a reply's included, and any other kind in the
// conversation; without it, every kind is answered in the conversation, the
// one request it always was.
func TestGitHubCommentRoutes(t *testing.T) {
	conversation := []string{`POST /repos/acme/app/issues/7/comments {"body":"on it"}`}

	for name, tc := range map[string]struct {
		params   map[string]any
		kind, id string
		sent     []string
		reply    string
	}{
		"inline": {map[string]any{"in_thread": true}, "review", "11", []string{
			"GET /repos/acme/app/pulls/comments/11",
			`POST /repos/acme/app/pulls/7/comments/11/replies {"body":"on it"}`,
		}, "901"},
		"inline reply": {map[string]any{"in_thread": true, "from": "said"}, "review", "12", []string{
			"GET /repos/acme/app/pulls/comments/12",
			`POST /repos/acme/app/pulls/7/comments/11/replies {"body":"on it"}`,
		}, "901"},
		"conversation":       {map[string]any{"in_thread": true}, "conversation", "11", conversation, "902"},
		"issue":              {map[string]any{"in_thread": true}, "issue", "11", conversation, "902"},
		"inline, flag off":   {map[string]any{}, "review", "12", conversation, "902"},
		"inline, flag false": {map[string]any{"in_thread": false}, "review", "12", conversation, "902"},
	} {
		t.Run(name, func(t *testing.T) {
			sent, version, err := commentPut(t, tc.params, tc.kind, tc.id, http.StatusCreated)
			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(sent, tc.sent) {
				t.Errorf("sent %q, want %q", sent, tc.sent)
			}

			if version["id"] != tc.reply || version["number"] != "7" || len(version) != 2 {
				t.Errorf("version = %v, want {id: %s, number: 7}, the comment posted and its pull request", version, tc.reply)
			}
		})
	}
}

func TestGitHubCommentInThreadFailsOnARefusal(t *testing.T) {
	_, _, err := commentPut(t, map[string]any{"in_thread": true}, "review", "12", http.StatusUnprocessableEntity)

	want := "github: POST /repos/acme/app/pulls/7/comments/11/replies: 422 Unprocessable Entity: Validation Failed"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want %q", err, want)
	}
}

// TestGitHubCommentInThreadFailsOnAnUnreadableComment: a command deleted
// before its answer fails the put on the read, and nothing is posted.
func TestGitHubCommentInThreadFailsOnAnUnreadableComment(t *testing.T) {
	sent, _, err := commentPut(t, map[string]any{"in_thread": true}, "review", "13", http.StatusCreated)

	want := "github: GET /repos/acme/app/pulls/comments/13: 404 Not Found: Not Found"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want %q", err, want)
	}

	if want := []string{"GET /repos/acme/app/pulls/comments/13"}; !slices.Equal(sent, want) {
		t.Errorf("sent %q, want only the read", sent)
	}
}

// TestGitHubCommentsCheckSkipsNothingWrittenBetweenItsListings: the two
// listings are separate reads, so a comment can land in the one already read
// while a NEWER one lands in the one still to read. Taking that newer one as
// the cursor would put the first behind since: for good.
func TestGitHubCommentsCheckSkipsNothingWrittenBetweenItsListings(t *testing.T) {
	connection := racingListings(t)

	source := map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "body": "^/go", "kinds": []any{"review", "issue"}}
	cursor := map[string]any{"id": "1", "kind": "issue", "number": "9", "updated": "2026-09-27T00:00:00Z"}

	var discovered []string

	for range 3 {
		versions, err := githubCommentsCheck(context.Background(), source, cursor, nil)
		if err != nil {
			t.Fatal(err)
		}

		for _, version := range versions {
			if id := versionField(version, "id"); !slices.Contains(discovered, id) {
				discovered = append(discovered, id)
			}
		}

		if len(versions) > 0 {
			cursor = versions[len(versions)-1]
		}
	}

	if strings.Join(discovered, ",") != "1,2,3,4,5" {
		t.Errorf("discovered %v across three checks, want 1 to 5 in the order they were written", discovered)
	}
}

// racingListings serves both comment listings, honoring since:, starting
// from one issue comment (id 1).
func racingListings(t *testing.T) config.GitHubConnection {
	t.Helper()

	const (
		issues = "/repos/acme/app/issues/comments"
		pulls  = "/repos/acme/app/pulls/comments"
	)

	type stored struct {
		id      int
		updated string
	}

	var (
		mu       sync.Mutex
		listings = map[string][]stored{issues: {{id: 1, updated: "2026-09-27T00:00:00Z"}}}
		reads    int
	)

	render := func(path string, comment stored) string {
		parent := `"issue_url":"https://x/issues/9","html_url":"https://x/issues/9#c"`
		if path == pulls {
			parent = `"pull_request_url":"https://x/pulls/7","html_url":"https://x/pull/7#c"`
		}

		return `{"id":` + strconv.Itoa(comment.id) + `,"body":"/go","updated_at":"` + comment.updated + `","user":{"login":"alice"},` + parent + `}`
	}

	return githubServer(t, withPullHeads(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		since := r.URL.Query().Get("since")

		var page []string

		listed := listings[r.URL.Path]
		for i := len(listed) - 1; i >= 0; i-- {
			if listed[i].updated >= since {
				page = append(page, render(r.URL.Path, listed[i]))
			}
		}

		_, _ = w.Write([]byte("[" + strings.Join(page, ",") + "]"))

		// Right after the first listing of each of the first check's first
		// two rounds: one comment in it, and a newer one in the other. The
		// second race is what a re-read that does not compare would miss.
		reads++
		if reads == 1 || reads == 3 {
			other := pulls
			if r.URL.Path == pulls {
				other = issues
			}

			listings[r.URL.Path] = append(listings[r.URL.Path], stored{id: reads + 1, updated: fmt.Sprintf("2026-09-27T00:00:0%dZ", reads)})
			listings[other] = append(listings[other], stored{id: reads + 2, updated: fmt.Sprintf("2026-09-27T00:00:0%dZ", reads+1)})
		}
	}))
}

// TestGitHubCommentsCheckGivesUpOnListingsThatNeverSettle: rather than report
// a moment no listing pair agreed on, the check fails and the next one tries.
func TestGitHubCommentsCheckGivesUpOnListingsThatNeverSettle(t *testing.T) {
	var reads atomic.Int32

	connection := githubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		id := reads.Add(1)
		_, _ = fmt.Fprintf(w, `[{"id":%d,"body":"/go","updated_at":"2026-09-27T00:00:00Z","user":{"login":"alice"},"issue_url":"https://x/issues/9","html_url":"https://x/issues/9#c"}]`, id)
	})

	source := map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "body": "^/go", "kinds": []any{"review", "issue"}}

	versions, err := githubCommentsCheck(context.Background(), source, map[string]any{"updated": "2026-09-26T00:00:00Z"}, nil)
	if err == nil || !strings.Contains(err.Error(), "kept changing") || versions != nil {
		t.Errorf("%v, %v; want the check refused", versions, err)
	}

	if want := int32(2 * (commentSnapshotRounds + 1)); reads.Load() != want {
		t.Errorf("%d reads, want %d: every round, and no more", reads.Load(), want)
	}
}

// TestGitHubCommentsCheckSeesACommentGitHubListsLate: GitHub can list a comment after a newer one is already the cursor, and since: the cursor exactly would pass it for good.
func TestGitHubCommentsCheckSeesACommentGitHubListsLate(t *testing.T) {
	newer := `{"id":2,"body":"/go","updated_at":"2026-09-27T00:10:00Z","user":{"login":"alice"},"issue_url":"https://x/issues/9","html_url":"https://x/issues/9#c"}`
	late := `{"id":1,"body":"/go","updated_at":"2026-09-27T00:08:00Z","user":{"login":"alice"},"issue_url":"https://x/issues/9","html_url":"https://x/issues/9#c"}`

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		var page []string

		since := r.URL.Query().Get("since")
		if since <= "2026-09-27T00:10:00Z" {
			page = append(page, newer)
		}

		if since <= "2026-09-27T00:08:00Z" {
			page = append(page, late)
		}

		_, _ = w.Write([]byte("[" + strings.Join(page, ",") + "]"))
	})

	source := map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "body": "^/go", "kinds": []any{"issue"}}
	cursor := map[string]any{"id": "2", "kind": "issue", "number": "9", "updated": "2026-09-27T00:10:00Z"}

	versions, err := githubCommentsCheck(context.Background(), source, cursor, nil)
	if err != nil {
		t.Fatal(err)
	}

	ids := make([]string, 0, len(versions))
	for _, version := range versions {
		ids = append(ids, versionField(version, "id"))
	}

	if !slices.Contains(ids, "1") {
		t.Errorf("versions %v, want the late comment 1 among them", ids)
	}

	// The cursor stays the newest: the late comment sorts before it, not after.
	if len(ids) == 0 || ids[len(ids)-1] != "2" {
		t.Errorf("versions %v, want the cursor's comment 2 last", ids)
	}
}

// TestGitHubCommentsCheckKeepsTheCursorAhead: the overlap lists comments older than the cursor, and when the cursor's own comment is no longer listed (deleted, reacted, edited away) the newest of them would be the next cursor, a step back that reads as a change.
func TestGitHubCommentsCheckKeepsTheCursorAhead(t *testing.T) {
	older := `{"id":1,"body":"/go","updated_at":"2026-09-27T00:08:00Z","user":{"login":"alice"},"issue_url":"https://x/issues/9","html_url":"https://x/issues/9#c"}`

	connection := githubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("[" + older + "]"))
	})

	source := map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint, "body": "^/go", "kinds": []any{"issue"}}
	cursor := map[string]any{"id": "2", "kind": "issue", "number": "9", "updated": "2026-09-27T00:10:00Z"}

	versions, err := githubCommentsCheck(context.Background(), source, cursor, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(versions) == 0 || !maps.Equal(versions[len(versions)-1], cursor) {
		t.Errorf("versions %v, want the cursor %v last", versions, cursor)
	}
}

// TestGitHubVersionNumbersMustBeDecimal: an id, number or commit is spliced into an API path, so a version pinned with `..` or a slash in it would steer a request carrying the token at another endpoint. GitHub mints only decimals, so anything else names nothing and no request is made.
func TestGitHubVersionNumbersMustBeDecimal(t *testing.T) {
	var (
		mu   sync.Mutex
		sent []string
	)

	connection := githubServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sent = append(sent, r.Method+" "+r.URL.Path)
		mu.Unlock()

		_, _ = w.Write([]byte(`{"id":1,"head":{"sha":"abc"}}`))
	})
	source := map[string]any{"repo": "acme/app", "token_env": connection.TokenEnv, "endpoint": connection.Endpoint}

	for name, in := range map[string]func() error{
		"comment number": func() error {
			return githubCommentsIn(context.Background(), source, map[string]any{"id": "1", "kind": "issue", "number": ".."}, t.TempDir())
		},
		"comment id": func() error {
			return githubCommentsIn(context.Background(), source, map[string]any{"id": "..", "kind": "issue", "number": "7"}, t.TempDir())
		},
		"pull request number": func() error {
			return githubPRsIn(context.Background(), source, map[string]any{"number": "7/../../../user", "sha": headA}, t.TempDir())
		},
		"pull request sha": func() error {
			return githubPRsIn(context.Background(), source, map[string]any{"number": "7", "sha": "x/../../user"}, t.TempDir())
		},
		"comment put": func() error {
			dir := t.TempDir()
			_ = os.WriteFile(filepath.Join(dir, "body.md"), []byte("hi"), 0o600)
			inputs := PutInputs{Names: []string{"said"}, Versions: map[string]map[string]any{"said": {"id": "1", "kind": "issue", "number": "..", "updated": "t"}}}
			_, err := githubCommentOut(context.Background(), source, map[string]any{"body_file": "body.md"}, inputs, dir)

			return err
		},
	} {
		err := in()
		if err == nil {
			t.Errorf("%s: in() succeeded, want a refusal", name)
		}
	}

	if len(sent) != 0 {
		t.Errorf("sent %q, want no request for a version naming no decimal id", sent)
	}
}

// token_env may name a key of the resource's secrets: map; the resolved value wins over a daemon variable of the same name, which the step never asked for.
func TestGitHubTokenComesFromTheResourcesSecretsFirst(t *testing.T) {
	t.Setenv("RESOURCE_TEST_SECRET_TOKEN", "from-the-daemon")

	ctx := shell.WithSecretEnv(t.Context(), map[string]string{"RESOURCE_TEST_SECRET_TOKEN": "from-the-secret"})

	client, err := newGitHubClient(ctx, config.GitHubConnection{TokenEnv: "RESOURCE_TEST_SECRET_TOKEN"})
	if err != nil {
		t.Fatalf("newGitHubClient: %v", err)
	}

	if client.token != "from-the-secret" {
		t.Errorf("token = %q, want the resolved secret", client.token)
	}
}

func TestAReviewAnsweringACommentLandsOnTheHeadTheCommentWasSeenAt(t *testing.T) {
	got := targetOf("command", map[string]any{"kind": "issue", "id": "9", "number": "7", "sha": "abc123"})
	if got.number != "7" || got.sha != "abc123" {
		t.Errorf("%+v; want #7 at abc123", got)
	}

	if old := targetOf("command", map[string]any{"kind": "issue", "id": "9", "number": "7"}); old.sha != "" {
		t.Errorf("%+v; a version with no recorded head names no commit", old)
	}
}
