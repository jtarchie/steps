package agent

import (
	"strings"
	"testing"
)

// TestShellProgramIsTheFirstProgramAndNothingElse: the span attribute must never carry an assignment's value, an argument or an expansion, so anything ambiguous answers "". A leading `cd <dir>` ended by &&, ; or a newline is read past, and a directory never comes out as the program: every cd that cannot be read past names its directory hush…, and reads cd.
func TestShellProgramIsTheFirstProgramAndNothingElse(t *testing.T) {
	t.Parallel()

	for command, want := range map[string]string{
		"git status":                         "git",
		"   \t git status":                   "git",
		"/usr/bin/git log -p":                "git",
		"./scripts/build.sh --fast":          "build.sh",
		"FOO=bar git push":                   "git",
		`FOO="a b" BAR='c d' go test ./...`:  "go",
		"FOO=a\\ b rg x":                     "rg",
		"env FOO=bar git":                    "git",
		"env -i PATH=/bin /usr/bin/make all": "make",
		"FOO=1 env BAR=2 go vet":             "go",
		"/usr/bin/env FOO=1 python3 x.py":    "python3",
		"env -u SECRET git":                  "",
		"env":                                "",
		"FOO=bar":                            "",
		"FOO=bar; git":                       "",
		"git log | grep fix":                 "git",
		"git|grep fix":                       "git",
		"cd sub && go test":                  "go",
		"(cd sub; make)":                     "make",
		"{ make; }":                          "make",
		`"/usr/local/bin/my tool" x`:         "",
		`"/usr/bin/git" status`:              "git",
		"$HOME":                              "",
		"$CMD --help":                        "",
		"$(which go) build":                  "",
		"`which go` build":                   "",
		`"$HOME/bin/x"`:                      "x",
		"'unclosed":                          "",
		"":                                   "",
		"   ":                                "",
		"; rm -rf /":                         "",
		"> out.txt":                          "",
		"# a comment":                        "",
	} {
		if got := shellProgram(command); got != want {
			t.Errorf("shellProgram(%q) = %q, want %q", command, got, want)
		}
	}
}

// TestShellProgramReadsPastALeadingCd: a cd ended by &&, ; or a newline is skipped by the same rules as an assignment prefix; anything else reads cd and never its directory, and what follows a skip passes the same filters as any program.
func TestShellProgramReadsPastALeadingCd(t *testing.T) {
	t.Parallel()

	chain := func(n int) string { return strings.Repeat("cd hushdir && ", n) + "make" }

	for command, want := range map[string]string{
		"cd && make":              "make",
		"cd;make":                 "make",
		"cd sub\nmake":            "make",
		"cd sub\r\nmake":          "make",
		"cd sub &&\n make":        "make",
		`cd "my dir" && make`:     "make",
		"cd a && cd b && go test": "go",
		"FOO=1 cd sub && make":    "make",
		"cd sub && FOO=1 env git": "git",
		"cd sub && (make)":        "make",
		"cd sub && { make; }":     "make",
		"cd sub && ! make":        "make",
		`cd "$(git rev-parse --show-toplevel)" && make`: "make",
		chain(maxCdSkips):                "make",
		"cd hushdir":                     "cd",
		"cd hushdir;":                    "cd",
		"cd hushdir\n":                   "cd",
		"cd hushdir && \n":               "cd",
		"cd hushdir extra && make":       "cd",
		"cd '' && make":                  "cd",
		"cd -P hushdir && make":          "cd",
		"cd hushdir || exit 1":           "cd",
		"cd hushdir | make":              "cd",
		"cd hushdir & make":              "cd",
		"cd hushdir ;; make":             "cd",
		"cd hushdir 2>/dev/null && make": "cd",
		"cd hushdir # && make":           "cd",
		"cd hushdir '&&' make":           "cd",
		`cd hushdir \&\& make`:           "cd",
		"cd $(mktemp -d) && make":        "cd",
		"/usr/bin/cd hushdir && make":    "cd",
		chain(maxCdSkips + 1):            "cd",
		"cd x && $TOKEN":                 "",
		"cd x && $(which go)":            "",
		`cd x && "$HOME/bin/$SECRET"`:    "",
		"cd x; env -u K git":             "",
		"cd x && env -u K git":           "",
		"cd 'unclosed && make":           "",
		"cd x &&& make":                  "",
		"cd x && ;":                      "",
	} {
		if got := shellProgram(command); got != want {
			t.Errorf("shellProgram(%q) = %q, want %q", command, got, want)
		}
	}
}
