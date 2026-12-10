package testdocker

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/dockerapi"
)

// Under a throwaway owner, never this process's real scope: a sabotaged sweep must not be able to reach the daemon's or another session's volumes.
func TestSweepTakesWhatItsScopeLabelledAndNothingElse(t *testing.T) {
	client := dial(t)
	ctx := context.WithoutCancel(t.Context())

	owner := "steps-test-sweep-" + suffix(t)
	mine := map[string]string{ownerLabel: owner, pidLabel: "1", hostLabel: "here"}
	theirs := map[string]string{ownerLabel: owner, pidLabel: "2", hostLabel: "here"}

	t.Cleanup(func() { _, _ = sweep(ctx, client, map[string]string{ownerLabel: owner}) })

	loose, err := client.CreateVolume(ctx, owner+"-loose", mine, nil)
	if err != nil {
		t.Fatal(err)
	}

	mounted, err := client.CreateVolume(ctx, owner+"-mounted", mine, nil)
	if err != nil {
		t.Fatal(err)
	}

	other, err := client.CreateVolume(ctx, owner+"-other", theirs, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = client.RemoveVolume(ctx, other.Name) })

	needHolderImage(t, client)

	_, err = client.CreateHolder(ctx, owner+"-holder", holderImage, mine, []dockerapi.Bind{{Source: mounted.Name, Target: TreePath}})
	if err != nil {
		t.Fatal(err)
	}

	removed, err := sweep(ctx, client, mine)
	if err != nil {
		t.Fatalf("a volume a labelled container mounts is still the scope's to take: %v", err)
	}

	slices.Sort(removed)
	if want := []string{loose.Name, mounted.Name}; !slices.Equal(removed, want) {
		t.Fatalf("sweep removed %v, want %v", removed, want)
	}

	left, err := client.ListVolumes(ctx, map[string]string{ownerLabel: owner})
	if err != nil {
		t.Fatal(err)
	}

	if len(left) != 1 || left[0].Name != other.Name {
		t.Fatalf("after the sweep %v remain, want only %s, another pid's", left, other.Name)
	}
}

// What a sweep could not take is the failure, by name: a leftover nobody hears about is how the docker VM filled.
func TestSweepNamesWhatItCouldNotRemove(t *testing.T) {
	client := dial(t)
	ctx := context.WithoutCancel(t.Context())

	owner := "steps-test-sweep-" + suffix(t)
	mine := map[string]string{ownerLabel: owner, pidLabel: "1", hostLabel: "here"}

	stuck, err := client.CreateVolume(ctx, owner+"-stuck", mine, nil)
	if err != nil {
		t.Fatal(err)
	}

	needHolderImage(t, client)

	// Unlabelled, so the sweep does not take the container and the volume it mounts refuses removal.
	holder, err := client.CreateHolder(ctx, owner+"-holder", holderImage, nil, []dockerapi.Bind{{Source: stuck.Name, Target: TreePath}})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = client.RemoveVolume(ctx, stuck.Name) })
	t.Cleanup(func() { _ = client.RemoveContainer(ctx, holder) })

	_, err = sweep(ctx, client, mine)
	if err == nil || !strings.Contains(err.Error(), stuck.Name) {
		t.Fatalf("a volume the sweep could not remove must fail it by name, got %v", err)
	}
}

// A tree whose holder cannot be made still gives its volume back, and carries this process's labels so the exit sweep would take it if it did not.
func TestATreeThatSkipsLeavesNoVolume(t *testing.T) {
	client := dial(t)
	ctx := context.WithoutCancel(t.Context())

	trees := func() []string {
		volumes, err := client.ListVolumes(ctx, ownScope())
		if err != nil {
			t.Fatal(err)
		}

		var names []string

		for _, volume := range volumes {
			if strings.HasPrefix(volume.Name, "steps-test-tree-") {
				names = append(names, volume.Name)
			}
		}

		return names
	}

	before := trees()

	old := holderImage

	t.Cleanup(func() { holderImage = old })

	var made []string

	t.Run("holder image present", func(t *testing.T) {
		Tree(t, t.TempDir())

		made = trees()
	})

	if len(made) != len(before)+1 {
		t.Fatalf("the tree volume was not labelled for this process: %v", made)
	}

	holderImage = "127.0.0.1:1/steps-test/absent:1"

	t.Run("holder image absent", func(t *testing.T) {
		// This pull fails on purpose: neither fail the remote tier nor mark the run's docker tier skipped.
		t.Setenv(remoteDaemonEnv, "")
		t.Setenv(unreachableMarkerEnv, "")

		Tree(t, t.TempDir())
	})

	if after := trees(); !slices.Equal(after, before) {
		t.Fatalf("a tree that skipped left %v behind", after)
	}
}

func needHolderImage(t *testing.T, client *dockerapi.Client) {
	t.Helper()

	if !client.ImagePresent(t.Context(), holderImage) {
		err := client.Pull(t.Context(), holderImage, io.Discard)
		if err != nil {
			t.Skipf("cannot pull %s: %v", holderImage, err)
		}
	}
}

type runFunc func() int

func (f runFunc) Run() int { return f() }

// The seam a TestMain crosses: tests that passed, and a volume of this process's that the exit sweep could not take, is a failed run naming it.
func TestSweepingFailsAPassingRunThatLeftAVolume(t *testing.T) {
	client := dial(t)
	ctx := context.WithoutCancel(t.Context())

	needHolderImage(t, client)

	var stuck, holder string

	tests := runFunc(func() int {
		volume, err := client.CreateVolume(ctx, "steps-test-stuck-"+suffix(t), ownScope(), nil)
		if err != nil {
			t.Fatal(err)
		}

		stuck = volume.Name

		// Unlabelled, so the sweep leaves it and the volume it mounts refuses removal.
		holder, err = client.CreateHolder(ctx, stuck, holderImage, nil, []dockerapi.Bind{{Source: stuck, Target: TreePath}})
		if err != nil {
			t.Fatal(err)
		}

		return 0
	})

	t.Cleanup(func() { _ = client.RemoveVolume(ctx, stuck) })
	t.Cleanup(func() { _ = client.RemoveContainer(ctx, holder) })

	var report strings.Builder

	code := Sweeping(tests, &report).Run()
	if code == 0 || !strings.Contains(report.String(), stuck) {
		t.Fatalf("Sweeping exited %d reporting %q; want a failed run naming %s", code, report.String(), stuck)
	}
}
