package resource

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
)

func checkFailureOf(t *testing.T, err error) *CheckFailure {
	t.Helper()

	var failure *CheckFailure
	if !errors.As(err, &failure) {
		t.Fatalf("err = %v, want a *CheckFailure", err)
	}

	return failure
}

func shellCheck(ctx context.Context, t *testing.T, script string) error {
	t.Helper()

	_, err := CheckVersions(ctx, Call{Type: config.ResourceType{Name: "flaky", Config: config.ResourceTypeConfig{Check: script}}})
	if err == nil {
		t.Fatal("a failing check succeeded")
	}

	return err
}

func TestAFailingCheckReportsItsStatusAndStderrNotItsScript(t *testing.T) {
	t.Parallel()

	err := shellCheck(t.Context(), t, `echo "fatal: no route $((40+2))" >&2; exit 128`)

	if want := "check \"flaky\" exited with status 128\nfatal: no route 42"; err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}

	if !shell.IsExitError(err) {
		t.Errorf("err = %v no longer classifies as the command's own exit", err)
	}

	failure := checkFailureOf(t, err)
	if failure.Code != 128 {
		t.Errorf("Code = %d, want 128", failure.Code)
	}
}

func TestAFailingCheckWithNoStderrIsItsStatusAlone(t *testing.T) {
	t.Parallel()

	err := shellCheck(t.Context(), t, "exit 2")
	if err.Error() != `check "flaky" exited with status 2` {
		t.Errorf("err = %q", err)
	}
}

func TestAKilledCheckSaysSoRatherThanStatusMinusOne(t *testing.T) {
	t.Parallel()

	err := shellCheck(t.Context(), t, `echo "out of memory" >&2; kill -9 $$`)
	if err.Error() != "check \"flaky\" was killed by a signal\nout of memory" {
		t.Errorf("err = %q", err)
	}
}

func TestAFailingCheckKeepsTheTailOfALongStderr(t *testing.T) {
	t.Parallel()

	err := shellCheck(t.Context(), t, `i=0; while [ $i -lt 400 ]; do echo "noise line $i" >&2; i=$((i+1)); done; echo "the reason" >&2; exit 5`)
	failure := checkFailureOf(t, err)

	if !strings.HasPrefix(err.Error(), "check \"flaky\" exited with status 5\n...\n") || !strings.HasSuffix(failure.Stderr, "\nthe reason") {
		t.Errorf("err = %q, want the status, a cut marker, and the last lines", err)
	}

	if len(failure.Stderr) > checkStderrTail+len("...\n") || strings.Contains(failure.Stderr, "noise line 0\n") {
		t.Errorf("kept %d bytes of stderr, want at most the last %d", len(failure.Stderr), checkStderrTail)
	}

	if !strings.HasPrefix(strings.TrimPrefix(failure.Stderr, "...\n"), "noise line ") {
		t.Errorf("the tail starts mid-line: %q", failure.Stderr[:40])
	}
}

// A credential in a URL that the tail's cut lands inside: masked before the cut, or the cut leaves userinfo with no scheme for the mask to recognise.
func TestAFailingChecksStderrIsMaskedBeforeItIsCut(t *testing.T) {
	t.Parallel()

	afterScheme := "bot:s3cr3t-token@example.com/repo "
	padding := strings.Repeat("x", checkStderrTail-len(afterScheme))
	err := shellCheck(t.Context(), t, `printf 'fatal: https://`+afterScheme+padding+`' >&2; exit 1`)

	if strings.Contains(err.Error(), "s3cr3t-token") {
		t.Errorf("err keeps the credential: %q", err)
	}
}

func TestACancelledCheckIsNotACheckFailure(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	err := shellCheck(ctx, t, "echo started >&2; exec sleep 10")

	var failure *CheckFailure
	if errors.As(err, &failure) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the cancellation, not a check failure", err)
	}
}

func TestAFailingConcourseCheckReportsItsStderr(t *testing.T) {
	t.Parallel()

	call := Call{Type: config.ResourceType{Name: "git", Config: config.ResourceTypeConfig{Check: `cat >/dev/null; echo "fatal: repository not found" >&2; exit 1`}}}

	_, err := runConcourseCheck(t.Context(), call, shell.RunnerSpec{}, "{}")
	if want := "check \"git\" exited with status 1\nfatal: repository not found"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
}
