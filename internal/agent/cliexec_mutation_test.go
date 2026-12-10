package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
)

func TestCLIEnvForwardsTheNamedAPIKey(t *testing.T) {
	t.Setenv("STEPS_TEST_CLIEXEC_KEY", "sekret")

	env := cliEnv(context.Background(), config.ResolvedInvocation{APIKeyEnv: "STEPS_TEST_CLIEXEC_KEY"}) //nolint:gosec // the name of a variable, not a credential
	if !slices.Contains(env, cliAPIKeyEnv+"=sekret") {
		t.Errorf("api_key_env named a set variable, but the child's environment has no %s", cliAPIKeyEnv)
	}
}

// The child is still writing when the parse gives up on an over-long line; without a drain it blocks on a full pipe and the step waits out its whole timeout.
func TestCLIExecDrainsAChildThatOutranTheParser(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake cli binaries are shell scripts")
	}

	dir := t.TempDir()
	script := "#!/bin/sh\ncat > /dev/null\n" +
		"head -c " + strconv.Itoa(cliStreamMaxLine+1024) + " /dev/zero | tr '\\0' a\nprintf '\\n'\n" +
		"head -c 1048576 /dev/zero | tr '\\0' b\nprintf '\\n'\n"

	err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o700) //nolint:gosec // a test stub must be executable
	if err != nil {
		t.Fatalf("writing the fake cli: %v", err)
	}

	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Generous on purpose: pumping ~2MB through tr took 18s on a loaded machine under -race, and the assertion only has to tell "ended with the child" from "waited out the timeout".
	const timeout = 3 * time.Minute

	start := time.Now()

	_, err = runCLIConversation(t.Context(), cliPrepared(t, nil), timeout)
	if err == nil || !strings.Contains(err.Error(), "reading claude output") {
		t.Fatalf("err = %v, want the over-long line reported as a read failure", err)
	}

	if elapsed := time.Since(start); elapsed > timeout/2 {
		t.Errorf("the step took %s to fail, want it to end when the child does rather than at its %s timeout", elapsed, timeout)
	}
}

// A CLI that exits 0 while a child it left holds stderr exited cleanly: os/exec's ErrWaitDelay is not what the CLI said.
func TestCLIExecReadsAWaitDelayAsTheCLIsOwnExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake cli binaries are shell scripts")
	}

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	script := "#!/bin/sh\ncat > /dev/null\nsleep 30 > /dev/null &\necho $! > " + pidFile + "\n"

	err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o700) //nolint:gosec // a test stub must be executable
	if err != nil {
		t.Fatalf("writing the fake cli: %v", err)
	}

	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	t.Cleanup(func() {
		raw, _ := os.ReadFile(pidFile) //nolint:gosec // the test's own temp file

		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			return
		}

		proc, err := os.FindProcess(pid)
		if err == nil {
			_ = proc.Kill()
		}
	})

	_, err = runCLIConversation(t.Context(), cliPrepared(t, nil), time.Minute)
	if err == nil || !strings.Contains(err.Error(), "exited cleanly without reporting a result") {
		t.Fatalf("err = %v, want the CLI's clean exit without a result", err)
	}
}

// os/exec's copy must never wait on the parser: a write with nobody reading returns, and what was written before close is all still read.
func TestCLIStdoutKeepsWhatWasWrittenBeforeClose(t *testing.T) {
	t.Parallel()

	out := newCLIStdout()

	for _, line := range []string{"one\n", "two\n"} {
		_, err := out.Write([]byte(line))
		if err != nil {
			t.Fatal(err)
		}
	}

	out.close()

	got, err := io.ReadAll(out)
	if err != nil || string(got) != "one\ntwo\n" {
		t.Errorf("read %q, %v; want both lines then EOF", got, err)
	}
}
