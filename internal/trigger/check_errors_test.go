package trigger

// A failing check used to leave nothing behind but a log line on whichever
// machine runs the daemon, and a resource whose last-checked time merely
// stopped moving reads as a quiet one.

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/store"
)

// checkErrorFor is the recorded reason for one resource, or "" when nothing is
// recorded.
func checkErrorFor(t *testing.T, st store.Store, resource string) string {
	t.Helper()

	errs, err := st.CheckErrors(t.Context())
	if err != nil {
		t.Fatalf("CheckErrors: %v", err)
	}

	for _, row := range errs {
		if row.Name == resource {
			return row.Message
		}
	}

	return ""
}

// TestAFailingCheckIsRecordedAndClearedWhenItRecovers is the whole seam: the
// poller has the reason and the store has the row, and nothing carried one to
// the other.
func TestAFailingCheckIsRecordedAndClearedWhenItRecovers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	versions := filepath.Join(dir, "versions.json")

	cfg := loadConfig(t, dir, strings.Replace(pollFeed, "VERSIONS", versions, 1))
	st := mustOpenStore(t, dir)

	// The file the check cats does not exist yet, so the check exits nonzero.
	_, err := pollOnce(t.Context(), cfg, st)
	if err == nil {
		t.Fatal("a check against a missing file succeeded")
	}

	reason := checkErrorFor(t, st, "items")
	if reason == "" {
		t.Fatal("a failing check recorded no reason")
	}

	// The row is keyed by the resource; the reason itself leads with what the command did.
	if !strings.HasPrefix(reason, `check "feed" exited with status 1`) {
		t.Errorf("recorded reason %q does not lead with the check's status", reason)
	}

	writeVersions(t, versions, `[{"n":"1"}]`)

	_, err = pollOnce(t.Context(), cfg, st)
	if err != nil {
		t.Fatalf("poll after recovery: %v", err)
	}

	if reason := checkErrorFor(t, st, "items"); reason != "" {
		t.Errorf("a recovered resource is still reported as failing: %q", reason)
	}
}

// A failing check's stderr reaches the store, so a credential it echoes must not: a registered secret, and a URL's userinfo, which nothing registered.
func TestAFailingChecksStderrKeepsItsCredentialsOutOfTheStore(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := loadConfig(t, dir, strings.Replace(pollFeed, "cat VERSIONS", `echo "token hunter2-token rejected by https://bot:s3cr3t-pass@example.com/repo" >&2; exit 1`, 1))
	st := mustOpenStore(t, dir)

	secrets := &redact.Secrets{}
	secrets.Add("hunter2-token")

	_, _ = pollOnce(redact.WithSecrets(t.Context(), secrets), cfg, st)

	reason := checkErrorFor(t, st, "items")
	if !strings.Contains(reason, "exited with status 1\ntoken ") {
		t.Fatalf("recorded reason %q does not carry the check's stderr", reason)
	}

	if strings.Contains(reason, "hunter2-token") || strings.Contains(reason, "s3cr3t-pass") {
		t.Errorf("recorded reason keeps a credential: %q", reason)
	}
}

// The stored reason is bounded at its head; a check that writes pages of stderr must still be stored with its status and its last line.
func TestALongFailingCheckIsStoredWithItsStatusAndReason(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := loadConfig(t, dir, strings.Replace(pollFeed, "cat VERSIONS", `i=0; while [ $i -lt 500 ]; do echo "noise line $i" >&2; i=$((i+1)); done; echo "the reason" >&2; exit 7`, 1))
	st := mustOpenStore(t, dir)

	_, _ = pollOnce(t.Context(), cfg, st)

	reason := checkErrorFor(t, st, "items")
	if !strings.HasPrefix(reason, `check "feed" exited with status 7`) || !strings.HasSuffix(reason, "\nthe reason") {
		t.Errorf("recorded reason lost its status or its reason: %q", reason)
	}
}

// TestShuttingDownDoesNotFileAnAlarm: cancelling the daemon cancels every
// check in flight, and filing what those return would leave the next start
// reporting the operator's own Ctrl-C as a broken pipeline.
func TestShuttingDownDoesNotFileAnAlarm(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	versions := filepath.Join(dir, "versions.json")
	writeVersions(t, versions, `[{"n":"1"}]`)

	cfg := loadConfig(t, dir, strings.Replace(pollFeed, "VERSIONS", versions, 1))
	st := mustOpenStore(t, dir)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _ = pollOnce(ctx, cfg, st)

	if reason := checkErrorFor(t, st, "items"); reason != "" {
		t.Errorf("a cancelled poll filed %q", reason)
	}
}
