package tree

// The parts of the container path that can be checked without a container.

import (
	"context"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/shell"
)

// TestShQuoteSurvivesTheShell is what stands in for an argv exec. Model-authored text reaches the container as one shell word, so anything this gets wrong is a path, a pattern or a file's contents being read as syntax — and `sh -c` is the only judge of that worth asking.
func TestShQuoteSurvivesTheShell(t *testing.T) {
	t.Parallel()

	_, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh to check quoting against")
	}

	cases := []string{
		"plain",
		"it's",
		`"double"`,
		"a b\tc",
		"semi; rm -rf /",
		"$(touch pwned)",
		"`touch pwned`",
		"back\\slash",
		"new\nline",
		"100%",
		"*glob*",
		"$HOME",
		"ünïcödé",
		`'\''nested'\''`,
		"",
	}

	for _, want := range cases {
		t.Run(want, func(t *testing.T) {
			t.Parallel()

			out, err := exec.CommandContext(t.Context(), "sh", "-c", "printf '%s' "+shQuote(want)).Output() //nolint:gosec // the tainted input IS the subject: shQuote has to make it inert
			if err != nil {
				t.Fatalf("sh rejected %s: %v", shQuote(want), err)
			}

			if string(out) != want {
				t.Errorf("sh read %s as %q, want %q", shQuote(want), out, want)
			}
		})
	}
}

// TestChunkQuotedBoundsTheQuotedLength is the property the chunking exists for. Splitting on raw bytes would still hand the kernel an argument list several times the size the split was chosen for, because every single quote quadruples on the way in — so a file full of them is exactly the case that would blow the limit.
func TestChunkQuotedBoundsTheQuotedLength(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"empty":       "",
		"short":       "hello",
		"all quotes":  strings.Repeat("'", 40_000),
		"mixed":       strings.Repeat("a'b", 30_000),
		"plain large": strings.Repeat("x", 100_000),
	}

	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var rebuilt strings.Builder

			for _, chunk := range chunkQuoted(content) {
				if len(chunk) > maxWriteChunkBytes*4 {
					t.Errorf("a quoted chunk is %d bytes, past what the bound allows for", len(chunk))
				}

				rebuilt.WriteString(unquote(t, chunk))
			}

			if rebuilt.String() != content {
				t.Errorf("chunks do not reassemble into the original (%d bytes vs %d)", rebuilt.Len(), len(content))
			}
		})
	}
}

// unquote reverses shQuote, so the test checks the chunks against what the shell would actually see rather than against how they were spelled.
func unquote(t *testing.T, quoted string) string {
	t.Helper()

	if !strings.HasPrefix(quoted, "'") || !strings.HasSuffix(quoted, "'") {
		t.Fatalf("chunk %q is not single-quoted", quoted)
	}

	return strings.ReplaceAll(quoted[1:len(quoted)-1], `'\''`, "'")
}

// TestSplitGrepPathPrefersTheLongestMatch covers the ambiguity grep's own output has and cannot resolve: it writes `path:line:text`, and a filename may contain a colon. Cutting at the first one attributes a file's matches to a file that does not exist.
func TestSplitGrepPathPrefersTheLongestMatch(t *testing.T) {
	t.Parallel()

	byPath := map[string]string{
		"/w/a.txt":        "a.txt",
		"/w/a.txt:1.txt":  "a.txt:1.txt",
		"/w/weird:name.g": "weird:name.g",
	}

	cases := []struct {
		row      string
		wantRel  string
		wantRest string
	}{
		{"/w/a.txt:7:hello", "a.txt", "7:hello"},
		{"/w/a.txt:1.txt:3:other", "a.txt:1.txt", "3:other"},
		{"/w/weird:name.g:1:colon 7", "weird:name.g", "1:colon 7"},
	}

	for _, tc := range cases {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()

			rel, rest, ok := splitGrepPath(tc.row, byPath)
			if !ok {
				t.Fatalf("splitGrepPath(%q) found no file", tc.row)
			}

			if rel != tc.wantRel || rest != tc.wantRest {
				t.Errorf("splitGrepPath(%q) = %q, %q; want %q, %q", tc.row, rel, rest, tc.wantRel, tc.wantRest)
			}
		})
	}
}

// TestParseUserlandReadsTheProbe pins the probe's own format, which is the only thing standing between a thin image and a conversation that fails on its first tool call.
func TestParseUserlandReadsTheProbe(t *testing.T) {
	t.Parallel()

	got := parseUserland("pwd=/work\nmissing=find\nmissing=tr\n")

	if got.pwd != "/work" {
		t.Errorf("pwd = %q, want /work", got.pwd)
	}

	if strings.Join(got.missing, ",") != "find,tr" {
		t.Errorf("missing = %v, want [find tr] sorted", got.missing)
	}
}

// TestParseListRowsKeepsNamesWithSpaces is why list_dir asks find rather than parsing ls: a name with a space in it is ordinary, and a format that loses it loses the entry.
func TestParseListRowsKeepsNamesWithSpaces(t *testing.T) {
	t.Parallel()

	rows := "d\t0\t/w/sub\nf\t22\t/w/a file with spaces.txt\nf\t8\t/w/weird:name.txt\n"

	entries := parseListRows(rows, "/w")
	if len(entries) != 3 {
		t.Fatalf("got %d entries, want 3: %v", len(entries), entries)
	}

	want := map[string]Entry{
		"sub":                    {Name: "sub", IsDir: true, Size: 0},
		"a file with spaces.txt": {Name: "a file with spaces.txt", Size: 22},
		"weird:name.txt":         {Name: "weird:name.txt", Size: 8},
	}

	for _, got := range entries {
		expected, ok := want[got.Name]
		if !ok {
			t.Errorf("unexpected entry %q", got.Name)

			continue
		}

		if got != expected {
			t.Errorf("entry %q = %+v, want %+v", got.Name, got, expected)
		}
	}
}

// TestSortLikeWalkDirMatchesTheHostWalk is what head_limit makes load-bearing: both sides cap the result, so two walks that visit the same files in a different order show the model a different subset. find lists a directory in whatever order it reads it, and filepath.WalkDir sorts each directory's entries — comparing whole paths is not the same thing, because '.' sorts below '/'.
func TestSortLikeWalkDirMatchesTheHostWalk(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	names := []string{"sub/deep.go", "sub.txt", "a.txt", "sub/a/b.txt", "zz.txt", "sub/A.txt", "sub-x/y.txt"}
	for _, name := range names {
		full := filepath.Join(dir, name)

		err := os.MkdirAll(filepath.Dir(full), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(full, []byte("x\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	var want []string

	walkErr := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if !d.IsDir() {
			want = append(want, p)
		}

		return nil
	})
	if walkErr != nil {
		t.Fatalf("WalkDir: %v", walkErr)
	}

	// Reversed, so a function that did nothing at all cannot pass.
	got := slices.Clone(want)
	slices.Reverse(got)
	sortLikeWalkDir(got)

	if !slices.Equal(got, want) {
		t.Errorf("sortLikeWalkDir = %v, want the order filepath.WalkDir produced %v", got, want)
	}
}

// TestContainerResolveScriptsConfineUnderThisMachinesSh runs the single script each resolve now is under this machine's sh, so the escapes the docker tests refuse, and the links inside the tree they must still allow, are checked wherever the suite runs.
func TestContainerResolveScriptsConfineUnderThisMachinesSh(t *testing.T) {
	t.Parallel()

	contained := linkedContainer(t)
	resolve, resolveWrite := contained.Resolve, contained.ResolveWrite

	expectRefused(t, "Resolve", resolve, "escapes the working directory (resolves to", "escape", "outside", "outside/passwd")
	expectRefused(t, "ResolveWrite", resolveWrite, "escapes the working directory (resolves to", "escape", "outside/new.txt", "outside/deeper/new.txt")
	expectRefused(t, "ResolveWrite", resolveWrite, "symlink to a path that does not exist", "dangling")

	for _, rel := range []string{"inside", "inside/new.txt", "sub", "missing.txt", "."} {
		_, err := resolve(t.Context(), rel)
		if err != nil {
			t.Errorf("Resolve(%q) = %v, want it allowed", rel, err)
		}
	}

	for _, rel := range []string{"inside/new.txt", "inside/fresh/deeper/new.txt", "sub/new.txt", "fresh/dir/new.txt"} {
		resolved, err := resolveWrite(t.Context(), rel)
		if err != nil || resolved != contained.dir+"/"+rel {
			t.Errorf("ResolveWrite(%q) = %q, %v; want it allowed in place", rel, resolved, err)
		}
	}
}

// linkedContainer is a Container over this machine's sh, in a tree holding links out of it, a dangling one, and one that stays inside.
func linkedContainer(t *testing.T) Container {
	t.Helper()

	dir := t.TempDir()

	err := os.MkdirAll(filepath.Join(dir, "sub"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	for link, target := range map[string]string{"escape": "/etc/passwd", "outside": "/etc", "dangling": "/nonexistent-steps-" + strconv.Itoa(os.Getpid()), "inside": "sub"} {
		err = os.Symlink(target, filepath.Join(dir, link))
		if err != nil {
			t.Fatal(err)
		}
	}

	runner, err := shell.NewRunner(shell.RunnerSpec{Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}

	return Container{Runner: runner, dir: dir, Lost: &Lost{}}
}

func expectRefused(t *testing.T, name string, resolve func(context.Context, string) (string, error), want string, rels ...string) {
	t.Helper()

	for _, rel := range rels {
		_, err := resolve(t.Context(), rel)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s(%q) = %v, want it refused with %q", name, rel, err, want)
		}
	}
}

// The program OpenRange sends is run by a real sed here, so a quit that stops a line early or a program sed refuses shows up as the wrong lines rather than as a passing string match.
func TestContainerOpenRangeScriptReturnsExactlyTheRange(t *testing.T) {
	t.Parallel()

	_, err := exec.LookPath("sed")
	if err != nil {
		t.Skip("no sed to run the range script against")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")

	err = os.WriteFile(path, []byte("one\ntwo\nthree\nfour\nfive\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	runner, err := shell.NewRunner(shell.RunnerSpec{Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}

	body, err := Container{Runner: runner, dir: dir, Lost: &Lost{}}.OpenRange(t.Context(), path, 3)
	if err != nil {
		t.Fatal(err)
	}

	got, err := io.ReadAll(body)
	if err != nil || string(got) != "one\ntwo\nthree\n" {
		t.Errorf("OpenRange(through 3) = %q, %v; want the first three lines", got, err)
	}
}

// TestContainerListDirScriptDoesNotFollowLinks runs list_dir's script under this machine's sh, the same answer the host side gives from lstat.
func TestContainerListDirScriptDoesNotFollowLinks(t *testing.T) {
	t.Parallel()

	_, err := exec.LookPath("mkfifo")
	if err != nil {
		t.Skip("no mkfifo to build the directory with")
	}

	dir := t.TempDir()

	runner, err := shell.NewRunner(shell.RunnerSpec{Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}

	contained := Container{Runner: runner, dir: dir, Lost: &Lost{}}
	got := listDirWithSpecials(t, contained)

	want, err := Host{Dir: dir}.ListDir(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	// A directory's size is the filesystem's bookkeeping, which no tool reads.
	for i := range want {
		if want[i].IsDir {
			want[i].Size = 0
		}
	}

	if !slices.Equal(got, want) {
		t.Errorf("container ListDir = %+v, host ListDir = %+v", got, want)
	}
}

// listDirWithSpecials lays a link to /dev/zero, a fifo, a link to a directory, a file and a directory into the tree's root from inside it, and lists it. Following either of the first two never returns, so a deadline stands guard; its length is a hang detector, not a timing claim.
func listDirWithSpecials(t *testing.T, contained Container) []Entry {
	t.Helper()

	_, code, err := contained.run(t.Context(), "cd "+shQuote(contained.dir)+" && ln -s /dev/zero z && mkfifo pipe && mkdir sub && ln -s sub dirlink && printf abc > f")
	if err != nil || code != 0 {
		t.Fatalf("building the directory: exit %d, %v", code, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	got, err := contained.ListDir(ctx, contained.dir)
	if err != nil {
		t.Fatalf("ListDir: %v", err)
	}

	want := []Entry{{Name: "dirlink", Size: 3}, {Name: "f", Size: 3}, {Name: "pipe"}, {Name: "sub", IsDir: true}, {Name: "z", Size: int64(len("/dev/zero"))}}
	if len(got) != len(want) {
		t.Fatalf("ListDir = %+v, want %+v", got, want)
	}

	for i := range want {
		if got[i].Name != want[i].Name || got[i].IsDir != want[i].IsDir || (!want[i].IsDir && got[i].Size != want[i].Size) {
			t.Errorf("entry %d = %+v, want %+v (a link listed as itself, not what it points at)", i, got[i], want[i])
		}
	}

	return got
}
