package shell

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/redact"
)

func TestAFailedScriptReportsItsLastLinesNotItself(t *testing.T) {
	t.Parallel()

	err := hostFailure(t, "set -e\necho starting\necho \"missing: $((40+2)).c\" >&2\nexit 3")

	if want := "command failed: exit status 3\nmissing: 42.c"; err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}

	if !IsExitError(err) || exitCodeOf(err) != 3 {
		t.Errorf("err = %v no longer classifies as the command's own exit 3", err)
	}
}

func TestAFailedOneLinerIsNamed(t *testing.T) {
	t.Parallel()

	if got := hostFailure(t, "exit 2").Error(); got != `command "exit 2" failed: exit status 2` {
		t.Errorf("err = %q", got)
	}
}

func TestACommandWithNoStderrReportsItsStdout(t *testing.T) {
	t.Parallel()

	if got := hostFailure(t, "echo \"FAIL $((40+2))\"\nexit 1").Error(); got != "command failed: exit status 1\nFAIL 42" {
		t.Errorf("err = %q", got)
	}
}

func TestACapturedStreamStaysOutOfTheError(t *testing.T) {
	t.Parallel()

	_, err := RunCapture(context.Background(), HostRunner{cwd: t.TempDir()}, "echo payload\necho reason >&2\nexit 1")
	if err == nil || strings.Contains(err.Error(), "payload") || !strings.HasSuffix(err.Error(), "\nreason") {
		t.Errorf("err = %v, want the streamed stderr and not the captured stdout", err)
	}
}

func TestAnErrorsTailIsMasked(t *testing.T) {
	t.Parallel()

	secrets := &redact.Secrets{}
	ctx := redact.WithSecrets(context.Background(), secrets)
	secrets.Add("hunter2-hunter2")

	err := Run(ctx, HostRunner{cwd: t.TempDir()}, "echo token hunter2-\"\"hunter2\necho https://u:pa55word@example.com/r.git\nexit 1")
	if err == nil || strings.Contains(err.Error(), "hunter2-hunter2") || strings.Contains(err.Error(), "pa55word") {
		t.Errorf("err = %v, leaks a secret the output masked", err)
	}
}

func TestOutputTailBounds(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", tailWindow)

	for name, tc := range map[string]struct{ in, want string }{
		"the last lines only":             {"1\n2\n3\n4\n5\n6\n7\n", "3\n4\n5\n6\n7"},
		"blank lines are not lines":       {"a\n\n  \nb\n\n", "a\nb"},
		"colors and redraws go":           {"\x1b[31mred\x1b[0m\n10%\r90%\rdone\r\n", "red\ndone"},
		"a line past the bound ends it":   {strings.Repeat("y", tailBytes) + "\nwhy\n", "why"},
		"one long line is cut":            {strings.Repeat("y", tailBytes+9), strings.Repeat("y", tailBytes) + "..."},
		"a partial first line is dropped": {long + "\nwhy\n", "why"},
		"nothing whole in the window":     {long + long, ""},
		"nothing printed":                 {"", ""},
	} {
		var tail outputTail

		_, _ = tail.Write([]byte(tc.in))

		if got := tail.String(); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// %q spells a non-printing byte as an escape, so a mask that knows only the raw value would let the quoted one through, on a command that failed and on one that never started.
func TestAQuotedCommandsSecretIsMasked(t *testing.T) {
	t.Parallel()

	const secret = "hunter2\x1bhunter2"

	secrets := &redact.Secrets{}
	secrets.Add(secret)

	cmd := Command{Script: "login '" + secret + "'"}

	for name, err := range map[string]error{
		"failed":      CommandFailed(context.Background(), cmd, Result{Code: 1}, "", errors.New("exit status 1")),
		"not started": CommandNotStarted(context.Background(), cmd, errors.New("argument list too long")),
	} {
		if got := secrets.Error(err).Error(); strings.Contains(got, "hunter2") {
			t.Errorf("%s: %q carries the secret", name, got)
		}
	}

	err := CommandNotStarted(context.Background(), Command{Script: strings.Repeat("x", 200)}, errors.New("no"))
	if err.Error() != "command failed to start: no" {
		t.Errorf("err = %q, want a long script left out", err)
	}
}
