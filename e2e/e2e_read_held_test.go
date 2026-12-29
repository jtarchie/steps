package e2e

// A step this machine evaluates reads one file out of a tree docker holds, where it used to bring the whole tree home to read it (steps#412, rung 4).

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestALoadVarReadsOneFileOfATreeDockerHolds: the var is the file's content, and the megabyte beside it never lands here.
func TestALoadVarReadsOneFileOfATreeDockerHolds(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	dir := t.TempDir()

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
`+untaggedProducer()+fmt.Sprintf(`      echo marker-7 > src/word
  - load_var: word
    inputs: [src]
    file: src/word
    reveal: true
  - task: publish
    run: echo ((.:word)) > %s/word
`, dir))

	out, kept, err := runKept(t, path, nil)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	if got := strings.TrimSpace(readFileString(t, filepath.Join(dir, "word"))); got != "marker-7" {
		t.Errorf("the var reads %q, want the file's content", got)
	}
}

// TestALoadVarReadsAFileAWorkerHoldsOverSSH: the holder is a docker+ssh:// worker, so the read crosses the forwarded socket a real worker's does.
func TestALoadVarReadsAFileAWorkerHoldsOverSSH(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	worker, _ := dockerSSHWorker(t)
	dir := t.TempDir()

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
`+placedProducer()+fmt.Sprintf(`      echo marker-7 > src/word
  - load_var: word
    inputs: [src]
    file: src/word
    reveal: true
  - task: publish
    run: echo ((.:word)) > %s/word
`, dir))

	out, kept, err := runKept(t, path, []string{"--worker", "box=" + worker})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	if got := strings.TrimSpace(readFileString(t, filepath.Join(dir, "word"))); got != "marker-7" {
		t.Errorf("the var reads %q, want the file's content", got)
	}
}

// TestAnAxisReadsItsFileFromATreeDockerHolds: the matrix is as wide as the file says, and the tree it sits in stays in docker.
func TestAnAxisReadsItsFileFromATreeDockerHolds(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	dir := t.TempDir()

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
`+untaggedProducer()+fmt.Sprintf(`      printf '["alpha","beta"]' > src/items.json
  - task: each
    across:
    - var: item
      from_file: src/items.json
    run: touch %s/{{ .vars.item | shellquote }}
`, dir))

	out, kept, err := runKept(t, path, nil)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	for _, item := range []string{"alpha", "beta"} {
		readFileString(t, filepath.Join(dir, item))
	}
}

// TestAFileDockerCannotHandOverIsAnsweredAsACopyHereWould: a missing file and one past the cap fail naming why. A link, at the path or on the way to it, is the holder's to follow into its own container, so the holder is not asked: a tree with one inside it is read from a copy brought home, and one leading out of the tree fails as it does for any reader here.
func TestAFileDockerCannotHandOverIsAnsweredAsACopyHereWould(t *testing.T) {
	t.Parallel()

	cases := map[string]struct{ setup, file, want string }{
		"missing":   {"true", "missing", "does not exist"},
		"big":       {"head -c 1048577 /dev/zero > src/big", "big", "above the limit"},
		"link":      {"ln -s word src/link", "link", ""},
		"link dir":  {"mkdir src/real && echo marker-7 > src/real/word && ln -s real src/via", "via/word", ""},
		"link away": {"ln -s /etc src/out", "out/passwd", "could not be brought home"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dockerSlot(t)
			requireDockerE2E(t)

			dir := t.TempDir()

			path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
`+untaggedProducer()+fmt.Sprintf(`      echo marker-7 > src/word
      %s
  - load_var: word
    inputs: [src]
    file: src/%s
    reveal: true
  - task: publish
    run: echo ((.:word)) > %s/word
`, tc.setup, tc.file, dir))

			out, kept, err := runKept(t, path, nil)

			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("run: %v\n%s", err, out)
			case tc.want == "":
				if got := strings.TrimSpace(readFileString(t, filepath.Join(dir, "word"))); got != "marker-7" {
					t.Errorf("the var read through the link is %q, want the file's content", got)
				}

				_, statErr := os.Stat(filepath.Join(kept, "artifacts", "src", "blob.bin"))
				if statErr != nil {
					t.Errorf("the tree was not brought home to read a link in it: %v", statErr)
				}
			case err == nil || !strings.Contains(err.Error(), tc.want):
				t.Errorf("run: %v, want an error saying %q", err, tc.want)
			}
		})
	}
}

// TestAPlacedAgentIsShownFilesOfATreeItsWorkerHolds: context_paths: and message_files: are read in this process, one file each from the holder, and the agent's own tools still see the whole tree on the worker.
func TestAPlacedAgentIsShownFilesOfATreeItsWorkerHolds(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	dir := t.TempDir()
	fake := newFakeLLM(t, callsTool("run_shell", map[string]any{"command": "test -s src/blob.bin && test -s src/note && test -s src/sum"}), says("read"))

	path := writePipeline(t, dir, strings.Replace(placedAgent(fake.URL), "tools: [run_shell]", "tools: [run_shell, read_file]", 1)+`
jobs:
- name: build
  plan:
`+placedProducer()+`      echo context-marker > src/note
      echo Message marker. > src/ask.md
  - agent: hand
    tags: [box]
    inputs: [src]
    context_paths: [src/note]
    message_files: [{artifact: src, path: ask.md}]
`)

	out, kept, err := runKept(t, path, []string{"--worker", "box=local:"})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	request := fake.request(1).Raw
	for _, want := range []string{"context-marker", "Message marker."} {
		if !strings.Contains(request, want) {
			t.Errorf("the model was not shown %q, which a file on the worker holds", want)
		}
	}

	if result := fake.request(2).Raw; strings.Contains(result, "exit status") || strings.Contains(result, "exit code 1") {
		t.Errorf("the agent's command did not find the whole tree on its worker:\n%s", result)
	}
}

// checkedProducer is untaggedProducer whose step asserts files of its own output.
func checkedProducer(extra, file string) string {
	return fmt.Sprintf(`  - task: make
    image: %s
    outputs: [src]
    run: |
      head -c %d /dev/urandom > src/blob.bin
      echo marker-7 > src/word
      %s
    assert:
      files: [src/%s]
`, dockerE2EImage, untaggedPayload, extra, file)
}

// TestATasksCheckedOutputStaysInDocker: assert: files: is answered in the step's own container, so the output it names is held there like any other and the next container step reads it.
func TestATasksCheckedOutputStaysInDocker(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	dir := t.TempDir()

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
`+checkedProducer("true", "word")+fmt.Sprintf(`  - task: consume
    image: %s
    inputs: [src]
    outputs: [out]
    run: cp src/word out/word
  - task: publish
    inputs: [out]
    run: cp out/word %s/word
`, dockerE2EImage, dir))

	out, kept, err := runKept(t, path, nil)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	if got := strings.TrimSpace(readFileString(t, filepath.Join(dir, "word"))); got != "marker-7" {
		t.Errorf("the next step read %q from the checked output, want what the step wrote", got)
	}
}

// TestACheckInTheContainerFailsAsACheckHereDoes: the three ways a file misses, each in the words a check on this machine uses.
func TestACheckInTheContainerFailsAsACheckHereDoes(t *testing.T) {
	t.Parallel()

	cases := map[string]struct{ extra, file, want string }{
		"missing":   {"true", "nope", "assert.files: src/nope does not exist"},
		"empty":     {"touch src/hollow", "hollow", "assert.files: src/hollow is empty"},
		"directory": {"mkdir src/sub", "sub", "assert.files: src/sub is a directory, not a file"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dockerSlot(t)
			requireDockerE2E(t)

			path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
`+checkedProducer(tc.extra, tc.file))

			out, kept, err := runKept(t, path, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("run: %v, want %q\n%s", err, tc.want, out)
			}

			assertNeverLanded(t, kept)
		})
	}
}

// shapedProducer is untaggedProducer whose step asserts the shape of a file in its own output.
func shapedProducer(write string) string {
	return fmt.Sprintf(`  - task: make
    image: %s
    outputs: [src]
    run: |
      head -c %d /dev/urandom > src/blob.bin
      %s
    assert:
      shape:
        src/index.json: {type: array, items: {type: string}}
`, dockerE2EImage, untaggedPayload, write)
}

// TestATasksShapedOutputStaysInDocker: assert: shape: reads its one file out of the step's container and judges it here, in the words it always used, and the megabyte beside it never lands.
func TestATasksShapedOutputStaysInDocker(t *testing.T) {
	t.Parallel()

	cases := map[string]struct{ write, want string }{
		"matches":   {`echo '["a","b"]' > src/index.json`, ""},
		"other":     {`echo '{"a":1}' > src/index.json`, "assert.shape: src/index.json does not match its schema: at the top level: got object, want array"},
		"not json":  {"echo nope > src/index.json", "assert.shape: src/index.json is not valid JSON"},
		"missing":   {"true", "assert.shape: src/index.json does not exist"},
		"empty":     {"touch src/index.json", "assert.shape: src/index.json is empty"},
		"directory": {"mkdir src/index.json", "assert.shape: src/index.json is a directory, not a file"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dockerSlot(t)
			requireDockerE2E(t)

			path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
`+shapedProducer(tc.write))

			out, kept, err := runKept(t, path, nil)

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
