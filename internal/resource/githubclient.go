package resource

// The HTTP half of the github-* types: authentication, retries, conditional
// requests, and GitHub's error shape. Nothing here knows what a pull request
// is; github.go does.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
)

const (
	githubJSON    = "application/vnd.github+json"
	githubDiff    = "application/vnd.github.diff"
	githubVersion = "2022-11-28"
	// githubFetchTimeout is a tarball download; one API request gets apiCallTimeout.
	githubFetchTimeout = 30 * time.Minute
)

var errGitHubToken = errors.New("no GitHub token")

type githubClient struct {
	api     string
	graphql string
	token   string
	// cacheKey keeps two tokens' conditional requests apart: an ETag is an
	// answer to one identity, and a private repository answers two
	// differently.
	cacheKey string
}

// newGitHubClient reads the token from the resource's resolved secrets first, so token_env may name a secrets: key, and from the daemon's environment otherwise.
func newGitHubClient(ctx context.Context, connection config.GitHubConnection) (*githubClient, error) {
	token, ok := shell.SecretEnv(ctx)[connection.Token()]
	if !ok {
		token = os.Getenv(connection.Token())
	}

	if token == "" {
		return nil, fmt.Errorf("%w: $%s is not set (source.token_env)", errGitHubToken, connection.Token())
	}

	api := connection.API()
	graphql := api + "/graphql"

	// A GitHub Enterprise Server serves REST under /api/v3 and GraphQL beside it.
	if host, ok := strings.CutSuffix(api, "/api/v3"); ok {
		graphql = host + "/api/graphql"
	}

	sum := sha256.Sum256([]byte(token))

	return &githubClient{api: api, graphql: graphql, token: token, cacheKey: hex.EncodeToString(sum[:8])}, nil
}

// get is a REST GET relative to the API base, answered from the conditional
// cache when GitHub says nothing changed — which costs no rate limit.
func (c *githubClient) get(ctx context.Context, path, accept string) (apiReply, error) {
	return c.send(ctx, http.MethodGet, c.api+path, accept, nil)
}

func (c *githubClient) send(ctx context.Context, method, target, accept string, payload any) (apiReply, error) {
	encoded, err := encodePayload(payload)
	if err != nil {
		return apiReply{}, fmt.Errorf("%s %s: %w", method, target, err)
	}

	accept = cmpOr(accept, githubJSON)
	cacheKey := c.cacheKey + " " + accept + " " + target
	cached, hasCached := githubETags.lookup(cacheKey)

	var waited time.Duration

	for attempt := 0; ; attempt++ {
		reply, etag, wait, err := c.once(retryContext(ctx, attempt, waited), method, target, accept, encoded, cached.etag)
		if err != nil {
			return apiReply{}, err
		}

		if reply.status == http.StatusNotModified && hasCached {
			return apiReply{status: http.StatusOK, body: cached.body}, nil
		}

		if !worthRetrying(method, reply.status, wait, attempt) {
			rememberETag(cacheKey, method, reply, etag)

			return reply, nil
		}

		err = sleepCtx(ctx, wait)
		if err != nil {
			return apiReply{}, fmt.Errorf("%s %s: %w", method, target, err)
		}

		waited += wait
	}
}

func rememberETag(cacheKey, method string, reply apiReply, etag string) {
	if method == http.MethodGet && reply.status == http.StatusOK && etag != "" {
		githubETags.store(cacheKey, etagEntry{etag: etag, body: reply.body})
	}
}

func encodePayload(payload any) ([]byte, error) {
	if payload == nil {
		return nil, nil
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	return encoded, nil
}

// once sends one request. retryAfter is how long to wait before sending it
// again, or negative when GitHub asked for longer than is worth waiting.
func (c *githubClient) once(ctx context.Context, method, target, accept string, payload []byte, etag string) (apiReply, string, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, apiCallTimeout)
	defer cancel()

	request, err := c.request(ctx, method, target, accept, payload)
	if err != nil {
		return apiReply{}, "", 0, err
	}

	if etag != "" {
		request.Header.Set("If-None-Match", etag)
	}

	response, err := apiHTTP.Do(request)
	if err != nil {
		return apiReply{}, "", 0, fmt.Errorf("%s %s: %w", method, target, err)
	}

	defer func() { _ = response.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(response.Body, apiMaxBody+1))
	if err != nil {
		return apiReply{}, "", 0, fmt.Errorf("%s %s: reading the answer: %w", method, target, err)
	}

	if len(body) > apiMaxBody {
		return apiReply{}, "", 0, fmt.Errorf("%s %s: the answer is larger than %d bytes", method, target, apiMaxBody)
	}

	return apiReply{status: response.StatusCode, body: body}, response.Header.Get("ETag"), retryDelay(response.Header, attemptBackoff), nil
}

func (c *githubClient) request(ctx context.Context, method, target, accept string, payload []byte) (*http.Request, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}

	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, target, err)
	}

	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Accept", accept)
	request.Header.Set("X-GitHub-Api-Version", githubVersion)
	request.Header.Set("User-Agent", "steps")

	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	return request, nil
}

// download streams a GET, for a tarball too large to hold. GitHub answers
// the tarball URL with a redirect to codeload; the client follows it, and
// drops the Authorization header on the way because the host changes — the
// redirect URL carries its own short-lived grant.
func (c *githubClient) download(ctx context.Context, path string) (io.ReadCloser, context.CancelFunc, error) {
	target := c.api + path

	var waited time.Duration

	for attempt := 0; ; attempt++ {
		fetchCtx, cancel := context.WithTimeout(retryContext(ctx, attempt, waited), githubFetchTimeout)

		request, err := c.request(fetchCtx, http.MethodGet, target, githubJSON, nil)
		if err != nil {
			cancel()

			return nil, nil, err
		}

		response, err := apiHTTP.Do(request)
		if err != nil {
			cancel()

			return nil, nil, fmt.Errorf("GET %s: %w", target, err)
		}

		if response.StatusCode == http.StatusOK {
			return response.Body, cancel, nil
		}

		body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<16))
		_ = response.Body.Close()

		cancel()

		wait := retryDelay(response.Header, attemptBackoff)
		if !worthRetrying(http.MethodGet, response.StatusCode, wait, attempt) {
			return nil, nil, githubFailure(http.MethodGet, path, apiReply{status: response.StatusCode, body: body})
		}

		err = sleepCtx(ctx, wait)
		if err != nil {
			return nil, nil, fmt.Errorf("GET %s: %w", target, err)
		}

		waited += wait
	}
}

// githubFailure turns an answer that was not the one asked for into an
// error carrying GitHub's own words, which name the actual problem far more
// often than the status does.
func githubFailure(method, path string, reply apiReply) error {
	var shaped struct {
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"errors"`
	}

	message := strings.TrimSpace(string(reply.body))

	if json.Unmarshal(reply.body, &shaped) == nil && shaped.Message != "" {
		var built strings.Builder

		built.WriteString(shaped.Message)

		for _, detail := range shaped.Errors {
			if said := cmpOr(detail.Message, detail.Code); said != "" {
				built.WriteString("; " + said)
			}
		}

		message = built.String()
	}

	return fmt.Errorf("github: %s %s: %d %s: %s", method, path, reply.status, http.StatusText(reply.status), truncate(message))
}

// getJSON is a GET that must answer 200 with a JSON document.
func (c *githubClient) getJSON(ctx context.Context, path string, out any) ([]byte, error) {
	reply, err := c.get(ctx, path, githubJSON)
	if err != nil {
		return nil, err
	}

	if reply.status != http.StatusOK {
		return nil, githubFailure(http.MethodGet, path, reply)
	}

	if out != nil {
		err = json.Unmarshal(reply.body, out)
		if err != nil {
			return nil, fmt.Errorf("github: GET %s: %w", path, err)
		}
	}

	return reply.body, nil
}

// login is the token's own user, which is what "@me" means.
func (c *githubClient) login(ctx context.Context) (string, error) {
	var user struct {
		Login string `json:"login"`
	}

	_, err := c.getJSON(ctx, "/user", &user)
	if err != nil {
		return "", err
	}

	return user.Login, nil
}

type etagEntry struct {
	etag string
	body []byte
}

// etagCache holds the last answer to each conditional GET. It is a cost saving and never a semantic one: a miss re-asks and gets the same answer, so the oldest may be dropped whenever it is full.
type etagCache struct {
	mu      sync.Mutex
	entries map[string]etagEntry
	order   []string
	bytes   int
}

const (
	etagCacheLimit = 512
	// etagCacheBudget bounds the bodies held in all; without it 512 cached diffs could each be apiMaxBody.
	etagCacheBudget = 64 << 20
	// etagMaxEntry is the largest answer cached: a bigger one would push out many small ones that are re-asked far more often.
	etagMaxEntry = 1 << 20
)

var githubETags = &etagCache{entries: map[string]etagEntry{}} //nolint:gochecknoglobals // one cache per process, as HTTP caches are

func (e *etagCache) lookup(key string) (etagEntry, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	entry, ok := e.entries[key]

	return entry, ok
}

func (e *etagCache) store(key string, entry etagEntry) {
	if len(entry.body) > etagMaxEntry {
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	e.remove(key)

	for len(e.order) > 0 && (len(e.entries) >= etagCacheLimit || e.bytes+len(entry.body) > etagCacheBudget) {
		e.remove(e.order[0])
	}

	e.entries[key] = entry
	e.order = append(e.order, key)
	e.bytes += len(entry.body)
}

func (e *etagCache) remove(key string) {
	old, ok := e.entries[key]
	if !ok {
		return
	}

	delete(e.entries, key)
	e.bytes -= len(old.body)
	e.order = slices.DeleteFunc(e.order, func(held string) bool { return held == key })
}
