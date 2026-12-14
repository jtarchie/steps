package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/pipeline"
	"github.com/jtarchie/steps/internal/scheduler"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/sqlite"
	"github.com/jtarchie/steps/internal/web"
)

// A daemon whose loops did not share machines would let one job's end stop the instance another is on — the registry off in the one mode it exists for, with nothing else able to notice.
func TestTheDaemonSharesAcquiredMachinesAcrossItsLoops(t *testing.T) {
	t.Parallel()

	held := newDaemon(t.Context(), nil, scheduler.NewLocalRunner(nil, pipeline.Run{}, 1),
		State(filepath.Join(t.TempDir(), "steps.db")), ExecFlags{}, HistoryFlags{}, time.Hour)
	defer held.Close()

	if !pipeline.SharesWorkers(held.base) {
		t.Fatal("the daemon's loops run on a context with no shared registry")
	}
}

// The registry stamps machines with the database's identity, so a daemon restarted on the same database recognises what it started before (#120).
func TestTheDaemonStampsMachinesWithItsDatabasesIdentity(t *testing.T) {
	t.Parallel()

	state := State(filepath.Join(t.TempDir(), "steps.db"))

	first := newDaemon(t.Context(), nil, scheduler.NewLocalRunner(nil, pipeline.Run{}, 1), state, ExecFlags{}, HistoryFlags{}, time.Hour)
	owner := pipeline.WorkerOwner(first.base)
	first.Close()

	if owner == "" {
		t.Fatal("the daemon's registry stamps nothing")
	}

	restarted := newDaemon(t.Context(), nil, scheduler.NewLocalRunner(nil, pipeline.Run{}, 1), state, ExecFlags{}, HistoryFlags{}, time.Hour)
	defer restarted.Close()

	if again := pipeline.WorkerOwner(restarted.base); again != owner {
		t.Errorf("restarted daemon stamps %q, want %q from before the restart", again, owner)
	}

	other := newDaemon(t.Context(), nil, scheduler.NewLocalRunner(nil, pipeline.Run{}, 1),
		State(filepath.Join(t.TempDir(), "steps.db")), ExecFlags{}, HistoryFlags{}, time.Hour)
	defer other.Close()

	if pipeline.WorkerOwner(other.base) == owner {
		t.Errorf("a daemon on another database stamps %q too", owner)
	}
}

// The stale-build sweep removes every b-* directory under a --workspace-root with no ownership check, so a neighbour set, or renamed, onto the same root deleted the build in flight there.
//
// Not t.Parallel(): a rename moves mcp logins, which live in process environment.
func TestANeighbourOnTheSameRootLeavesABuildInFlightAlone(t *testing.T) {
	isolateLogins(t)

	held := servingDaemon(t)
	root := held.exec.WorkspaceRoot
	gate := filepath.Join(t.TempDir(), "gate")

	setPipeline(t, held, "a", onRoot("while [ ! -e "+gate+" ]; do sleep 0.02; done; echo built > out/x"))
	enqueue(t, held, "a")

	build := buildInFlight(t, root)

	setPipeline(t, held, "b", onRoot("true"))

	err := held.Rename(t.Context(), "b", "c")
	if err != nil {
		t.Fatalf("rename: %v", err)
	}

	_, err = os.Stat(build)
	if err != nil {
		t.Errorf("a neighbour set and renamed onto the same root removed the build in flight there: %v", err)
	}

	writePipelineFile(t, gate, "")

	if status := finishedRun(t, held, "a"); status != "succeeded" {
		t.Errorf("the run whose build was in flight %s, want succeeded", status)
	}
}

// The refusal is what somebody reads to decide what to abort, so it names the build in flight and claims no others; not parallel, a rename consults mcp logins in process environment.
func TestARenameRefusedWhileABuildRunsNamesThatBuild(t *testing.T) {
	isolateLogins(t)

	held := servingDaemon(t)
	root := held.exec.WorkspaceRoot
	gate := filepath.Join(t.TempDir(), "gate")

	setPipeline(t, held, "app", onRoot("while [ ! -e "+gate+" ]; do sleep 0.02; done; echo built > out/x"))
	enqueue(t, held, "app")
	buildInFlight(t, root)

	defer func() {
		writePipelineFile(t, gate, "")
		finishedRun(t, held, "app")
	}()

	err := held.Rename(t.Context(), "app", "renamed")
	if !errors.Is(err, web.ErrRefused) {
		t.Fatalf("a rename while a build runs = %v, want refused", err)
	}

	if msg := err.Error(); !strings.Contains(msg, "builds running: build/") || strings.Contains(msg, "more") {
		t.Errorf("the refusal reads %q; want the one running build named and nothing more claimed", msg)
	}
}

// Exactly as many builds as a refusal lists: every one is named, so there is no "more" to claim.
func TestARefusalListingEveryRunningBuildClaimsNoMore(t *testing.T) {
	isolateLogins(t)

	local := scheduler.NewLocalRunner(nil, pipeline.Run{}, runningListed)

	server, err := web.New(nil, local)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	held := newDaemon(t.Context(), server, local, State(filepath.Join(t.TempDir(), "steps.db")), ExecFlags{}, HistoryFlags{}, time.Hour)
	t.Cleanup(held.Close)

	gate := filepath.Join(t.TempDir(), "gate")
	setPipeline(t, held, "app", gatedJobs(gate, runningListed))

	for i := range runningListed {
		err = served(t, held, "app").Store.EnqueueJob(t.Context(), fmt.Sprintf("j%d", i), "test", "")
		if err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}

	// Finished rather than cancelled by Close, which keeps a cancelled build's tree for a resume.
	defer func() {
		writePipelineFile(t, gate, "")

		for len(local.Running("app")) > 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}()

	deadline := time.Now().Add(30 * time.Second)
	for len(local.Running("app")) < runningListed {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d builds started", len(local.Running("app")), runningListed)
		}

		time.Sleep(10 * time.Millisecond)
	}

	err = held.Rename(t.Context(), "app", "renamed")
	if !errors.Is(err, web.ErrRefused) {
		t.Fatalf("a rename while builds run = %v, want refused", err)
	}

	if msg := err.Error(); strings.Contains(msg, "more") || strings.Count(msg, "/") < runningListed {
		t.Errorf("the refusal reads %q; want all %d builds named and nothing more claimed", msg, runningListed)
	}
}

// gatedJobs is n jobs, j0 onwards, each waiting for gate to exist.
func gatedJobs(gate string, n int) string {
	var source strings.Builder

	source.WriteString("jobs:\n")

	for i := range n {
		fmt.Fprintf(&source, "- name: j%d\n  plan:\n  - task: wait\n    run: %s\n", i, strconv.Quote("while [ ! -e "+gate+" ]; do sleep 0.02; done"))
	}

	return source.String()
}

// A rename is one UPDATE and what serves the new name is built after it, so a refusal there used to leave the pipeline served under neither name while the database — and so the next restart — named the new one.
//
// Not t.Parallel(): the rename consults mcp logins, which live in process environment, and a real user's login directory for the new name would refuse it for the wrong reason.
func TestARefusedRenameLeavesThePipelineWhereItWas(t *testing.T) {
	isolateLogins(t)

	held := servingDaemon(t)
	root := held.exec.WorkspaceRoot

	setPipeline(t, held, "app", onRoot("echo built > out/x"))

	breakRoot(t, root)

	err := held.Rename(t.Context(), "app", "renamed")
	if !errors.Is(err, web.ErrRefused) {
		t.Fatalf("a rename whose new name this machine cannot serve = %v, want refused", err)
	}

	if strings.Contains(err.Error(), "nor could") {
		t.Errorf("a rename whose undo succeeded says the undo failed: %v", err)
	}

	if held.server.Lookup("renamed") != nil {
		t.Error("a refused rename serves the new name")
	}

	if names := pipelineNames(t, string(held.state)); !slices.Contains(names, "app") || slices.Contains(names, "renamed") {
		t.Errorf("after a refused rename the database holds %v, want app and not renamed", names)
	}

	repairRoot(t, root)

	enqueue(t, held, "app")

	if status := finishedRun(t, held, "app"); status != "succeeded" {
		t.Errorf("after a refused rename the pipeline's run %s, want it still served and running", status)
	}
}

// breakRoot's file fails NewProvider before the daemon's Probe (swept root, the rename) or Validate (unswept, the restart) runs, so only a root that exists but refuses the write proves those refuse; not t.Parallel() because the rename reads mcp logins from the process environment.
func TestTheDaemonsWorkspaceCheckRefusesARootItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through a read-only mode; breakRoot's tests cover root")
	}

	isolateLogins(t)

	held := servingDaemon(t)
	root := held.exec.WorkspaceRoot

	setPipeline(t, held, "app", onRoot("true"))

	err := os.Chmod(root, 0o500) //nolint:gosec // read-only is the point: the workspace probe writes, and this root refuses it
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(root, 0o700) }) //nolint:gosec // a directory needs its execute bit to be removable

	err = held.Rename(t.Context(), "app", "renamed")
	if !errors.Is(err, web.ErrRefused) {
		t.Errorf("a rename onto a swept root that refuses the probe = %v, want refused", err)
	}

	held.Close()

	local := scheduler.NewLocalRunner(nil, pipeline.Run{}, 1)

	server, err := web.New(nil, local)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	restarted := newDaemon(t.Context(), server, local, held.state, held.exec, HistoryFlags{}, time.Hour)
	t.Cleanup(restarted.Close)

	err = restarted.load(t.Context())
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if _, broken := server.BrokenReason("app"); !broken {
		t.Error("a restart onto a root that refuses Validate serves app, want it held broken")
	}
}

// A rename is refused while a build runs, but not while one waits: a queued build is a row keyed by the pipeline's id, so it moves with the name and runs under the new one.
//
// Not t.Parallel(): a rename moves mcp logins, which live in process environment.
func TestAQueuedBuildSurvivesARename(t *testing.T) {
	isolateLogins(t)

	held := servingDaemon(t)

	_, err := held.Set(t.Context(), "app", web.SetRequest{Source: idlePipeline, Pause: true})
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	enqueue(t, held, "app")

	err = held.Rename(t.Context(), "app", "renamed")
	if err != nil {
		t.Fatalf("a rename with only a queued build was refused: %v", err)
	}

	err = served(t, held, "renamed").Store.Unpause(t.Context())
	if err != nil {
		t.Fatalf("unpause: %v", err)
	}

	if status := finishedRun(t, held, "renamed"); status != "succeeded" {
		t.Errorf("the build queued before the rename %s, want succeeded under the new name", status)
	}
}

// Every mid-life close lets go of one pipeline's handle while its neighbours keep writing to the same file, and Close's reclaim holds the file's write lock as long as it takes — 31s measured after a destroy freed a gigabyte, the neighbours' queue writes failing SQLITE_BUSY meanwhile.
//
// Not t.Parallel(): a destroy and a rename touch mcp logins, which live in process environment.
func TestOnlyTheDaemonsExitCompactsTheFile(t *testing.T) {
	isolateLogins(t)

	held := servingDaemon(t)

	setPipeline(t, held, "doomed", idlePipeline)
	setPipeline(t, held, "kept", idlePipeline)

	doomed := served(t, held, "doomed").Store

	for i := range 16 {
		err := doomed.RecordRevision(t.Context(), fmt.Sprintf("big-%d", i), strconv.Itoa(i)+strings.Repeat("x", 64<<10), nil)
		if err != nil {
			t.Fatalf("RecordRevision: %v", err)
		}
	}

	err := held.Destroy(t.Context(), "doomed")
	if err != nil {
		t.Fatalf("destroy: %v", err)
	}

	assertUncompacted(t, string(held.state), "a destroy")

	_, err = held.Set(t.Context(), "refused", web.SetRequest{Source: idlePipeline, ExpectSHA: "stale"})
	if !errors.Is(err, web.ErrRevisionMoved) {
		t.Fatalf("a set against a sha nothing serves = %v, want refused", err)
	}

	assertUncompacted(t, string(held.state), "a refused set")

	err = held.Rename(t.Context(), "kept", "renamed")
	if err != nil {
		t.Fatalf("rename: %v", err)
	}

	assertUncompacted(t, string(held.state), "a rename")

	held.Close()

	if free := freePages(t, string(held.state)); free != 0 {
		t.Errorf("the daemon's exit left %d freed pages unreclaimed", free)
	}
}

// A sender that went away between the revision and the switch to it, or a file too busy for a write after the switch, used to leave the database naming a configuration the daemon never started serving, which the next restart then quietly switched to.
func TestASetTheSenderHangsUpOnStillServesWhatTheDatabaseNames(t *testing.T) {
	t.Parallel()

	for _, after := range []string{"RecordRevision", "SetCurrentRevision"} {
		t.Run(after, func(t *testing.T) {
			t.Parallel()

			held := servingDaemon(t)

			raw, err := sqlite.OpenStore(string(held.state), "app")
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}

			sender := &hangsUp{Store: raw}
			serveOn(t, held, "app", sender, idlePipeline)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			sender.after, sender.cancel = after, cancel

			edited := strings.Replace(idlePipeline, `"true"`, `"echo edited"`, 1)

			_, err = held.Set(ctx, "app", web.SetRequest{Source: edited, From: "/src/app.yml"})
			if err != nil {
				t.Fatalf("a set whose sender hung up after %s = %v, want it applied: all it can refuse for was asked before the first write", after, err)
			}

			current, _, err := raw.CurrentRevision(t.Context())
			if err != nil {
				t.Fatalf("CurrentRevision: %v", err)
			}

			if serving := served(t, held, "app").Config().Revision.SHA; current.Source != edited || serving != current.SHA {
				t.Errorf("the database names %s and the daemon serves %s, want both the configuration that was set", shortConfig(current.SHA), shortConfig(serving))
			}
		})
	}
}

// hangsUp is a sender gone mid-set: once the write it names returns, the request's context is cancelled, and after the switch the file refuses this handle's writes as a busy one does.
type hangsUp struct {
	store.Store
	after  string
	cancel context.CancelFunc
	busy   atomic.Bool
}

var errBusy = errors.New("database is locked")

func (h *hangsUp) RecordRevision(ctx context.Context, sha, source string, includes map[string]string) error {
	if h.busy.Load() {
		return errBusy
	}

	err := h.Store.RecordRevision(ctx, sha, source, includes)
	h.hangUp("RecordRevision")

	return err //nolint:wrapcheck // the wrapped store's error, untouched, is what the daemon has to handle
}

func (h *hangsUp) SetCurrentRevision(ctx context.Context, sha, from, by string) error {
	if h.busy.Load() {
		return errBusy
	}

	err := h.Store.SetCurrentRevision(ctx, sha, from, by)
	h.hangUp("SetCurrentRevision")

	return err //nolint:wrapcheck // as above
}

func (h *hangsUp) SetSourcePath(ctx context.Context, source string) error {
	if h.busy.Load() {
		return errBusy
	}

	return h.Store.SetSourcePath(ctx, source) //nolint:wrapcheck // as above
}

func (h *hangsUp) hangUp(write string) {
	if h.cancel == nil || write != h.after {
		return
	}

	h.cancel()
	h.busy.Store(write == "SetCurrentRevision")
}

// serveOn serves a pipeline as a first set does, over a handle the test holds, so a wrapper can stand between the daemon and the file.
func serveOn(t *testing.T, held *daemon, name string, st store.Store, source string) {
	t.Helper()

	held.mu.Lock()
	defer held.mu.Unlock()

	cfg, err := held.accept(name, source, nil)
	if err != nil {
		t.Fatalf("accept: %v", err)
	}

	req := web.SetRequest{Source: source, From: "/src/" + name + ".yml"}

	err = held.record(t.Context(), st, cfg, req)
	if err != nil {
		t.Fatalf("record: %v", err)
	}

	provider, err := held.provider(st)
	if err != nil {
		t.Fatalf("provider: %v", err)
	}

	held.start(name, cfg, st, provider, req.From, false)
}

const idlePipeline = "jobs:\n- name: build\n  plan:\n  - task: work\n    inputs: []\n    run: \"true\"\n"

// isolateLogins points the mcp login directory at a temp dir, since a destroy removes and a rename moves the real user's logins for a pipeline of the same name.
func isolateLogins(t testing.TB) string {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("HOME", dir)

	root, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}

	return filepath.Join(root, "steps", "mcp")
}

// servingDaemon is the daemon `steps web` builds, over a state file of the test's own.
func servingDaemon(t testing.TB) *daemon {
	t.Helper()

	local := scheduler.NewLocalRunner(nil, pipeline.Run{}, 1)

	server, err := web.New(nil, local)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	held := newDaemon(t.Context(), server, local, State(filepath.Join(t.TempDir(), "steps.db")), ExecFlags{WorkspaceRoot: t.TempDir()}, HistoryFlags{}, time.Hour)
	held.ready = func() error { return nil }
	t.Cleanup(held.Close)

	return held
}

func setPipeline(t testing.TB, held *daemon, name, source string) {
	t.Helper()

	_, err := held.Set(t.Context(), name, web.SetRequest{Source: source, From: "/src/" + name + ".yml"})
	if err != nil {
		t.Fatalf("set %s: %v", name, err)
	}
}

// onRoot is one job, which builds under the daemon's --workspace-root.
func onRoot(run string) string {
	return "jobs:\n- name: build\n  plan:\n  - task: work\n    outputs: [out]\n    run: " + strconv.Quote(run) + "\n"
}

func served(t *testing.T, held *daemon, name string) *web.Pipeline {
	t.Helper()

	target := held.server.Lookup(name)
	if target == nil {
		t.Fatalf("%s is not served", name)
	}

	return target
}

func enqueue(t *testing.T, held *daemon, name string) {
	t.Helper()

	err := served(t, held, name).Store.EnqueueJob(t.Context(), "build", "test", "")
	if err != nil {
		t.Fatalf("enqueue %s: %v", name, err)
	}
}

// finishedRun waits out the newest run of the pipeline's build job and says how it ended.
func finishedRun(t *testing.T, held *daemon, name string) string {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)

	for time.Now().Before(deadline) {
		runs, err := served(t, held, name).Store.ListRuns(t.Context(), "build", 1)
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}

		if len(runs) == 1 && !runs[0].FinishedAt.IsZero() {
			return string(runs[0].Status)
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("%s never finished a build\n%s", name, queueStory(t, held, name))

	return ""
}

// buildInFlight waits for a build under root to reach its step, and names the build's directory.
func buildInFlight(t *testing.T, root string) string {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)

	for time.Now().Before(deadline) {
		steps, err := filepath.Glob(filepath.Join(root, "b-*", "steps", "*"))
		if err != nil {
			t.Fatal(err)
		}

		if len(steps) > 0 {
			return filepath.Dir(filepath.Dir(steps[0]))
		}

		// A host step works at its stable path, outside the build tree, while the tree holds its artifacts.
		working, err := filepath.Glob(filepath.Join(root, "steps-work", "*", "out"))
		if err != nil {
			t.Fatal(err)
		}

		builds, err := filepath.Glob(filepath.Join(root, "b-*", "artifacts"))
		if err != nil {
			t.Fatal(err)
		}

		if len(working) > 0 && len(builds) == 1 {
			return filepath.Dir(builds[0])
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("no build under the root reached its step")

	return ""
}

func pipelineNames(t *testing.T, state string) []string {
	t.Helper()

	reader, err := sqlite.OpenReader(state)
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}

	defer func() { _ = reader.Close() }()

	rows, err := reader.Pipelines(t.Context())
	if err != nil {
		t.Fatalf("Pipelines: %v", err)
	}

	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Name)
	}

	return names
}

func assertUncompacted(t *testing.T, state, after string) {
	t.Helper()

	if freePages(t, state) == 0 {
		t.Errorf("%s compacted the shared file, holding its write lock while the other pipelines in it were writing", after)
	}
}

// freePages is what deletes freed and no reclaim has handed back yet.
func freePages(t *testing.T, state string) int {
	t.Helper()

	db, err := sql.Open("sqlite", state)
	if err != nil {
		t.Fatalf("open %s: %v", state, err)
	}

	defer func() { _ = db.Close() }()

	var free int

	err = db.QueryRowContext(t.Context(), "PRAGMA freelist_count").Scan(&free)
	if err != nil {
		t.Fatalf("freelist_count: %v", err)
	}

	return free
}

// The API's answer is the only place a script learns its set was a no-op, and check derives it rather than the store.
func TestASetSaysWhetherItChangedAnything(t *testing.T) {
	t.Parallel()

	held := servingDaemon(t)

	for _, step := range []struct {
		source             string
		created, unchanged bool
	}{
		{idlePipeline, true, false},
		{idlePipeline, false, true},
		{strings.Replace(idlePipeline, `"true"`, `"echo edited"`, 1), false, false},
	} {
		result, err := held.Set(t.Context(), "app", web.SetRequest{Source: step.source})
		if err != nil {
			t.Fatalf("set: %v", err)
		}

		if result.Created != step.created || result.Unchanged != step.unchanged {
			t.Errorf("set = created %t unchanged %t, want created %t unchanged %t",
				result.Created, result.Unchanged, step.created, step.unchanged)
		}
	}
}

// A pause that arrives as its own request after the set is a race with the new pipeline's first poll, so --pause has to be on the row before anything starts.
func TestASetCanArrivePaused(t *testing.T) {
	t.Parallel()

	held := servingDaemon(t)

	_, err := held.Set(t.Context(), "app", web.SetRequest{Source: idlePipeline, Pause: true})
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	paused, err := held.served["app"].target.Store.Paused(t.Context())
	if err != nil {
		t.Fatalf("paused: %v", err)
	}

	if !paused {
		t.Error("a set with Pause left the pipeline running")
	}
}

// Only the first provider opened on a root sweeps it, so a root wrongly counted as swept keeps a crashed process's builds.
func TestTheFirstSetOnARootSweepsWhatACrashLeftThere(t *testing.T) {
	t.Parallel()

	held := servingDaemon(t)
	root := held.exec.WorkspaceRoot
	stale := filepath.Join(root, "b-crashed")

	err := os.Mkdir(stale, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	setPipeline(t, held, "app", onRoot("true"))

	_, err = os.Stat(stale)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the first set on a root left a crashed build behind: %v", err)
	}
}

// A set carries none of the process's flags, so accept is where they meet a pipeline — and each is routinely given without the other.
func TestAHistoryFlagGivenAloneReachesASetPipeline(t *testing.T) {
	t.Parallel()

	held := servingDaemon(t)

	for _, flags := range []HistoryFlags{{VersionHistory: 3}, {RunHistory: 4}} {
		held.history = flags

		cfg, err := held.accept("app", idlePipeline, nil)
		if err != nil {
			t.Fatalf("accept: %v", err)
		}

		// The flag NOT given must leave its limit at the default: written as zero it would mean no limit at all.
		want := HistoryFlags{VersionHistory: config.DefaultVersionHistory, RunHistory: config.DefaultRunHistory}
		if flags.VersionHistory != 0 {
			want.VersionHistory = flags.VersionHistory
		}

		if flags.RunHistory != 0 {
			want.RunHistory = flags.RunHistory
		}

		if got := (HistoryFlags{VersionHistory: cfg.VersionHistoryLimit(), RunHistory: cfg.RunHistoryLimit()}); got != want {
			t.Errorf("flags %+v reached the set pipeline as limits %+v, want %+v", flags, got, want)
		}
	}
}

// --max-run-history is a ceiling on what a set pipeline asks, never a default: a cap under it stays, one over it or unbounded comes down to it.
func TestMaxRunHistoryCapsASetPipelineOnlyWhereItAsksForMore(t *testing.T) {
	t.Parallel()

	held := servingDaemon(t)
	held.history = HistoryFlags{MaxRunHistory: 5}

	cfg, err := held.accept("app", `
defaults:
  run_history: 2
jobs:
- name: under
  build_log_retention: {builds: 3, minimum_succeeded_builds: 1}
  plan: [{task: work, inputs: [], run: "true"}]
- name: over
  build_log_retention: {builds: 50, minimum_succeeded_builds: 2}
  plan: [{task: work, inputs: [], run: "true"}]
- name: unbounded
  build_log_retention: {builds: 0}
  plan: [{task: work, inputs: [], run: "true"}]
- name: silent
  plan: [{task: work, inputs: [], run: "true"}]
`, nil)
	if err != nil {
		t.Fatalf("accept: %v", err)
	}

	for job, want := range map[string][2]int{"under": {3, 1}, "over": {5, 2}, "unbounded": {5, 0}, "silent": {2, 0}} {
		if runs, green := cfg.RunRetention(job); runs != want[0] || green != want[1] {
			t.Errorf("%s keeps (%d runs, %d green), want %v", job, runs, green, want)
		}
	}
}

// pipeline.FileProblems is the half of validate that needs no machine; a set skipping it serves an expression that can never compile, or a step reading an input nothing makes.
func TestASetIsRefusedForWhatValidateWouldRefuse(t *testing.T) {
	t.Parallel()

	held := servingDaemon(t)

	for want, source := range map[string]string{
		"expr.check": "resource_types:\n- name: api\n  config:\n    expr:\n      check: 'source.items | map('\n" +
			"resources:\n- name: thing\n  type: api\n  source: {}\njobs:\n- name: build\n  plan:\n  - get: thing\n",
		`input "ghost"`: "jobs:\n- name: build\n  plan:\n  - task: work\n    inputs: [ghost]\n    run: \"true\"\n",
	} {
		_, err := held.Set(t.Context(), "app", web.SetRequest{Source: source})
		if !errors.Is(err, web.ErrRefused) || !strings.Contains(err.Error(), want) {
			t.Errorf("a set naming %s = %v, want it refused", want, err)
		}
	}

	if held.server.Lookup("app") != nil {
		t.Error("a refused set is served")
	}
}

// A refused set answers while another verb holds the daemon's lock: validation is not serialized behind a slow Destroy.
func TestARefusedSetDoesNotWaitForTheDaemonLock(t *testing.T) {
	t.Parallel()

	held := servingDaemon(t)

	held.mu.Lock()
	defer held.mu.Unlock()

	done := make(chan error, 1)

	go func() {
		_, err := held.Set(t.Context(), "app", web.SetRequest{Source: "jobs:\n- name: build\n  plan:\n  - task: work\n    inputs: [ghost]\n    run: \"true\"\n"})
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, web.ErrRefused) {
			t.Errorf("Set = %v, want a refusal", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a set that validation refuses still waited for the daemon lock")
	}
}

// Not t.Parallel(), as it sets the environment: a held pipeline this machine can no longer run used to stop the restarted daemon from serving any of the others.
func TestARestartSkipsAPipelineThisMachineCannotRunAndServesTheRest(t *testing.T) {
	held := servingDaemon(t)

	t.Setenv("DAEMON_RESTART_KEY", "x")
	setPipeline(t, held, "needs-key", "resource_types:\n- name: api\n  env: [DAEMON_RESTART_KEY]\n  config:\n    expr:\n      check: '[{v: env(\"DAEMON_RESTART_KEY\")}]'\n"+
		"resources:\n- name: thing\n  type: api\n  source: {}\njobs:\n- name: build\n  plan:\n  - get: thing\n")
	setPipeline(t, held, "plain", idlePipeline)
	held.Close()

	t.Setenv("DAEMON_RESTART_KEY", "")

	local := scheduler.NewLocalRunner(nil, pipeline.Run{}, 1)

	server, err := web.New(nil, local)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	restarted := newDaemon(t.Context(), server, local, held.state, held.exec, HistoryFlags{}, time.Hour)
	t.Cleanup(restarted.Close)

	err = restarted.load(t.Context())
	if err != nil {
		t.Fatalf("load refused the whole daemon over one pipeline's missing key: %v", err)
	}

	if server.Lookup("plain") == nil {
		t.Error("the pipeline this machine can run is not served")
	}

	if server.Lookup("needs-key") != nil {
		t.Error("the pipeline missing its key is served anyway")
	}

	// Not dropped: a daemon that skipped it silently would look healthy while missing it.
	broken := server.Broken()
	if len(broken) != 1 || broken[0].Name != "needs-key" {
		t.Fatalf("broken = %+v, want needs-key listed", broken)
	}

	// A set cannot fix this machine's environment, so the reason must not send somebody to try.
	if reason := broken[0].Reason; !strings.Contains(reason, "DAEMON_RESTART_KEY") || !strings.Contains(reason, "restart the daemon") {
		t.Errorf("reason = %q, want the missing key named and a restart suggested", reason)
	}
}

// A daemon killed mid-build used to leave that run's row reading "running" forever: startup re-queued the job but never closed the run, so the page kept a live spinner on a build no process was running.
//
// Not t.Parallel(): a restart reads mcp logins, which live in process environment.
func TestARestartClosesTheRunAKilledDaemonLeftRunning(t *testing.T) {
	held := servingDaemon(t)
	setPipeline(t, held, "app", idlePipeline)
	held.Close()

	// What a SIGKILL leaves: StartRun happened, FinishRun never did.
	st, err := sqlite.OpenStore(string(held.state), "app")
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}

	err = st.StartRun(t.Context(), store.NewRun{ID: "LEFTOVER", JobName: "build", Workspace: t.TempDir()})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	_ = st.Close()

	local := scheduler.NewLocalRunner(nil, pipeline.Run{}, 1)

	server, err := web.New(nil, local)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	restarted := newDaemon(t.Context(), server, local, held.state, held.exec, HistoryFlags{}, time.Hour)
	t.Cleanup(restarted.Close)

	err = restarted.load(t.Context())
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	run, ok, err := served(t, restarted, "app").Store.FindRunRow(t.Context(), "LEFTOVER")
	if err != nil || !ok {
		t.Fatalf("FindRunRow: %v (found %v)", err, ok)
	}

	if run.Status != "aborted" || run.FinishedAt.IsZero() {
		t.Errorf("the run the killed daemon left behind reads %q (finished %v), want aborted with a finish time", run.Status, run.FinishedAt)
	}
}

// brokenOnRestart leaves "app" held and unserved by a restarted daemon: the command its mcp server names is gone, which this machine checks of that pipeline alone (a daemon-wide root broken would break its neighbours too). It returns the command's path, which writeTool repairs.
func brokenOnRestart(t *testing.T) (*daemon, string) {
	t.Helper()

	held := servingDaemon(t)
	tool := filepath.Join(t.TempDir(), "tool")

	writeTool(t, tool)
	setPipeline(t, held, "app", "mcp_servers:\n- name: probe\n  command: "+tool+"\n"+onRoot("true"))
	held.Close()

	err := os.Remove(tool)
	if err != nil {
		t.Fatal(err)
	}

	local := scheduler.NewLocalRunner(nil, pipeline.Run{}, 1)

	server, err := web.New(nil, local)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	restarted := newDaemon(t.Context(), server, local, held.state, held.exec, HistoryFlags{}, time.Hour)
	t.Cleanup(restarted.Close)

	err = restarted.load(t.Context())
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if _, broken := server.BrokenReason("app"); !broken {
		t.Fatal("app is not held broken, so this proves nothing")
	}

	return restarted, tool
}

// A restore that fails lets go of its handle beside pipelines already restored and writing to the same file, so it must not compact it.
//
// Not t.Parallel(): a restart reads mcp logins, which live in process environment.
func TestAFailedRestoreDoesNotCompactTheFile(t *testing.T) {
	isolateLogins(t)

	held := servingDaemon(t)
	root := held.exec.WorkspaceRoot

	setPipeline(t, held, "kept", idlePipeline)
	setPipeline(t, held, "app", onRoot("true"))
	held.Close()

	// Freed after the exit's own compaction, so only a compaction during the restart can reclaim them.
	scratch, err := sqlite.OpenStore(string(held.state), "scratch")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	for i := range 16 {
		err = scratch.RecordRevision(t.Context(), fmt.Sprintf("big-%d", i), strconv.Itoa(i)+strings.Repeat("x", 64<<10), nil)
		if err != nil {
			t.Fatalf("RecordRevision: %v", err)
		}
	}

	err = scratch.Delete(t.Context())
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}

	_ = scratch.Release()

	breakRoot(t, root)

	local := scheduler.NewLocalRunner(nil, pipeline.Run{}, 1)

	server, err := web.New(nil, local)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	restarted := newDaemon(t.Context(), server, local, held.state, held.exec, HistoryFlags{}, time.Hour)
	t.Cleanup(restarted.Close)

	err = restarted.load(t.Context())
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if _, broken := server.BrokenReason("app"); !broken {
		t.Fatal("app is not held broken, so this proves nothing")
	}

	assertUncompacted(t, string(held.state), "a restore that failed")
}

// A root gone for good fails every repairing set the way it failed the restore, so destroy is the only way to stop listing it.
//
// Not t.Parallel(): a destroy removes mcp logins, which live in process environment.
func TestABrokenPipelineCanBeDestroyed(t *testing.T) {
	isolateLogins(t)

	restarted, _ := brokenOnRestart(t)

	err := restarted.Destroy(t.Context(), "app")
	if err != nil {
		t.Fatalf("destroy: %v", err)
	}

	if slices.Contains(pipelineNames(t, string(restarted.state)), "app") {
		t.Error("the destroyed broken pipeline is still in the database, so the next restart lists it again")
	}

	if len(restarted.server.Broken()) != 0 {
		t.Error("the destroyed broken pipeline is still listed broken")
	}
}

// A rename onto a broken name hit the UNIQUE constraint raw; one from it has no served pipeline to move.
//
// Not t.Parallel(): a rename consults mcp logins, which live in process environment.
func TestARenameOntoOrFromABrokenPipelineIsRefused(t *testing.T) {
	isolateLogins(t)

	restarted, _ := brokenOnRestart(t)
	setPipeline(t, restarted, "other", idlePipeline)

	for _, rename := range [][2]string{{"other", "app"}, {"app", "renamed"}} {
		err := restarted.Rename(t.Context(), rename[0], rename[1])
		if !errors.Is(err, web.ErrRefused) || !strings.Contains(err.Error(), "repair") {
			t.Errorf("rename %s to %s = %v, want it refused, saying how to repair", rename[0], rename[1], err)
		}
	}
}

// The repairing set is the normal fix, and the terminal says so rather than calling it an update.
//
// Not t.Parallel(): brokenOnRestart's restart runs with the environment as the test left it.
func TestASetRepairsABrokenPipeline(t *testing.T) {
	isolateLogins(t)

	restarted, tool := brokenOnRestart(t)

	writeTool(t, tool)

	result, err := restarted.Set(t.Context(), "app", web.SetRequest{Source: onRoot("true")})
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	if !result.Repaired {
		t.Errorf("result = %+v, want it called a repair", result)
	}

	if _, broken := restarted.server.BrokenReason("app"); broken || restarted.server.Lookup("app") == nil {
		t.Error("the repaired pipeline is still broken, or not served")
	}
}

// The read commands open .steps/steps.db unless told otherwise, so a daemon on any other file must name it in the answer command a parked step records for its page.
func TestAParkedStepUnderTheDaemonNamesItsDatabase(t *testing.T) {
	isolateLogins(t)

	held := servingDaemon(t)

	setPipeline(t, held, "app", "jobs:\n- name: build\n  plan:\n  - approval:\n      message: ship it?\n")
	enqueue(t, held, "app")

	st := served(t, held, "app").Store
	deadline := time.Now().Add(30 * time.Second)

	var pending []store.Approval

	for len(pending) == 0 && time.Now().Before(deadline) {
		var err error

		pending, err = st.Approvals(t.Context(), true, 0)
		if err != nil {
			t.Fatalf("Approvals: %v", err)
		}

		time.Sleep(20 * time.Millisecond)
	}

	if len(pending) == 0 {
		t.Fatal("the approval never parked")
	}

	err := st.DecideApproval(t.Context(), pending[0].ID, "rejected", "test", "")
	if err != nil {
		t.Fatalf("DecideApproval: %v", err)
	}

	finishedRun(t, held, "app")

	if notes := recordedNotes(t, st); !strings.Contains(notes, "--db "+shellArg(string(held.state))) {
		t.Errorf("the recorded answer command does not name the daemon's database %s:\n%s", held.state, notes)
	}
}

// recordedNotes is every step_note the newest build recorded, one per line.
func recordedNotes(t *testing.T, st store.Store) string {
	t.Helper()

	runs, err := st.ListRuns(t.Context(), "build", 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns: %v (%d runs)", err, len(runs))
	}

	rows, err := st.RunEvents(t.Context(), runs[0].ID, 0, 500)
	if err != nil {
		t.Fatalf("RunEvents: %v", err)
	}

	var notes strings.Builder

	for _, row := range rows {
		if row.Type == events.TypeStepNote {
			notes.WriteString(row.Text + "\n")
		}
	}

	return notes.String()
}

type deleteFails struct {
	store.Store
	fail *bool
}

func (s deleteFails) Delete(ctx context.Context) error {
	if *s.fail {
		return errors.New("disk on fire")
	}

	return s.Store.Delete(ctx) //nolint:wrapcheck // test double
}

func TestAFailedDestroyLeavesThePipelineServed(t *testing.T) {
	isolateLogins(t)

	held := servingDaemon(t)

	fail := true
	held.wrapStore = func(st store.Store) store.Store { return deleteFails{Store: st, fail: &fail} }

	setPipeline(t, held, "doomed", idlePipeline)

	err := held.Destroy(t.Context(), "doomed")
	if err == nil {
		t.Fatal("destroy succeeded with a store that refuses to delete")
	}

	if held.server.Lookup("doomed") == nil {
		t.Fatal("a failed destroy left the pipeline unserved")
	}

	fail = false

	err = held.Destroy(t.Context(), "doomed")
	if err != nil {
		t.Fatalf("retry destroy: %v", err)
	}

	if held.server.Lookup("doomed") != nil {
		t.Fatal("pipeline still served after a successful destroy")
	}
}

type destroyStuck struct {
	store.Store
	fail *atomic.Bool
}

func (s destroyStuck) Delete(ctx context.Context) error {
	if s.fail.Load() {
		return errors.New("disk on fire")
	}

	return s.Store.Delete(ctx) //nolint:wrapcheck // test double
}

func (s destroyStuck) CurrentRevision(ctx context.Context) (store.Revision, bool, error) {
	if s.fail.Load() {
		return store.Revision{}, false, errors.New("disk gone")
	}

	return s.Store.CurrentRevision(ctx) //nolint:wrapcheck // test double
}

// A destroy that can neither delete nor serve again leaves the rows behind, so the pipeline is shown broken, where a second destroy finds it, rather than vanishing until a restart.
func TestADestroyThatCannotRestoreShowsThePipelineBroken(t *testing.T) {
	isolateLogins(t)

	held := servingDaemon(t)

	var fail atomic.Bool

	held.wrapStore = func(st store.Store) store.Store { return destroyStuck{Store: st, fail: &fail} }

	setPipeline(t, held, "doomed", idlePipeline)

	fail.Store(true)

	err := held.Destroy(t.Context(), "doomed")
	if err == nil || !strings.Contains(err.Error(), "nor could it be served again") {
		t.Fatalf("destroy = %v, want both the delete and the restore failed", err)
	}

	reason, broken := held.server.BrokenReason("doomed")
	if !broken || !strings.Contains(reason, "disk gone") {
		t.Fatalf("after a destroy whose restore failed, broken = %v (%q), want listed broken with the restore's error", broken, reason)
	}

	fail.Store(false)

	err = held.Destroy(t.Context(), "doomed")
	if err != nil {
		t.Fatalf("destroying the broken pipeline: %v", err)
	}

	if slices.Contains(pipelineNames(t, string(held.state)), "doomed") {
		t.Error("the broken pipeline's rows survived its destroy")
	}
}

type lockProbe struct {
	store.Store
	held           *daemon
	probing, under *atomic.Bool
	listed         *atomic.Int32
}

func (s lockProbe) ListTriggerQueue(ctx context.Context, limit int) ([]store.QueueRow, error) {
	if s.probing.Load() {
		s.listed.Add(1)

		if s.held.mu.TryLock() {
			s.held.mu.Unlock()
		} else {
			s.under.Store(true)
		}
	}

	return s.Store.ListTriggerQueue(ctx, limit) //nolint:wrapcheck // test double
}

// The gauge's scrape reads every pipeline's queue, which must not hold up the set, destroy or reap waiting on the daemon's lock.
func TestThePendingGaugeReadsQueuesOutsideTheDaemonLock(t *testing.T) {
	t.Parallel()

	held := servingDaemon(t)

	var probing, under atomic.Bool

	var listed atomic.Int32

	held.wrapStore = func(st store.Store) store.Store {
		return lockProbe{Store: st, held: held, probing: &probing, under: &under, listed: &listed}
	}

	setPipeline(t, held, "a", idlePipeline)
	setPipeline(t, held, "b", idlePipeline)

	probing.Store(true)
	counts := held.pending(t.Context())
	probing.Store(false)

	if listed.Load() < 2 || under.Load() {
		t.Errorf("pending listed %d queues, under the daemon lock = %v; want both listed, neither under it (counts %v)", listed.Load(), under.Load(), counts)
	}
}

type deleteExpires struct {
	store.Store
	grant func()
}

func (s deleteExpires) Delete(ctx context.Context) error {
	<-ctx.Done()
	s.grant()

	return ctx.Err() //nolint:wrapcheck // test double
}

func TestADestroyWhoseDeleteRunsOutOfTimeStillRestoresThePipeline(t *testing.T) {
	isolateLogins(t)

	held := servingDaemon(t)

	orig := daemonWriteBound
	t.Cleanup(func() { daemonWriteBound = orig })

	held.wrapStore = func(st store.Store) store.Store {
		return deleteExpires{Store: st, grant: func() { daemonWriteBound = orig }}
	}

	setPipeline(t, held, "doomed", idlePipeline)

	daemonWriteBound = time.Millisecond

	err := held.Destroy(t.Context(), "doomed")
	if err == nil || !strings.Contains(err.Error(), "could not destroy") {
		t.Fatalf("destroy error = %v, want could not destroy", err)
	}

	if strings.Contains(err.Error(), "nor could it be served again") {
		t.Fatalf("restore failed on the dead write context: %v", err)
	}

	if held.server.Lookup("doomed") == nil {
		t.Fatal("a destroy whose delete timed out left the pipeline unserved")
	}
}
