package testpostgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
)

func fakeStart(t *testing.T, errs ...error) *int {
	t.Helper()

	calls := 0
	orig := startDB
	startDB = func(*embeddedpostgres.EmbeddedPostgres) error {
		defer func() { calls++ }()

		if calls < len(errs) {
			return errs[calls]
		}

		return nil
	}

	t.Cleanup(func() { startDB = orig })
	fakeCanary(t, nil)
	fakeEUID(t, 1000)

	return &calls
}

func fakeEUID(t *testing.T, uid int) {
	t.Helper()

	orig := geteuid
	geteuid = func() int { return uid }

	t.Cleanup(func() { geteuid = orig })
}

func TestRootSkipsByDefault(t *testing.T) {
	t.Setenv(RequireEnv, "")
	calls := fakeStart(t)
	fakeEUID(t, 0)

	server, err := Start(nil)
	if !errors.Is(err, ErrUnavailable) || server != nil || *calls != 0 {
		t.Fatalf("Start as root = %v, %v after %d starts; want ErrUnavailable before any start", server, err, *calls)
	}
}

func TestRootFailsWhenRequired(t *testing.T) {
	t.Setenv(RequireEnv, "1")
	fakeStart(t)
	fakeEUID(t, 0)

	_, err := Start(nil)
	if err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want a failure that is not ErrUnavailable", err)
	}
}

func fakeCanary(t *testing.T, answer error) {
	t.Helper()

	orig := canary
	canary = func(context.Context, string) error { return answer }

	t.Cleanup(func() { canary = orig })
}

var errFetch = errors.New("error fetching postgres: unable to connect to repo1.maven.org")

func TestUnavailableSkipsByDefault(t *testing.T) {
	t.Setenv(RequireEnv, "")
	fakeStart(t, errFetch)

	_, err := Start(nil)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable so callers skip", err)
	}
}

func TestUnavailableFailsWhenRequired(t *testing.T) {
	t.Setenv(RequireEnv, "1")
	fakeStart(t, errFetch)

	_, err := Start(nil)
	if err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want a failure that is not ErrUnavailable", err)
	}
}

func TestTakenPortIsRetried(t *testing.T) {
	taken := errors.New("listen tcp: address already in use")
	calls := fakeStart(t, taken, taken)

	server, err := Start(nil)
	if err != nil || server == nil {
		t.Fatalf("Start = %v, %v; want success on the third attempt", server, err)
	}

	if *calls != 3 {
		t.Errorf("startDB calls = %d, want 3", *calls)
	}
}

func TestTakenPortGivesUpAfterThree(t *testing.T) {
	taken := errors.New("listen tcp: address already in use")
	calls := fakeStart(t, taken, taken, taken, taken)

	_, err := Start(nil)
	if err == nil || *calls != 3 {
		t.Fatalf("err = %v after %d calls, want an error after exactly 3", err, *calls)
	}
}

var errSum = fmt.Errorf("%w: it sums the bigints 200 and 200 as 7378697629483820646400", errMiscomputes)

func TestAServerThatCannotAddSkipsByDefault(t *testing.T) {
	t.Setenv(RequireEnv, "")
	fakeStart(t)
	fakeCanary(t, errSum)

	server, err := Start(nil)
	if !errors.Is(err, ErrUnavailable) || server != nil {
		t.Fatalf("Start = %v, %v; want no server and ErrUnavailable so callers skip", server, err)
	}
}

func TestAServerThatCannotAddFailsWhenRequired(t *testing.T) {
	t.Setenv(RequireEnv, "1")
	fakeStart(t)
	fakeCanary(t, errSum)

	_, err := Start(nil)
	if err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want a failure that is not ErrUnavailable", err)
	}
}

// A server that started and then refused a connection or a query is broken, not missing: reading it as unavailable would turn a real failure into a skipped tier.
func TestAServerThatStartedButCannotAnswerFails(t *testing.T) {
	t.Setenv(RequireEnv, "")
	fakeStart(t)
	fakeCanary(t, errors.New("asking the test postgres to add: connection refused"))

	server, err := Start(nil)
	if err == nil || errors.Is(err, ErrUnavailable) || server != nil {
		t.Fatalf("Start = %v, %v; want a failure that is not ErrUnavailable", server, err)
	}
}

// The marker is the seam to tools/stamp: a skip leaves it, so the stamp says the Postgres tier never ran.
func TestASkipLeavesTheMarker(t *testing.T) {
	t.Setenv(RequireEnv, "")

	marker := filepath.Join(t.TempDir(), "marker")
	t.Setenv(unavailableMarkerEnv, marker)
	fakeStart(t, errFetch)

	_, err := Start(nil)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}

	reason, err := os.ReadFile(marker) //nolint:gosec // a path under this test's own temp dir
	if err != nil || !strings.Contains(string(reason), "error fetching postgres") {
		t.Fatalf("a skipped Postgres tier left no marker saying why: %q, %v", reason, err)
	}
}
