package venue

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/shell"
)

// cachePairs is each cache's kept directory beside the step's place for it, shell-quoted, and the test that a symlink sits between, in a stable order.
func (s *bareSession) cachePairs() [][3]string {
	rels := slices.Sorted(maps.Keys(s.spec.Caches))
	pairs := make([][3]string, 0, len(rels))

	for _, rel := range rels {
		pairs = append(pairs, [3]string{s.root() + "/steps-task-caches/" + shellQuote(s.spec.Caches[rel]), shellQuote(path.Join(s.dir, rel)), s.linkedAbove(rel)})
	}

	return pairs
}

// linkedAbove is a shell test, true when a directory between the step's directory and rel is a symlink: an uploaded input keeps its symlinks, and an rm or mv through one reaches outside the step.
func (s *bareSession) linkedAbove(rel string) string {
	var test strings.Builder

	test.WriteString("{ false")

	for dir := path.Dir(path.Clean(rel)); dir != "."; dir = path.Dir(dir) {
		test.WriteString(" || [ -L " + shellQuote(path.Join(s.dir, dir)) + " ]")
	}

	test.WriteString("; }")

	return test.String()
}

// attachCaches moves each kept cache over the uploaded stand-in, the rename the local workspace does, on the worker.
func (s *bareSession) attachCaches(ctx context.Context) error {
	if len(s.spec.Caches) == 0 {
		return nil
	}

	s.pipeline = shell.MetadataFrom(ctx).PipelineName

	var stdout, stderr strings.Builder

	_, err := s.exec(ctx, s.attachScript(), nil, &stdout, &stderr)
	if err != nil {
		return fmt.Errorf("restoring the step's caches: %w", err)
	}

	s.markAttached(stdout.String())

	// A cache is a speed-up, so one that cannot be put back is an empty cache, as on this machine, never a failed step.
	if len(s.attached) < len(s.spec.Caches) {
		slog.WarnContext(ctx, "venue.ssh.task_cache_restore_failed", "worker", s.worker.Address(), "restored", len(s.attached), "caches", len(s.spec.Caches), "stderr", strings.TrimSpace(stderr.String()))
	}

	return nil
}

// markAttached reads attachScript's one "attached <i>" line per cache it put in place.
func (s *bareSession) markAttached(stdout string) {
	s.attached = map[int]bool{}

	for line := range strings.Lines(stdout) {
		i, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(line), "attached "))
		if err == nil {
			s.attached[i] = true
		}
	}
}

// ttlOf is the ttl of the i'th of cachePairs, zero for none.
func (s *bareSession) ttlOf(i int) time.Duration {
	rels := slices.Sorted(maps.Keys(s.spec.Caches))

	return s.spec.CacheTTLs[s.spec.Caches[rels[i]]]
}

// staleTest is the shell that sets $stale when the kept cache's last use, the worker's clock in its .used file, is more than ttl ago by that same clock, so a daemon whose clock differs judges nothing. A missing or malformed file is a fresh cache, never an expired one: digits only, no leading zero, which shell arithmetic would read as octal, and at most 18 of them, past which dash's arithmetic aborts the whole script. A last use in the future is stale: no stamp steps wrote is, so a step that forged one to keep its cache forever loses it instead.
func staleTest(kept string, ttl time.Duration) string {
	return fmt.Sprintf(`stale=; u=$(cat %[1]s.used 2>/dev/null); case "$u" in ''|0*|*[!0-9]*|???????????????????*) ;; *) a=$(( $(date +%%s) - u )); if [ "$a" -gt %[2]d ] || [ "$a" -lt 0 ]; then stale=1; fi ;; esac`, kept, int64(ttl/time.Second))
}

func (s *bareSession) attachScript() string {
	var script strings.Builder

	for i, pair := range s.cachePairs() {
		take := "mv %[1]s %[2]s"

		ttl := s.ttlOf(i)
		if ttl > 0 {
			// Judged before the move, emptied after it, so a concurrent session's attach never takes a half-removed cache.
			script.WriteString(staleTest(pair[0], ttl) + "; ")

			take += ` && if [ -n "$stale" ]; then rm -rf %[2]s && mkdir %[2]s; fi`
		}

		// A failure leaves the cache where it was kept; the step gets an empty directory if one can be made.
		fmt.Fprintf(&script, `if ! %[3]s; then { rm -rf %[2]s && mkdir -p "$(dirname %[2]s)" && if [ -d %[1]s ]; then `+take+`; else mkdir -p %[2]s; fi && echo attached %[4]d; } || mkdir -p %[2]s; fi; `, pair[0], pair[1], pair[2], i)
	}

	return script.String()
}

// detachCaches is the shell that files each cache back, replacing one a concurrent session filed first; run after the step's processes are gone.
func (s *bareSession) detachCaches() string {
	if len(s.attached) == 0 {
		return ""
	}

	var script strings.Builder

	script.WriteString("mkdir -p " + s.root() + "/steps-task-caches; ")

	// A concurrent close can file the entry between the rm and the mv, and a plain mv then moves this cache inside it. GNU mv -T refuses instead, and one retry keeps the last finisher's. ponytail: no -T outside Linux, so the race can still nest there; a lock is the upgrade.
	move := "mv %[2]s %[1]s"
	if s.goos == "linux" {
		move = "{ mv -T %[2]s %[1]s || { rm -rf %[1]s; mv -T %[2]s %[1]s; }; }"
	}

	for i, pair := range s.cachePairs() {
		if !s.attached[i] {
			continue
		}

		// The last use, stamped by the worker's clock, which is the clock that judges it; before the move, so a reap that sees the filed cache sees its new stamp.
		stamp := ""
		if s.ttlOf(i) > 0 {
			stamp = `date +%%s > %[1]s.used; `
		}

		// The .pipeline file is what a later run of this pipeline judges the cache by when its config stops naming it.
		fmt.Fprintf(&script, `if ! %[4]s && [ -d %[2]s ]; then `+stamp+`rm -rf %[1]s; `+move+` && printf %%s %[3]s > %[1]s.pipeline; fi; `, pair[0], pair[1], shellQuote(s.pipeline), pair[2])
	}

	return script.String()
}
