package venue

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/events"
)

// releasePins gives run's pins back when the test ends: a pinned entry counts against the bound a later eviction test sets for this process.
func releasePins(t *testing.T, holder, run string) {
	t.Helper()

	t.Cleanup(func() {
		err := Unpin(context.Background(), holder, run)
		if err != nil {
			t.Errorf("releasing the pins of %s: %v", run, err)
		}
	})
}

// TestAComposedTreeIsHeldAsAStepsOutputIs: it hashes as the same tree here would (Pull proves it), carries every part and each empty directory, and is pinned against another session's eviction.
func TestAComposedTreeIsHeldAsAStepsOutputIs(t *testing.T) {
	worker := localWorker(t, t.TempDir()).Worker

	scopeEviction(t, 8<<30, time.Hour)

	ctx := events.WithRunID(t.Context(), "RUN-COMPOSE")
	first, holder := holdAs(ctx, t, worker, "echo one > out/word; head -c 65536 /dev/urandom > out/blob")
	second, _ := holdAs(ctx, t, worker, "echo two > out/word; ln -s word out/link; chmod +x out/word")

	releasePins(t, holder, "RUN-COMPOSE")

	digest, err := Compose(t.Context(), holder, "RUN-COMPOSE", map[string]string{"a": first, "b/deep": second, "nothing": ""})
	if err != nil {
		t.Fatalf("Compose: %v", err)
	}

	evictAll(t, worker)

	dst := t.TempDir()

	_, err = Pull(t.Context(), holder, digest, dst)
	if err != nil {
		t.Fatalf("Pull of the composed tree: %v", err)
	}

	for file, want := range map[string]string{"a/word": "one\n", "b/deep/word": "two\n", "b/deep/link": "two\n"} {
		body, err := os.ReadFile(filepath.Join(dst, file)) //nolint:gosec // under t.TempDir()
		if err != nil || string(body) != want {
			t.Errorf("%s reads %q, %v; want %q", file, body, err, want)
		}
	}

	info, err := os.Stat(filepath.Join(dst, "nothing"))
	if err != nil || !info.IsDir() {
		t.Errorf("the empty part: %v, %v", info, err)
	}
}

// TestComposeRefusesAPartThatIsNotTheTreeFiled: a part evicted, and one somebody edited in its volume, both fail rather than file the wrong bytes under a good name.
func TestComposeRefusesAPartThatIsNotTheTreeFiled(t *testing.T) {
	worker := localWorker(t, t.TempDir()).Worker

	scopeEviction(t, 8<<30, time.Hour)

	digest, holder := holdUnderRun(t, worker, "RUN-TAMPER")
	releasePins(t, holder, "RUN-TAMPER")

	_, err := Compose(t.Context(), holder, "RUN-TAMPER", map[string]string{"a": digest, "b": strings.Repeat("0", 64)})
	if !errors.Is(err, errNotHeld) {
		t.Errorf("Compose with a part nobody holds = %v, want errNotHeld", err)
	}

	volume, err := exec.CommandContext(t.Context(), "docker", "volume", "ls", "--format", `{{.Label "`+cacheData+`"}}`, "--filter", "label="+cacheDigest+"="+digest, "--filter", "label="+cacheLabel+"=alias").Output() //nolint:gosec // a digest this test made
	if err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // the volume named above
	out, err := exec.CommandContext(t.Context(), "docker", "run", "--rm", "-v", strings.TrimSpace(string(volume))+":/v", "busybox:1.37", "sh", "-c", "echo edited > /v/blob").CombinedOutput()
	if err != nil {
		t.Fatalf("editing the part: %v: %s", err, out)
	}

	_, err = Compose(t.Context(), holder, "RUN-TAMPER", map[string]string{"a": digest})
	if !errors.Is(err, errComposeFailed) {
		t.Errorf("Compose with an edited part = %v, want it refused", err)
	}
}
