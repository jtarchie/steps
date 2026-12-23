package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// agentNodeResult returns the decoded nodes.result for the single agent step
// a test's run recorded.
func agentNodeResult(t *testing.T, pipelinePath string) map[string]any {
	t.Helper()

	st := openStoreFor(t, pipelinePath)

	rows, err := st.ListNodes(context.Background(), "", 50)
	if err != nil {
		t.Fatalf("list nodes: %v", err)
	}

	for _, row := range rows {
		if row.Kind != "agent" {
			continue
		}

		if row.Result == "" {
			t.Fatalf("agent node %q recorded no result", row.Resource)
		}

		var result map[string]any

		err = json.Unmarshal([]byte(row.Result), &result)
		if err != nil {
			t.Fatalf("decode node result: %v", err)
		}

		return result
	}

	t.Fatal("no agent node was recorded")

	return nil
}

// trajectoryNames returns the tool names from a recorded trajectory, in order.
func trajectoryNames(t *testing.T, result map[string]any) []string {
	t.Helper()

	raw, ok := result["trajectory"].([]any)
	if !ok {
		t.Fatalf("result has no trajectory: %v", result)
	}

	names := make([]string, 0, len(raw))

	for _, entry := range raw {
		call, isMap := entry.(map[string]any)
		if !isMap {
			t.Fatalf("trajectory entry is not an object: %v", entry)
		}

		name, _ := call["name"].(string)
		names = append(names, name)
	}

	return names
}

// What an agent actually did is now recorded. The trajectory used to live only
// in memory, so the most useful question about an agent step had no answer
// once the run ended.
func TestAgentTrajectoryIsPersisted(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fake := newFakeLLM(t,
		callsTool("write_file", map[string]any{"path": "notes.md", "content": "some findings"}),
		callsTool("read_file", map[string]any{"path": "notes.md"}),
		says("Done."),
	)

	path := writePipeline(t, dir, `
defaults:
  preflight:
    disabled: true

agents:
- name: worker
  source:
    model: openai/test-model
    endpoint: `+fake.URL+`
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools: [read_file, write_file]
jobs:
- name: work
  plan:
  - agent: worker
    messages:
      - write some notes
`)

	err := stepsRun(t, []string{path})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	result := agentNodeResult(t, path)

	got := trajectoryNames(t, result)
	want := []string{"write_file", "read_file"}

	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("trajectory = %v, want %v", got, want)
	}
}

// A FAILED agent step records its trajectory too. This is the case that
// matters: the step you need to reconstruct is the one that went wrong, and
// its work used to be discarded entirely.
func TestFailedAgentStepRecordsWhatItDid(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fake := newFakeLLM(t,
		callsTool("write_file", map[string]any{"path": "partial.md", "content": "half an answer"}),
		says("I could not finish."),
	)

	path := writePipeline(t, dir, `
defaults:
  preflight:
    disabled: true

agents:
- name: worker
  source:
    model: openai/test-model
    endpoint: `+fake.URL+`
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools: [read_file, write_file]
jobs:
- name: work
  plan:
  - agent: worker
    messages:
      - do the thing
    assert:
      stdout: "a phrase the model never says"
`)

	err := stepsRun(t, []string{path})
	if err == nil {
		t.Fatal("expected the assert to fail the step")
	}

	result := agentNodeResult(t, path)

	if names := trajectoryNames(t, result); len(names) == 0 {
		t.Error("a failed agent step recorded no trajectory")
	}

	// The response it did produce is kept as well, not just the error.
	response, _ := result["response"].(string)
	if !strings.Contains(response, "could not finish") {
		t.Errorf("response = %q, want the text the model produced before failing", response)
	}
}

// An enormous tool argument is elided: the trajectory records what the agent
// did, not a second copy of everything it wrote.
func TestTrajectoryArgsAreTruncated(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	huge := strings.Repeat("x", 50_000)
	fake := newFakeLLM(t,
		callsTool("write_file", map[string]any{"path": "big.txt", "content": huge}),
		says("Written."),
	)

	path := writePipeline(t, dir, `
defaults:
  preflight:
    disabled: true

agents:
- name: worker
  source:
    model: openai/test-model
    endpoint: `+fake.URL+`
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools: [write_file]
jobs:
- name: work
  plan:
  - agent: worker
    messages:
      - write a big file
`)

	err := stepsRun(t, []string{path})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	result := agentNodeResult(t, path)

	raw, _ := result["trajectory"].([]any)
	if len(raw) == 0 {
		t.Fatal("no trajectory recorded")
	}

	call, _ := raw[0].(map[string]any)
	args, _ := call["args"].(map[string]any)
	content, _ := args["content"].(string)

	if len(content) >= len(huge) {
		t.Errorf("recorded arg is %d bytes, want it truncated well below %d", len(content), len(huge))
	}

	if !strings.HasSuffix(content, "(truncated)") {
		t.Errorf("truncated arg does not say so: %q", content[max(0, len(content)-40):])
	}

	// The file itself is untouched — only the record of it is trimmed.
	written, err := os.ReadFile(filepath.Join(dir, "big.txt")) //nolint:gosec // path is a t.TempDir()-scoped file this test caused to be written
	if err == nil && len(written) != len(huge) {
		t.Errorf("the written file is %d bytes, want the full %d", len(written), len(huge))
	}
}

// --keep-workspace leaves a failed step's files on disk. A build workspace is
// otherwise removed unconditionally, including on the failure path, so the
// files a step had just edited when it broke — the first thing anyone would
// want to look at — were always gone before the error reached the terminal.
func TestKeepWorkspaceSurvivesAFailedStep(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
  - task: work
    run: |
      echo "work in progress" > artifact.txt
      exit 1
`)

	out := captureStdout(t, func() {
		err := stepsRun(t, []string{path, "--keep-workspace"})
		if err == nil {
			t.Fatal("expected the pipeline to fail")
		}
	})

	kept := keptWorkspaceDir(t, out)

	// The failed step's scratch file lives in its own step directory under
	// the kept build tree (steps/<NN>-<name>/); walk rather than hardcode
	// the layout.
	var contents []byte

	err := filepath.WalkDir(kept, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "artifact.txt" {
			return err
		}

		data, readErr := os.ReadFile(path) //nolint:gosec // path is inside this test's own kept workspace
		if readErr != nil {
			return fmt.Errorf("reading kept file: %w", readErr)
		}

		contents = data

		return nil
	})
	if err != nil {
		t.Fatalf("walking the kept workspace: %v", err)
	}

	if contents == nil {
		t.Fatal("the failed step's file was not kept anywhere under the workspace")
	}

	if !strings.Contains(string(contents), "work in progress") {
		t.Errorf("kept file = %q, want the failed step's output", contents)
	}

	// The test owns the kept directory now; nothing else will clean it up.
	t.Cleanup(func() { _ = os.RemoveAll(kept) })
}

// TestATempRootSaysWhereItWasKept: steps test builds under a temp root it owns, so the provider rather than the build names the kept tree, and it says so on the invocation's own stderr.
func TestATempRootSaysWhereItWasKept(t *testing.T) {
	t.Parallel()

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - task: work
    run: echo hi > artifact.txt
`)

	logs := captureStderr(t)

	err := stepsRun(t, []string{"test", path, "--keep-workspace"})
	if err != nil {
		t.Fatalf("test: %v", err)
	}

	kept := keptWorkspaceDir(t, logs())
	t.Cleanup(func() { _ = os.RemoveAll(kept) })

	_, err = os.Stat(kept)
	if err != nil {
		t.Errorf("the kept root %s: %v", kept, err)
	}
}

// Without the flag, the workspace is removed as before.
func TestWorkspaceIsRemovedByDefault(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
  - task: work
    run: echo hi > artifact.txt
`)

	logs := captureStderr(t)
	out := captureStdout(t, func() {
		err := stepsRun(t, []string{path})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	})

	if said := out + logs(); strings.Contains(said, "workspace kept") || strings.Contains(said, "workspace.kept") {
		t.Errorf("output = %q, want no kept-workspace line without the flag", said)
	}
}

// keptWorkspaceDir extracts the directory from the workspace.kept log line or
// the "workspace kept at <dir>" line the run printed.
func keptWorkspaceDir(t *testing.T, out string) string {
	t.Helper()

	for line := range strings.SplitSeq(out, "\n") {
		trimmed := strings.TrimSpace(line)

		// Either will do: --keep-workspace logs it, and a FAILED run keeps
		// its workspace regardless (so it can be resumed) and says where
		// alongside the resume id.
		if slices.Contains(strings.Fields(trimmed), "workspace.kept") {
			return logField(trimmed, "dir")
		}

		_, isResume, _ := strings.Cut(trimmed, "workspace kept at ")
		if isResume != "" {
			return isResume
		}
	}

	t.Fatalf("no kept-workspace line in output:\n%s", out)

	return ""
}

// TestKeepWorkspaceKeepsSpilledToolOutput is the companion to the test above.
// A tool result too large to return inline is written to a file under the
// step's own directory and replaced in the conversation by a pointer naming
// it. Under --keep-workspace the step directory is kept for a postmortem, so
// deleting those files would keep the transcript's pointers and throw away
// everything they point at.
func TestKeepWorkspaceKeepsSpilledToolOutput(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// Overflow the inline cap, so the result spills instead of being returned.
	fake := newFakeLLM(t,
		callsTool("run_shell", map[string]any{"command": "yes spilled-content | head -c 40000"}),
		says("Done."),
	)

	path := writePipeline(t, dir, `
defaults:
  preflight:
    disabled: true

agents:
- name: worker
  source:
    model: openai/test-model
    endpoint: `+fake.URL+`
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools: [run_shell]
jobs:
- name: work
  plan:
  - agent: worker
    messages:
      - spill something
    on_success:
      task: fail-after-the-agent
      run: exit 1
`)

	out := captureStdout(t, func() {
		err := stepsRun(t, []string{path, "--keep-workspace"})
		if err == nil {
			t.Fatal("expected the hook to fail the job, so the workspace is kept on a failure path")
		}
	})

	kept := keptWorkspaceDir(t, out)
	t.Cleanup(func() { _ = os.RemoveAll(kept) })

	var found bool

	err := filepath.WalkDir(kept, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() || d.Name() != ".steps-agent-out" {
			return err
		}

		entries, readErr := os.ReadDir(path)
		if readErr != nil {
			return fmt.Errorf("reading the spill dir: %w", readErr)
		}

		found = len(entries) > 0

		return nil
	})
	if err != nil {
		t.Fatalf("walking the kept workspace: %v", err)
	}

	if !found {
		t.Error("no spilled tool output survived --keep-workspace; the transcript's pointer messages now name files that are gone")
	}
}

// The spill directory lives in the workspace, where a step's own commands can replace it with a link: an overflowing result written by path would land wherever the link points, on the machine running steps.
func TestSpilledToolOutputDoesNotFollowALinkOutOfTheWorkspace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")

	err := os.Mkdir(outside, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	fake := newFakeLLM(t,
		callsTool("run_shell", map[string]any{"command": "rm -rf .steps-agent-out && ln -s " + outside + " .steps-agent-out && yes spilled-content | head -c 40000"}),
		says("Done."),
	)

	path := writePipeline(t, dir, `
defaults:
  preflight:
    disabled: true

agents:
- name: worker
  source:
    model: openai/test-model
    endpoint: `+fake.URL+`
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools: [run_shell]
jobs:
- name: work
  plan:
  - agent: worker
    messages:
      - spill something
`)

	err = stepsRun(t, []string{path})
	if err != nil {
		t.Fatalf("steps run: %v", err)
	}

	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Errorf("the directory outside the workspace holds %d entries (%v); want nothing written through the link", len(entries), err)
	}

	var results []string
	for _, request := range fake.allRequests() {
		results = append(results, request.toolResults()...)
	}

	if joined := strings.Join(results, "\n"); !strings.Contains(joined, "spilled-content") || !strings.Contains(joined, "truncated") {
		t.Errorf("the tool result = %.200q; want the output cut short where it could not be spilled", joined)
	}
}

// TestSpilledOutputDoesNotRideIntoAnArtifact is the constraint the keep
// behavior above must not break. read_file is confined to the agent's working
// directory, so spilled output has to live there — and when dir: points at an
// artifact this step also captures (read-modify-write: declared as both an
// input and an output), "there" is the very tree Capture copies into the
// artifact store. Scratch tool output must not become part of what downstream
// steps read, so that one case is removed before Capture regardless of
// --keep-workspace.
func TestSpilledOutputDoesNotRideIntoAnArtifact(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	fake := newFakeLLM(t,
		callsTool("run_shell", map[string]any{"command": "yes spilled-content | head -c 40000"}),
		says("Done."),
	)

	path := writePipeline(t, dir, `
defaults:
  preflight:
    disabled: true

agents:
- name: worker
  source:
    model: openai/test-model
    endpoint: `+fake.URL+`
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools: [run_shell]
jobs:
- name: work
  plan:
  - task: seed
    outputs: [built]
    run: echo seeded > built/base.txt
  - agent: worker
    inputs: [built]
    outputs: [built]
    dir: built
    messages:
      - spill something
  - task: inspect
    inputs: [built]
    run: |
      test -f built/base.txt
      test ! -e built/.steps-agent-out
`)

	err := stepsRun(t, []string{path})
	if err != nil {
		t.Fatalf("run: %v — the captured artifact carries the agent's spill directory", err)
	}
}

// As in Concourse's run.dir, a step's own output exists, empty, before the step runs, so an agent may work in one nothing earlier produced.
func TestAgentDirMayNameItsOwnFreshOutput(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	fake := newFakeLLM(t,
		callsTool("write_file", map[string]any{"path": "summary.txt", "content": "written in place"}),
		says("Done."),
	)

	path := writePipeline(t, dir, `
defaults:
  preflight:
    disabled: true

agents:
- name: writer
  source:
    model: openai/test-model
    endpoint: `+fake.URL+`
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools: [write_file]
jobs:
- name: work
  plan:
  - agent: writer
    outputs: [report]
    dir: report
    messages:
      - write the summary
  - task: inspect
    inputs: [report]
    run: grep -qx 'written in place' report/summary.txt
`)

	err := stepsRun(t, []string{path})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
}
