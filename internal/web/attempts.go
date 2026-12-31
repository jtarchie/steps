package web

// A limit on guessing passwords, since bcrypt alone only prices a guess.

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
)

const (
	// retryAfterKey is where credentialed leaves how long a refused Basic pair must wait.
	retryAfterKey = "steps.retry_after"
	// freeAttempts is how many failures in a row one source has at one account before it waits: a page opening on a cold cache sends several at once, all counted until the first is verified.
	freeAttempts = 20
	// freeAttemptsAnywhere is the same for the account from every source together, high enough that a stranger must work to slow its owner.
	freeAttemptsAnywhere = 200
	// maxAttemptWait bounds the wait, so a lockout somebody else caused is never more than this.
	maxAttemptWait = time.Minute
	// attemptMemory is how long after its last failure a count is kept.
	attemptMemory = 15 * time.Minute
	// maxAttemptKeys bounds the table; a full one is emptied, which costs a guesser that many guesses to arrange.
	maxAttemptKeys = 10_000
)

// attempts counts failed sign-ins, for names that exist and names that do not alike: a limit only real accounts had would say which are real.
type attempts struct {
	mu     sync.Mutex
	counts map[string]attempt
	// now is time.Now outside a test that holds the clock still.
	now func() time.Time
}

func (a *attempts) clock() time.Time {
	if a.now != nil {
		return a.now()
	}

	return time.Now()
}

type attempt struct {
	failed int
	last   time.Time
}

// start counts an attempt under keys (the account from one source, then the account from anywhere), or says how long until one is allowed, counting nothing.
func (a *attempts) start(now time.Time, keys []string) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.counts == nil || len(a.counts) >= maxAttemptKeys {
		a.counts = map[string]attempt{}
	}

	var wait time.Duration

	for i, key := range keys {
		seen := a.counts[key]
		if now.Sub(seen.last) >= attemptMemory {
			delete(a.counts, key)

			continue
		}

		over := seen.failed - []int{freeAttempts, freeAttemptsAnywhere}[i]
		if over >= 0 {
			wait = max(wait, seen.last.Add(min(time.Second<<min(over, 6), maxAttemptWait)).Sub(now))
		}
	}

	if wait > 0 {
		return wait
	}

	for _, key := range keys {
		a.counts[key] = attempt{failed: a.counts[key].failed + 1, last: now}
	}

	return 0
}

// forgive forgets the failures behind a sign-in that worked.
func (a *attempts) forgive(keys []string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	for _, key := range keys {
		delete(a.counts, key)
	}
}

func retryAfter(c *echo.Context, wait time.Duration) {
	c.Response().Header().Set(echo.HeaderRetryAfter, strconv.Itoa(int(math.Ceil(wait.Seconds()))))
}

func tooManyAttempts(c *echo.Context, wait time.Duration) error {
	retryAfter(c, wait)

	return echo.NewHTTPError(http.StatusTooManyRequests, "too many failed sign-ins; try again shortly")
}
