package e2e

// Readers that used to bring a whole tree home for one answer (steps#412, rung 4).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAGuardReadsAHeldInputWhereItIs: a when: runs in a container on the holder, over the tree already there.
func TestAGuardReadsAHeldInputWhereItIs(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
`+untaggedProducer()+`      echo marker-7 > src/word
  - task: runs
    image: `+dockerE2EImage+`
    when: {run: grep -q marker-7 src/word}
    inputs: [src]
    run: echo ran-with-$(cat src/word)
  - task: skipped
    image: `+dockerE2EImage+`
    when: {run: grep -q nothing src/word}
    inputs: [src]
    run: echo must-not-run
`)

	out, kept, err := runKept(t, path, nil)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	if !strings.Contains(out, "ran-with-marker-7") || strings.Contains(out, "must-not-run") {
		t.Errorf("the guards decided wrongly:\n%s", out)
	}
}

// TestARenamedInputStaysOnItsWorker: input_mapping and output_mapping both rename the tree, and neither fetches it.
func TestARenamedInputStaysOnItsWorker(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
`+strings.Replace(untaggedProducer(), "    run: |", "    output_mapping: {src: tree}\n    run: |", 1)+`      echo marker-7 > src/word
  - task: produced
    image: `+dockerE2EImage+`
    inputs: [tree]
    run: echo tree-$(cat tree/word)
  - task: consumed
    image: `+dockerE2EImage+`
    inputs: [mine]
    input_mapping: {mine: tree}
    run: echo mine-$(cat mine/word)
`)

	out, kept, err := runKept(t, path, nil)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	for _, want := range []string{"tree-marker-7", "mine-marker-7"} {
		if !strings.Contains(out, want) {
			t.Errorf("the run never said %s:\n%s", want, out)
		}
	}
}

// TestAPublishedFileComesOutOfAHeldTreeAlone: a put this process makes reads the one file its params name, and an input it reads nothing of never moves.
func TestAPublishedFileComesOutOfAHeldTreeAlone(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	fake := newFakeLinear(t)
	draftIssue(fake)

	path := writePipeline(t, t.TempDir(), linearPipeline(fake, "\n"+untaggedProducer()+`      echo the answer > src/body.md
  - put: moved
    resource: board
    inputs: [src]
    params: {state: In Progress, issue: ENG-12}
  - put: answered
    resource: reply
    inputs: [src]
    params: {body_file: src/body.md, issue: ENG-12}
`))

	out, kept, err := runKept(t, path, nil)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	if posted := fake.postedComments(); len(posted) != 1 || !strings.Contains(posted[0], "the answer") {
		t.Errorf("posted %q, want the file's text", posted)
	}
}

// TestAPutStillRefusesAFileOfAnArtifactItNeverDeclared: reading a holder must not reach past inputs:.
func TestAPutStillRefusesAFileOfAnArtifactItNeverDeclared(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	fake := newFakeLinear(t)
	draftIssue(fake)

	path := writePipeline(t, t.TempDir(), linearPipeline(fake, "\n"+untaggedProducer()+`      echo the answer > src/body.md
  - task: other
    outputs: [notes]
    run: echo hi > notes/hi
  - put: answered
    resource: reply
    inputs: [notes]
    params: {body_file: src/body.md, issue: ENG-12}
`))

	err := stepsRun(t, []string{"run", path})
	if err == nil || !strings.Contains(err.Error(), "src") {
		t.Errorf("run = %v, want the undeclared file refused", err)
	}

	if posted := fake.postedComments(); len(posted) != 0 {
		t.Errorf("posted %q, want nothing", posted)
	}
}

// TestACollectedMatrixStaysOnItsWorker: the cells' trees are put together where they were made, so the consumer finds each under its coordinates and the megabyte in each never lands; a cell that failed contributes nothing.
func TestACollectedMatrixStaysOnItsWorker(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	matrix := `
jobs:
- name: build
  plan:
  - across:
    - var: lens
      values: [alpha, beta, broken]
    try:
      task: find
      image: ` + dockerE2EImage + `
      outputs: [findings]
      run: |
        head -c 1048576 /dev/urandom > findings/blob.bin
        echo found-{{ .vars.lens }} > findings/word
        test {{ .vars.lens }} != broken
  - task: read
    image: ` + dockerE2EImage + `
    inputs: [findings]
    run: echo "$(cd findings && echo *) $(cat findings/alpha/word) $(cat findings/beta/word)"
`
	path := writePipeline(t, t.TempDir(), matrix)

	out, kept, err := runKept(t, path, nil)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	if !strings.Contains(out, "alpha beta found-alpha found-beta") {
		t.Errorf("the consumer did not read the collection:\n%s", out)
	}

	// The two cells that passed are answered from the cache, as trees docker holds, and put together again for a consumer that changed.
	err = os.WriteFile(path, []byte(strings.Replace(matrix, "run: echo \"$(cd", "run: echo \"again $(cd", 1)), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	out, kept, err = runKept(t, path, nil)
	if err != nil {
		t.Fatalf("second run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	if !strings.Contains(out, "again alpha beta found-alpha found-beta") {
		t.Errorf("the consumer did not read the collection made from cached cells:\n%s", out)
	}
}

// TestAResumeAndAReplayReadACollectionItsWorkerHolds: what the matrix left on its worker is recorded with the run as the one artifact it was made into, so a later process finds it whole.
func TestAResumeAndAReplayReadACollectionItsWorkerHolds(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
  - across:
    - var: lens
      values: [alpha, beta]
    task: find
    image: `+dockerE2EImage+`
    outputs: [findings]
    run: |
      head -c 1048576 /dev/urandom > findings/blob.bin
      echo found-{{ .vars.lens }} > findings/word
  - task: wait
    inputs: []
    run: test -e `+ready+`
  - task: read
    image: `+dockerE2EImage+`
    inputs: [findings]
    run: echo "$(cat findings/alpha/word) $(cat findings/beta/word)"
`)

	first, kept, err := runKept(t, path, nil)
	if err == nil {
		t.Fatalf("the first run passed; want it stopped at wait:\n%s", first)
	}

	assertNeverLanded(t, kept)

	err = os.WriteFile(ready, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	run := lastRunID(t, path)

	// In this order: a replay needs the run to have reached read, which the resume does.
	for _, args := range [][]string{{"--resume", run}, {"--replay", run, "--from", "read"}} {
		var err error

		logs := captureStderr(t)
		out := captureStdout(t, func() { err = stepsRun(t, append([]string{"run", path}, args...)) })

		if err != nil || !strings.Contains(out, "found-alpha found-beta") || strings.Contains(logs(), "workspace.brought_home") {
			t.Errorf("%s = %v, want the collection read where the first run left it:\n%s", args[0], err, out)
		}
	}
}
