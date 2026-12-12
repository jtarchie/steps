package shell

// The contract a container step keeps, asked of a real daemon.
//
// Every other test in this package asserts the ARGV this package builds, which
// is only a proxy: it proves what `docker` was told, never what the daemon
// did with it. That proxy is also exactly what a move off the docker CLI
// deletes, so a suite made of it would go green through a port that changed
// the behaviour underneath. These tests ask the daemon instead — what the
// container was actually configured with, and what a command inside it can
// actually see — so they mean the same thing before and after such a change.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/testdocker"
)

// daemonView is the daemon's own account of a container, as `docker inspect`
// reports it. Only the fields this package sets are named: the point is to
// compare what was asked for against what the daemon recorded, not to mirror
// the API.
type daemonView struct {
	Name   string `json:"Name"`
	Config struct {
		Image      string            `json:"Image"`
		Cmd        []string          `json:"Cmd"`
		Env        []string          `json:"Env"`
		User       string            `json:"User"`
		WorkingDir string            `json:"WorkingDir"`
		Labels     map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		Binds       []string `json:"Binds"`
		NetworkMode string   `json:"NetworkMode"`
		ExtraHosts  []string `json:"ExtraHosts"`
		Privileged  bool     `json:"Privileged"`
		CPUShares   int64    `json:"CpuShares"`
		Memory      int64    `json:"Memory"`
		MemorySwap  int64    `json:"MemorySwap"`
		PidsLimit   *int64   `json:"PidsLimit"`
		Init        *bool    `json:"Init"`
		AutoRemove  bool     `json:"AutoRemove"`
	} `json:"HostConfig"`
}

// inspectContainerOf is the daemon's view of the container a runner started, asked for by the id the runner's own session holds. It used to list every container labelled with this process's pid and demand exactly one, which assumed the previous test's container was already gone: true on an idle daemon, false under `go test ./...` where every package shares it, and the flake cost a whole validation run. The labels it searched by are still asserted, on the view.
func inspectContainerOf(t *testing.T, runner Runner) daemonView {
	t.Helper()

	docker, ok := runner.(DockerRunner)
	if !ok {
		t.Fatalf("runner is %T, want a DockerRunner", runner)
	}

	docker.session.mu.Lock()
	id := docker.session.id
	docker.session.mu.Unlock()

	if id == "" {
		t.Fatal("the runner has started no container")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	//nolint:gosec // the id came from the daemon
	raw, err := exec.CommandContext(ctx, "docker", "inspect", id).Output()
	if err != nil {
		t.Fatalf("inspecting %s: %v", id, err)
	}

	var views []daemonView

	err = json.Unmarshal(raw, &views)
	if err != nil {
		t.Fatalf("decoding docker inspect: %v", err)
	}

	if len(views) != 1 {
		t.Fatalf("docker inspect returned %d entries, want 1", len(views))
	}

	return views[0]
}

// Two live containers owned by one process is the state the old pid-label lookup could not survive, reproduced on purpose rather than waited for.
func TestContractInspectionFindsEachRunnersOwnContainer(t *testing.T) {
	testdocker.Require(t)

	names := make([]string, 0, 2)

	for range 2 {
		runner := newTestRunner(t, RunnerSpec{Image: testImage})

		_, _, _, err := RunCaptureFull(t.Context(), runner, "true")
		if err != nil {
			t.Fatalf("RunCaptureFull: %v", err)
		}

		names = append(names, inspectContainerOf(t, runner).Name)
	}

	if names[0] == "" || names[0] == names[1] {
		t.Errorf("inspected %q then %q, want each runner's own container", names[0], names[1])
	}
}

// TestContractSessionContainerConfiguration is the whole flag block, asked of
// the daemon at once.
//
// One container rather than a test per knob: each assertion costs nothing once
// it is started, and the thing worth pinning is that EVERY setting a pipeline
// can write survives the trip — a port that dropped one would otherwise be
// caught only by whichever knob happened to have its own test.
func TestContractSessionContainerConfiguration(t *testing.T) {
	testdocker.Require(t)

	mount := testdocker.Tree(t, t.TempDir())

	t.Setenv("STEPS_TEST_CONTRACT_SET", "visible")
	_ = os.Unsetenv("STEPS_TEST_CONTRACT_UNSET")

	runner, err := NewRunner(RunnerSpec{
		Image:       testImage,
		MountPath:   testdocker.TreePath,
		Volumes:     mount.Volumes,
		Env:         []string{"STEPS_TEST_CONTRACT_SET", "STEPS_TEST_CONTRACT_UNSET"},
		EnvValues:   map[string]string{"STEPS_TEST_CONTRACT_SUPPLIED": "from-the-caller"},
		User:        "1234:5678",
		Network:     "none",
		ExtraHosts:  []string{"contract.test:10.9.8.7"},
		Privileged:  true,
		CPUShares:   512,
		MemoryBytes: 64 << 20,
		PidsLimit:   777,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	defer CloseRunner(runner, "test")

	// Each exec carries its own build metadata: a session outlives the context that started its container.
	for _, runID := range []string{"CONTRACTRUN", "LATERRUN"} {
		stdout, _, _, err := RunCaptureFull(WithBuildMetadata(context.Background(), BuildMetadata{RunID: runID}), runner, `printf %s "$STEPS_RUN_ID"`)
		if err != nil {
			t.Fatalf("RunCaptureFull: %v", err)
		}

		if stdout != runID {
			t.Errorf("STEPS_RUN_ID = %q, want this exec's %q", stdout, runID)
		}
	}

	view := inspectContainerOf(t, runner)

	assertContainerLimits(t, view)
	assertContainerLifecycle(t, view)
	assertContainerPlacement(t, view, mount)
	assertContainerEnv(t, view)
}

// assertContainerLimits checks the knobs a pipeline sets to bound or place a
// container.
func assertContainerLimits(t *testing.T, view daemonView) {
	t.Helper()

	if view.Config.User != "1234:5678" {
		t.Errorf("User = %q, want the configured user", view.Config.User)
	}

	if view.HostConfig.NetworkMode != "none" {
		t.Errorf("NetworkMode = %q, want none", view.HostConfig.NetworkMode)
	}

	if !slices.Equal(view.HostConfig.ExtraHosts, []string{"contract.test:10.9.8.7"}) {
		t.Errorf("ExtraHosts = %q, want the configured entry", view.HostConfig.ExtraHosts)
	}

	if !view.HostConfig.Privileged {
		t.Error("Privileged = false, want the container privileged")
	}

	if view.HostConfig.CPUShares != 512 {
		t.Errorf("CpuShares = %d, want 512", view.HostConfig.CPUShares)
	}

	if view.HostConfig.Memory != 64<<20 {
		t.Errorf("Memory = %d, want %d", view.HostConfig.Memory, 64<<20)
	}

	if view.HostConfig.MemorySwap != view.HostConfig.Memory {
		t.Errorf("MemorySwap = %d, want it equal to Memory so swap adds nothing", view.HostConfig.MemorySwap)
	}

	if view.HostConfig.PidsLimit == nil || *view.HostConfig.PidsLimit != 777 {
		t.Errorf("PidsLimit = %v, want 777", view.HostConfig.PidsLimit)
	}
}

// assertContainerLifecycle checks the two settings that decide what the
// container does on its own — reap its orphans, and survive its own death long
// enough to be diagnosed.
func assertContainerLifecycle(t *testing.T, view daemonView) {
	t.Helper()

	// --init supplies a real PID 1, without which an exec's orphans have
	// nothing to reap them for the container's whole life.
	if view.HostConfig.Init == nil || !*view.HostConfig.Init {
		t.Errorf("Init = %v, want the container to have a real PID 1", view.HostConfig.Init)
	}

	// Not self-removing, deliberately: a container that removes itself takes
	// the postmortem checkAlive reads with it.
	if view.HostConfig.AutoRemove {
		t.Error("AutoRemove = true, want the session container to outlive its own death so it can be diagnosed")
	}
}

// assertContainerPlacement checks where the container's work happens and whose
// it is.
func assertContainerPlacement(t *testing.T, view daemonView, mount testdocker.TreeVolume) {
	t.Helper()

	if len(view.HostConfig.Binds) != 1 || view.HostConfig.Binds[0] != mount.Volumes[0].String() {
		t.Errorf("Binds = %v, want exactly the tree's volume %v", view.HostConfig.Binds, mount.Volumes)
	}

	if view.Config.WorkingDir != testdocker.TreePath {
		t.Errorf("WorkingDir = %q, want %q", view.Config.WorkingDir, testdocker.TreePath)
	}

	if view.Config.Labels[dockerOwnerLabel] != "steps" {
		t.Errorf("owner label = %q, want steps", view.Config.Labels[dockerOwnerLabel])
	}

	if view.Config.Labels[dockerPIDLabel] != strconv.Itoa(os.Getpid()) {
		t.Errorf("pid label = %q, want this process's pid", view.Config.Labels[dockerPIDLabel])
	}

	if view.Config.Labels[dockerHostLabel] != ownerHostname() {
		t.Errorf("host label = %q, want this machine's hostname", view.Config.Labels[dockerHostLabel])
	}
}

// assertContainerEnv checks which variables reached the container, and — the
// half that matters more — which did not.
func assertContainerEnv(t *testing.T, view daemonView) {
	t.Helper()

	// A bare name with no '=' is docker's spelling of "forward this from the
	// client, which did not have it" — the DAEMON drops such an entry when it
	// builds the process environment, so it is recorded here as forwarded but
	// valueless rather than as a variable the container will see.
	got := map[string]string{}
	valueless := map[string]bool{}

	for _, entry := range view.Config.Env {
		name, value, hasValue := strings.Cut(entry, "=")
		if !hasValue {
			valueless[name] = true

			continue
		}

		got[name] = value
	}

	if got["STEPS_TEST_CONTRACT_SET"] != "visible" {
		t.Errorf("STEPS_TEST_CONTRACT_SET = %q, want the value from this process's environment", got["STEPS_TEST_CONTRACT_SET"])
	}

	if got["STEPS_TEST_CONTRACT_SUPPLIED"] != "from-the-caller" {
		t.Errorf("STEPS_TEST_CONTRACT_SUPPLIED = %q, want the caller-supplied value", got["STEPS_TEST_CONTRACT_SUPPLIED"])
	}

	// A named variable this process does not have never acquires a value.
	// Whether the daemon records the bare name is an implementation detail of
	// how it was asked; carrying a value would not be, and neither would
	// inventing an empty one — see the sibling test for what the container
	// actually sees.
	if value, present := got["STEPS_TEST_CONTRACT_UNSET"]; present {
		t.Errorf("STEPS_TEST_CONTRACT_UNSET = %q, want a variable this process does not have to carry no value", value)
	}

	// The env: allowlist is the whole boundary: nothing the pipeline did not
	// name gets in, however ordinary the variable looks.
	if _, present := got["HOME"]; present {
		t.Error("HOME reached the container; only the pipeline's env: names should")
	}

	if valueless["HOME"] {
		t.Error("HOME was forwarded to the container; only the pipeline's env: names should be")
	}
}

// TestContractEnvValueIsReadableInsideTheContainer is the same question asked
// from inside, because the daemon's record and the process's environment are
// not the same claim.
func TestContractEnvValueIsReadableInsideTheContainer(t *testing.T) {
	testdocker.Require(t)

	t.Setenv("STEPS_TEST_CONTRACT_READ", "read-me")
	_ = os.Unsetenv("STEPS_TEST_CONTRACT_ABSENT")

	runner, err := NewRunner(RunnerSpec{
		Image:     testImage,
		Env:       []string{"STEPS_TEST_CONTRACT_READ", "STEPS_TEST_CONTRACT_ABSENT"},
		EnvValues: map[string]string{"STEPS_TEST_CONTRACT_WORKER": "worker-1"},
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	defer CloseRunner(runner, "test")

	stdout, _, _, err := RunCaptureFull(context.Background(), runner,
		`echo "[$STEPS_TEST_CONTRACT_READ][$STEPS_TEST_CONTRACT_WORKER]"`)
	if err != nil {
		t.Fatalf("RunCaptureFull: %v", err)
	}

	if strings.TrimSpace(stdout) != "[read-me][worker-1]" {
		t.Errorf("stdout = %q, want both variables readable by a command in the container", stdout)
	}

	// The name this process does not have must not exist in the container at
	// all. Set-but-empty is a different answer to a script that tests for the
	// variable's presence, and naming an optional variable is exactly what
	// env: is for.
	absent, _, _, err := RunCaptureFull(context.Background(), runner,
		`if [ -z "${STEPS_TEST_CONTRACT_ABSENT+set}" ]; then echo absent; else echo present; fi`)
	if err != nil {
		t.Fatalf("RunCaptureFull: %v", err)
	}

	if strings.TrimSpace(absent) != "absent" {
		t.Errorf("an env: name this process does not have was %s in the container, want absent", strings.TrimSpace(absent))
	}
}

// TestContractBadImageSurfacesAsData pins the classification a bad image gets,
// against a daemon rather than a fake.
//
// This is load-bearing twice over. An agent must see it as ordinary
// tool-result data rather than a crashed step, and a task must classify it as
// a FAILURE rather than an infrastructure error — both of which follow from
// "RunCaptureFull returns an exit code and no Go error" and "the underlying
// error satisfies IsExitError". The existing tests for it drive a fake docker
// on PATH, so they pin the shape of a script's exit status, not the daemon's.
func TestContractBadImageSurfacesAsData(t *testing.T) {
	testdocker.Require(t)

	runner, err := NewRunner(RunnerSpec{
		Image: "steps-test-no-such-image:definitely-not-here",
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	defer CloseRunner(runner, "test")

	stdout, stderr, exitCode, err := RunCaptureFull(context.Background(), runner, "true")
	if err != nil {
		t.Fatalf("RunCaptureFull returned a Go error for a bad image: %v", err)
	}

	if exitCode == 0 {
		t.Errorf("exitCode = 0, want a nonzero status for an image that does not exist")
	}

	if stdout != "" {
		t.Errorf("stdout = %q, want nothing from a container that never started", stdout)
	}

	if stderr == "" {
		t.Error("stderr was empty; the daemon's explanation is the only thing that says WHY the step failed")
	}
}

// TestContractBadImageIsAnExitError is the other half: the same failure,
// reached through Run, has to classify as the step's own verdict.
func TestContractBadImageIsAnExitError(t *testing.T) {
	testdocker.Require(t)

	runner, err := NewRunner(RunnerSpec{
		Image: "steps-test-no-such-image:definitely-not-here",
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	defer CloseRunner(runner, "test")

	runErr := Run(context.Background(), runner, "true")
	if runErr == nil {
		t.Fatal("Run succeeded against an image that does not exist")
	}

	if !IsExitError(runErr) {
		t.Errorf("IsExitError(%v) = false, want a bad image to read as the step failing rather than the machinery breaking", runErr)
	}
}

// TestContractStartFailureIsSticky pins that a bad image is diagnosed once.
//
// An agent conversation issues dozens of commands through one runner, and a
// session that re-attempted the start each time would ask the daemon for the
// same missing image dozens of times — which is a re-PULL against a registry
// in the case that matters.
func TestContractStartFailureIsSticky(t *testing.T) {
	testdocker.Require(t)

	runner, err := NewRunner(RunnerSpec{
		Image: "steps-test-no-such-image:definitely-not-here",
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	defer CloseRunner(runner, "test")

	first := time.Now()
	_, _, _, _ = RunCaptureFull(context.Background(), runner, "true")
	firstElapsed := time.Since(first)

	second := time.Now()

	_, stderr, exitCode, err := RunCaptureFull(context.Background(), runner, "true")
	if err != nil {
		t.Fatalf("RunCaptureFull: %v", err)
	}

	secondElapsed := time.Since(second)

	if exitCode == 0 || stderr == "" {
		t.Errorf("the second command reported exit %d / stderr %q, want the first failure repeated verbatim", exitCode, stderr)
	}

	// The remembered failure is returned without touching the daemon, so it
	// cannot plausibly take as long as asking did.
	if secondElapsed > firstElapsed {
		t.Errorf("second attempt took %s against the first's %s, want the failure remembered rather than re-asked", secondElapsed, firstElapsed)
	}
}

// TestContractSweepRemovesOnlyADeadOwnersContainer pins the sweep against a
// real daemon, in both directions.
//
// The existing coverage checks the argv of a `docker ps` and the parsing of
// its output; neither can catch a filter that the daemon reads differently
// from how it was meant. Both directions are asserted because a sweep that
// removes everything passes a one-sided test and destroys a concurrent run.
func TestContractSweepRemovesOnlyADeadOwnersContainer(t *testing.T) {
	testdocker.Require(t)

	// A pid that cannot be running: the sweep's whole rule is "the owning
	// process is gone". Chosen far above any plausible live pid rather than
	// picked from a table, so it cannot collide with this test's own process.
	const deadPID = 4194303

	orphan := startLabelledContainer(t, strconv.Itoa(deadPID))
	live := startLabelledContainer(t, strconv.Itoa(os.Getpid()))

	SweepOrphanedContainers(context.Background(), "")

	// Waited for, not checked once: every RunJob sweeps, so under a full suite another process's sweep can be mid-removal of this orphan, which answers this one's remove with a conflict while the container is still listed.
	deadline := time.Now().Add(30 * time.Second)
	for containerExists(t, orphan) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}

	if containerExists(t, orphan) {
		t.Error("a container whose owning process is gone survived the sweep")
	}

	if !containerExists(t, live) {
		t.Error("a container owned by a LIVE process was swept — a concurrent run's step just lost its container")
	}
}

// startLabelledContainer runs a container wearing this tool's ownership
// labels and the given owner pid, returning its name.
func startLabelledContainer(t *testing.T, pid string) string {
	t.Helper()

	name, err := newContainerName()
	if err != nil {
		t.Fatalf("newContainerName: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	//nolint:gosec // every value is generated by this test
	cmd := exec.CommandContext(ctx, "docker", "run", "-d", "--name", name,
		"--label", dockerOwnerLabel+"=steps",
		"--label", dockerPIDLabel+"="+pid,
		"--label", dockerHostLabel+"="+ownerHostname(),
		"--", testImage, "sh", "-c", "sleep 120")

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("starting a labelled container: %v\n%s", err, out)
	}

	t.Cleanup(func() { _ = exec.CommandContext(context.Background(), "docker", "rm", "-f", name).Run() }) //nolint:gosec // a name this test generated

	return name
}

// containerExists reports whether the daemon still has a container by name.
func containerExists(t *testing.T, name string) bool {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	//nolint:gosec // name was generated by this test
	err := exec.CommandContext(ctx, "docker", "inspect", "--type", "container", name).Run()

	var exitErr *exec.ExitError

	if errors.As(err, &exitErr) {
		return false
	}

	if err != nil {
		t.Fatalf("asking whether %s exists: %v", name, err)
	}

	return true
}

// TestContractPrepareImagesSkipsAPresentImage pins that a warm daemon costs no
// network.
//
// The check is what keeps a locally-BUILT image working — one that exists in
// no registry is found, so nothing is pulled — and it is the difference
// between a warm run adding milliseconds and a warm run hitting a registry
// once per image per job.
func TestContractPrepareImagesSkipsAPresentImage(t *testing.T) {
	testdocker.Require(t)

	requireImagePresent(t, testImage)

	announced := captureStdout(t, func() {
		err := PrepareImages(context.Background(), []string{testImage})
		if err != nil {
			t.Errorf("PrepareImages: %v", err)
		}
	})

	// The announcement, not the clock. Elapsed time cannot tell "checked and
	// skipped" from "pulled again" once the layers are cached — a re-pull of a
	// warm image returns in milliseconds, so a timing bound passes for the
	// behaviour it was written to catch.
	if strings.Contains(announced, "pulling image") {
		t.Errorf("PrepareImages announced %q for an image already on the daemon, want it skipped", strings.TrimSpace(announced))
	}
}

// TestContractPrepareImagesReportsAMissingImage pins that a name no registry
// can answer for fails startup rather than the first step that needs it.
func TestContractPrepareImagesReportsAMissingImage(t *testing.T) {
	testdocker.Require(t)

	err := PrepareImages(context.Background(), []string{"steps-test-no-such-image:definitely-not-here"})
	if err == nil {
		t.Fatal("PrepareImages succeeded for an image that cannot be pulled")
	}

	if !strings.Contains(err.Error(), "steps-test-no-such-image") {
		t.Errorf("error = %v, want it to name the image that could not be pulled", err)
	}
}

// requireImagePresent skips unless the daemon already has image, so a test
// about not pulling never becomes a test that pulls.
func requireImagePresent(t *testing.T, image string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	//nolint:gosec // image is a constant in this package
	err := exec.CommandContext(ctx, "docker", "image", "inspect", "--", image).Run()
	if err != nil {
		t.Skipf("%s is not on the daemon; this test is about NOT pulling", image)
	}
}

// TestContractResolvesTheDaemonFromADockerContext pins the answer to "which
// daemon" when nothing in the environment says.
//
// Today the docker CLI answers it: with DOCKER_HOST unset it reads
// config.json for a current context and looks that context up in its own
// store, which is how `docker context use colima` works and how a great many
// machines are actually configured. Nothing in this repo implements that, so
// nothing in this repo tested it — it arrived free with the binary. It stops
// being free the moment the daemon is reached any other way, and the failure
// is total rather than partial: every containerized step on such a machine
// goes looking for a socket at /var/run/docker.sock that is not there.
//
// DOCKER_CONFIG points the whole lookup at a directory this test writes, so
// the operator's own configuration is neither read nor disturbed.
func TestContractResolvesTheDaemonFromADockerContext(t *testing.T) {
	testdocker.Require(t)

	host := currentDockerHost(t)

	writeDockerContext(t, "steps-test-context", host)

	// Unset, so the context store is the only thing left that knows.
	t.Setenv("DOCKER_HOST", "")

	err := os.Unsetenv("DOCKER_HOST")
	if err != nil {
		t.Fatalf("unsetting DOCKER_HOST: %v", err)
	}

	runner, err := NewRunner(RunnerSpec{Image: testImage})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	defer CloseRunner(runner, "test")

	stdout, stderr, exitCode, err := RunCaptureFull(context.Background(), runner, "echo reached")
	if err != nil {
		t.Fatalf("RunCaptureFull: %v", err)
	}

	if exitCode != 0 || strings.TrimSpace(stdout) != "reached" {
		t.Errorf("exit %d, stdout %q, stderr %q; want the daemon found through the current context alone",
			exitCode, stdout, stderr)
	}
}

// TestContractValidateDockerUsesTheContextToo is the same question asked of
// preflight, which is where the failure would actually be reported.
func TestContractValidateDockerUsesTheContextToo(t *testing.T) {
	testdocker.Require(t)

	writeDockerContext(t, "steps-test-context", currentDockerHost(t))

	t.Setenv("DOCKER_HOST", "")

	err := os.Unsetenv("DOCKER_HOST")
	if err != nil {
		t.Fatalf("unsetting DOCKER_HOST: %v", err)
	}

	err = ValidateDocker(context.Background())
	if err != nil {
		t.Errorf("ValidateDocker: %v; want the daemon reachable through the current context", err)
	}
}

// writeDockerContext builds a throwaway docker configuration directory whose
// current context names host, and points DOCKER_CONFIG at it.
//
// The layout is docker's own: config.json names the context, and the context
// itself lives under contexts/meta/<sha256 of its name>/meta.json.
func writeDockerContext(t *testing.T, name, host string) {
	t.Helper()

	root := t.TempDir()
	digest := sha256.Sum256([]byte(name))
	metaDir := filepath.Join(root, "contexts", "meta", hex.EncodeToString(digest[:]))

	err := os.MkdirAll(metaDir, 0o700)
	if err != nil {
		t.Fatalf("making the context directory: %v", err)
	}

	meta := map[string]any{
		"Name":     name,
		"Metadata": map[string]any{},
		"Endpoints": map[string]any{
			"docker": map[string]any{"Host": host, "SkipTLSVerify": false},
		},
	}

	writeJSON(t, filepath.Join(metaDir, "meta.json"), meta)
	writeJSON(t, filepath.Join(root, "config.json"), map[string]any{"currentContext": name})

	t.Setenv("DOCKER_CONFIG", root)
}

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()

	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encoding %s: %v", path, err)
	}

	err = os.WriteFile(path, encoded, 0o600)
	if err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// TestContractCancelledCommandKeepsItsOutput pins what a step that hits its
// timeout: inside a container reports.
//
// A cancelled command RAN. It produced output, and it was cut off — which is
// the same thing a locally signalled process is, and os/exec reports that as
// exit -1 WITH whatever was captured before the kill. RunCaptureFull's own
// doc promises the same: a signal-killed command surfaces as data, and only a
// failure to have a container at all is a Go error.
//
// Getting this wrong is expensive twice over. The partial output is the only
// evidence of what the step managed to do before its deadline, and the
// classification decides whether the author's on_failure: or on_error: runs.
func TestContractCancelledCommandKeepsItsOutput(t *testing.T) {
	testdocker.Require(t)

	runner := newTestRunner(t, RunnerSpec{Image: testImage})

	// Started first, so the container exists and the cancel lands on the
	// command rather than on the session start.
	_, _, _, err := RunCaptureFull(context.Background(), runner, "true")
	if err != nil {
		t.Fatalf("RunCaptureFull: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	go func() {
		time.Sleep(750 * time.Millisecond)
		cancel()
	}()

	defer cancel()

	stdout, _, exitCode, err := RunCaptureFull(ctx, runner, "echo partial; sleep 30")
	if err != nil {
		t.Fatalf("a cancelled command must be reported as data, not a Go error: %v", err)
	}

	if exitCode != SignalledExitCode {
		t.Errorf("exitCode = %d, want %d for a command that was cut off", exitCode, SignalledExitCode)
	}

	if !strings.Contains(stdout, "partial") {
		t.Errorf("stdout = %q, want the output captured before the cancel", stdout)
	}
}

// A secret rides each exec's Env, never the container's create-time Env: dockerd writes the latter to config.v2.json and `docker inspect` shows it, and the container is kept after the step for postmortem.
func TestContractSecretEnvNeverReachesTheContainerConfig(t *testing.T) {
	testdocker.Require(t)

	const value = "contract-secret-value-71c2"

	runner := newTestRunner(t, RunnerSpec{Image: testImage})
	ctx := WithSecretEnv(t.Context(), map[string]string{"STEPS_TEST_SECRET": value})

	stdout, _, _, err := RunCaptureFull(ctx, runner, `printf %s "$STEPS_TEST_SECRET"`)
	if err != nil {
		t.Fatalf("RunCaptureFull: %v", err)
	}

	if stdout != value {
		t.Errorf("the command saw %q, want the secret", stdout)
	}

	view := inspectContainerOf(t, runner)

	for _, entry := range view.Config.Env {
		if strings.Contains(entry, value) || strings.HasPrefix(entry, "STEPS_TEST_SECRET") {
			t.Errorf("the container's create-time Env carries the secret: %q", entry)
		}
	}
}

// A command cut off by its caller's deadline keeps running in the session container, which outlives that caller; the next command must find it dead, not racing it.
func TestContractCutOffCommandIsKilledBeforeTheNextOne(t *testing.T) {
	testdocker.Require(t)

	runner := newTestRunner(t, RunnerSpec{Image: testImage})

	_, _, _, err := RunCaptureFull(t.Context(), runner, "true")
	if err != nil {
		t.Fatalf("RunCaptureFull: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go cancelOncePidWritten(ctx, cancel, runner)

	_, _, code, err := RunCaptureFull(ctx, runner, "echo $$ > /tmp/victim.pid; exec sleep 300")
	if err != nil || code != SignalledExitCode {
		t.Fatalf("cut-off command: exit %d, err %v; want %d as data", code, err, SignalledExitCode)
	}

	awaitVictimDead(t, runner)
}

// cancelOncePidWritten polls the pidfile from a second exec rather than sleeping: the cancel must land after the command has written its pid and before it finishes, and only the file says which moment that is.
func cancelOncePidWritten(ctx context.Context, cancel context.CancelFunc, runner Runner) {
	for ctx.Err() == nil {
		data, _, _, err := RunCaptureFull(context.WithoutCancel(ctx), runner, "cat /tmp/victim.pid 2>/dev/null")
		if err == nil && strings.HasSuffix(data, "\n") {
			cancel()

			return
		}

		runtime.Gosched()
	}
}

// awaitVictimDead probes from the same session until the pid in victim.pid is gone or a zombie; the 30s bound is a failure guard, not an assertion on timing.
func awaitVictimDead(t *testing.T, runner Runner) {
	t.Helper()

	bound, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()

	for {
		stdout, _, _, err := RunCaptureFull(bound, runner, `p=$(cat /tmp/victim.pid); if [ -r /proc/$p/stat ] && ! grep -q ') Z' /proc/$p/stat; then echo alive; else echo dead; fi`)
		if err != nil {
			t.Fatalf("liveness probe: %v", err)
		}

		if strings.TrimSpace(stdout) == "dead" {
			return
		}

		if bound.Err() != nil {
			t.Fatal("the cut-off command was still running after the next command started")
		}
	}
}
