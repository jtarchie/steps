package e2e

// The daemon reaps the task caches of a pipeline it no longer holds, as Concourse's task_caches rows cascade off a destroyed pipeline's jobs (#384).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/dockerapi"
)

// taskCacheKey is workspace.TaskCacheKey, which depguard keeps out of e2e; a drift fails every test here at its first check that the run left caches.
func taskCacheKey(pipeline, step, path string) string {
	sum := sha256.New()

	for _, part := range []string{"steps/task-cache/v1", pipeline, "build", step, path} {
		sum.Write([]byte(part))
		sum.Write([]byte{0})
	}

	return hex.EncodeToString(sum.Sum(nil))
}

// gcPipeline keeps a cache on this machine (host), one in this machine's docker (boxed), a second there that the test holds mounted (held), and one on a local: worker with a root of its own (placed).
func gcPipeline(t *testing.T) string {
	t.Helper()

	return writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - task: host
    volatile: true
    caches: [{path: .h}]
    run: echo x > .h/x
  - task: boxed
    image: `+dockerE2EImage+`
    volatile: true
    caches: [{path: .d}]
    run: echo x > .d/x
  - task: held
    image: `+dockerE2EImage+`
    volatile: true
    caches: [{path: .d}]
    run: echo x > .d/x
  - task: placed
    tags: [box]
    image: `+dockerE2EImage+`
    volatile: true
    caches: [{path: .d}]
    run: echo x > .d/x
`)
}

type gcDaemon struct {
	served *webProcess
	docker *dockerapi.Client
	root   string
	home   string
}

// startGCDaemon serves each pipeline and runs its build once, so every cache exists.
func startGCDaemon(t *testing.T, paths ...string) *gcDaemon {
	t.Helper()
	requireDockerE2E(t)

	// A destroy or rename acts on the mcp logins filed under the pipeline's name, so not the real user's.
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("STEPS_ENCRYPTION_KEY", testEncryptionKey)
	t.Setenv("HOME", home)

	docker, err := dockerapi.New("")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = docker.Close() })
	t.Cleanup(func() { removeTaskCacheVolumes(t) })

	served := startWebFor(t, paths[0], "--interval", "1h", "--worker", "box=local:"+filepath.Join(home, "box"))
	t.Cleanup(func() { served.stopIfRunning(t) })

	for _, path := range paths[1:] {
		served.set(t, cli.PipelineName(path), path)
	}

	for _, path := range paths {
		served.trigger(t, cli.PipelineName(path), "build")
		waitForQueueSuccess(t, served.state, cli.PipelineName(path), 1)
	}

	return &gcDaemon{served: served, docker: docker, root: filepath.Join(filepath.Dir(served.state), "workspace"), home: home}
}

// volume is the docker volume holding pipeline's cache of step, or "" with none.
func (d *gcDaemon) volume(t *testing.T, pipeline, step string) string {
	t.Helper()

	key := taskCacheKey(pipeline, step, ".d")

	volumes, err := d.docker.ListVolumes(t.Context(), map[string]string{"steps.task-cache": key})
	if err != nil {
		t.Fatal(err)
	}

	if len(volumes) == 0 {
		return ""
	}

	return volumes[0].Name
}

func (d *gcDaemon) hostCacheKept(pipeline string) bool {
	_, err := os.Stat(filepath.Join(d.root, "steps-task-caches", taskCacheKey(pipeline, "host", ".h")))

	return err == nil
}

// hold mounts volume into a never-started container, which is what a running step's mount looks like to the daemon's refusal.
func (d *gcDaemon) hold(t *testing.T, volume string) {
	t.Helper()

	holder, err := d.docker.CreateHolder(t.Context(), "steps-test-gc-hold-"+strconv.Itoa(os.Getpid()), dockerE2EImage, nil, []dockerapi.Bind{{Source: volume, Target: "/cache"}})
	if err != nil {
		t.Fatal(err)
	}

	// Before removeTaskCacheVolumes, which runs after: cleanups are last in, first out.
	t.Cleanup(func() { _ = d.docker.RemoveContainer(context.WithoutCancel(t.Context()), holder) })
}

// spoof is a volume carrying pipeline's labels under a name steps never gives a cache, which a reap must leave alone.
func (d *gcDaemon) spoof(t *testing.T, pipeline string) string {
	t.Helper()

	name := fmt.Sprintf("steps-tc-spoof-%d", os.Getpid())
	labels := map[string]string{"steps.task-cache": taskCacheKey(pipeline, "gone", ".d"), "steps.task-cache.pipeline": pipeline, "steps.pid": strconv.Itoa(os.Getpid())}

	_, err := d.docker.CreateVolume(t.Context(), name, labels, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = d.docker.RemoveVolume(context.WithoutCancel(t.Context()), name) })

	return name
}

// reaped waits for the reap a destroy leaves running after it answers to remove volume, and reports whether it did.
func (d *gcDaemon) reaped(t *testing.T, volume string) bool {
	t.Helper()

	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if !d.exists(t, volume) {
			return true
		}
	}

	return false
}

func (d *gcDaemon) exists(t *testing.T, volume string) bool {
	t.Helper()

	_, err := d.docker.InspectVolume(t.Context(), volume)
	if err != nil && !dockerapi.IsNotFound(err) {
		t.Fatal(err)
	}

	return err == nil
}

// TestEndToEndDestroyReapsItsTaskCaches: a destroyed pipeline's caches go from this machine and its docker; another pipeline's, one still mounted, and a volume merely labelled as the pipeline's stay.
func TestEndToEndDestroyReapsItsTaskCaches(t *testing.T) {
	path, otherPath := gcPipeline(t), gcPipeline(t)
	name, other := cli.PipelineName(path), cli.PipelineName(otherPath)
	d := startGCDaemon(t, path, otherPath)

	boxed, held, placed, otherBoxed := d.volume(t, name, "boxed"), d.volume(t, name, "held"), d.volume(t, name, "placed"), d.volume(t, other, "boxed")
	if boxed == "" || held == "" || placed == "" || otherBoxed == "" || !d.hostCacheKept(name) || !d.hostCacheKept(other) {
		t.Fatalf("the runs left caches boxed=%q held=%q placed=%q other=%q host=%v other host=%v, want every one", boxed, held, placed, otherBoxed, d.hostCacheKept(name), d.hostCacheKept(other))
	}

	d.hold(t, held)
	spoofed := d.spoof(t, name)

	d.served.pipeline(t, "destroy", "-p", name, "-n")

	// placed first: its worker is reaped after the implicit local:, so once it is gone every volume that one had to judge has been judged.
	if !d.reaped(t, placed) {
		t.Errorf("the destroyed pipeline's cache volume on a local: worker (%s) is still there", placed)
	}

	if !d.reaped(t, boxed) {
		t.Errorf("the destroyed pipeline's cache volume %s is still there", boxed)
	}

	if d.hostCacheKept(name) {
		t.Error("the destroyed pipeline's cache under the workspace root is still there")
	}

	d.assertSpared(t, held, spoofed, otherBoxed, other)
}

// assertSpared: what a destroy must leave, the volume a container mounts, the one merely labelled as the pipeline's, and another pipeline's caches.
func (d *gcDaemon) assertSpared(t *testing.T, held, spoofed, otherBoxed, other string) {
	t.Helper()

	if !d.exists(t, held) {
		t.Errorf("a cache volume a container mounts (%s) was removed", held)
	}

	if !d.exists(t, spoofed) {
		t.Error("a volume steps never named as a cache was removed for carrying the destroyed pipeline's labels")
	}

	if !d.exists(t, otherBoxed) || !d.hostCacheKept(other) {
		t.Error("another pipeline's caches went with the destroyed one's")
	}
}

// TestEndToEndRenameReapsTheOldNamesTaskCaches: a cache is keyed by the pipeline's name, so a rename starts cold and the old name's caches would otherwise be kept for nobody.
func TestEndToEndRenameReapsTheOldNamesTaskCaches(t *testing.T) {
	path := gcPipeline(t)
	name := cli.PipelineName(path)
	d := startGCDaemon(t, path)

	boxed := d.volume(t, name, "boxed")
	if boxed == "" || !d.hostCacheKept(name) {
		t.Fatalf("the run left caches boxed=%q host=%v, want both", boxed, d.hostCacheKept(name))
	}

	d.served.pipeline(t, "rename", "-p", name, "--to", name+"-renamed")

	if !d.reaped(t, boxed) || d.hostCacheKept(name) {
		t.Errorf("the old name's caches are still there after the rename (volume %v, host %v)", d.exists(t, boxed), d.hostCacheKept(name))
	}
}

// TestEndToEndDestroyOfABrokenPipelineReapsItsDockerCaches: a pipeline the daemon only shows broken has no config to read keys from, and its volumes are still found by their label.
func TestEndToEndDestroyOfABrokenPipelineReapsItsDockerCaches(t *testing.T) {
	path := gcPipeline(t)
	name := cli.PipelineName(path)
	d := startGCDaemon(t, path)

	boxed := d.volume(t, name, "boxed")
	if boxed == "" {
		t.Fatal("the run left no cache volume")
	}

	d.served.stop(t)

	// Restarted under enforce, which refuses the unfenced host step and shows the pipeline broken.
	config := filepath.Join(t.TempDir(), "steps.yml")
	writeConfigFile(t, config, enforceConfig)

	restarted := startFenced(t, "--db", d.served.state, "--config", config, "--interval", "1h", "--worker", "box=local:"+filepath.Join(d.home, "box"))
	t.Cleanup(func() { restarted.stopIfRunning(t) })

	if reason := restarted.brokenReason(t, name); reason == "" {
		t.Fatal("the pipeline restored under enforce is not broken")
	}

	restarted.pipeline(t, "destroy", "-p", name, "-n")

	if !d.reaped(t, boxed) {
		t.Errorf("the broken pipeline's cache volume %s is still there", boxed)
	}
}
