package shell

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// selfExecSites is every file that starts its own binary again, and why it cannot recurse: a test binary re-run without a guard reruns its suite, which is how the 2026-12-12 fork bomb happened.
var selfExecSites = map[string]int{ //nolint:gochecknoglobals // the reviewed list
	"internal/shell/sandbox.go":              1, // only after RegisterSandboxHelper
	"internal/shell/sandbox_test.go":         2, // a comment naming it, and the proof an unregistered binary is refused
	"e2e/e2e_sandbox_reexec_test.go":         1, // the child is under STEPS_E2E_NO_REENTRY
	"e2e/fakeprovider_test.go":               1, // the one test it runs skips without its env
	"internal/cli/signal_unix_test.go":       1, // the helper blocks on select{} before it could spawn
	"internal/testdocker/testdocker_test.go": 3, // each child returns under TESTDOCKER_CHILD
	"internal/mcp/stdio_test.go":             1, // TestMain serves the marker before m.Run
}

func TestEverySelfExecIsReviewed(t *testing.T) {
	t.Parallel()

	seen, err := selfExecCounts(filepath.Join("..", ".."))
	if err != nil || len(seen) < 500 {
		t.Fatalf("scanned %d files, %v: the walk has stopped seeing the module", len(seen), err)
	}

	for file, got := range seen {
		if got != selfExecSites[file] {
			t.Errorf("%s starts its own binary %d times, reviewed %d: a re-executed test binary must not reach m.Run or the test that spawned it; guard it, then update selfExecSites", file, got, selfExecSites[file])
		}
	}

	for file, want := range selfExecSites {
		if _, ok := seen[file]; !ok {
			t.Errorf("%s is in selfExecSites (%d) but was not scanned: drop it", file, want)
		}
	}
}

// selfExecCounts maps every .go file under root to how often it names its own binary; the needles are split so this file does not count itself.
func selfExecCounts(root string) (map[string]int, error) {
	needles := []string{"os." + "Executable()", "os." + "Args[0]", "/proc/" + "self/exe"}
	seen := map[string]int{}

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.IsDir() {
			if path != root && skippedDir(entry.Name()) {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		src, err := os.ReadFile(path) //nolint:gosec // this module's own source
		if err != nil {
			return fmt.Errorf("reading %s: %w", path, err)
		}

		rel, _ := filepath.Rel(root, path)
		for _, needle := range needles {
			seen[filepath.ToSlash(rel)] += strings.Count(string(src), needle)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walking %s: %w", root, err)
	}

	return seen, nil
}

func skippedDir(name string) bool {
	return strings.HasPrefix(name, ".") || name == "testdata" || name == "vendor" || name == "node_modules"
}
