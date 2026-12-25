package e2e

// A step this machine evaluates reads one file out of a tree docker holds, where it used to bring the whole tree home to read it (steps#412, rung 4).

import (
	"fmt"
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

// TestAFileDockerCannotHandOverIsAnsweredAsACopyHereWould: a missing file and one past the cap fail naming why, and a link inside the tree, which the holder will not follow, is read from a copy brought home.
func TestAFileDockerCannotHandOverIsAnsweredAsACopyHereWould(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]string{"missing": "does not exist", "big": "above the limit", "link": ""} {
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
      ln -s word src/link
      head -c 1048577 /dev/zero > src/big
  - load_var: word
    inputs: [src]
    file: src/%s
    reveal: true
  - task: publish
    run: echo ((.:word)) > %s/word
`, name, dir))

			out, _, err := runKept(t, path, nil)

			switch {
			case want == "" && err != nil:
				t.Fatalf("run: %v\n%s", err, out)
			case want == "":
				if got := strings.TrimSpace(readFileString(t, filepath.Join(dir, "word"))); got != "marker-7" {
					t.Errorf("the var read through the link is %q, want the file's content", got)
				}
			case err == nil || !strings.Contains(err.Error(), want):
				t.Errorf("run: %v, want an error saying %q", err, want)
			}
		})
	}
}
