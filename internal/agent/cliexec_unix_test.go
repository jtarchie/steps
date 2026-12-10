//go:build unix

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/events"
)

// A CLI that reports its result and exits while a child it started still holds stdout is done: the parse stops once the CLI has exited, rather than at the step's timeout, and the child dies with the step.
func TestCLIExecEndsWhenTheCLIExitsDespiteAChildHoldingStdout(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	script := "#!/bin/sh\ncat > /dev/null\n" +
		`printf '%s\n' '` + cliInitEventJSON(nil) + "'\n" +
		`printf '%s\n' '{"type":"result","subtype":"success","result":"answered","num_turns":1,"is_error":false}'` + "\n" +
		"sleep 1000 &\necho $! > " + pidFile + "\n"

	err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o700) //nolint:gosec // a test stub must be executable
	if err != nil {
		t.Fatalf("writing the fake cli: %v", err)
	}

	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	pid := -1

	t.Cleanup(func() {
		if pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	// Generous on purpose: the assertion only has to tell "ended with the CLI, plus its wait delay" from "waited out the timeout".
	const timeout = 2 * time.Minute

	ctx := events.WithOutput(t.Context(), events.Output{Headless: true})
	start := time.Now()

	res, err := runCLIConversation(ctx, cliPrepared(t, nil), timeout)
	elapsed := time.Since(start)

	raw, readErr := os.ReadFile(pidFile) //nolint:gosec // the test's own temp file
	if readErr != nil {
		t.Fatalf("the fake cli never started its child: %v", readErr)
	}

	pid, err2 := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err2 != nil {
		t.Fatal(err2)
	}

	if err != nil {
		t.Fatalf("err = %v, want the CLI's reported result", err)
	}

	if res.text != "answered" {
		t.Errorf("text = %q, want the result the CLI reported", res.text)
	}

	if elapsed > timeout/2 {
		t.Errorf("the step took %s, want it to end shortly after the CLI exited rather than at its %s timeout", elapsed, timeout)
	}

	// The sleeper is reaped by init once killed, which takes a moment; a live one would still be here in a thousand seconds.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Errorf("the CLI's child %d outlived the step", pid)
}
