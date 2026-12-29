package e2e

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/pipeline"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/testdocker"
)

// pushMarked pushes pullTestImage's filesystem plus a /marker file holding marker to ref, anonymously, and returns the digest the tag now names.
func pushMarked(t *testing.T, ref, marker string) string {
	t.Helper()

	return pushMarkedAs(t, ref, marker, authn.Anonymous)
}

func pushMarkedAs(t *testing.T, ref, marker string, auth authn.Authenticator) string {
	t.Helper()

	rootfs, os, arch := testdocker.RootFS(t, pullTestImage)

	base, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(rootfs)), nil })
	if err != nil {
		t.Fatal(err)
	}

	image, err := mutate.AppendLayers(empty.Image, base, fileLayer(t, "marker", marker))
	if err != nil {
		t.Fatal(err)
	}

	image, err = mutate.ConfigFile(image, &v1.ConfigFile{OS: os, Architecture: arch, Config: v1.Config{Env: []string{"PATH=/bin:/usr/bin"}}, RootFS: mustRootFS(t, image)})
	if err != nil {
		t.Fatal(err)
	}

	tag, err := name.NewTag(ref)
	if err != nil {
		t.Fatal(err)
	}

	transport, _ := remote.DefaultTransport.(*http.Transport)
	transport = transport.Clone()
	t.Cleanup(transport.CloseIdleConnections)

	err = remote.Write(tag, image, remote.WithContext(t.Context()), remote.WithTransport(transport), remote.WithAuth(auth))
	if err != nil {
		t.Fatalf("pushing %s: %v", ref, err)
	}

	digest, err := image.Digest()
	if err != nil {
		t.Fatal(err)
	}

	return digest.String()
}

func fileLayer(t *testing.T, path, content string) v1.Layer {
	t.Helper()

	var buffer bytes.Buffer

	writer := tar.NewWriter(&buffer)

	err := writer.WriteHeader(&tar.Header{Name: path, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))})
	if err == nil {
		_, err = writer.Write([]byte(content))
	}

	if err == nil {
		err = writer.Close()
	}

	if err != nil {
		t.Fatal(err)
	}

	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(buffer.Bytes())), nil })
	if err != nil {
		t.Fatal(err)
	}

	return layer
}

// TestEndToEndATagThatMovesRunsTheNewImage: an image: tag is checked on every run and each digest it names filed in version_history, so after it moves the next run pulls the new digest and runs a step its cache would otherwise have skipped (#403).
func TestEndToEndATagThatMovesRunsTheNewImage(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	repository := testdocker.OpenRegistry(t) + "/moving/busybox-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	first := pushMarked(t, repository+":v1", "one")

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - task: show
    image: `+repository+`:v1
    run: cat /marker
`)

	out := captureStdout(t, func() { runAskingRegistry(t, path) })
	if !strings.Contains(out, "one") || !strings.Contains(out, repository+":v1@"+first) {
		t.Fatalf("first run printed %q, want the step's output from the image the tag named and the digest it resolved to", out)
	}

	// The tag unchanged, the step is a cache hit: the digest the run checked is what its key holds.
	out = captureStdout(t, func() { runAskingRegistry(t, path) })
	if !strings.Contains(out, "skip: show") {
		t.Errorf("a run with the tag unmoved printed %q, want the step skipped as unchanged", out)
	}

	second := pushMarked(t, repository+":v1", "two")

	out = captureStdout(t, func() { runAskingRegistry(t, path) })
	if !strings.Contains(out, "two") || !strings.Contains(out, repository+":v1@"+second) {
		t.Errorf("second run printed %q, want the step run again in the image the tag moved to", out)
	}

	if got := imageVersions(t, openStoreFor(t, path), repository+":v1"); !slices.Equal(got, []string{first, second}) {
		t.Errorf("version_history for the tag = %v, want both digests it named, in order", got)
	}
}

// imageVersions are the digests the hidden resource image: image became has filed, oldest first.
func imageVersions(t *testing.T, st store.Versions, image string) []string {
	t.Helper()

	encoded, err := st.ResourceVersionsJSON(t.Context(), config.ImageResourceName(image))
	if err != nil {
		t.Fatal(err)
	}

	versions, err := store.DecodeVersions(encoded)
	if err != nil {
		t.Fatal(err)
	}

	digests := make([]string, 0, len(versions))
	for _, version := range versions {
		digest, _ := version["digest"].(string)
		digests = append(digests, digest)
	}

	return digests
}

// TestEndToEndARegistryDownOnTheFirstCheckRunsWhatTheDaemonPulls: with no digest ever filed and the check failing, the step still runs — the daemon pulls the tag — under the same digest an online run hashes, and nothing is filed as a version no check reported.
func TestEndToEndARegistryDownOnTheFirstCheckRunsWhatTheDaemonPulls(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	repository := testdocker.OpenRegistry(t) + "/down/busybox-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	digest := pushMarked(t, repository+":v1", "fallback")

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - task: show
    image: `+repository+`:v1
    run: cat /marker
`)

	out := captureStdout(t, func() { mustRun(t, "run", path, "--job", "build") })
	if !strings.Contains(out, "fallback") || !strings.Contains(out, repository+":v1@"+digest) || !strings.Contains(out, "pulled by tag") {
		t.Errorf("run printed %q, want the step run from the tag the daemon pulled, under the registry's digest, saying so", out)
	}

	if got := imageVersions(t, openStoreFor(t, path), repository+":v1"); len(got) != 0 {
		t.Errorf("version_history = %v, want nothing filed: no check reported it", got)
	}
}

// TestEndToEndAServedRunChecksItsImageAndThePollerNever: under steps web the job's run checks the tag, and the poll after it leaves the hidden resource alone, while it keeps checking the pipeline's own.
func TestEndToEndAServedRunChecksItsImageAndThePollerNever(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	repository := testdocker.OpenRegistry(t) + "/served/busybox-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	digest := pushMarked(t, repository+":v1", "served")

	path := writePipeline(t, t.TempDir(), probeType+`
resources:
- name: repo
  type: probe
  source: {}
jobs:
- name: build
  plan:
  - get: repo
    trigger: true
  - task: show
    image: `+repository+`:v1
    run: cat /marker
`)

	resolver := &countingResolver{}
	served := startWebForIn(t, func(ctx context.Context) context.Context { return pipeline.WithImageResolver(ctx, resolver) }, path, "--interval", "50ms")

	defer served.stop(t)

	name := cli.PipelineName(path)

	// The first poll builds the version it finds, which is the one run.
	run := waitForNthRun(t, served.state, name, "build", 1)
	waitForRunStatus(t, served.state, name, run.ID, string(store.RunSucceeded))

	settle(t, served.state, name, "repo")

	resolver.mu.Lock()
	asked := slices.Clone(resolver.asked)
	resolver.mu.Unlock()

	if !slices.Equal(asked, []string{repository + ":v1"}) {
		t.Errorf("the tag was checked for %q, want once, by the run", asked)
	}

	for _, page := range []string{"/p/" + name, "/p/" + name + "/resources"} {
		status, body := httpGet(t, "http://"+served.addr+page)
		if status != http.StatusOK || strings.Contains(body, config.ImageResourcePrefix) {
			t.Errorf("%s answered %d naming a hidden resource: %v; want it on no graph and no list", page, status, strings.Contains(body, config.ImageResourcePrefix))
		}
	}

	st := waitForStore(t, served.state, name)
	defer func() { _ = st.Close() }()

	_, found, err := st.LastChecked(t.Context(), config.ImageResourceName(repository+":v1"))
	if err != nil || found {
		t.Errorf("LastChecked(hidden) = %v, %v; want the poller never to have checked it", found, err)
	}

	if got := imageVersions(t, st, repository+":v1"); !slices.Equal(got, []string{digest}) {
		t.Errorf("version_history = %v, want the digest the run checked", got)
	}
}

// runAskingRegistry runs path's build job checking tags in their real registry, which the harness otherwise never asks.
func runAskingRegistry(t *testing.T, path string) {
	t.Helper()

	err := cli.RunContext(pipeline.WithImageResolver(t.Context(), pipeline.RegistryImageResolver{}), streamsFor(t), []string{"run", path, "--job", "build"})
	if err != nil {
		t.Fatal(err)
	}
}

// countingResolver answers every check from the real registry and remembers what it was asked.
type countingResolver struct {
	mu    sync.Mutex
	asked []string
}

func (c *countingResolver) ImageDigest(ctx context.Context, image string) (string, error) {
	c.mu.Lock()
	c.asked = append(c.asked, image)
	c.mu.Unlock()

	return pipeline.RegistryImageResolver{}.ImageDigest(ctx, image) //nolint:wrapcheck // the test reads the outcome, not the error's shape
}

// TestEndToEndAPinnedImageAsksNoRegistry: repo:tag@sha256:… is the author's pin, so the run makes no check for it, while a tag beside it in the same job is checked once.
func TestEndToEndAPinnedImageAsksNoRegistry(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	repository := testdocker.OpenRegistry(t) + "/pinned/busybox-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	digest := pushMarked(t, repository+":v1", "pinned")
	pushMarked(t, repository+":v2", "tagged")

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - task: pinned
    image: `+repository+`:v1@`+digest+`
    run: cat /marker
  - task: tagged
    image: `+repository+`:v2
    run: cat /marker
  - task: tagged-again
    image: `+repository+`:v2
    run: cat /marker
`)

	resolver := &countingResolver{}

	out := captureStdout(t, func() {
		err := cli.RunContext(pipeline.WithImageResolver(t.Context(), resolver), streamsFor(t), []string{"run", path, "--job", "build"})
		if err != nil {
			t.Fatal(err)
		}
	})

	if !strings.Contains(out, "pinned") || !strings.Contains(out, "tagged") {
		t.Errorf("run printed %q, want both steps to have run", out)
	}

	if !slices.Equal(resolver.asked, []string{repository + ":v2"}) {
		t.Errorf("the registry was asked for %q, want only the tag, once for the job", resolver.asked)
	}
}
