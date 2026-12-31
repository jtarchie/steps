package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jtarchie/steps/internal/shell"
)

// The key a worker's URL names logs in to that worker, so a fenced step on this machine must not read it wherever the operator keeps it.
func TestAWorkersKeyIsHiddenFromAFencedStep(t *testing.T) {
	key := filepath.Join(t.TempDir(), "worker-key")

	err := os.WriteFile(key, []byte("private"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = WithWorkers(context.Background(), map[string]string{"box": "ssh://ci@box?identity=" + key})
	if err != nil {
		t.Fatal(err)
	}

	runner, err := shell.NewRunner(shell.RunnerSpec{Cwd: t.TempDir(), Sandbox: true})
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = runner.Close() }()

	out, _, code, err := shell.RunCaptureFull(context.Background(), runner, "cat "+key)
	if err != nil {
		t.Fatal(err)
	}

	if code == 0 {
		t.Errorf("a fenced step read the worker's key: %s", out)
	}
}
