// Package workspace materializes the per-step/per-build filesystem views a
// job's steps run against: per-step directories, copied (copy-on-write where the filesystem offers it),
// built from each step's declared inputs/outputs. It also statically validates
// a job's declared artifact flow before any step runs.
package workspace

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/jtarchie/steps/internal/config"
)

// Provider is built once per CLI invocation from the operator's Settings (nil taking every default — see NewProvider), and fails fast at startup on a root that would only surface as a confusing mid-build error otherwise.
type Provider interface {
	Validate() error
	// NewBuild creates the workspace for one triggered build (see
	// runTriggeredBuild) — or, called once from RunJob, the job-level build
	// that steps preceding any get run in. Each call is fully independent:
	// it never shares state with a build from a previous call, matching
	// today's per-triggered-build isolation (see runTriggeredBuild's doc).
	NewBuild(ctx context.Context, label string) (BuildWorkspace, error)
	// Probe is Validate without the stale-build sweep, for a provider opened
	// on a root this process may already be building under: the sweep takes
	// every build directory there for a crashed process's leftovers.
	Probe() error
	// Reuse continues a previous run in an existing build tree, or with ""
	// stops doing so. It continues in the BUILD tree: what a provider tears
	// down per step is the step's own view, which a resume does not need —
	// the artifacts finished steps produced live at the build root, and
	// per-step views are materialized from them every time a step runs.
	Reuse(dir string)
	// Resuming is Reuse for one run: a provider whose every NewBuild answers with dir, leaving this one as it was, since a daemon builds other runs beside the one it resumes.
	Resuming(dir string) Provider
	// Spare keeps dirs out of the stale-build sweep, the trees of runs a restart resumes. Called before Validate, which sweeps.
	Spare(dirs []string)
	// AttachCacheIndex turns the step and resource caches on over index, reporting false with no durable --workspace-root, where nothing outlives the run to be indexed.
	AttachCacheIndex(index CacheIndex) bool
	// AttachArtifactStore mirrors the step cache's trees to blobs; false without a step cache.
	AttachArtifactStore(blobs BlobStore) bool
	Close() error
}

// Every capability is on the interface rather than type-asserted at its call
// site, so a wrapper that embeds one forwards all of it instead of silently
// switching caching or placement off.
var (
	_ Provider       = (*isolatingProvider)(nil)
	_ BuildWorkspace = (*isolatingBuild)(nil)
)

// BuildWorkspace is one triggered build's filesystem view: where get steps
// land pristine resource contents, and where task/agent/put steps draw
// their per-step workspace from.
type BuildWorkspace interface {
	// ResourceDir returns the (empty, freshly created) directory a get step
	// should fetch resource name into.
	ResourceDir(ctx context.Context, name string) (string, error)
	// TaskSpace materializes a task or agent step's working directory: a
	// directory containing only an <input>/ copy or snapshot of each named
	// input plus an empty <output>/ directory for each named output. inputMapping/
	// outputMapping rename a declared name to the plan-artifact name it draws
	// from / is captured as (see config.Step.InputMapping); nil leaves names
	// unmapped. Agent steps carry no author-written mapping, but a cell of a
	// collecting matrix (task or agent) passes the machine-composed
	// coordinate mapping config.CollectedOutputMapping builds.
	TaskSpace(ctx context.Context, label string, inputs, outputs []string, inputMapping, outputMapping map[string]string) (StepSpace, error)
	// HostTaskSpace is TaskSpace for a step that runs on this machine: at the stable path key (StableWorkKey) names when no other run holds it, a throwaway one otherwise.
	HostTaskSpace(ctx context.Context, key, label string, inputs, outputs []string, inputMapping, outputMapping map[string]string) (StepSpace, error)
	// PutSpace composes a put step's read view from its declared inputs, or —
	// when all is true (inputs: all) — from every artifact in the build store.
	// Unlike TaskSpace/agent steps, a put step never has outputs of its own.
	PutSpace(ctx context.Context, label string, inputs []string, all bool) (StepSpace, error)
	// GuardSpace composes a when: guard's read view: the same inputs the
	// step's own TaskSpace/PutSpace would materialize — under the same
	// inputMapping, and every artifact in the store when all is true — minus
	// any the build store does not hold.
	//
	// A guard decides whether its step runs at all, and the question it is
	// usually asked — is there anything in this artifact worth publishing —
	// is about an artifact an earlier guarded step may legitimately never
	// have written. Demanding every input first made such a guard FAIL
	// instead of answer: the missing directory errored before the command
	// that would have said "nothing to do" ever ran. Absent is an answer
	// here, not an error.
	//
	// Only "not produced" is lenient. A name the step's own space would
	// reject is kept, so it is reported from the one place that reports it;
	// and the step's own space still requires every declared input, so a
	// misspelled name is still an error the moment the step itself runs.
	//
	// placed is a guard whose step runs on a worker: inputs workers hold stay there and are reported, as PlacedTaskSpace's do.
	GuardSpace(ctx context.Context, label string, inputs []string, inputMapping map[string]string, all, placed bool) (space StepSpace, remote map[string]RemoteArtifact, err error)
	// PlacedTaskSpace is TaskSpace for a step that runs on a worker, leaving
	// inputs other workers hold on their holders, reported by declared name. lazy leaves an input that is not also an output uncopied until its venue asks (shell.LazyInputs); here names the inputs something on this machine reads, which are brought home whoever holds them.
	PlacedTaskSpace(ctx context.Context, label string, inputs, outputs []string, inputMapping, outputMapping map[string]string, lazy bool, here []string) (StepSpace, map[string]RemoteArtifact, error)
	// PlacedPutSpace is PutSpace, the same way.
	PlacedPutSpace(ctx context.Context, label string, inputs []string, all bool, here []string) (StepSpace, map[string]RemoteArtifact, error)
	// ReadHeld reads rel out of artifact name where a worker holds it, so an evaluator of one file does not bring a tree home for it (steps#412). held is false when the artifact is here, or its holder cannot answer for that path: read it from a space instead.
	ReadHeld(ctx context.Context, name, rel string, limit int) (body []byte, held bool, err error)
	// GatherHeld ends a collecting matrix: name, whose cells may have left their parts on a worker, is one artifact afterwards.
	GatherHeld(ctx context.Context, name string) error
	// HoldRemote records an output a placed step left on its worker.
	HoldRemote(name string, remote RemoteArtifact) error
	// RestoreHeld names the ledger this build records its holds in and reads back the holds a previous process recorded there for this tree, for a resume or a replay continuing in it; pull makes each one's Pull.
	RestoreHeld(ledger HoldLedger, pull func(holder, digest string) func(context.Context, string) error) error
	// FetchResource returns the directory for resource name, populated either
	// from the cache entry for cacheKey or by calling fetch. fetch receives the
	// directory to populate and is called at most once; when it is not called,
	// the directory already holds that version's content. With no cache
	// configured, or an empty cacheKey, it is ResourceDir followed by fetch.
	//
	// A cache failure is never a fetch failure: anything that goes wrong with
	// the cache falls back to calling fetch.
	FetchResource(ctx context.Context, name, cacheKey string, fetch func(dir string) error) (string, error)
	// RestoreStep computes a step's action key and, when an entry for it
	// holds every declared output, materializes them into the artifact store.
	// With no durable --workspace-root it answers "miss, no key" — there is
	// nowhere for an entry to outlive the run that wrote it.
	RestoreStep(ctx context.Context, req StepCacheRequest) (StepCacheResult, error)
	// StoreStep files the outputs a step just captured under key. Called only
	// after the step succeeded and space.Capture put its outputs in the store.
	StoreStep(ctx context.Context, key string, req StepCacheRequest) error
	// ResetArtifact replaces whatever the store holds under name with a fresh
	// empty directory, for a collecting across: (see isolatingBuild's).
	ResetArtifact(ctx context.Context, name string) error
	// AttachCaches puts each cache (path relative to dir → TaskCacheKey) in place before a step runs; the func it returns files them back and must run before the space closes.
	// A cache whose key has a ttl in ttls and went unused longer than it starts empty.
	AttachCaches(ctx context.Context, dir string, caches map[string]string, ttls map[string]time.Duration) func()
	// Shelve files a failed build's artifacts into the store and keeps only the record of their digests, which a resume clones back from; a no-op under --keep-workspace or with no store.
	Shelve(ctx context.Context) error
	// HasArtifact reports whether name is in the build store, or held by a
	// worker on the build's behalf, so a resume that keeps a get's artifact
	// can refuse a tree that lost it.
	HasArtifact(name string) bool
	// NoteSkipped records that step, whose when: guard was false, would have produced artifact, so a later step needing it is told why it is missing.
	NoteSkipped(artifact, step string)
	// Root is where the build's files are: recorded as the run's workspace,
	// and printed for a resume to continue in.
	Root() string
	Close() error
}

// StepSpace is one step's materialized working directory.
type StepSpace interface {
	Dir() string
	// Capture persists the step's declared outputs back into the build's
	// artifact store, so later steps can name them as inputs. Called only
	// after the step itself succeeded.
	Capture(ctx context.Context) error
	// Close removes anything TaskSpace/PutSpace/GuardSpace created for this
	// step.
	Close() error
}

// Kept reports whether space survives its own Close (--keep-workspace), so a
// caller that puts scratch state inside the step's directory can leave it in
// place for the same postmortem the directory itself is being kept for — see
// internal/agent's spill directory. False for a space that does not implement
// the optional capability.
func Kept(space StepSpace) bool {
	kept, ok := space.(interface{ Kept() bool })

	return ok && kept.Kept()
}

// labelSanitizePattern replaces anything outside this set with '_' when
// building a step directory name from a task/agent/put/resource name, so an
// unusual but otherwise-valid config name can never introduce a path
// separator or traversal segment into a generated directory name.
var labelSanitizePattern = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func sanitizeLabel(label string) string {
	sanitized := labelSanitizePattern.ReplaceAllString(label, "_")
	if sanitized == "" {
		return "_"
	}

	return sanitized
}

// NewProvider builds the operator's provider, ws == nil taking every default (a system temp root); a step's directory is materialized from its declared inputs:/outputs: and nothing else, because an undeclared artifact reaching a step is ambient data flow.
//
// keep leaves each build's directory on disk instead of removing it at Close,
// and prints where it is. A build workspace is otherwise destroyed
// unconditionally, including on the failure path — so the files an agent or
// task had just edited when it failed, the most useful thing to look at, were
// always already gone by the time the error reached the terminal.
func NewProvider(ctx context.Context, ws *Settings, keep bool) (Provider, error) {
	provider, err := newProvider(ws, keep)
	if err != nil {
		return nil, err
	}

	provider.logs = context.WithoutCancel(ctx)

	return provider, nil
}

func newProvider(ws *Settings, keep bool) (*isolatingProvider, error) {
	if ws == nil {
		ws = &Settings{}
	}

	if ws.StoreMaxBytes < 0 {
		return nil, fmt.Errorf("--store-max-bytes %d must not be negative", ws.StoreMaxBytes)
	}

	if ws.ResourceCacheMaxEntries < 0 {
		return nil, fmt.Errorf("--resource-cache-max %d must not be negative", ws.ResourceCacheMaxEntries)
	}

	return newCopyProvider(ws, keep)
}

// Settings are where and how a machine keeps build trees: the operator's decision (a flag on steps run and steps web), never the pipeline's, since a pipeline names no machine.
type Settings struct {
	// Root is where build trees, the step cache, task caches and the resource cache live; empty is a temp directory removed at the end of the invocation, which keeps none of them past it.
	Root string
	// ResourceCacheMaxEntries bounds the resource cache by count; 0 takes DefaultResourceCacheMaxEntries. The cache itself is always on under a durable Root, as Concourse's resource caches are: a fetched version is reused by type, source, params and version.
	ResourceCacheMaxEntries int
	// StoreMaxBytes bounds the store's trees by file bytes; 0 takes DefaultStoreMaxBytes.
	StoreMaxBytes int64
	// Placed is a daemon that keeps files on its workers (artifacts: placed): Root is throwaway, a small fetched tree rides in the run's record, and the resource cache's small trees are not tied to Root.
	Placed bool
}

func (s *Settings) storeMaxBytes() int64 {
	if s.StoreMaxBytes <= 0 {
		return DefaultStoreMaxBytes
	}

	return s.StoreMaxBytes
}

// DefaultResourceCacheMaxEntries bounds the resource cache when the operator does not say how big: big enough that a handful of resources never evicts what it still wants, small enough that an abandoned pipeline's entries are bounded.
const DefaultResourceCacheMaxEntries = 50

func (s *Settings) resourceCacheMax() int {
	if s.ResourceCacheMaxEntries <= 0 {
		return DefaultResourceCacheMaxEntries
	}

	return s.ResourceCacheMaxEntries
}

// keepWorkspace reports that root is being left in place, and reports whether
// the caller should skip removing it.
func keepWorkspace(ctx context.Context, keep bool, root string) bool {
	if !keep {
		return false
	}

	slog.InfoContext(ctx, "workspace.kept", "dir", root)

	return true
}

// CloseBuild is a best-effort cleanup helper for the pipeline/agent
// packages' deferred Close calls: a cleanup failure must never mask the
// original error already being returned, so it's only logged.
func CloseBuild(bw BuildWorkspace, label string) {
	err := bw.Close()
	if err != nil {
		slog.Error("workspace.build_close", "label", label, "error", err)
	}
}

// CloseSpace is CloseBuild's StepSpace counterpart.
func CloseSpace(space StepSpace, label string) {
	err := space.Close()
	if err != nil {
		slog.Error("workspace.space_close", "label", label, "error", err)
	}
}

func (b *isolatingBuild) Root() string { return b.root }

func (b *isolatingBuild) HasArtifact(name string) bool {
	if config.ValidateArtifactName(name) != nil {
		return false
	}

	if _, held := b.remoteArtifact(name); held {
		return true
	}

	_, err := os.Lstat(filepath.Join(b.artifacts, name))

	return err == nil
}

// rejectSymlinkSrc enforces treeBackend.materialize's implicit precondition
// that src is a real directory, not a symlink. This matters specifically
// because the copy backend's `cp -R -P -p src/. dst` (and its Linux/other
// variants) dereferences a symlink AT src itself despite -P: the trailing
// "/." (needed to copy src's *contents* into an already-existing dst rather
// than creating dst as a copy of src) forces path resolution through the
// link before -P's never-follow guarantee can apply to it. -P still protects
// symlinks nested *inside* src's tree — only the top-level src argument is
// at risk, which is exactly the case a step (or an attacker-influenced task/
// agent) can trigger by deleting its materialized directory and replacing it
// with a symlink to an arbitrary host path. Checked with os.Lstat (which,
// unlike os.Stat, reports the link itself rather than resolving it) so a
// legitimate missing path still fails with the same "does not exist" shape
// callers already handle.
func rejectSymlinkSrc(src string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%q is a symlink, not a directory — refusing to copy/snapshot through it", src)
	}

	return nil
}

// treeBackend is how a directory is created empty, how one directory's
// contents are materialized into a fresh one, and how a materialized tree is
// torn down. copyBackend is the one implementation; tests wrap it to inject
// an interrupted copy.
type treeBackend interface {
	// createEmpty creates a fresh, empty directory at dir. dir's parent must
	// already exist.
	createEmpty(ctx context.Context, dir string) error
	// materialize copies or snapshots src's contents into a fresh directory
	// at dst (dst must not already exist; dst's parent must).
	materialize(ctx context.Context, src, dst string) error
	// remove tears down a single tree created by createEmpty/materialize.
	// It must not depend on ctx staying valid —
	// callers may invoke it during cleanup after ctx has already been
	// canceled (e.g. on SIGINT), so implementations that shell out use their
	// own bounded-lifetime context internally. remove is a no-op, not an
	// error, if dir does not exist.
	remove(dir string) error
}

// mappedName renames name through mapping (declared name -> plan-artifact
// name), returning name unchanged when unmapped.
func mappedName(name string, mapping map[string]string) string {
	if mapped, ok := mapping[name]; ok {
		return mapped
	}

	return name
}
