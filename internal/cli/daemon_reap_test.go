package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/workspace"
)

const cachedPipeline = "jobs:\n- name: build\n  plan:\n  - task: work\n    inputs: []\n    caches: [{path: .c}]\n    run: \"true\"\n"

// TestADestroyAnswersWhileItsCachesAreStillBeingReaped: the verbs' lock and the request wait on neither a docker that is slow to answer nor a large cache's removal; the root cache is out of reach the moment destroy answers, and gone once the reap behind it ends.
func TestADestroyAnswersWhileItsCachesAreStillBeingReaped(t *testing.T) {
	isolateLogins(t)

	held := servingDaemon(t)

	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	// Registered after servingDaemon's Close, so it runs first: Close waits for the reap.
	t.Cleanup(unblock)

	reaped := make(chan string, 1)
	held.reapDocker = func(_ context.Context, name string) {
		reaped <- name
		<-release
	}

	setPipeline(t, held, "doomed", cachedPipeline)

	root := held.exec.WorkspaceRoot
	entry := warmCache(t, root, "doomed")

	var err error

	done := make(chan error, 1)

	go func() { done <- held.Destroy(t.Context(), "doomed") }()

	select {
	case err = <-done:
		if err != nil {
			t.Fatalf("destroy: %v", err)
		}
	case <-time.After(10 * time.Second):
		unblock()
		<-done
		t.Fatal("destroy waited on the docker reap before answering")
	}

	select {
	case name := <-reaped:
		if name != "doomed" {
			t.Errorf("docker was asked to reap %q, want doomed", name)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a destroy never asked docker to reap the pipeline's caches")
	}

	_, err = os.Stat(entry)
	if !os.IsNotExist(err) {
		t.Errorf("the root cache is still where a set of the same name would find it: %v", err)
	}

	unblock()
	held.reaping.Wait()
	assertNoTrash(t, root)
}

// warmCache files a cache for the cachedPipeline's step under root, as a run would have.
func warmCache(t *testing.T, root, name string) string {
	t.Helper()

	entry := filepath.Join(root, "steps-task-caches", workspace.TaskCacheKey(name, "build", "work", ".c"))

	err := os.MkdirAll(entry, 0o750)
	if err == nil {
		err = os.WriteFile(filepath.Join(entry, "warm"), []byte("x"), 0o600)
	}

	if err != nil {
		t.Fatal(err)
	}

	return entry
}

func assertNoTrash(t *testing.T, root string) {
	t.Helper()

	left, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}

	for _, dirent := range left {
		if strings.HasPrefix(dirent.Name(), "b-") {
			t.Errorf("the reaped cache was left under the root at %s", dirent.Name())
		}
	}
}
