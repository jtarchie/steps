package workspace

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

var errComposeRefused = errors.New("no")

// collected is a build whose findings artifact was reset and then left in parts on workers, with a Holds that counts what is composed and pulled.
func collected(t *testing.T, holders map[string]string, composeErr error) (BuildWorkspace, context.Context, *map[string]string, *int) {
	t.Helper()

	bw := newBuild(t)
	pulls, asked := 0, map[string]string(nil)

	holds := Holds{
		Pull: func(_, digest string) func(context.Context, string) error {
			return func(_ context.Context, dst string) error {
				pulls++

				return os.WriteFile(filepath.Join(dst, "f.txt"), []byte(digest), 0o600)
			}
		},
		Claim: func(context.Context, string, string) error { return nil },
		Compose: func(_ context.Context, _ string, parts map[string]string) (string, error) {
			asked = parts

			return "whole", composeErr
		},
	}

	err := bw.ResetArtifact(t.Context(), "findings")
	if err != nil {
		t.Fatal(err)
	}

	for dir, holder := range holders {
		err = bw.HoldRemote("findings/"+dir, RemoteArtifact{Digest: "d-" + dir, Holder: holder, Pull: holds.Pull(holder, "d-"+dir)})
		if err != nil {
			t.Fatal(err)
		}
	}

	return bw, WithHolds(t.Context(), holds), &asked, &pulls
}

// TestACollectionWhollyOnOneWorkerStaysThere: the parts become one held artifact, a cell that produced nothing keeps its directory, and no part is left to shadow it.
func TestACollectionWhollyOnOneWorkerStaysThere(t *testing.T) {
	t.Parallel()

	bw, ctx, asked, pulls := collected(t, map[string]string{"a": "local:", "b": "local:"}, nil)
	build, _ := bw.(*isolatingBuild)

	err := os.Mkdir(filepath.Join(build.artifacts, "findings", "empty"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = bw.GatherHeld(ctx, "findings")
	if err != nil {
		t.Fatalf("GatherHeld: %v", err)
	}

	if want := map[string]string{"a": "d-a", "b": "d-b", "empty": ""}; !maps.Equal(*asked, want) {
		t.Errorf("composed %v, want %v", *asked, want)
	}

	held, ok := build.remoteArtifact("findings")
	if !ok || held.Digest != "whole" || len(build.partsOf("findings")) != 0 || *pulls != 0 {
		t.Errorf("held %+v (%v), parts %v, %d pulls; want the composed tree alone, nothing fetched", held, ok, build.partsOf("findings"), *pulls)
	}
}

// TestACollectionNoOneWorkerCanComposeComesHome: parts on two machines, a part already here, and a worker that refuses each end as one whole tree on this disk.
func TestACollectionNoOneWorkerCanComposeComesHome(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		holders map[string]string
		here    bool
		refuse  error
	}{
		"two workers": {holders: map[string]string{"a": "local:/one", "b": "local:/two"}},
		"part here":   {holders: map[string]string{"a": "local:", "b": "local:"}, here: true},
		"refused":     {holders: map[string]string{"a": "local:", "b": "local:"}, refuse: errComposeRefused},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			bw, ctx, _, pulls := collected(t, tc.holders, tc.refuse)
			build, _ := bw.(*isolatingBuild)

			if tc.here {
				err := os.Mkdir(filepath.Join(build.artifacts, "findings", "c"), 0o750)
				if err != nil {
					t.Fatal(err)
				}

				writeFile(t, filepath.Join(build.artifacts, "findings", "c", "f.txt"), "d-c")
			}

			err := bw.GatherHeld(ctx, "findings")
			if err != nil {
				t.Fatalf("GatherHeld: %v", err)
			}

			for _, dir := range []string{"a", "b"} {
				body, err := os.ReadFile(filepath.Join(build.artifacts, "findings", dir, "f.txt")) //nolint:gosec // under the test's own build
				if err != nil || string(body) != "d-"+dir {
					t.Errorf("findings/%s reads %q, %v", dir, body, err)
				}
			}

			if *pulls != 2 || len(build.partsOf("findings")) != 0 {
				t.Errorf("%d pulls, parts left %v; want each part fetched once", *pulls, build.partsOf("findings"))
			}
		})
	}
}

// TestResettingACollectionForgetsItsParts: a second visit to the block must not merge the first one's cells into its own.
func TestResettingACollectionForgetsItsParts(t *testing.T) {
	t.Parallel()

	bw, ctx, _, _ := collected(t, map[string]string{"stale": "local:"}, nil)
	build, _ := bw.(*isolatingBuild)

	err := bw.ResetArtifact(ctx, "findings")
	if err != nil {
		t.Fatal(err)
	}

	if parts := build.partsOf("findings"); len(parts) != 0 {
		t.Errorf("parts = %v after the reset, want none", parts)
	}
}

// TestACellFiledAsTheWholeCollectionIsAnError: a matrix whose cells replaced each other must stop at the matrix, not hand the next step one cell's files as if they were all of them.
func TestACellFiledAsTheWholeCollectionIsAnError(t *testing.T) {
	t.Parallel()

	bw, ctx, _, _ := collected(t, map[string]string{"a": "local:"}, nil)

	err := bw.HoldRemote("findings", RemoteArtifact{Digest: "d-b", Holder: "local:", Pull: func(context.Context, string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}

	err = bw.GatherHeld(ctx, "findings")
	if !errors.Is(err, ErrFiledWhole) {
		t.Errorf("GatherHeld = %v, want %v", err, ErrFiledWhole)
	}
}
