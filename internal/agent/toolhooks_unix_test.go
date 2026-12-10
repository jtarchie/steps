//go:build unix

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// An operator's hook that runs out of time takes what it started with it: a grandchild left running would outlive every call on the daemon's machine.
func TestAnOperatorsHookThatTimesOutTakesItsChildrenWithIt(t *testing.T) {
	t.Parallel()

	pidFile := filepath.Join(t.TempDir(), "pid")

	hooked := withToolHooks("t", nil, hookSet{pre: []toolHook{{label: "--tool-hook-pre[0]", run: "sleep 60 & echo $! > " + pidFile + "; wait", timeout: 2 * time.Second, host: true}}}, func(context.Context, map[string]any, toolEnv) map[string]any {
		t.Error("the call ran past a hook that ran out of time")

		return nil
	})

	if got := hooked(t.Context(), nil, toolEnv{}); got[HookKey] != "--tool-hook-pre[0]" {
		t.Fatalf("a hook that ran out of time must refuse: %v", got)
	}

	raw, err := os.ReadFile(pidFile) //nolint:gosec // the test's own temp file
	if err != nil {
		t.Fatalf("the hook never started its child: %v", err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}

	// The grandchild is reaped by init once killed, which takes a moment; a live one would still be here in a minute.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	_ = syscall.Kill(pid, syscall.SIGKILL)

	t.Errorf("the hook's child %d outlived the hook", pid)
}

// A hook that exits 0 with a child still holding its stdout said yes: os/exec's ErrWaitDelay is not a hook that could not run.
func TestAnOperatorsHookThatLeavesAChildBehindStillAllows(t *testing.T) {
	t.Parallel()

	pidFile := filepath.Join(t.TempDir(), "pid")
	ran := false

	hooked := withToolHooks("t", nil, hookSet{pre: []toolHook{{label: "--tool-hook-pre[0]", run: "sleep 30 & echo $! > " + pidFile, timeout: 20 * time.Second, host: true}}}, func(context.Context, map[string]any, toolEnv) map[string]any {
		ran = true

		return map[string]any{"stdout": "ok"}
	})

	t.Cleanup(func() {
		raw, _ := os.ReadFile(pidFile) //nolint:gosec // the test's own temp file

		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	if got := hooked(t.Context(), nil, toolEnv{}); !ran || got["stdout"] != "ok" {
		t.Errorf("a hook that exited 0 refused the call: %v", got)
	}
}
