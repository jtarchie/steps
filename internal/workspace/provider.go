package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// --- isolatingProvider: common lifecycle over a treeBackend ---

// buildDirPrefix is what every build directory under an isolating root starts
// with — the marker sweepStaleBuilds recognizes as ours to remove.
const buildDirPrefix = "b-"

// isolatingProvider is the Provider, over a treeBackend.
type isolatingProvider struct {
	// logs is the context of the invocation that made the provider, so the kept-workspace lines Close logs reach that invocation's stderr; nil, which slog reads as background, where nothing made it through NewProvider.
	logs     context.Context //nolint:containedctx // carried only for its values: Close takes no context
	backend  treeBackend
	validate func() error
	root     string
	ownsRoot bool
	keep     bool
	// reuse, when set, is an existing build directory a resumed run continues
	// in instead of creating a new one (see Reuse).
	reuse string
	spare map[string]bool
	// token distinguishes this invocation's build directories from any other's
	// — see newInvocationToken.
	token string
	// cache and stepCache are nil until AttachCacheIndex, which needs a durable root.
	cache     *resourceCache
	stepCache *stepCache
	// taskCaches holds caches: directories between runs; under a provider-owned temp root they last only the run.
	taskCaches *entryStore
	// store holds the bytes both caches point at, nil under a provider-owned temp root.
	store            *treeStore
	resourceCacheMax int
	// placed is Settings.Placed.
	placed bool
	builds atomic.Int64
}

// legacyCacheDirs held whole trees per entry before the store and the index replaced them; nothing reads them, and they can be gigabytes. cache/ is a name an operator's own root may use, so it goes only when it looks like ours (isLegacyCache).
var legacyCacheDirs = []string{"cache", "steps-cache"} //nolint:gochecknoglobals // a fact about old roots

// legacyCacheEntry is an old cache/ child: a directory named by a ResourceCacheKey (sha256 hex), or one's staging sibling a SIGKILL left behind.
var legacyCacheEntry = regexp.MustCompile(`^[0-9a-f]{64}(` + regexp.QuoteMeta(stagedMarker) + `[0-9a-f]{16})?$`) //nolint:gochecknoglobals // compiled once

// isLegacyCache reports whether dir is a real directory holding nothing but old cache entries. An empty one is left: nothing to reclaim, and it may be the operator's.
func isLegacyCache(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return false
	}

	for _, entry := range entries {
		if !entry.IsDir() || !legacyCacheEntry.MatchString(entry.Name()) {
			return false
		}
	}

	return true
}

// enableCache prepares what a durable root keeps across builds. The step and resource caches ask for no opt-in beyond the root (Concourse's resource caches are always on); volatile: is the per-step control.
func (p *isolatingProvider) enableCache(ws *Settings) error {
	taskCaches, err := newEntryStore(p.root, taskCacheDirName, defaultTaskCacheMaxEntries, p.backend.remove)
	if err != nil {
		return err
	}

	p.taskCaches = taskCaches

	if p.ownsRoot {
		return nil
	}

	for _, dir := range legacyCacheDirs {
		if dir == "cache" && !isLegacyCache(filepath.Join(p.root, dir)) {
			continue
		}

		removeErr := p.backend.remove(filepath.Join(p.root, dir))
		if removeErr != nil {
			slog.Warn("workspace.legacy_cache_remove_failed", "dir", dir, "error", removeErr)
		}
	}

	p.store, err = newTreeStore(p.backend, p.root, ws.storeMaxBytes())
	p.resourceCacheMax = ws.resourceCacheMax()

	return err
}

func (p *isolatingProvider) Validate() error {
	err := p.Probe()
	if err != nil {
		return err
	}

	p.sweepStaleBuilds()

	return nil
}

// Probe is Validate without the stale-build sweep.
func (p *isolatingProvider) Probe() error {
	if p.validate == nil {
		return nil
	}

	return p.validate()
}

// sweepStaleBuilds removes build directories left behind by an earlier run.
//
// A build is normally torn down at Close, so anything still here belongs to a
// process that never got to run it: a SIGKILL, a panicking host, a pulled
// plug. Without this they accumulate, and the disk they hold is only
// recoverable by hand.
//
// Skipped entirely under --keep-workspace: that flag means "leave the files
// for me to look at", and deleting the previous run's kept workspace at the
// start of the next one would defeat the only reason to pass it.
//
// Best-effort and non-fatal: a failure here is logged, never returned. Not
// being able to tidy up is not a reason to refuse to run.
func (p *isolatingProvider) sweepStaleBuilds() {
	if p.keep {
		return
	}

	entries, err := os.ReadDir(p.root)
	if err != nil {
		slog.Debug("workspace.sweep_skipped", "root", p.root, "error", err)

		return
	}

	for _, entry := range entries {
		// Only build directories. The cache lives under this root too and is
		// the whole point of surviving a crash, so the prefix test is what
		// keeps the sweep from throwing away the asset along with the garbage.
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), buildDirPrefix) {
			continue
		}

		dir := filepath.Join(p.root, entry.Name())

		if p.spare[absDir(dir)] {
			slog.Info("workspace.sweep_spared", "dir", dir)

			continue
		}

		slog.Info("workspace.sweep_stale_build", "dir", dir)

		removeErr := p.backend.remove(dir)
		if removeErr != nil {
			slog.Warn("workspace.sweep_failed", "dir", dir, "error", removeErr)
		}
	}
}

// Reuse makes every NewBuild answer with dir: a resumed run is one run
// continuing, and splitting it back into fresh per-build directories would
// hide the artifacts it is resuming FOR.
func (p *isolatingProvider) Reuse(dir string) { p.reuse = dir }

func (p *isolatingProvider) Spare(dirs []string) {
	p.spare = map[string]bool{}

	for _, dir := range dirs {
		p.spare[absDir(dir)] = true
	}
}

// absDir is how a spared tree and a swept one are compared: a relative --workspace-root and the absolute path a run recorded name one directory.
func absDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}

	return abs
}

func (p *isolatingProvider) Resuming(dir string) Provider {
	return resumingProvider{isolatingProvider: p, dir: dir}
}

// resumingProvider shares everything with the provider it was made from but the tree its builds continue in.
type resumingProvider struct {
	*isolatingProvider
	dir string
}

func (r resumingProvider) NewBuild(ctx context.Context, _ string) (BuildWorkspace, error) {
	return r.reusedBuild(ctx, r.dir), nil
}

// Close is the shared provider's to call, never one run's.
func (resumingProvider) Close() error { return nil }

// retainedBuild names a build directory from THIS invocation that is still on
// disk, or "" when every build was closed. Scoped to the invocation's own
// token so another process's builds under a shared root are never mistaken for
// ours.
func (p *isolatingProvider) retainedBuild() string {
	entries, err := os.ReadDir(p.root)
	if err != nil {
		return ""
	}

	prefix := buildDirPrefix + p.token + "-"

	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) {
			return filepath.Join(p.root, entry.Name())
		}
	}

	return ""
}

func (p *isolatingProvider) NewBuild(ctx context.Context, label string) (BuildWorkspace, error) {
	if p.reuse != "" {
		return p.reusedBuild(ctx, p.reuse), nil
	}

	// The token comes before the counter because the counter alone is not
	// unique: it restarts at 1 in every process, so a crashed run's leftover
	// b-1-<label> would collide with the next run's — MkdirAll succeeds on the
	// existing directory and the backend then fails creating an artifact
	// directory that is already there. sweepStaleBuilds normally removes those
	// first; the token is what makes the collision impossible even when the
	// sweep is skipped (--keep-workspace) or two processes share a root.
	n := p.builds.Add(1)
	root := filepath.Join(p.root, fmt.Sprintf("%s%s-%d-%s", buildDirPrefix, p.token, n, sanitizeLabel(label)))

	err := os.MkdirAll(root, 0o750)
	if err != nil {
		return nil, fmt.Errorf("could not create build workspace %q: %w", root, err)
	}

	artifacts := filepath.Join(root, "artifacts")

	err = os.MkdirAll(artifacts, 0o750)
	if err != nil {
		return nil, fmt.Errorf("could not create artifact store %q: %w", artifacts, err)
	}

	steps := filepath.Join(root, "steps")

	err = os.MkdirAll(steps, 0o750)
	if err != nil {
		return nil, fmt.Errorf("could not create step directory %q: %w", steps, err)
	}

	slog.DebugContext(ctx, "workspace.create", "dir", root, "backend", "isolating")

	return &isolatingBuild{
		logs:    context.WithoutCancel(ctx),
		backend: p.backend, root: root, artifacts: artifacts, stepsDir: steps,
		keep: p.keep, keepFiles: p.keep, announce: p.keep && !p.ownsRoot, cache: p.cache, stepCache: p.stepCache, taskCaches: p.taskCaches,
		workRoot: filepath.Join(p.root, workDirName), shelf: p.store, placed: p.placed,
	}, nil
}

// reusedBuild continues in a tree that already has its artifacts/ and steps/ from the run being continued; per-step directories under steps/ are rebuilt per step anyway, which is what makes an isolating strategy resumable at all.
func (p *isolatingProvider) reusedBuild(ctx context.Context, dir string) *isolatingBuild {
	slog.DebugContext(ctx, "workspace.reuse", "dir", dir, "backend", "isolating")

	// A failed run whose every artifact was filed left no tree (Shelve), so the resume makes it again, and owns what it made.
	_, statErr := os.Lstat(dir)
	remade := errors.Is(statErr, fs.ErrNotExist)

	for _, sub := range []string{"artifacts", "steps"} {
		err := os.MkdirAll(filepath.Join(dir, sub), 0o750)
		if err != nil {
			slog.WarnContext(ctx, "workspace.reuse_failed", "dir", dir, "error", err)
		}
	}

	return &isolatingBuild{
		logs:    context.WithoutCancel(ctx),
		backend: p.backend, root: dir,
		artifacts:  filepath.Join(dir, "artifacts"),
		stepsDir:   filepath.Join(dir, "steps"),
		keep:       !remade || p.keep, // never tear down a tree we did not create
		keepFiles:  p.keep,
		cache:      p.cache,
		stepCache:  p.stepCache,
		taskCaches: p.taskCaches,
		workRoot:   filepath.Join(p.root, workDirName),
		shelf:      p.shelfFor(dir),
		placed:     p.placed,
	}
}

func (p *isolatingProvider) Close() error {
	if !p.ownsRoot {
		return nil
	}

	if keepWorkspace(p.logs, p.keep, p.root) {
		return nil
	}

	// A build that was never closed was kept ON PURPOSE — the pipeline skips
	// CloseBuild when a build failed, so its tree is what --resume continues
	// in. Removing the root here would delete it, which is what made an
	// isolated run unresumable no matter what the provider allowed: the run
	// row survived, pointing at a directory this line had just erased.
	if p.retainedBuild() != "" {
		slog.InfoContext(p.logs, "workspace.kept_for_resume", "dir", p.root)

		return nil
	}

	err := os.RemoveAll(p.root)
	if err != nil {
		return fmt.Errorf("could not remove workspace root %q: %w", p.root, err)
	}

	return nil
}

// newInvocationToken returns a short random string identifying one steps
// invocation's build directories.
//
// Random rather than the pid: pids are reused, and a run whose leftovers are
// still on disk is exactly the run whose pid is now free. It only has to be
// distinct from whatever else is under the root, so eight hex characters is
// ample; a failure to read randomness falls back to the process start time,
// since a token that is merely probably-unique still beats no token.
func newInvocationToken() string {
	var buf [4]byte

	_, err := rand.Read(buf[:])
	if err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}

	return hex.EncodeToString(buf[:])
}

// newIsolatingRoot resolves the on-disk root an isolating provider
// materializes builds under: root if the config set one (created if
// missing), otherwise a fresh system-temp directory the provider owns and
// removes on Close.
func newIsolatingRoot(configuredRoot string) (root string, ownsRoot bool, err error) {
	if configuredRoot != "" {
		err = os.MkdirAll(configuredRoot, 0o750)
		if err != nil {
			return "", false, fmt.Errorf("could not create workspace root %q: %w", configuredRoot, err)
		}

		// Absolute, because everything below names paths from it and a relative one means something else to every reader with another working directory: a container resolved an agent's spill path under its own (#410).
		root, err = filepath.Abs(configuredRoot)
		if err != nil {
			return "", false, fmt.Errorf("could not resolve workspace root %q: %w", configuredRoot, err)
		}

		return root, false, nil
	}

	root, err = os.MkdirTemp("", "steps-ws-*")
	if err != nil {
		return "", false, fmt.Errorf("could not create workspace root: %w", err)
	}

	return root, true, nil
}
