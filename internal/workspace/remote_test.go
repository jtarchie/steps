package workspace

// Artifacts a worker holds on the build's behalf (steps#138, rung 2): what
// pulls them, what does not, and what a lost holder costs.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// heldTree records src as held elsewhere, with a pull that writes one file
// into dst and counts how often it was asked.
func heldTree(t *testing.T, bw BuildWorkspace) *int {
	t.Helper()

	pulls := 0

	err := bw.HoldRemote("src", RemoteArtifact{
		Digest: strings.Repeat("ab", 32),
		Holder: "local:/somewhere",
		Pull: func(_ context.Context, dst string) error {
			pulls++

			return os.WriteFile(filepath.Join(dst, "f.txt"), []byte("held\n"), 0o600)
		},
	})
	if err != nil {
		t.Fatalf("HoldRemote: %v", err)
	}

	return &pulls
}

func newBuild(t *testing.T) BuildWorkspace {
	t.Helper()

	provider := newTestCopyProvider(t)

	bw, err := provider.NewBuild(context.Background(), "build")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = bw.Close() })

	err = bw.RestoreHeld(testLedger, nil)
	if err != nil {
		t.Fatal(err)
	}

	return bw
}

// TestAHeldArtifactIsPulledOnceForItsFirstReader: the first step that
// materializes it pulls; the second reads the copy that landed.
func TestAHeldArtifactIsPulledOnceForItsFirstReader(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)
	pulls := heldTree(t, bw)

	for i := range 2 {
		space, err := bw.TaskSpace(context.Background(), "reader", []string{"src"}, nil, nil, nil)
		if err != nil {
			t.Fatalf("TaskSpace %d: %v", i, err)
		}

		content, err := os.ReadFile(filepath.Join(space.Dir(), "src", "f.txt"))
		if err != nil || string(content) != "held\n" {
			t.Fatalf("reader %d saw %q, %v", i, content, err)
		}

		_ = space.Close()
	}

	if *pulls != 1 {
		t.Errorf("pulled %d times for two readers, want once", *pulls)
	}
}

// TestALostHolderFailsTheReaderByName: the error names the artifact and the
// machine, and nothing runs against an empty directory.
func TestALostHolderFailsTheReaderByName(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)

	err := bw.HoldRemote("src", RemoteArtifact{
		Digest: strings.Repeat("cd", 32),
		Holder: "local:/gone",
		Pull:   func(context.Context, string) error { return errors.New("this worker does not hold the artifact") },
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = bw.TaskSpace(context.Background(), "reader", []string{"src"}, nil, nil, nil)
	if err == nil {
		t.Fatal("TaskSpace succeeded with its input on a worker that lost it")
	}

	for _, want := range []string{`"src"`, "local:/gone"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

// TestAHeldArtifactCountsAsPresentWithoutBeingPulled: a guard's view and a
// put's inputs: all see the artifact; neither listing pulls it.
func TestAHeldArtifactCountsAsPresentWithoutBeingPulled(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)
	pulls := heldTree(t, bw)

	build, _ := bw.(*isolatingBuild)

	names, err := build.allArtifacts()
	if err != nil || len(names) != 1 || names[0] != "src" {
		t.Errorf("allArtifacts = %v, %v; want [src]", names, err)
	}

	if *pulls != 0 {
		t.Errorf("listing the store pulled %d times, want never", *pulls)
	}

	space, err := bw.GuardSpace(context.Background(), "guard", []string{"src"}, nil, false)
	if err != nil {
		t.Fatalf("GuardSpace: %v", err)
	}

	defer func() { _ = space.Close() }()

	_, err = os.Stat(filepath.Join(space.Dir(), "src", "f.txt"))
	if err != nil {
		t.Errorf("the guard's view lacks the held input: %v", err)
	}
}

// TestTheResourceCachePullsWhatAPlacedGetLeftBehind: the cache lives here,
// so it is a reader — the entry it files is the worker's tree, not the empty
// directory the deferred fetch left.
func TestTheResourceCachePullsWhatAPlacedGetLeftBehind(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	first := cachingBuild(t, root, 10)

	pulls := 0

	fetch := func(string) error {
		return first.HoldRemote("src", RemoteArtifact{
			Digest: strings.Repeat("ef", 32),
			Holder: "local:/worker",
			Pull: func(_ context.Context, dst string) error {
				pulls++

				return os.WriteFile(filepath.Join(dst, "NOTES.txt"), []byte("from the worker"), 0o600)
			},
		})
	}

	_, err := first.FetchResource(context.Background(), "src", strings.Repeat("11", 32), fetch)
	if err != nil {
		t.Fatalf("FetchResource: %v", err)
	}

	if pulls != 1 {
		t.Fatalf("the cache pulled %d times, want once to file the entry", pulls)
	}

	second := cachingBuild(t, root, 10)

	dir, err := second.FetchResource(context.Background(), "src", strings.Repeat("11", 32), func(string) error {
		t.Fatal("the second build fetched instead of hitting the cache")

		return nil
	})
	if err != nil {
		t.Fatalf("FetchResource on the second build: %v", err)
	}

	content, err := os.ReadFile(filepath.Join(dir, "NOTES.txt")) //nolint:gosec // a path under this test's own build
	if err != nil || string(content) != "from the worker" {
		t.Errorf("the cached entry holds %q, %v; want the worker's tree", content, err)
	}
}

// TestHoldRemoteRefusesAnUnsafeName: the name comes from the plan, but the
// path it becomes must stay inside the store all the same.
func TestHoldRemoteRefusesAnUnsafeName(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)

	err := bw.HoldRemote("../escape", RemoteArtifact{Digest: "d", Pull: func(context.Context, string) error { return nil }})
	if err == nil {
		t.Error("HoldRemote accepted a name that leaves the store")
	}

	if !strings.Contains(err.Error(), "escape") {
		t.Errorf("error %v does not name the offending name", err)
	}
}

// TestAPlacedSpaceLeavesAHeldInputOnItsHolder: nothing is pulled, the input
// is reported with its holder, and the step directory has no copy of it.
func TestAPlacedSpaceLeavesAHeldInputOnItsHolder(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)
	pulls := heldTree(t, bw)

	space, remote, err := bw.PlacedTaskSpace(context.Background(), "consumer", []string{"src"}, []string{"out"}, nil, nil, false, nil)
	if err != nil {
		t.Fatalf("PlacedTaskSpace: %v", err)
	}

	defer func() { _ = space.Close() }()

	if remote["src"].Holder != "local:/somewhere" {
		t.Errorf("remote = %v, want src on its holder", remote)
	}

	if *pulls != 0 {
		t.Errorf("pulled %d times for a placed step, want never", *pulls)
	}

	_, err = os.Stat(filepath.Join(space.Dir(), "src"))
	if err == nil {
		t.Error("the step directory holds a copy of an input left on its holder")
	}
}

// TestAPlacedSpacePullsAnInputReadHere: something on this machine reads it, so it comes home like a host step's.
func TestAPlacedSpacePullsAnInputReadHere(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)
	pulls := heldTree(t, bw)

	space, remote, err := bw.PlacedTaskSpace(context.Background(), "consumer", []string{"src"}, nil, nil, nil, false, []string{"src"})
	if err != nil {
		t.Fatalf("PlacedTaskSpace: %v", err)
	}

	defer func() { _ = space.Close() }()

	if len(remote) != 0 || *pulls != 1 {
		t.Errorf("remote = %v after %d pulls, want src pulled once rather than left", remote, *pulls)
	}

	content, err := os.ReadFile(filepath.Join(space.Dir(), "src", "f.txt"))
	if err != nil || string(content) != "held\n" {
		t.Errorf("the input reads %q, %v", content, err)
	}
}

// TestAPlacedSpacePullsAMappedInput: a renamed input hashes under the wrong
// name for the holder's entry, so it comes here and is materialized under
// its declared name as always.
func TestAPlacedSpacePullsAMappedInput(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)
	pulls := heldTree(t, bw)

	space, remote, err := bw.PlacedTaskSpace(context.Background(), "consumer", []string{"code"}, nil, map[string]string{"code": "src"}, nil, false, nil)
	if err != nil {
		t.Fatalf("PlacedTaskSpace: %v", err)
	}

	defer func() { _ = space.Close() }()

	if len(remote) != 0 {
		t.Errorf("remote = %v, want a mapped input pulled rather than left", remote)
	}

	if *pulls != 1 {
		t.Errorf("pulled %d times, want once", *pulls)
	}

	content, err := os.ReadFile(filepath.Join(space.Dir(), "code", "f.txt"))
	if err != nil || string(content) != "held\n" {
		t.Errorf("the mapped input reads %q, %v", content, err)
	}
}

// TestAPlacedSpaceDoesNotClobberAHeldInputItAlsoOutputs: read-modify-write
// over a held artifact leaves no empty output directory where the worker
// will place the input.
func TestAPlacedSpaceDoesNotClobberAHeldInputItAlsoOutputs(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)
	_ = heldTree(t, bw)

	space, _, err := bw.PlacedTaskSpace(context.Background(), "editor", []string{"src"}, []string{"src"}, nil, nil, false, nil)
	if err != nil {
		t.Fatalf("PlacedTaskSpace: %v", err)
	}

	defer func() { _ = space.Close() }()

	_, err = os.Stat(filepath.Join(space.Dir(), "src"))
	if err == nil {
		t.Error("an empty output directory was created over an input the worker will place")
	}
}

// TestACaptureSupersedesAHeldArtifact: a step that produces src HERE after a
// worker held an earlier src leaves the local copy as the artifact — the
// stale record must not pull the old tree over it.
func TestACaptureSupersedesAHeldArtifact(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)
	pulls := heldTree(t, bw)

	space, err := bw.TaskSpace(context.Background(), "producer", nil, []string{"src"}, nil, nil)
	if err != nil {
		t.Fatalf("TaskSpace: %v", err)
	}

	err = os.WriteFile(filepath.Join(space.Dir(), "src", "f.txt"), []byte("local\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = space.Capture(context.Background())
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	_ = space.Close()

	reader, err := bw.TaskSpace(context.Background(), "reader", []string{"src"}, nil, nil, nil)
	if err != nil {
		t.Fatalf("reader TaskSpace: %v", err)
	}

	defer func() { _ = reader.Close() }()

	content, err := os.ReadFile(filepath.Join(reader.Dir(), "src", "f.txt"))
	if err != nil || string(content) != "local\n" {
		t.Errorf("the reader saw %q, %v; want what was captured here", content, err)
	}

	if *pulls != 0 {
		t.Errorf("pulled %d times after a local capture, want never", *pulls)
	}
}

// TestAResourceDirSupersedesAHeldArtifact is the get's shape of the same
// rule: a fresh resource directory replaces whatever a worker held under it.
func TestAResourceDirSupersedesAHeldArtifact(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)
	pulls := heldTree(t, bw)

	dir, err := bw.ResourceDir(context.Background(), "src")
	if err != nil {
		t.Fatalf("ResourceDir: %v", err)
	}

	err = os.WriteFile(filepath.Join(dir, "f.txt"), []byte("fetched here\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	reader, err := bw.TaskSpace(context.Background(), "reader", []string{"src"}, nil, nil, nil)
	if err != nil {
		t.Fatalf("reader TaskSpace: %v", err)
	}

	defer func() { _ = reader.Close() }()

	content, err := os.ReadFile(filepath.Join(reader.Dir(), "src", "f.txt"))
	if err != nil || string(content) != "fetched here\n" {
		t.Errorf("the reader saw %q, %v; want the local fetch", content, err)
	}

	if *pulls != 0 {
		t.Errorf("pulled %d times after a local fetch, want never", *pulls)
	}
}

// TestAPlacedSpaceCapturesAnOutputItsWorkerKept: read-modify-write over a
// held input, where the worker keeps the result too — the step directory
// never had the tree, and Capture must not fail the step over that.
func TestAPlacedSpaceCapturesAnOutputItsWorkerKept(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)
	_ = heldTree(t, bw)

	space, _, err := bw.PlacedTaskSpace(context.Background(), "editor", []string{"src"}, []string{"src"}, nil, nil, false, nil)
	if err != nil {
		t.Fatalf("PlacedTaskSpace: %v", err)
	}

	defer func() { _ = space.Close() }()

	err = space.Capture(context.Background())
	if err != nil {
		t.Fatalf("Capture of an output the worker kept: %v", err)
	}

	err = bw.HoldRemote("src", RemoteArtifact{
		Digest: strings.Repeat("ef", 32),
		Holder: "local:/somewhere",
		Pull:   func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatalf("HoldRemote after the capture: %v", err)
	}

	build, _ := bw.(*isolatingBuild)
	if _, held := build.remoteArtifact("src"); !held {
		t.Error("the edited tree is not recorded on its worker")
	}
}

// TestAPlacedSpacePullsAnInputTheHolderFiledUnderAnotherName: a producer's
// output_mapping files the tree as `out` and captures it as `x`; the digest
// binds the filed name, so x cannot be offered by digest and comes here.
func TestAPlacedSpacePullsAnInputTheHolderFiledUnderAnotherName(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)

	pulls := 0

	err := bw.HoldRemote("x", RemoteArtifact{
		Name:   "out",
		Digest: strings.Repeat("ab", 32),
		Holder: "local:/somewhere",
		Pull: func(_ context.Context, dst string) error {
			pulls++

			return os.WriteFile(filepath.Join(dst, "f.txt"), []byte("held\n"), 0o600)
		},
	})
	if err != nil {
		t.Fatalf("HoldRemote: %v", err)
	}

	space, remote, err := bw.PlacedTaskSpace(context.Background(), "consumer", []string{"x"}, nil, nil, nil, false, nil)
	if err != nil {
		t.Fatalf("PlacedTaskSpace: %v", err)
	}

	defer func() { _ = space.Close() }()

	if len(remote) != 0 {
		t.Errorf("remote = %v, want an input filed under another name pulled rather than left", remote)
	}

	if pulls != 1 {
		t.Errorf("pulled %d times, want once", pulls)
	}

	content, err := os.ReadFile(filepath.Join(space.Dir(), "x", "f.txt"))
	if err != nil || string(content) != "held\n" {
		t.Errorf("the input reads %q, %v", content, err)
	}
}

// TestHasArtifactSeesTheStoreAndWhatAWorkerHolds: a resume that keeps a get's
// artifact asks this before continuing, so a held one must count without a
// pull, and a missing one must not count.
func TestHasArtifactSeesTheStoreAndWhatAWorkerHolds(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)

	if bw.HasArtifact("repo") {
		t.Error("an artifact nothing produced counts as present")
	}

	_, err := bw.ResourceDir(context.Background(), "repo")
	if err != nil {
		t.Fatal(err)
	}

	if !bw.HasArtifact("repo") {
		t.Error("an artifact in the store counts as missing")
	}

	// The build root itself exists, so a name that climbs out of the store
	// must not read as present.
	if bw.HasArtifact("..") {
		t.Error("a name escaping the artifact store counts as present")
	}

	pulls := heldTree(t, bw)

	if !bw.HasArtifact("src") || *pulls != 0 {
		t.Errorf("a held artifact: present = %v after %d pulls, want present without one", bw.HasArtifact("src"), *pulls)
	}
}

// concurrentReader opens a task space reading src in the background and
// reports whether it saw the whole tree.
func concurrentReader(ctx context.Context, bw BuildWorkspace, step string) <-chan error {
	done := make(chan error, 1)

	go func() {
		space, err := bw.TaskSpace(ctx, step, []string{"src"}, nil, nil, nil)
		if err != nil {
			done <- err

			return
		}

		defer func() { _ = space.Close() }()

		content, err := os.ReadFile(filepath.Join(space.Dir(), "src", "f.txt"))
		if err == nil && string(content) != "held\n" {
			err = errors.New("read " + string(content))
		}

		done <- err
	}()

	return done
}

// earlyResult is what done delivered within a short wait, if anything — a
// margin, not a bound: a slow machine can only hide the race, never make a
// working gate look broken.
func earlyResult(done <-chan error) (finished bool, err error) {
	select {
	case err = <-done:
		return true, err
	case <-time.After(300 * time.Millisecond):
		return false, nil
	}
}

// TestConcurrentReadersOfAHeldArtifactShareOnePull: two in_parallel branches
// reading one held artifact. The second waits for the first's pull rather
// than deleting the directory it is filling and pulling again.
func TestConcurrentReadersOfAHeldArtifactShareOnePull(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)

	var pulls atomic.Int32

	started := make(chan struct{})
	release := make(chan struct{})

	err := bw.HoldRemote("src", RemoteArtifact{
		Digest: strings.Repeat("ab", 32),
		Holder: "local:/somewhere",
		Pull: func(_ context.Context, dst string) error {
			if pulls.Add(1) == 1 {
				close(started)
				<-release
			}

			return os.WriteFile(filepath.Join(dst, "f.txt"), []byte("held\n"), 0o600)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	first := concurrentReader(context.Background(), bw, "a")
	<-started

	second := concurrentReader(context.Background(), bw, "b")
	finished, secondErr := earlyResult(second)

	close(release)

	if finished {
		t.Errorf("the second reader finished (%v) while the first pull was still in flight", secondErr)
	} else {
		secondErr = <-second
	}

	firstErr := <-first
	if firstErr != nil {
		t.Errorf("first reader: %v", firstErr)
	}

	if secondErr != nil {
		t.Errorf("second reader: %v", secondErr)
	}

	if n := pulls.Load(); n != 1 {
		t.Errorf("pulled %d times for two concurrent readers, want once", n)
	}
}

// TestAWaitingReaderPullsItselfWhenTheFirstPullIsAbandoned: the pull a reader
// waited on failed for the first reader's own reason — its branch cancelled
// under fail_fast — so the waiter pulls rather than inheriting that failure.
func TestAWaitingReaderPullsItselfWhenTheFirstPullIsAbandoned(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)

	var pulls atomic.Int32

	started := make(chan struct{})

	err := bw.HoldRemote("src", RemoteArtifact{
		Digest: strings.Repeat("ab", 32),
		Holder: "local:/somewhere",
		Pull: func(ctx context.Context, dst string) error {
			if pulls.Add(1) == 1 {
				close(started)
				<-ctx.Done()

				return ctx.Err()
			}

			return os.WriteFile(filepath.Join(dst, "f.txt"), []byte("held\n"), 0o600)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	first := concurrentReader(ctx, bw, "a")
	<-started

	second := concurrentReader(context.Background(), bw, "b")
	finished, secondErr := earlyResult(second)

	cancel()

	if !finished {
		secondErr = <-second
	}

	firstErr := <-first
	if !errors.Is(firstErr, context.Canceled) {
		t.Errorf("first reader: %v, want its own cancellation", firstErr)
	}

	if secondErr != nil {
		t.Errorf("second reader inherited the first's failure: %v", secondErr)
	}
}

// TestAHoldOutlivesTheProcessThatMadeIt: a build continuing in the same tree, as a resume does, learns what a worker held from the tree and pulls it, while a hold a later capture superseded stays superseded.
func TestAHoldOutlivesTheProcessThatMadeIt(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)
	heldTree(t, bw)
	supersededHold(t, bw, "old")

	provider := newTestCopyProvider(t)
	provider.Reuse(bw.Root())

	resumed, err := provider.NewBuild(t.Context(), "build")
	if err != nil {
		t.Fatal(err)
	}

	var asked []string

	err = resumed.RestoreHeld(testLedger, func(holder, digest string) func(context.Context, string) error {
		asked = append(asked, holder+" "+digest)

		return func(_ context.Context, dst string) error {
			return os.WriteFile(filepath.Join(dst, "f.txt"), []byte("held\n"), 0o600)
		}
	})
	if err != nil {
		t.Fatalf("RestoreHeld: %v", err)
	}

	reader, err := resumed.TaskSpace(t.Context(), "reader", []string{"src"}, nil, nil, nil)
	if err != nil {
		t.Fatalf("the continuing build could not read what the worker held: %v", err)
	}

	defer func() { _ = reader.Close() }()

	content, err := os.ReadFile(filepath.Join(reader.Dir(), "src", "f.txt"))
	if err != nil || string(content) != "held\n" {
		t.Errorf("the reader saw %q, %v; want the pulled tree", content, err)
	}

	if want := "local:/somewhere " + strings.Repeat("ab", 32); len(asked) != 1 || asked[0] != want {
		t.Errorf("restored pulls for %q, want only %q: the superseded hold must stay superseded", asked, want)
	}
}

// TestAPullCutShortLeavesTheHoldStanding: a process killed mid-pull leaves whatever it had written; a resume must still see the artifact as held, not take the partial tree as landed.
func TestAPullCutShortLeavesTheHoldStanding(t *testing.T) {
	t.Parallel()

	bw := newBuild(t)

	var asked []string

	err := bw.HoldRemote("src", RemoteArtifact{
		Digest: strings.Repeat("ab", 32),
		Holder: "local:/somewhere",
		Pull: func(ctx context.Context, dst string) error {
			writeFile(t, filepath.Join(dst, "half.txt"), "partial\n")

			// The process dies here: whatever a resume finds on disk now is all it gets.
			asked = restoredHolds(ctx, t, bw.Root())

			return errors.New("killed")
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	space, err := bw.TaskSpace(t.Context(), "reader", []string{"src"}, nil, nil, nil)
	if err == nil {
		_ = space.Close()

		t.Fatal("the reader ran against a pull that failed")
	}

	if want := "local:/somewhere " + strings.Repeat("ab", 32); len(asked) != 1 || asked[0] != want {
		t.Errorf("a resume mid-pull restored holds %q, want %q: a partial tree was taken as landed", asked, want)
	}
}

// TestAHoldRecordedInTheTreeBeforeTheLedgerIsStillRead: a run that failed under an older steps left held.json in its tree, and its resume must not start with those artifacts absent.
func TestAHoldRecordedInTheTreeBeforeTheLedgerIsStillRead(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	err := os.WriteFile(filepath.Join(root, "held.json"), []byte(`{"src":{"name":"","digest":"`+strings.Repeat("ab", 32)+`","holder":"local:/somewhere"}}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if want, got := []string{"local:/somewhere " + strings.Repeat("ab", 32)}, restoredHolds(t.Context(), t, root); !slices.Equal(got, want) {
		t.Errorf("restored holds %q, want %q from the tree's own record", got, want)
	}
}

// restoredHolds opens a build continuing in root, as a resume does, and lists the holds it restored as "holder digest".
func restoredHolds(ctx context.Context, t *testing.T, root string) []string {
	t.Helper()

	provider := newTestCopyProvider(t)
	provider.Reuse(root)

	resumed, err := provider.NewBuild(ctx, "build")
	if err != nil {
		t.Fatal(err)
	}

	var asked []string

	err = resumed.RestoreHeld(testLedger, func(holder, digest string) func(context.Context, string) error {
		asked = append(asked, holder+" "+digest)

		return func(context.Context, string) error { return nil }
	})
	if err != nil {
		t.Fatal(err)
	}

	return asked
}

// supersededHold records name as held and then captures it here, which is what a later step producing it locally does.
func supersededHold(t *testing.T, bw BuildWorkspace, name string) {
	t.Helper()

	err := bw.HoldRemote(name, RemoteArtifact{Digest: strings.Repeat("ef", 32), Holder: "local:", Pull: func(context.Context, string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}

	space, err := bw.TaskSpace(t.Context(), "producer", nil, []string{name}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	err = space.Capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	_ = space.Close()
}

// testLedger is every test's: a tree's name carries its provider's random token, so no two tests share a record.
//
//nolint:gochecknoglobals // shared the way a state database is
var testLedger = &memLedger{}

// memLedger is a HoldLedger a test's two builds share, as two processes share a run's row.
type memLedger struct {
	mu    sync.Mutex
	holds map[string][]byte
	filed map[string]bool
}

func (l *memLedger) SaveHolds(tree string, filed bool, holds []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.holds == nil {
		l.holds, l.filed = map[string][]byte{}, map[string]bool{}
	}

	l.holds[tree], l.filed[tree] = holds, filed

	return nil
}

func (l *memLedger) Holds(tree string) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.holds[tree], nil
}
