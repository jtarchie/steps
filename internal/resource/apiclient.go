package resource

// What the HTTP API clients (github-*, linear-*) share: the answer shape, its bounds, and when and how long to wait before sending a request again.

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/jtarchie/steps/internal/httpspan"
)

const (
	// apiMaxBody bounds a JSON or diff answer read into memory. A GitHub tarball is streamed instead and bounded by what it unpacks to.
	apiMaxBody = 64 << 20
	// apiCallTimeout is one API request; a GitHub tarball gets githubFetchTimeout.
	apiCallTimeout = 2 * time.Minute
	// apiRetries is how many times a throttled or briefly-unavailable request is sent again, and apiMaxWait the longest Retry-After honored: a longer one is a rate limit, and waiting it out inside a poll would hold the poll hostage.
	apiRetries = 3
	apiMaxWait = 60 * time.Second
)

// apiHTTP is the GitHub, Linear and Slack clients' transport; their paths name repositories and endpoints, never a token.
var apiHTTP = &http.Client{Transport: httpspan.Transport(nil, httpspan.Path)} //nolint:gochecknoglobals // shared, as http.DefaultClient was, for its connection pool

type apiReply struct {
	status int
	body   []byte
}

func worthRetrying(method string, status int, wait time.Duration, attempt int) bool {
	return wait >= 0 && attempt < apiRetries && retryable(method, status)
}

// attemptBackoff is the wait when the server names none. A variable so a test can take it to zero.
var attemptBackoff = time.Second //nolint:gochecknoglobals // a test seam, read-only in production

// retryable is the statuses worth sending again. A POST only on 429, because a 502 after a comment was accepted would post it twice.
func retryable(method string, status int) bool {
	switch status {
	case http.StatusTooManyRequests:
		return true
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return method != http.MethodPost
	default:
		return false
	}
}

// retryDelay reads Retry-After in seconds, else fallback. Negative means longer than is worth waiting inside one stage.
func retryDelay(header http.Header, fallback time.Duration) time.Duration {
	raw := header.Get("Retry-After")
	if raw == "" {
		return fallback
	}

	seconds, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}

	wait := time.Duration(seconds) * time.Second
	if wait > apiMaxWait {
		return -1
	}

	return wait
}

// retryContext marks every attempt after the first, so its span says which resend it is and how long was waited before it.
func retryContext(ctx context.Context, attempt int, waited time.Duration) context.Context {
	if attempt == 0 {
		return ctx
	}

	return httpspan.Retry(ctx, attempt, waited)
}

func sleepCtx(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("%w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// truncate cuts a server's message to 500 bytes on a rune boundary, so one error line stays readable.
func truncate(message string) string {
	const limit = 500

	if len(message) <= limit {
		return message
	}

	cut := limit
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}

	return message[:cut] + "…"
}
