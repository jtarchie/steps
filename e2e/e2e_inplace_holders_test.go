package e2e

// A step that edits an input in place (inputs: [src], outputs: [src]) leaves the edited tree where it ran, as a step with a fresh output does (steps#412, rung 1).

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// inPlaceProducer is untaggedProducer with a file for the edit to delete: a hold of the edit's changes alone would still show it.
func inPlaceProducer() string {
	return untaggedProducer() + "      echo gone-soon > src/doomed\n"
}

// inPlaceReader copies what a host step sees of src into dir: the blob and its sum, whether doomed is there, and what the edit added.
func inPlaceReader(dir string) string {
	return fmt.Sprintf(`  - task: read
    inputs: [src]
    run: |
      cp src/blob.bin src/sum %[1]s/
      if test -e src/doomed; then echo there > %[1]s/doomed; else echo gone > %[1]s/doomed; fi
      cat src/added > %[1]s/added 2>/dev/null || echo none > %[1]s/added
`, dir)
}

func requireInPlace(t *testing.T, dir, doomed, added string) {
	t.Helper()

	requireSumMatches(t, dir)

	if got := strings.TrimSpace(readFileString(t, filepath.Join(dir, "doomed"))); got != doomed {
		t.Errorf("the file the edit deletes is %s, want %s", got, doomed)
	}

	if got := strings.TrimSpace(readFileString(t, filepath.Join(dir, "added"))); got != added {
		t.Errorf("the file the edit adds reads %q, want %q", got, added)
	}
}

// TestAnEditedInputStaysInDocker: the edit's tree never comes home and the next image: step is not sent it, yet that step sees the add, the delete and the untouched payload.
func TestAnEditedInputStaysInDocker(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	dir := t.TempDir()

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
`+inPlaceProducer()+fmt.Sprintf(`  - task: edit
    image: %[1]s
    inputs: [src]
    outputs: [src]
    run: |
      rm src/doomed
      echo new > src/added
  - task: consume
    image: %[1]s
    inputs: [src]
    outputs: [out]
    run: |
      test "$(sha256sum src/blob.bin | cut -d' ' -f1)" = "$(cat src/sum)"
      test ! -e src/doomed
      cp src/added out/added
  - task: publish
    inputs: [out]
    run: cp out/added %[2]s/added
`, dockerE2EImage, dir))

	// No step here reads src, so nothing may bring it home: a pull by the capture or the step cache is not on edit's own placement row.
	out, kept, err := runKept(t, path, nil)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	assertNeverLanded(t, kept)

	if got := strings.TrimSpace(readFileString(t, filepath.Join(dir, "added"))); got != "new" {
		t.Errorf("consume read %q from the edited tree, want what the edit added", got)
	}

	placements := runPlacements(t, path)

	if edited := placementNamed(t, placements, "edit"); edited.BytesReceived > movedNothing || edited.BytesSent > movedNothing {
		t.Errorf("edit sent %d and received %d bytes, want at most %d each: the tree it edits is in docker and stays there", edited.BytesSent, edited.BytesReceived, movedNothing)
	}

	if consumed := placementNamed(t, placements, "consume"); consumed.BytesSent > movedNothing {
		t.Errorf("consume sent %d bytes, want at most %d: the edited tree is already in docker", consumed.BytesSent, movedNothing)
	}
}

// TestAFailedEditLeavesItsInputAsItWas: the edit wrote before failing, and what the next step reads is still the producer's tree.
func TestAFailedEditLeavesItsInputAsItWas(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	requireDockerE2E(t)

	dir := t.TempDir()

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
`+inPlaceProducer()+fmt.Sprintf(`  - try:
      task: edit
      image: %s
      inputs: [src]
      outputs: [src]
      run: |
        rm src/doomed
        echo new > src/added
        exit 1
`, dockerE2EImage)+inPlaceReader(dir))

	mustRun(t, path)

	requireInPlace(t, dir, "there", "none")
}

// TestAnEditKeptUnderAnotherNameLeavesItsInputAsItWas: the edited tree is a copy, never the producer's volume written through.
func TestAnEditKeptUnderAnotherNameLeavesItsInputAsItWas(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	requireDockerE2E(t)

	dir := t.TempDir()

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
`+inPlaceProducer()+fmt.Sprintf(`  - task: edit
    image: %[1]s
    inputs: [src]
    outputs: [src]
    output_mapping: {src: edited}
    run: |
      rm src/doomed
      echo new > src/added
  - task: both
    inputs: [edited]
    run: test ! -e edited/doomed && test "$(cat edited/added)" = new && test -s edited/blob.bin
`, dockerE2EImage)+inPlaceReader(dir))

	mustRun(t, path)

	requireInPlace(t, dir, "there", "none")
}

// TestAnEditThatChangesNothingKeepsItsInput: the tree is already filed under its digest, so there is nothing to copy and the next step reads the same hold.
func TestAnEditThatChangesNothingKeepsItsInput(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	requireDockerE2E(t)

	dir := t.TempDir()

	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
`+inPlaceProducer()+fmt.Sprintf(`  - task: edit
    image: %s
    inputs: [src]
    outputs: [src]
    run: "true"
`, dockerE2EImage)+inPlaceReader(dir))

	mustRun(t, path)

	requireInPlace(t, dir, "there", "none")
}
