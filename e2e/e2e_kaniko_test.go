package e2e

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/dockerapi"
	"github.com/jtarchie/steps/internal/testdocker"
)

// kanikoDockerfile is the shape that broke kaniko under steps: a usrmerge Debian base (its /sbin is a symlink, which kaniko cannot lay over a mounted /sbin/docker-init), a RUN, a stage copied from, and a Dockerfile that branches on TARGETARCH, which kaniko leaves empty. The base from ECR's mirror of Docker Hub, whose anonymous pull limit the machine shares; kaniko pulls it itself, past the daemon's store.
const kanikoDockerfile = `FROM ` + kanikoBase + ` AS build
ARG TARGETARCH
ARG TARGETOS
ARG TARGETPLATFORM
ARG BUILDOS
ARG BUILDARCH
ARG BUILDPLATFORM
RUN test -n "$TARGETARCH" && test "$TARGETPLATFORM" = "$TARGETOS/$TARGETARCH" && test "$BUILDPLATFORM" = "$BUILDOS/$BUILDARCH" && test "$BUILDPLATFORM" = "$TARGETPLATFORM" && echo "$TARGETARCH" > /arch
FROM ` + kanikoBase + `
COPY --from=build /arch /arch
COPY hello /hello
`

// kanikoPasswordOnce exports the registry password once for the whole process: every kaniko test wants the same value, so leaving it set is what lets them run in parallel, which t.Setenv refuses.
var kanikoPasswordOnce sync.Once //nolint:gochecknoglobals // one export the package's kaniko tests share by design

// exportKanikoPassword sets KANIKO_REGISTRY_PASSWORD, the name kanikoPipeline's password_env reads, to the test registry's password.
func exportKanikoPassword(t *testing.T) {
	t.Helper()

	kanikoPasswordOnce.Do(func() {
		err := os.Setenv("KANIKO_REGISTRY_PASSWORD", testdocker.RegistryPassword) //nolint:usetesting // deliberately process-wide; see kanikoPasswordOnce
		if err != nil {
			t.Fatalf("export the kaniko password: %v", err)
		}
	})
}

const kanikoBase = "public.ecr.aws/docker/library/debian:trixie-slim@sha256:a72b4433de1cf7d6bae0c4cee74d0547f58601a643b3375f070c51600d63b6b2"

// kanikoPipeline builds kanikoDockerfile with the built-in, pushes it to repository, fetches the pushed digest back and runs a task in it.
func kanikoPipeline(repository string) string {
	return kanikoPipelineWith(repository, "src/app/Dockerfile", "CONTEXT: src/app", `echo "built $(cat /hello) for $(cat /arch)"`)
}

// kanikoPipelineWith writes kanikoDockerfile at dockerfile, gives the built-in params, and runs smoke in what it built.
func kanikoPipelineWith(repository, dockerfile, params, smoke string) string {
	return `
resources:
- name: app
  type: registry-image
  source:
    repository: ` + repository + `
    username: ` + testdocker.RegistryUsername + `
    password_env: KANIKO_REGISTRY_PASSWORD
jobs:
- name: publish
  plan:
  - task: source
    outputs: [src]
    run: |
      mkdir src/app
      cat > ` + dockerfile + ` <<'EOF'
` + indentLines(kanikoDockerfile, "      ") + `      EOF
      echo hello > src/app/hello
  - task: "@builtin/kaniko-build"
    inputs: [src]
    params:
      ` + params + `
  - task: format
    inputs: [image]
    run: tar -tf image/image.tar | grep -qx './oci-layout' && echo "an OCI tarball"
  - put: app
    inputs: [image]
    params:
      image: image/image.tar
  - get: app
  - task: smoke
    image: app
    run: ` + smoke + `
`
}

// TestEndToEndKanikoBuildPushesAnImageATaskRuns: @builtin/kaniko-build builds a multi-stage Debian Dockerfile without privilege, the registry-image put pushes its tarball, and the pushed digest runs as a task's image, built for the daemon's own architecture.
func TestEndToEndKanikoBuildPushesAnImageATaskRuns(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)
	exportKanikoPassword(t)

	_, arch := testdocker.Platform(t.Context(), t)
	repository := testdocker.Registry(t) + "/kaniko/app-" + strconv.FormatInt(time.Now().UnixNano(), 36)

	path := writePipeline(t, t.TempDir(), kanikoPipeline(repository))

	out := captureStdout(t, func() { mustRun(t, "run", path, "--job", "publish") })
	if !strings.Contains(out, "built hello for "+arch) {
		t.Errorf("run printed %q, want the smoke task to report hello built for %s", out, arch)
	}

	if !strings.Contains(out, "an OCI tarball") {
		t.Errorf("run printed %q, want image/image.tar to be an OCI layout's tarball, as oci-build writes, not docker-save's", out)
	}
}

// TestEndToEndKanikoBuildTakesATargetAndADockerfileOutsideTheContext: DOCKERFILE and TARGET mean what they mean to oci-build, so the image is the named stage alone.
func TestEndToEndKanikoBuildTakesATargetAndADockerfileOutsideTheContext(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)
	exportKanikoPassword(t)

	path := writePipeline(t, t.TempDir(), kanikoPipelineWith(testdocker.Registry(t)+"/kaniko/target",
		"src/Dockerfile.kaniko", "{CONTEXT: src/app, DOCKERFILE: src/Dockerfile.kaniko, TARGET: build}",
		`test -s /arch && ! test -e /hello && echo "the build stage alone"`))

	out := captureStdout(t, func() { mustRun(t, "run", path, "--job", "publish") })
	if !strings.Contains(out, "the build stage alone") {
		t.Errorf("run printed %q, want the image to be the build stage, with no /hello", out)
	}
}

// TestEndToEndKanikoBuildIsReproducibleAndCached: two cold builds of one context push one digest, and a forced rebuild beside the first reads its base image and its RUN layer from the caches: path rather than fetching and running them again.
func TestEndToEndKanikoBuildIsReproducibleAndCached(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)
	exportKanikoPassword(t)

	registry := testdocker.Registry(t)
	first := writePipeline(t, t.TempDir(), kanikoPipeline(registry+"/kaniko/first"))
	second := writePipeline(t, t.TempDir(), kanikoPipeline(registry+"/kaniko/second"))
	root := t.TempDir()

	digests := map[string]string{}
	stderr := captureStderr(t)

	for _, run := range []struct {
		name, path, repository string
		args                   []string
	}{
		{"cold", first, "first", []string{"--workspace-root", root}},
		{"warm", first, "first", []string{"--workspace-root", root, "--force"}},
		{"cold elsewhere", second, "second", []string{"--workspace-root", t.TempDir()}},
	} {
		before := len(stderr())
		mustRun(t, append([]string{"run", run.path, "--job", "publish"}, run.args...)...)
		out := stderr()[before:]

		warm := run.name == "warm"

		// The warmer says this once per FROM it finds in --cache-dir: cold, only the second FROM of the base the first just fetched.
		if found, want := strings.Count(out, "Image already in cache"), map[bool]int{true: 2, false: 1}[warm]; found != want {
			t.Errorf("%s build: %d bases found in --cache-dir, want %d\n%s", run.name, found, want, out)
		}

		if cached := strings.Contains(out, "Found cached layer"); cached != warm {
			t.Errorf("%s build: read its RUN layer from --cache-repo = %t, want %t\n%s", run.name, cached, warm, out)
		}

		digests[run.name] = registryDescriptor(t, registry+"/kaniko/"+run.repository+":latest").Digest.String()
	}

	if digests["cold"] != digests["warm"] || digests["cold"] != digests["cold elsewhere"] {
		t.Errorf("digests %v, want one image from one context", digests)
	}
}

// TestEndToEndKanikoBuildStopsWhenCancelled: with no init, the task's shell is PID 1, which ignores a TERM it has no handler for, so a cancelled build waited out the grace and was killed. It exits 143, the TERM it forwarded, where the grace's force removal is a 137.
func TestEndToEndKanikoBuildStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: publish
  plan:
  - task: source
    outputs: [src]
    run: printf 'FROM `+kanikoBase+`\nRUN echo kaniko-$((40+2)) && sleep 300\n' > src/Dockerfile
  - task: "@builtin/kaniko-build"
    inputs: [src]
    params: {CONTEXT: src}
`)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	out, errOut := &lockedBuffer{}, &lockedBuffer{}
	done := make(chan error, 1)

	go func() {
		done <- cli.RunContext(askNoRegistry(ctx), cli.Streams{Out: out, Err: errOut}, []string{"run", path, "--job", "publish"})
	}()

	// The RUN's own output, which kaniko's log of the command (kaniko-$((40+2))) never matches: the TERM lands in the executor, not in a pull.
	deadline := time.After(5 * time.Minute)
	for !strings.Contains(out.String()+errOut.String(), "kaniko-42") {
		select {
		case err := <-done:
			t.Fatalf("the run ended before the RUN started: %v\n%s\n%s", err, out.String(), errOut.String())
		case <-deadline:
			t.Fatalf("the RUN never started:\n%s\n%s", out.String(), errOut.String())
		case <-time.After(100 * time.Millisecond):
		}
	}

	// Exit status, not elapsed time: a loaded machine stretched the forwarded stop past 7s.
	exited := awaitBuildExit(t, errOut.String())

	cancelled := time.Now()

	cancel()

	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the run never ended after its cancel")
	}

	t.Logf("ended %s after its cancel", time.Since(cancelled).Round(100*time.Millisecond))

	if got := <-exited; got.err != nil || got.code != 143 {
		t.Errorf("the cancelled build exited %d (%v), want 143: the TERM forwarded, not the force removal after the grace", got.code, got.err)
	}
}

// buildExit is how the build's container ended, as docker reports it.
type buildExit struct {
	code int
	err  error
}

// awaitBuildExit waits on the container of the run logged in transcript that printed kaniko-42. The exit code comes from docker, since steps discards it on a cancel; registered before the cancel, so it outruns steps' own TERM, wait and removal, and a lost race is "no such container", not a 137.
func awaitBuildExit(t *testing.T, transcript string) <-chan buildExit {
	t.Helper()

	_, afterRun, _ := strings.Cut(transcript, " run=")
	runID, _, _ := strings.Cut(afterRun, " ")

	docker, err := dockerapi.New("")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = docker.Close() })

	containers, err := docker.ListContainers(t.Context(), map[string]string{"steps.run": runID})
	if err != nil {
		t.Fatal(err)
	}

	// The run's other containers (source's, until it is reclaimed) never printed the RUN's output.
	build := ""

	for _, container := range containers {
		if strings.Contains(docker.ContainerLogTail(t.Context(), container.ID, 20), "kaniko-42") {
			build = container.ID
		}
	}

	if build == "" {
		t.Fatalf("no container of run %q printed kaniko-42: %v", runID, containers)
	}

	exited := make(chan buildExit, 1)

	go func() {
		code, err := docker.Wait(t.Context(), build)
		exited <- buildExit{code, err}
	}()

	return exited
}

// registryDescriptor is what testdocker.Registry serves for ref, over a transport closed with the test, which goleak would otherwise find idling.
func registryDescriptor(t *testing.T, ref string) *v1.Descriptor {
	t.Helper()

	parsed, err := name.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}

	transport, _ := remote.DefaultTransport.(*http.Transport)
	transport = transport.Clone()
	t.Cleanup(transport.CloseIdleConnections)

	descriptor, err := remote.Head(parsed, remote.WithContext(t.Context()), remote.WithTransport(transport),
		remote.WithAuth(&authn.Basic{Username: testdocker.RegistryUsername, Password: testdocker.RegistryPassword}))
	if err != nil {
		t.Fatalf("HEAD %s: %v", ref, err)
	}

	return descriptor
}
