package venue

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/shell"
)

// TestBareStepWithoutCachesSpendsNoRoundTrip: the zero session has no connection, so any exec here panics.
func TestBareStepWithoutCachesSpendsNoRoundTrip(t *testing.T) {
	t.Parallel()

	s := &bareSession{}

	err := s.attachCaches(WithLiveTaskCaches(t.Context(), "p", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
}

// TestBareCloseFilesBackOnlyAttachedCaches: until attachCaches has run, a cache path inside an input holds the input's upload, and filing that back would replace the worker's cache with it.
func TestBareCloseFilesBackOnlyAttachedCaches(t *testing.T) {
	t.Parallel()

	s := &bareSession{dir: "/w/steps-build.x", spec: shell.RunnerSpec{Caches: map[string]string{"src/node_modules": "abc"}}}

	if script := s.detachCaches(); script != "" {
		t.Errorf("close would file back a cache never attached: %q", script)
	}

	s.attached = map[int]bool{0: true}

	if s.detachCaches() == "" {
		t.Error("close would leave an attached cache behind")
	}
}

// TestBareDetachNeverNestsOnLinux: a plain mv onto a directory a concurrent close just filed moves the cache inside it; GNU mv -T refuses instead.
func TestBareDetachNeverNestsOnLinux(t *testing.T) {
	t.Parallel()

	s := &bareSession{dir: "/w/steps-build.x", attached: map[int]bool{0: true}, spec: shell.RunnerSpec{Caches: map[string]string{"c": "abc"}}}

	s.goos = "linux"
	if script := s.detachCaches(); !strings.Contains(script, "mv -T ") || strings.Contains(script, "; mv '") {
		t.Errorf("a linux worker files the cache back without mv -T: %q", script)
	}

	s.goos = "darwin"
	if script := s.detachCaches(); strings.Contains(script, "mv -T") {
		t.Errorf("a worker without GNU mv is handed -T: %q", script)
	}
}

// TestBareCachesNeverFollowASymlinkOutOfTheStep: an uploaded input keeps its symlinks, so a src linked elsewhere must not have that elsewhere's node_modules removed, nor filed into the cache; a path with no link still round-trips.
func TestBareCachesNeverFollowASymlinkOutOfTheStep(t *testing.T) {
	t.Parallel()

	root, outside := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "steps-build.x")

	err := os.MkdirAll(filepath.Join(outside, "node_modules"), 0o750)
	if err == nil {
		err = os.WriteFile(filepath.Join(outside, "node_modules/precious"), []byte("x"), 0o600)
	}

	if err == nil {
		err = os.MkdirAll(dir, 0o750)
	}

	if err == nil {
		err = os.Symlink(outside, filepath.Join(dir, "src"))
	}

	if err != nil {
		t.Fatal(err)
	}

	s := &bareSession{dir: dir, worker: Worker{Root: root}, attached: map[int]bool{0: true, 1: true}, spec: shell.RunnerSpec{Caches: map[string]string{"src/node_modules": "abc", "c/d": "def"}}}

	out, err := exec.CommandContext(t.Context(), "sh", "-c", s.attachScript()+s.detachCaches()).CombinedOutput() //nolint:gosec // the scripts under test, over t.TempDir() paths
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}

	_, err = os.Stat(filepath.Join(outside, "node_modules/precious"))
	if err != nil {
		t.Errorf("a cache reached through a symlink out of the step: %v", err)
	}

	info, err := os.Stat(filepath.Join(root, "steps-task-caches/def"))
	if err != nil || !info.IsDir() {
		t.Errorf("a cache with no link above it was not filed back: %v", err)
	}
}

// TestBareCacheKeyReachesTheShellQuoted: a key is a digest today, but it lands in an rm -rf, where a space would split it into two targets.
func TestBareCacheKeyReachesTheShellQuoted(t *testing.T) {
	t.Parallel()

	const key = "a b'c"

	root := t.TempDir()
	dir := filepath.Join(root, "steps-build.x")

	err := os.MkdirAll(filepath.Join(dir, "c"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	s := &bareSession{dir: dir, worker: Worker{Root: root}, attached: map[int]bool{0: true}, pipeline: "p", spec: shell.RunnerSpec{Caches: map[string]string{"c": key}}}

	out, err := exec.CommandContext(t.Context(), "sh", "-c", s.attachScript()+s.detachCaches()).CombinedOutput() //nolint:gosec // the scripts under test, over t.TempDir() paths
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}

	info, err := os.Stat(filepath.Join(root, "steps-task-caches", key))
	if err != nil || !info.IsDir() {
		t.Errorf("the cache was not filed back under its own key: %v (%s)", err, out)
	}

	pipeline, err := os.ReadFile(filepath.Join(root, "steps-task-caches", key+".pipeline")) //nolint:gosec // under t.TempDir()
	if err != nil || string(pipeline) != "p" {
		t.Errorf("the cache's pipeline record = %q, %v; want p", pipeline, err)
	}
}

// TestBareCloseFilesBackOnlyTheCachesPutInPlace: one cache of two failing to restore leaves its path to the input, which close must not file over the kept cache.
func TestBareCloseFilesBackOnlyTheCachesPutInPlace(t *testing.T) {
	t.Parallel()

	s := &bareSession{dir: "/w/steps-build.x", spec: shell.RunnerSpec{Caches: map[string]string{"a": "aaa", "src/b": "bbb"}}}
	s.markAttached("attached 0\n")

	script := s.detachCaches()
	if !strings.Contains(script, "steps-task-caches/'aaa'") || strings.Contains(script, "steps-task-caches/'bbb'") {
		t.Errorf("close files back %q, want only the cache put in place (aaa)", script)
	}
}

func TestReapDueOncePerWorkerAndConfig(t *testing.T) {
	t.Parallel()

	live := liveCaches{pipeline: t.Name(), keys: []string{"b", "a"}}

	if !reapDue("w1", live) {
		t.Error("the first connect of a config does not reap")
	}

	if reapDue("w1", liveCaches{pipeline: t.Name(), keys: []string{"a", "b"}}) {
		t.Error("a second connect under the same config reaps again")
	}

	if !reapDue("w2", live) {
		t.Error("another worker is not reaped")
	}

	if !reapDue("w1", liveCaches{pipeline: t.Name(), keys: []string{"a"}}) {
		t.Error("a changed config is not reaped")
	}
}

// bareTTLFixture is a worker root keeping cache "k" (holding a file) with last use stamp, and a session that mounts it at c with ttl.
func bareTTLFixture(t *testing.T, stamp string, ttl time.Duration) (*bareSession, string) {
	t.Helper()

	root := t.TempDir()
	dir := filepath.Join(root, "steps-build.x")
	kept := filepath.Join(root, "steps-task-caches", "k")

	err := os.MkdirAll(kept, 0o750)
	if err == nil {
		err = os.WriteFile(filepath.Join(kept, "warm"), []byte("x"), 0o600)
	}

	if err == nil {
		err = os.WriteFile(kept+".used", []byte(stamp), 0o600)
	}

	if err == nil {
		err = os.MkdirAll(dir, 0o750)
	}

	if err != nil {
		t.Fatal(err)
	}

	return &bareSession{dir: dir, worker: Worker{Root: root}, pipeline: "p", spec: shell.RunnerSpec{Caches: map[string]string{"c": "k"}, CacheTTLs: map[string]time.Duration{"k": ttl}}}, root
}

func runScript(t *testing.T, script string) {
	t.Helper()

	runScriptIn(t, "sh", script)
}

// runScriptIn fails unless the script runs to its end: a shell that aborts part way restores no cache after the one it aborted on.
func runScriptIn(t *testing.T, sh, script string) {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), sh, "-c", script).CombinedOutput() //nolint:gosec // the scripts under test, over t.TempDir() paths
	if err != nil || (strings.HasSuffix(script, "echo done") && !strings.Contains(string(out), "done")) {
		t.Fatalf("%v: %s", err, out)
	}
}

// TestBareCacheExpiresByTheWorkersClock: a last use older than the ttl starts the step empty; a recent one, and the same old one with no ttl, start it warm.
func TestBareCacheExpiresByTheWorkersClock(t *testing.T) {
	t.Parallel()

	old := strconv.FormatInt(time.Now().Add(-2*time.Hour).Unix(), 10)

	for _, tc := range []struct {
		name, stamp string
		ttl         time.Duration
		warm        bool
	}{
		{"past its ttl", old, time.Hour, false},
		{"within its ttl", old, 3 * time.Hour, true},
		{"no ttl", old, 0, true},
		{"stamped in the future", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10), 3 * time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			s, _ := bareTTLFixture(t, tc.stamp, tc.ttl)
			runScript(t, s.attachScript())

			_, err := os.Stat(filepath.Join(s.dir, "c", "warm"))
			if warm := err == nil; warm != tc.warm {
				t.Errorf("warm = %v, want %v", warm, tc.warm)
			}
		})
	}
}

// TestBareForgedLastUseIsAFreshCache: the stamp is a file a step on that worker can write, so what is not a plain decimal is never evaluated, and keeps the cache rather than expire it.
func TestBareForgedLastUseIsAFreshCache(t *testing.T) {
	t.Parallel()

	shells := []string{"sh"}
	// dash is what most Linux workers' sh is, and it aborts on a number out of range where bash wraps.
	_, err := exec.LookPath("dash")
	if err == nil {
		shells = append(shells, "dash")
	}

	for _, sh := range shells {
		for _, stamp := range []string{"", "0", "08", "$(touch pwned)", "1+1", "x[$(touch pwned)]", "-5", "999999999999999999999999999999"} {
			t.Run(sh+" "+stamp, func(t *testing.T) {
				t.Parallel()

				s, root := bareTTLFixture(t, stamp, time.Second)
				runScriptIn(t, sh, "cd "+root+" && "+s.attachScript()+"echo done")

				_, err := os.Stat(filepath.Join(s.dir, "c", "warm"))
				if err != nil {
					t.Errorf("a stamp of %q expired the cache: %v", stamp, err)
				}

				_, err = os.Stat(filepath.Join(root, "pwned"))
				if err == nil {
					t.Errorf("a stamp of %q ran a command", stamp)
				}
			})
		}
	}
}

// TestBareDetachStampsTheLastUse: filing a cache back with a ttl stamps it now, by the worker's clock.
func TestBareDetachStampsTheLastUse(t *testing.T) {
	t.Parallel()

	s, root := bareTTLFixture(t, "1", time.Hour)
	s.attached = map[int]bool{0: true}

	err := os.MkdirAll(filepath.Join(s.dir, "c"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	runScript(t, s.detachCaches())

	stamp, err := os.ReadFile(filepath.Join(root, "steps-task-caches", "k.used")) //nolint:gosec // under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}

	used, err := strconv.ParseInt(strings.TrimSpace(string(stamp)), 10, 64)
	if err != nil || time.Since(time.Unix(used, 0)) > time.Minute {
		t.Errorf("the last use stamped is %q, want now", stamp)
	}
}

// TestBareReapDropsALiveCachePastItsTTL: the connect-time reap expires what it can judge for free, and a removed cache's stamp goes with it.
func TestBareReapDropsALiveCachePastItsTTL(t *testing.T) {
	t.Parallel()

	old := strconv.FormatInt(time.Now().Add(-2*time.Hour).Unix(), 10)
	caches := filepath.Join(t.TempDir(), "steps-task-caches")

	for key, stamp := range map[string]string{"stale": old, "fresh": old, "gone": old} {
		err := os.MkdirAll(filepath.Join(caches, key), 0o750)
		if err == nil {
			err = os.WriteFile(filepath.Join(caches, key+".pipeline"), []byte("p"), 0o600)
		}

		if err == nil {
			err = os.WriteFile(filepath.Join(caches, key+".used"), []byte(stamp), 0o600)
		}

		if err != nil {
			t.Fatal(err)
		}
	}

	ctx := WithLiveTaskCaches(t.Context(), "p", []string{"stale", "fresh"}, map[string]time.Duration{"stale": time.Hour, "fresh": 3 * time.Hour})
	runScript(t, reapScript(ctx, shellQuote(filepath.Dir(caches))))

	for key, kept := range map[string]bool{"stale": false, "fresh": true, "gone": false} {
		for _, file := range []string{key, key + ".used"} {
			_, err := os.Stat(filepath.Join(caches, file))
			if (err == nil) != kept {
				t.Errorf("%s kept = %v, want %v", file, err == nil, kept)
			}
		}
	}
}
