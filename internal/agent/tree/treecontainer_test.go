package tree

// The container half of the file tools, against real images: they run whenever a daemon is reachable and skip cleanly when one is not, because a test that only runs when somebody opts in is how a shipped feature stays broken without anybody noticing.

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/testdocker"
)

// probeImages are the two userlands worth disagreeing: busybox, where grep has no -P and accepts -I without honouring it, and GNU, where -E reads `\d` as a literal d. Anything that behaves the same in both behaves the same nearly everywhere.
var probeImages = []string{"alpine:3", "debian:13-slim"}

// newContainerTree starts a container over a volume seeded from dir, as a step's container gets its tree, and returns the tree its file tools would use.
func newContainerTree(t *testing.T, image, dir string) Container {
	t.Helper()

	return newContainerTreeOver(t, image, testdocker.Tree(t, dir))
}

// newContainerTreeOver is newContainerTree on a volume the caller keeps, to read back what the container wrote.
func newContainerTreeOver(t *testing.T, image string, mount testdocker.TreeVolume) Container {
	t.Helper()

	runner, err := shell.NewRunner(shell.RunnerSpec{Image: image, MountPath: testdocker.TreePath, Volumes: mount.Volumes})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	t.Cleanup(func() { shell.CloseRunner(runner, "test") })

	caps, err := probeUserland(t.Context(), runner, image)
	if err != nil {
		t.Fatalf("probeUserland(%s): %v", image, err)
	}

	return Container{Runner: runner, dir: caps.pwd, Lost: &Lost{}}
}

// writeFixture lays down the tree both halves are asked about.
func writeFixture(t *testing.T, dir string) {
	t.Helper()

	files := map[string]string{
		"main.go":                "package main\n\nfunc main() { x := 42 }\nvar re = 1\n",
		"a file with spaces.txt": "alpha 7\nbeta\ngamma 99\n",
		"weird:name.txt":         "colon 7\n",
		"sub/deep.go":            "package sub\n\nfunc Deep() int { return 7 }\n",
		".git/objects.txt":       "pruned 7\n",
		"node_modules/pkg.js":    "pruned 7\n",
		"vendor/v.go":            "pruned 7\n",
		"lines.txt":              "line1\nline2\nline3\nline4\nline5\n",
		// The four characters a POSIX bracket expression can only position, in a file a pattern naming them has to find.
		"brackets.txt": "a]b^c-d 7\n",
		// A backslash is the fourth character a bracket expression can only position, and the one Go's own regexp cannot be asked about: RE2 reads it as an escape inside brackets where POSIX reads it as a literal, so the rendered class is well-formed to grep and unparseable to Go. Real greps are the only judge available.
		"backslash.txt": "a\\\\b 7\n",
	}

	for name, body := range files {
		full := filepath.Join(dir, name)

		err := os.MkdirAll(filepath.Dir(full), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(full, []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	err := os.WriteFile(filepath.Join(dir, "blob.bin"), []byte("bin\x00\x01\x02 7 data\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// Over the size a content scan refuses to open, and under no size rule at all for a filename search — which is the divergence a `find -size` applied to every candidate introduces.
	err = os.WriteFile(filepath.Join(dir, "big.txt"), []byte(strings.Repeat("x", MaxSearchFileBytes+1)), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// TestContainerTreeMatchesHostTree is the guarantee the shell-out puts at risk. The same fixture, the same call, the same answer — from Go walking this filesystem and from find and grep walking the container's. Anything that differs here is a pipeline whose results depend on where its agent ran, which is the one thing placement must not change.
func TestContainerTreeMatchesHostTree(t *testing.T) {
	t.Parallel()
	testdocker.Require(t)

	dir := t.TempDir()
	writeFixture(t, dir)

	host := Host{Dir: dir}

	for _, image := range probeImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()

			contained := newContainerTree(t, image, dir)

			for _, tc := range parityCases() {
				t.Run(tc.name, func(t *testing.T) {
					want, err := host.Search(t.Context(), dir, tc.opts)
					if err != nil {
						t.Fatalf("host search: %v", err)
					}

					got, err := contained.Search(t.Context(), contained.dir, tc.opts)
					if err != nil {
						t.Fatalf("container search: %v", err)
					}

					compareSearchResults(t, want, got)
				})
			}

			// A base that IS one of the prune names. searchWalk skips a skip directory only below the base, so asking about `vendor` directly is an ordinary search — while a find that prunes by name alone answers with nothing at all.
			t.Run("base is a pruned directory", func(t *testing.T) {
				opts := mustOpts(t7Pattern, "", "content")

				want, err := host.Search(t.Context(), filepath.Join(dir, "vendor"), opts)
				if err != nil {
					t.Fatalf("host search: %v", err)
				}

				if want.Total == 0 {
					t.Fatal("the fixture no longer puts a match inside vendor, so this proves nothing")
				}

				got, err := contained.Search(t.Context(), contained.dir+"/vendor", opts)
				if err != nil {
					t.Fatalf("container search: %v", err)
				}

				compareSearchResults(t, want, got)
			})
		})
	}
}

type parityCase struct {
	name string
	opts SearchOpts
}

// parityCases covers each thing the container does differently from a Go walk: find's prune list and size filter, the glob applied on this side, grep's own output parsed back, and a pattern whose meaning the two greps disagree about until it is rendered.
func parityCases() []parityCase {
	return []parityCase{
		{"literal files_with_matches", mustOpts(t7Pattern, "", "files_with_matches")},
		{"literal content", mustOpts(t7Pattern, "", "content")},
		{"literal count", mustOpts(t7Pattern, "", "count")},
		{"digit shorthand", mustOpts(`\d\d`, "", "content")},
		{"word shorthand", mustOpts(`func\s+\w+\(`, "", "content")},
		{"anchored", mustOpts(`^package `, "", "content")},
		{"glob only", mustOpts("", "**/*.go", "files_with_matches")},
		{"glob and pattern", mustOpts("7", "**/*.go", "content")},
		{"double star mid-glob and a brace list", mustOpts("", "{sub,vendor}/**/*.go", "files_with_matches")},
		{"no matches", mustOpts("zzzznothing", "", "content")},
		// A class holding one of the four characters a bracket expression can only POSITION. Spelled as a collating symbol these compile on debian and are refused outright by musl, where grep exits before matching anything and the refusal reads as an empty tree.
		{"dash in a class", mustOpts(`[a-z-]+ 99`, "", "content")},
		{"bracket specials in a class", mustOpts(`[\]\^\-]`, "", "content")},
		{"backslash in a class", mustOpts(`[a\\b]+`, "", "content")},
		{"negated class", mustOpts(`[^ ]7`, "", "content")},
		{"word characters and a dash", mustOpts(`[a-zA-Z0-9_-]+`, "", "files_with_matches")},
		// A filename search applies no size rule on this machine, so it must apply none in the container either: big.txt has to be in both answers.
		{"glob only over a large file", mustOpts("", "**/*.txt", "files_with_matches")},
	}
}

const t7Pattern = "7"

// mustOpts is a search_files call as the tool resolves one with no head_limit: 50 is the default in every mode.
func mustOpts(pattern, glob, mode string) SearchOpts {
	opts := SearchOpts{Glob: glob, Mode: mode, Pattern: pattern, HeadLimit: 50}
	if pattern != "" {
		opts.Re = regexp.MustCompile(pattern)
	}

	return opts
}

// compareSearchResults checks every field the model is shown, since a difference in any of them is a difference the pipeline author sees.
func compareSearchResults(t *testing.T, want, got SearchResult) {
	t.Helper()

	if want.Total != got.Total {
		t.Errorf("total = %d, want %d", got.Total, want.Total)
	}

	if want.FilesScanned != got.FilesScanned {
		t.Errorf("files_scanned = %d, want %d", got.FilesScanned, want.FilesScanned)
	}

	compareStringSets(t, "files", want.Files, got.Files)

	if len(want.Matches) != len(got.Matches) {
		t.Fatalf("matches = %d, want %d\n got: %v\nwant: %v", len(got.Matches), len(want.Matches), got.Matches, want.Matches)
	}

	wantMatches := make(map[string]bool, len(want.Matches))
	for _, m := range want.Matches {
		wantMatches[matchKey(m)] = true
	}

	for _, m := range got.Matches {
		if !wantMatches[matchKey(m)] {
			t.Errorf("match %s is not one the host found", matchKey(m))
		}
	}

	if len(want.Counts) != len(got.Counts) {
		t.Errorf("counts = %v, want %v", got.Counts, want.Counts)
	}
}

func matchKey(m Match) string {
	return m.Path + ":" + strconv.Itoa(m.Line) + ":" + m.Text
}

func compareStringSets(t *testing.T, label string, want, got []string) {
	t.Helper()

	if len(want) != len(got) {
		t.Errorf("%s = %v, want %v", label, got, want)

		return
	}

	seen := make(map[string]bool, len(want))
	for _, w := range want {
		seen[w] = true
	}

	for _, g := range got {
		if !seen[g] {
			t.Errorf("%s has %q, which the host did not report", label, g)
		}
	}
}

// TestContainerTreeConfinesPaths is the security half. A container's root holds a real /etc/passwd, so a symlink planted in the tree resolves to something — and the answer has to be the same refusal the host gives, not a file.
func TestContainerTreeConfinesPaths(t *testing.T) {
	t.Parallel()
	testdocker.Require(t)

	dir := t.TempDir()
	writeFixture(t, dir)

	err := os.Symlink("/etc/passwd", filepath.Join(dir, "escape"))
	if err != nil {
		t.Fatal(err)
	}

	contained := newContainerTree(t, "alpine:3", dir)

	// The last two escape LEXICALLY and resolve to nothing: readlink cannot object to a path whose intermediate directories do not exist, so they are the only cases the string check alone refuses. Without them the symlink check answers every one of these, and a broken lexical check goes unnoticed — which is how it survived mutation.
	for _, rel := range []string{"escape", "../outside.txt", "/etc/passwd", "sub/../../elsewhere", "../nosuchdir/deeper.txt", "sub/../../nosuchdir/x/y.txt"} {
		t.Run(rel, func(t *testing.T) {
			_, err := contained.Resolve(t.Context(), rel)
			if err == nil {
				t.Fatalf("resolve(%q) was allowed; it must be refused the way the host refuses it", rel)
			}

			if !strings.Contains(err.Error(), "escapes the working directory") {
				t.Errorf("resolve(%q) error = %v, want it to name the confinement", rel, err)
			}
		})
	}

	// A path inside the tree still resolves, or the refusal above would be proving nothing.
	_, err = contained.Resolve(t.Context(), "sub/deep.go")
	if err != nil {
		t.Errorf("resolve of an ordinary path failed: %v", err)
	}
}

// TestContainerTreeRoundTripsFiles covers the write half in both directions, including the mode an edit must not strip: a rename would have replaced the inode and quietly dropped the executable bit off a checked-in script.
func TestContainerTreeRoundTripsFiles(t *testing.T) {
	t.Parallel()
	testdocker.Require(t)

	dir := t.TempDir()
	writeFixture(t, dir)

	script := filepath.Join(dir, "run.sh")

	err := os.WriteFile(script, []byte("#!/bin/sh\necho one\n"), 0o755) //nolint:gosec // the executable bit is what this test is about
	if err != nil {
		t.Fatal(err)
	}

	mount := testdocker.Tree(t, dir)
	contained := newContainerTreeOver(t, "alpine:3", mount)

	err = contained.WriteFile(t.Context(), contained.dir+"/run.sh", []byte("#!/bin/sh\necho two\n"), false)
	if err != nil {
		t.Fatalf("writeFile: %v", err)
	}

	body, mode, err := testdocker.ReadTree(t, mount, "run.sh")
	if err != nil {
		t.Fatal(err)
	}

	if mode != 0o755 {
		t.Errorf("mode = %v, want 0755 kept — the write replaced the file instead of writing through it", mode)
	}

	if !strings.Contains(string(body), "echo two") {
		t.Errorf("content = %q, want the container's write", body)
	}

	// A quote, a newline and a percent sign all have to survive being carried in as one shell word.
	awkward := "it's \"quoted\"\nsecond 100%\n"

	err = contained.WriteFile(t.Context(), contained.dir+"/awkward.txt", []byte(awkward), false)
	if err != nil {
		t.Fatalf("writeFile(awkward): %v", err)
	}

	got, _, err := testdocker.ReadTree(t, mount, "awkward.txt")
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != awkward {
		t.Errorf("content = %q, want %q", got, awkward)
	}
}

// TestContainerWriteRefusesNUL covers the byte no argv can carry. The content crosses into the container as one shell word, and a NUL in it is not an error the shell reports — it is where the shell stops reading, so the file would be written silently truncated. A NUL at the very start is the case a length check gets wrong.
func TestContainerWriteRefusesNUL(t *testing.T) {
	t.Parallel()
	testdocker.Require(t)

	mount := testdocker.Tree(t, t.TempDir())
	contained := newContainerTreeOver(t, "alpine:3", mount)

	for name, content := range map[string][]byte{
		"leading":  []byte("\x00after the nul\n"),
		"embedded": []byte("before\x00after\n"),
	} {
		t.Run(name, func(t *testing.T) {
			err := contained.WriteFile(t.Context(), contained.dir+"/nul-"+name+".txt", content, false)
			if !errors.Is(err, errNULInContent) {
				t.Fatalf("writeFile with a %s NUL = %v, want it refused before the shell truncates it", name, err)
			}

			_, _, statErr := testdocker.ReadTree(t, mount, "nul-"+name+".txt")
			if statErr == nil {
				t.Error("the file was created anyway, so a truncated write reached the tree")
			}
		})
	}
}

// TestProbeRefusesAnImageWithoutTheFileUtilities is why the probe runs at preparation. An image too thin to answer a read_file has to say so before a token is spent, naming itself and what it lacks, rather than failing the model's first call with whatever the shell said.
func TestProbeRefusesAnImageWithoutTheFileUtilities(t *testing.T) {
	t.Parallel()
	testdocker.Require(t)

	dir := t.TempDir()

	runner, err := shell.NewRunner(shell.RunnerSpec{Image: "alpine:3", MountPath: testdocker.TreePath, Volumes: testdocker.Tree(t, dir).Volumes})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { shell.CloseRunner(runner, "test") })

	// The image is fine; hiding the binaries is what makes it thin, and it proves the probe reads the container rather than assuming.
	_, _, _, err = shell.RunCaptureFullLimited(t.Context(), runner, "rm -f /bin/find /usr/bin/find", 4096, "")
	if err != nil {
		t.Fatalf("preparing the fixture: %v", err)
	}

	_, err = probeUserland(t.Context(), runner, "alpine:3")
	if err == nil {
		t.Fatal("probeUserland accepted an image with no find")
	}

	for _, want := range []string{"alpine:3", "find"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to name %q", err, want)
		}
	}
}

// TestContainerListDirDoesNotFollowLinks: a link to /dev/zero or a fifo in the step's tree must not hang list_dir in either userland.
func TestContainerListDirDoesNotFollowLinks(t *testing.T) {
	t.Parallel()
	testdocker.Require(t)

	for _, image := range probeImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()

			listDirWithSpecials(t, newContainerTree(t, image, t.TempDir()))
		})
	}
}

// TestContainerTreeStatMatchesHostTree: a stat answered from the container is the same answer os.Stat gives the host — kind, and a file's size; a directory's size is the filesystem's bookkeeping and no tool reads it — and a missing path is os.ErrNotExist on both.
func TestContainerTreeStatMatchesHostTree(t *testing.T) {
	t.Parallel()
	testdocker.Require(t)

	dir := t.TempDir()
	writeFixture(t, dir)

	contained := newContainerTree(t, "alpine:3", dir)
	host := Host{Dir: dir}

	for _, rel := range []string{"sub", "main.go", "a file with spaces.txt"} {
		want, err := host.Stat(t.Context(), filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}

		got, err := contained.Stat(t.Context(), contained.dir+"/"+rel)
		if err != nil || got.IsDir != want.IsDir || (!want.IsDir && got.Size != want.Size) {
			t.Errorf("stat(%q) = %+v, %v; want %+v", rel, got, err, want)
		}
	}

	_, err := contained.Stat(t.Context(), contained.dir+"/missing.txt")
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat of a missing path = %v, want os.ErrNotExist", err)
	}
}

// TestContainerTreeResolveWriteRefusesLinkEscapes: a write follows links, so a link at the leaf or at any parent that leads out of the tree must be refused even though the file itself does not exist yet.
func TestContainerTreeResolveWriteRefusesLinkEscapes(t *testing.T) {
	t.Parallel()
	testdocker.Require(t)

	dir := t.TempDir()
	writeFixture(t, dir)

	escapeTarget := "/tmp/steps-escape-" + rand.Text()

	for link, target := range map[string]string{"escape": "/etc/passwd", "outside": "/etc", "dangling": escapeTarget} {
		err := os.Symlink(target, filepath.Join(dir, link))
		if err != nil {
			t.Fatal(err)
		}
	}

	contained := newContainerTree(t, "alpine:3", dir)

	assertDanglingLinkRefused(t, contained, "dangling", escapeTarget)

	for _, rel := range []string{"escape", "outside/steps-new.txt", "outside/deeper/steps-new.txt"} {
		_, err := contained.ResolveWrite(t.Context(), rel)
		if err == nil || !strings.Contains(err.Error(), "escapes the working directory") {
			t.Errorf("resolveWrite(%q) = %v, want it refused as an escape", rel, err)
		}
	}

	for _, rel := range []string{"main.go", "sub/new.txt", "fresh/dir/new.txt"} {
		resolved, err := contained.ResolveWrite(t.Context(), rel)
		if err != nil || resolved != contained.dir+"/"+rel {
			t.Errorf("resolveWrite(%q) = %q, %v; want it allowed in place", rel, resolved, err)
		}
	}
}

// assertDanglingLinkRefused writes through link the way write_file would, so a refusal that never came shows up as the target existing.
func assertDanglingLinkRefused(t *testing.T, contained Container, link, target string) {
	t.Helper()

	resolved, err := contained.ResolveWrite(t.Context(), link)
	if err == nil || !strings.Contains(err.Error(), "symlink to a path that does not exist") {
		t.Errorf("resolveWrite(%q) = %v, want it refused as a dangling link", link, err)
	}

	if err == nil {
		_ = contained.WriteFile(t.Context(), resolved, []byte("escaped"), false)
	}

	out, _, err := contained.read(t.Context(), `[ -e `+shQuote(target)+` ] && printf created`)
	if err != nil || out != "" {
		t.Errorf("the dangling link's target %s = %q, %v; want it never created", target, out, err)
	}
}
