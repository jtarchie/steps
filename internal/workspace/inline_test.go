package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func placedBuild(t *testing.T, root string, index CacheIndex) *isolatingBuild {
	t.Helper()

	provider, err := NewProvider(context.Background(), &Settings{Root: root, Placed: true}, false)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = provider.Close() })
	provider.AttachCacheIndex(index)

	bw, err := provider.NewBuild(context.Background(), "build")
	if err != nil {
		t.Fatal(err)
	}

	return bw.(*isolatingBuild)
}

func wantFilled(t *testing.T, pull func(context.Context, string) error) {
	t.Helper()

	dst := t.TempDir()

	err := pull(context.Background(), dst)
	if err != nil {
		t.Fatal(err)
	}

	if got := readFile(t, filepath.Join(dst, "V")); got != "tick" {
		t.Errorf("the carried tree reads %q, want tick", got)
	}
}

// TestAPlacedBuildCarriesASmallFetch: nothing of it stays in the build tree, a worker is offered its bytes, a process that has only the run's record gets them back, and a new root still finds the version cached.
func TestAPlacedBuildCarriesASmallFetch(t *testing.T) {
	t.Parallel()

	index, ledger := newMemIndex(), &memLedger{}
	fetch := func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "V"), []byte("tick"), 0o600)
	}

	first := placedBuild(t, t.TempDir(), index)

	err := first.RestoreHeld(ledger, nil)
	if err == nil {
		_, err = first.FetchResource(context.Background(), "tick", "key", fetch)
	}

	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Stat(filepath.Join(first.artifacts, "tick"))
	if !os.IsNotExist(err) {
		t.Errorf("the fetched tree stayed in the build tree: %v", err)
	}

	_, remote, err := first.PlacedTaskSpace(context.Background(), "use", []string{"tick"}, nil, nil, nil, false, nil)
	if err != nil || !remote["tick"].Inline() {
		t.Fatalf("a placed step is offered %+v (%v), want the tree carried here", remote, err)
	}

	wantFilled(t, remote["tick"].Pull)

	gone, err := ShelvedGone(first.root, ledger.holds[filepath.Base(first.root)])
	if gone != "" || err != nil {
		t.Errorf("a resume would refuse over %q (%v), and the record has it", gone, err)
	}

	wantARestartToFindTheFetch(t, first, index, ledger)
}

func wantARestartToFindTheFetch(t *testing.T, first *isolatingBuild, index CacheIndex, ledger *memLedger) {
	t.Helper()

	second := placedBuild(t, t.TempDir(), index)
	ledger.holds[filepath.Base(second.root)] = ledger.holds[filepath.Base(first.root)]

	err := second.RestoreHeld(ledger, nil)
	if err != nil {
		t.Fatal(err)
	}

	wantFilled(t, second.remote["tick"].Pull)

	_, err = second.FetchResource(context.Background(), "tick", "key", func(string) error { return errors.New("fetched again") })
	if err != nil {
		t.Errorf("a placed daemon's cache is its database, and a new root missed: %v", err)
	}
}
