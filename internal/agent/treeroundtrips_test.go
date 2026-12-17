package agent

// What one file tool call costs an agent whose tools run in a container: every script is a docker exec, and the per-exec cost is what made read_file several times a run_shell (steps#407).

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jtarchie/steps/internal/agent/tree"
	"github.com/jtarchie/steps/internal/shell"
)

type tripCountingRunner struct {
	shell.Runner
	trips atomic.Int64
}

func (r *tripCountingRunner) Exec(ctx context.Context, cmd shell.Command) (shell.Result, error) {
	r.trips.Add(1)

	return r.Runner.Exec(ctx, cmd) //nolint:wrapcheck // the runner's error is the command's
}

// TestContainerFileToolsCostFewRoundTrips runs the container tree's real scripts under this machine's sh and counts them. The bound is the regression guard: a path check that grows its own exec is a cost every call of every container step pays.
func TestContainerFileToolsCostFewRoundTrips(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	env, runner := countedContainerEnv(t, dir)

	cases := []struct {
		name string
		call func(context.Context, map[string]any, toolEnv) map[string]any
		args map[string]any
		want string
		max  int64
	}{
		{"read_file", execReadFile, map[string]any{"path": "main.go"}, "func main", 2},
		{"read_file with a range", execReadFile, map[string]any{"path": "main.go", "start_line": 3}, "func main", 3},
		{"list_dir", execListDir, map[string]any{"path": "."}, "main.go", 2},
		{"write_file over an existing file", execWriteFile, map[string]any{"path": "main.go", "content": "package main\n"}, "bytes_written", 2},
		{"write_file into new directories", execWriteFile, map[string]any{"path": "sub/fresh/deeper/new.txt", "content": "hello\n"}, "bytes_written", 2},
	}

	for _, tc := range cases {
		runner.trips.Store(0)

		result := tc.call(t.Context(), tc.args, env)
		if msg, failed := result[resultErrorKey]; failed {
			t.Fatalf("%s: %v", tc.name, msg)
		}

		if rendered := fmt.Sprint(result); !strings.Contains(rendered, tc.want) {
			t.Errorf("%s answered %s, want it to mention %q", tc.name, rendered, tc.want)
		}

		if got := runner.trips.Load(); got > tc.max {
			t.Errorf("%s made %d round trips into the container, want at most %d", tc.name, got, tc.max)
		}
	}

	body, err := fs.ReadFile(os.DirFS(dir), "sub/fresh/deeper/new.txt")
	if err != nil || string(body) != "hello\n" {
		t.Errorf("the nested write left %q, %v", body, err)
	}
}

// countedContainerEnv is a container step's tool env whose scripts run under this machine's sh, counted.
func countedContainerEnv(t *testing.T, dir string) (toolEnv, *tripCountingRunner) {
	t.Helper()

	err := os.MkdirAll(filepath.Join(dir, "sub"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	host, err := shell.NewRunner(shell.RunnerSpec{Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}

	runner := &tripCountingRunner{Runner: host}

	files, _, err := tree.ForStep(t.Context(), runner, "this machine", dir, nil, &tree.Lost{})
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := files.(tree.Container); !ok {
		t.Fatalf("ForStep answered %T, so nothing here goes through the container's scripts", files)
	}

	return toolEnv{dir: dir, runner: runner, tree: files, lost: &tree.Lost{}}, runner
}
