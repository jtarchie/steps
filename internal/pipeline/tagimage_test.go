package pipeline

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/sqlite"
)

type fakeResolver struct {
	digest string
	err    error
}

func (f fakeResolver) ImageDigest(context.Context, string) (string, error) { return f.digest, f.err }

// fakeDaemon holds digest (registry or not) once held is true, which a pull makes so unless pullErr says otherwise.
type fakeDaemon struct {
	held     bool
	digest   string
	registry bool
	pullErr  error
	pulled   []string
}

func (f *fakeDaemon) LocalImage(context.Context, string) (string, bool, error) {
	if !f.held {
		return "", false, nil
	}

	return f.digest, f.registry, nil
}

func (f *fakeDaemon) Pull(_ context.Context, image string) error {
	f.pulled = append(f.pulled, image)
	if f.pullErr != nil {
		return f.pullErr
	}

	f.held = true

	return nil
}

const (
	onlineDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	localID      = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// tagPipeline is a job whose one task runs image, placed on a worker unless local, adopted into a fresh store.
func tagPipeline(t *testing.T, image string, local bool) (*config.Config, store.Store, string) {
	t.Helper()

	placement := "\n      tags: [remote]"
	if local {
		placement = ""
	}

	cfg, err := config.Parse([]byte("jobs:\n- name: build\n  plan:\n    - task: t\n      run: 'true'\n      image: "+image+placement+"\n"), "p", nil)
	if err != nil {
		t.Fatal(err)
	}

	st, err := sqlite.OpenStore(filepath.Join(t.TempDir(), "state.db"), "test")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = st.Close() })

	err = Adopt(t.Context(), st, cfg)
	if err != nil {
		t.Fatal(err)
	}

	return cfg, st, config.ImageResourceName(image)
}

func TestATagChecksToTheSameReferenceOnlineAndFromTheLocalCopy(t *testing.T) {
	t.Parallel()

	const image = "localhost:5000/team/go:1.23"

	online := "localhost:5000/team/go@" + onlineDigest
	down := errors.New("registry down")

	for name, tc := range map[string]struct {
		resolver  fakeResolver
		daemon    *fakeDaemon
		placed    bool
		recorded  string
		pull      bool
		reference string
		pulled    int
		failed    bool
	}{
		"online":            {resolver: fakeResolver{digest: onlineDigest}, daemon: &fakeDaemon{}, pull: true, reference: online},
		"recorded":          {resolver: fakeResolver{err: down}, daemon: &fakeDaemon{held: true, digest: localID}, recorded: onlineDigest, pull: true, reference: online},
		"held":              {resolver: fakeResolver{err: down}, daemon: &fakeDaemon{held: true, digest: onlineDigest, registry: true}, pull: true, reference: online},
		"pulled by tag":     {resolver: fakeResolver{err: down}, daemon: &fakeDaemon{digest: onlineDigest, registry: true}, pull: true, reference: online, pulled: 1},
		"planned":           {resolver: fakeResolver{err: down}, daemon: &fakeDaemon{digest: onlineDigest, registry: true}, reference: image},
		"built here":        {resolver: fakeResolver{err: down}, daemon: &fakeDaemon{held: true, digest: localID}, pull: true, reference: localID},
		"pull fails":        {resolver: fakeResolver{err: down}, daemon: &fakeDaemon{pullErr: errors.New("pull refused")}, pull: true, pulled: 1, failed: true},
		"placed on workers": {resolver: fakeResolver{err: down}, daemon: &fakeDaemon{held: true, digest: onlineDigest, registry: true}, placed: true, pull: true, reference: image},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg, st, resource := tagPipeline(t, image, !tc.placed)

			if tc.recorded != "" {
				_, err := st.RecordVersions(t.Context(), resource, []map[string]any{{"digest": tc.recorded}}, 0)
				if err != nil {
					t.Fatal(err)
				}
			}

			ctx := checkTagImages(WithImageResolver(t.Context(), tc.resolver), cfg, st, "build", tc.daemon, tc.pull)
			got := tagImagesFrom(ctx)[resource]

			if got.reference != tc.reference || len(tc.daemon.pulled) != tc.pulled || (got.err != nil) != tc.failed {
				t.Errorf("checked = %+v after %d pulls, want reference %q, %d pulls, failed %v", got, len(tc.daemon.pulled), tc.reference, tc.pulled, tc.failed)
			}

			if tc.failed && (!strings.Contains(got.err.Error(), "registry down") || !strings.Contains(got.err.Error(), "pull refused")) {
				t.Errorf("err = %v, want both failures named", got.err)
			}

			assertFiled(t, st, resource, map[string][]string{"online": {onlineDigest}, "built here": {}}[name])
		})
	}
}

// assertFiled holds resource's version_history to want, unless want is nil.
func assertFiled(t *testing.T, st store.Versions, resource string, want []string) {
	t.Helper()

	if want == nil {
		return
	}

	recorded, err := checkedVersions(t.Context(), st, resource)
	if err != nil {
		t.Fatal(err)
	}

	got := make([]string, 0, len(recorded))
	for _, version := range recorded {
		digest, _ := version["digest"].(string)
		got = append(got, digest)
	}

	if !slices.Equal(got, want) {
		t.Errorf("version_history = %v, want %v: a check's digest filed, never a copy only this machine holds", got, want)
	}
}

// A plan checks nothing: it hashes a tag's step under the digest last filed, and under no digest before one is.
func TestAPlanReadsTheDigestLastFiled(t *testing.T) {
	t.Parallel()

	const image = "localhost:5000/team/go:1.23"

	cfg, st, resource := tagPipeline(t, image, true)

	if _, ok := tagImagesFrom(recordedTagImages(t.Context(), cfg, st, "build"))[resource]; ok {
		t.Fatal("a plan resolved a tag nothing has filed a digest for")
	}

	_, err := st.RecordVersions(t.Context(), resource, []map[string]any{{"digest": onlineDigest}}, 0)
	if err != nil {
		t.Fatal(err)
	}

	got := tagImagesFrom(recordedTagImages(t.Context(), cfg, st, "build"))[resource]
	if got.reference != "localhost:5000/team/go@"+onlineDigest {
		t.Errorf("planned reference = %q, want the digest last filed", got.reference)
	}
}

// tagImageRow runs fetchTagImage for a placed step (so nothing is pulled) under a container whose id is 41, with images as the run's lookups.
func tagImageRow(t *testing.T, images map[string]tagImage) ([]events.Event, error) {
	t.Helper()

	var collected []events.Event

	bus := events.New(func(e events.Event) { collected = append(collected, e) })
	ctx := withResume(events.WithBus(context.Background(), bus), newRunState("run"))
	ctx = withTagImages(withChildrenOf(ctx, stepMark{id: 41}), images)

	err := fetchTagImage(ctx, &config.Config{}, "build", config.Step{Task: "t", Run: "true", Image: "golang:1.23", Tags: []string{"remote"}})
	bus.Close()

	return collected, err
}

func TestATagImagesGetIsAChildRowOfTheStepItServes(t *testing.T) {
	t.Parallel()

	collected, err := tagImageRow(t, map[string]tagImage{"golang:1.23": {reference: "golang@" + onlineDigest, shown: "golang:1.23@" + onlineDigest}})
	if err != nil {
		t.Fatal(err)
	}

	started := stepStartedNamed(t, collected, "get", "golang:1.23")
	if started.ParentStepID != 41 {
		t.Errorf("the get's parent = %d, want the step it serves (41)", started.ParentStepID)
	}

	said := slices.ContainsFunc(collected, func(e events.Event) bool {
		return e.StepID == started.StepID && strings.Contains(e.Text, "golang:1.23@"+onlineDigest)
	})
	finished := slices.ContainsFunc(collected, func(e events.Event) bool {
		return e.StepID == started.StepID && e.Type == events.TypeStepFinished && e.Status == events.StatusSucceeded
	})

	if !said || !finished {
		t.Errorf("events %+v: want the full tag@digest said on the get's own row, and the row finished", collected)
	}
}

func TestATagThatCouldNotBeHadFailsTheStepItServes(t *testing.T) {
	t.Parallel()

	_, err := tagImageRow(t, map[string]tagImage{"golang:1.23": {err: errors.New("both failed")}})
	if err == nil || !strings.Contains(err.Error(), "both failed") {
		t.Errorf("fetchTagImage = %v, want the lookup's failure to fail the step", err)
	}
}

type movingResolver struct {
	digest *string
	asked  *int
}

func (m movingResolver) ImageDigest(context.Context, string) (string, error) {
	*m.asked++

	return *m.digest, nil
}

// TestAnExportsCallRunsTheDigestItsTagNamesCheckedAtMostOncePerInterval: the runner spec a call is handed carries the digest, a call inside the interval asks no registry, and one after it runs what the tag moved to (#404).
func TestAnExportsCallRunsTheDigestItsTagNamesCheckedAtMostOncePerInterval(t *testing.T) {
	t.Parallel()

	cfg, err := config.Parse([]byte(`
mcp_exports:
- name: shell
  access: "true"
  image: example.com/tools:1
  tools:
  - {name: where, description: Say where this runs, run: pwd}
jobs:
- name: build
  plan:
  - task: noop
    run: "true"
`), "p", nil)
	if err != nil {
		t.Fatal(err)
	}

	digest, asked, now := onlineDigest, 0, time.Unix(0, 0)
	ctx := WithImageResolver(t.Context(), movingResolver{digest: &digest, asked: &asked})
	pins := &exportPins{cfg: cfg, every: time.Minute, now: func() time.Time { return now }, checked: map[string]exportPin{}}

	if got := pins.pinned(ctx, "example.com/tools:1"); got != "example.com/tools@"+onlineDigest {
		t.Fatalf("the call runs %q, want the tag's digest", got)
	}

	digest = localID

	if got := pins.pinned(ctx, "example.com/tools:1"); got != "example.com/tools@"+onlineDigest || asked != 1 {
		t.Errorf("a call inside the interval runs %q after %d checks, want the digest held and one check", got, asked)
	}

	now = now.Add(time.Minute)

	if got := pins.pinned(ctx, "example.com/tools:1"); got != "example.com/tools@"+localID {
		t.Errorf("a call after the interval runs %q, want the digest the tag moved to", got)
	}

	if got := pins.pinned(ctx, "example.com/other:1"); got != "example.com/other:1" || asked != 2 {
		t.Errorf("an image the export does not name runs %q after %d checks, want it untouched and unasked", got, asked)
	}
}
