package venue

import (
	"context"
	"testing"

	"github.com/jtarchie/steps/internal/shell"
)

// A command killed by a signal over ssh:// reads as the machine ending it, the -1 asEvictionOf knows, never sshd's exit-status for one: that spelling is a number no signalled-exit check recognizes.
func TestSSHWorkerReportsASignalledCommandAsSignalled(t *testing.T) {
	t.Parallel()

	runner, err := openRunner(sshSpec(t, newTestSSHD(t), t.TempDir()))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	t.Cleanup(func() { _ = runner.Close() })

	_, _, code, err := shell.RunCaptureFull(context.Background(), runner, "kill -KILL $$")
	if err != nil {
		t.Fatalf("RunCaptureFull: %v", err)
	}

	if code != shell.SignalledExitCode {
		t.Errorf("exit code = %d, want %d for a command killed by a signal", code, shell.SignalledExitCode)
	}
}
