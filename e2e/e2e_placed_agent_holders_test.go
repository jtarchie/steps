package e2e

// A placed agent's files stay on its worker, as a placed task's do: the daemon machine holds an artifact only when the work runs there (steps#347).

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// placedAgent is an agent whose tools run in a container, with run_shell to write its payload.
func placedAgent(url string) string {
	return fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

agents:
- name: hand
  image: %[2]s
  source:
    endpoint: %[1]s/v1/
    model: test-model
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools: [run_shell]
`, url, dockerE2EImage)
}

// writesPayload is the fake model's one command: a random payload and its sum into src.
func writesPayload() turn {
	return callsTool("run_shell", map[string]any{"command": fmt.Sprintf("head -c %d /dev/urandom > src/blob.bin && sha256sum src/blob.bin | cut -d' ' -f1 > src/sum", untaggedPayload)})
}

// TestAPlacedAgentsOutputStaysOnItsWorker: the agent's output never lands on this machine, and the placed task after it reads the agent's bytes without being sent them.
func TestAPlacedAgentsOutputStaysOnItsWorker(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	dir := t.TempDir()
	fake := newFakeLLM(t, writesPayload(), says("written"))

	path := writePipeline(t, dir, placedAgent(fake.URL)+fmt.Sprintf(`
jobs:
- name: build
  plan:
  - agent: hand
    tags: [box]
    outputs: [src]
    messages:
      - Write the payload.
  - task: consume
    tags: [box]
    image: %[1]s
    inputs: [src]
    outputs: [out]
    run: |
      sha256sum src/blob.bin | cut -d' ' -f1 > out/got
      cp src/sum out/want
  - task: publish
    inputs: [out]
    run: cp out/got %[2]s/got && cp out/want %[2]s/want
`, dockerE2EImage, dir))

	out, kept, err := runKept(t, path, []string{"--worker", "box=local:"})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	got, want := readFileString(t, filepath.Join(dir, "got")), readFileString(t, filepath.Join(dir, "want"))
	if got != want || strings.TrimSpace(got) == "" {
		t.Errorf("the consumer hashed %q, the agent wrote %q: the consumer must read the agent's bytes", got, want)
	}

	placements := runPlacements(t, path)

	if made := placementNamed(t, placements, "hand"); made.BytesReceived > movedNothing {
		t.Errorf("hand received %d bytes home, want at most %d: its output stays on the worker", made.BytesReceived, movedNothing)
	}

	if consumed := placementNamed(t, placements, "consume"); consumed.BytesSent > movedNothing {
		t.Errorf("consume sent %d bytes, want at most %d: the tree it reads is already on the worker", consumed.BytesSent, movedNothing)
	}
}

// TestAPlacedAgentsCheckedOutputStaysOnItsWorker: an agent's assert: reads the files it names out of the step's container, so the output holding them is held like any other (steps#412); a file that is not there fails the step in the words a check here uses, and dir: does not move what the paths are relative to.
func TestAPlacedAgentsCheckedOutputStaysOnItsWorker(t *testing.T) {
	t.Parallel()

	inDir := callsTool("run_shell", map[string]any{"command": fmt.Sprintf("head -c %d /dev/urandom > ../src/blob.bin && echo sum > ../src/sum", untaggedPayload)})

	cases := map[string]struct {
		write              turn
		before, step, want string
	}{
		"met":     {writesPayload(), "", "assert: {files: [src/sum]}", ""},
		"unmet":   {writesPayload(), "", "assert: {files: [src/nope]}", "assert.files: src/nope does not exist"},
		"in dir:": {inDir, "  - task: seed\n    outputs: [work]\n    run: echo x > work/x\n", "inputs: [work]\n    dir: work\n    assert: {files: [src/sum]}", ""},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dockerSlot(t)
			requireDockerE2E(t)

			fake := newFakeLLM(t, tc.write, says("written"))

			path := writePipeline(t, t.TempDir(), placedAgent(fake.URL)+`
jobs:
- name: build
  plan:
`+tc.before+`  - agent: hand
    tags: [box]
    outputs: [src]
    `+tc.step+`
    messages:
      - Write the payload.
`)

			out, kept, err := runKept(t, path, []string{"--worker", "box=local:"})

			switch {
			case tc.want == "" && err != nil:
				t.Errorf("run: %v\n%s", err, out)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("run: %v, want %q\n%s", err, tc.want, out)
			}

			assertNeverLanded(t, kept)
		})
	}
}

// TestAPlacedAgentIsNudgedAboutAFileOnItsWorker: the nudge reads the container too, so a model that stops early is told what it owes and its second try is judged, shape included, with the output never brought here.
func TestAPlacedAgentIsNudgedAboutAFileOnItsWorker(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	fake := newFakeLLM(t,
		writesPayload(),
		says("written"),
		callsTool("run_shell", map[string]any{"command": `echo '["a"]' > src/index.json`}),
		says("and the index"),
	)

	path := writePipeline(t, t.TempDir(), placedAgent(fake.URL)+`
jobs:
- name: build
  plan:
  - agent: hand
    tags: [box]
    outputs: [src]
    assert:
      files: [src/index.json]
      shape:
        src/index.json: {type: array, items: {type: string}}
      nudge: true
    messages:
      - Write the payload.
`)

	out, kept, err := runKept(t, path, []string{"--worker", "box=local:"})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	if nudge := fake.request(3).Raw; !strings.Contains(nudge, "src/index.json") {
		t.Errorf("the model's third request does not name the file it owes:\n%s", nudge)
	}
}

// TestAResumeReadsWhatAPlacedAgentHeld: the failed run shelves nothing of the agent's on this machine, its output staying pinned on the worker, and the resumed run pulls it for the host step that reads it.
func TestAResumeReadsWhatAPlacedAgentHeld(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	requireDockerE2E(t)

	dir := t.TempDir()
	fixed := filepath.Join(dir, "fixed")
	fake := newFakeLLM(t, writesPayload(), says("written"))

	path := writePipeline(t, dir, placedAgent(fake.URL)+fmt.Sprintf(`
jobs:
- name: build
  plan:
  - agent: hand
    tags: [box]
    outputs: [src]
    messages:
      - Write the payload.
  - task: fragile
    run: test -f %s
  - task: read
    inputs: [src]
    run: cp src/blob.bin src/sum %s/
`, fixed, dir))

	out := captureStdout(t, func() {
		if stepsRun(t, []string{"run", path, "--worker", "box=local:"}) == nil {
			t.Fatal("expected the fragile step to fail")
		}
	})

	assertNeverLanded(t, filepath.Join(dir, ".steps"))

	writePipelineFile(t, fixed, "")

	out = captureStdout(t, func() {
		err := stepsRun(t, []string{"run", path, "--worker", "box=local:", "--resume", resumeID(t, out)})
		if err != nil {
			t.Fatalf("resume failed: %v", err)
		}
	})

	if !strings.Contains(out, "skip: hand") {
		t.Fatalf("the resume ran the agent again, so this test proves nothing about a held output:\n%s", out)
	}

	requireSumMatches(t, dir)
}

// TestTheStepCacheKeepsWhatAPlacedAgentHeld: the entry records where the worker holds the agent's output, so the second run asks no model and brings nothing home.
func TestTheStepCacheKeepsWhatAPlacedAgentHeld(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	requireDockerE2E(t)

	dir := t.TempDir()
	sums := filepath.Join(dir, "sums")
	fake := newFakeLLM(t, writesPayload(), says("written"))

	path := writePipeline(t, dir, placedAgent(fake.URL)+fmt.Sprintf(`
jobs:
- name: build
  plan:
  - agent: hand
    tags: [box]
    outputs: [src]
    messages:
      - Write the payload.
  - task: consume
    tags: [box]
    image: %[1]s
    inputs: [src]
    outputs: [out]
    run: sha256sum src/blob.bin | cut -d' ' -f1 > out/got
  - task: publish
    volatile: true
    inputs: [out]
    run: cat out/got >> %[2]s
`, dockerE2EImage, sums))

	mustRun(t, "run", path, "--force", "--worker", "box=local:", "--workspace-root", wsRoot(path))

	assertNeverLanded(t, wsRoot(path))

	rewritePipeline(t, path, "run: cat out/got >> ", "run: true && cat out/got >> ")

	mustRun(t, "run", path, "--worker", "box=local:", "--workspace-root", wsRoot(path))

	lines := strings.Fields(readFileString(t, sums))
	if len(lines) != 2 || lines[0] != lines[1] {
		t.Errorf("the two runs saw %q, want one payload twice: the agent must be restored from the cache, not run again", lines)
	}

	if got := storeNodeResult(t, path, "hand"); !strings.Contains(got, `"reused":true`) {
		t.Errorf("hand on the second run: %s, want it restored from the step cache", got)
	}

	assertNeverLanded(t, wsRoot(path))
}

// TestAPlacedAgentHooksOutputStaysOnItsWorker: an agent run as a hook keeps its output on the worker too, and a later step reading the artifact it replaced reads the hook's bytes.
func TestAPlacedAgentHooksOutputStaysOnItsWorker(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	requireDockerE2E(t)

	dir := t.TempDir()
	fake := newFakeLLM(t, writesPayload(), says("written"))

	path := writePipeline(t, dir, placedAgent(fake.URL)+fmt.Sprintf(`
jobs:
- name: build
  plan:
  - task: work
    outputs: [src]
    run: "true"
    on_success:
      agent: hand
      tags: [box]
      outputs: [src]
      messages:
        - Write the payload.
  - task: read
    inputs: [src]
    run: cp src/blob.bin src/sum %s/
`, dir))

	mustRun(t, path, "--worker", "box=local:")

	requireSumMatches(t, dir)

	if hook := placementNamed(t, runPlacements(t, path), "hand"); hook.BytesReceived > movedNothing {
		t.Errorf("the hook received %d bytes home, want at most %d: its output stays on the worker until the host step reads it", hook.BytesReceived, movedNothing)
	}
}

// placedProducer writes a random payload and its sum into src, from a task placed on box.
func placedProducer() string {
	return fmt.Sprintf(`  - task: make
    tags: [box]
    image: %s
    outputs: [src, notes, brief]
    run: |
      head -c %d /dev/urandom > src/blob.bin
      sha256sum src/blob.bin | cut -d' ' -f1 > src/sum
      echo the sum is in src/sum > notes/readme
      echo Hash the payload. > brief/prompt.md
`, dockerE2EImage, untaggedPayload)
}

// TestAPlacedAgentReadsAHeldInputWhereItIs: the input the worker holds is never brought here to be sent back, yet the agent reads its bytes.
func TestAPlacedAgentReadsAHeldInputWhereItIs(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	dir := t.TempDir()
	fake := newFakeLLM(t, callsTool("run_shell", map[string]any{"command": "sha256sum src/blob.bin | cut -d' ' -f1 > out/got && cp src/sum out/want"}), says("hashed"))

	path := writePipeline(t, dir, placedAgent(fake.URL)+`
jobs:
- name: build
  plan:
`+placedProducer()+fmt.Sprintf(`  - agent: hand
    tags: [box]
    inputs: [src]
    outputs: [out]
    messages:
      - Hash the payload.
  - task: publish
    inputs: [out]
    run: cp out/got %[1]s/got && cp out/want %[1]s/want
`, dir))

	out, kept, err := runKept(t, path, []string{"--worker", "box=local:"})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	got, want := readFileString(t, filepath.Join(dir, "got")), readFileString(t, filepath.Join(dir, "want"))
	if got != want || strings.TrimSpace(got) == "" {
		t.Errorf("the agent hashed %q, the producer wrote %q: the agent must read the producer's bytes", got, want)
	}

	if hand := placementNamed(t, runPlacements(t, path), "hand"); hand.BytesSent > movedNothing {
		t.Errorf("hand sent %d bytes, want at most %d: the input it reads is already on the worker", hand.BytesSent, movedNothing)
	}
}

// TestAPlacedAgentPullsOnlyTheInputsItReadsHere: context_paths: and message_files: are read in this process, so the inputs they name come home; the one nothing here reads stays on the worker.
func TestAPlacedAgentPullsOnlyTheInputsItReadsHere(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	dir := t.TempDir()
	fake := newFakeLLM(t, says("read"))

	path := writePipeline(t, dir, strings.Replace(placedAgent(fake.URL), "tools: [run_shell]", "tools: [run_shell, read_file]", 1)+`
jobs:
- name: build
  plan:
`+placedProducer()+`  - agent: hand
    tags: [box]
    inputs: [src, notes, brief]
    context_paths: [notes/readme]
    message_files: [{artifact: brief, path: prompt.md}]
`)

	out, kept, err := runKept(t, path, []string{"--worker", "box=local:"})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	request := fake.request(1).Raw
	for _, want := range []string{"the sum is in src/sum", "Hash the payload."} {
		if !strings.Contains(request, want) {
			t.Errorf("the model was not shown %q, which a file this process read holds", want)
		}
	}
}

// TestAPlacedAgentWorksInAHeldInput: dir: is resolved and the spill directory made in this copy of the tree, so the input it names comes home.
func TestAPlacedAgentWorksInAHeldInput(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	requireDockerE2E(t)

	dir := t.TempDir()
	fake := newFakeLLM(t, callsTool("run_shell", map[string]any{"command": "test -s blob.bin"}), says("found it"))

	path := writePipeline(t, dir, placedAgent(fake.URL)+`
jobs:
- name: build
  plan:
`+placedProducer()+`  - agent: hand
    tags: [box]
    inputs: [src]
    dir: src
    messages:
      - Check the payload.
`)

	mustRun(t, path, "--worker", "box=local:")

	if got := fake.request(2).Raw; !strings.Contains(got, `{\"exit_code\":0,`) {
		t.Errorf("the agent did not find the payload in the directory dir: names: %s", got)
	}
}

// placedCLIAgent is a CLI agent whose tools run on box, reading an input box already holds; extra is one more line of the agent's entry.
func placedCLIAgent(extra string) string {
	return fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

agents:
- name: builder
  image: %s
  source:
    model: "@claude/sonnet"
  tools: [run_shell]
%s
jobs:
- name: build
  plan:
`, dockerE2EImage, extra) + placedProducer() + `  - agent: builder
    tags: [box]
    inputs: [src]
    outputs: [made]
    messages:
      - Read the sum.
`
}

// TestAPlacedCLIAgentLeavesItsInputsOnTheWorker: its tools reach the tree over the bridge and its process loads nothing, so no input comes here for it and it runs in an empty directory.
func TestAPlacedCLIAgentLeavesItsInputsOnTheWorker(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	seen, answered := filepath.Join(t.TempDir(), "ls"), filepath.Join(t.TempDir(), "shell.json")

	writeFakeClaude(t, strings.Join([]string{
		"echo '" + cliInitEvent("mcp__steps__run_shell") + "'",
		"{ pwd; ls -A; } > " + seen,
		captureBridgeScript(answered, "run_shell", fmt.Sprintf(`{"command":"wc -c < src/sum && head -c %d /dev/urandom > made/blob.bin"}`, untaggedPayload)),
		"echo '" + cliResultEvent("read it", 1) + "'",
	}, "\n"))

	path := writePipeline(t, t.TempDir(), placedCLIAgent(""))
	logs := captureStderr(t)

	mustRun(t, path, "--worker", "box=local:")

	if strings.Contains(logs(), "workspace.brought_home") {
		t.Errorf("an input came home for a CLI that reads none:\n%s", logs())
	}

	cwd, listing, _ := strings.Cut(readFileString(t, seen), "\n")
	if listing != "" {
		t.Errorf("the CLI ran in %s holding %q, want an empty directory", cwd, listing)
	}

	_, err := os.Stat(cwd)
	if !os.IsNotExist(err) {
		t.Errorf("the CLI's directory %s outlived its step: %v", cwd, err)
	}

	if got := readFileString(t, answered); !strings.Contains(got, "65") {
		t.Errorf("the agent's shell answered %q, want the size of the sum the worker holds", got)
	}

	if builder := placementNamed(t, runPlacements(t, path), "builder"); builder.BytesReceived > movedNothing {
		t.Errorf("builder received %d bytes home, want at most %d: a CLI agent's outputs stay on the worker", builder.BytesReceived, movedNothing)
	}
}

// TestAPlacedCLIAgentWithProjectSettingsRunsInItsTree: the repository's own settings and hooks load from the directory the CLI runs in, so opting in is what brings the inputs here.
func TestAPlacedCLIAgentWithProjectSettingsRunsInItsTree(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	captured := filepath.Join(t.TempDir(), "sum")

	writeFakeClaude(t, strings.Join([]string{
		"echo '" + cliInitEvent("mcp__steps__run_shell") + "'",
		"cat src/sum > " + captured,
		"echo '" + cliResultEvent("read it", 1) + "'",
	}, "\n"))

	mustRun(t, writePipeline(t, t.TempDir(), placedCLIAgent("  settings: project\n")), "--worker", "box=local:")

	if got := strings.TrimSpace(readFileString(t, captured)); len(got) != 64 {
		t.Errorf("the CLI read %q from its working directory, want the producer's sha256", got)
	}
}

// TestAPlacedAgentEditsAHeldInputItAlsoOutputs: an input the worker holds and the agent declares as an output reaches the next step whole, with the agent's edit.
func TestAPlacedAgentEditsAHeldInputItAlsoOutputs(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	requireDockerE2E(t)

	dir := t.TempDir()
	fake := newFakeLLM(t, callsTool("run_shell", map[string]any{"command": "echo edited > src/edit"}), says("edited"))

	path := writePipeline(t, dir, placedAgent(fake.URL)+`
jobs:
- name: build
  plan:
`+placedProducer()+fmt.Sprintf(`  - agent: hand
    tags: [box]
    inputs: [src]
    outputs: [src]
    messages:
      - Edit the tree.
  - task: read
    inputs: [src]
    run: test "$(cat src/edit)" = edited && cp src/blob.bin src/sum %s/
`, dir))

	mustRun(t, path, "--worker", "box=local:")

	requireSumMatches(t, dir)
}
