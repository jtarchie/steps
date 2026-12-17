package agent

import "testing"

// TestShellProgramIsTheFirstProgramAndNothingElse: the span attribute must never carry an assignment's value, an argument or an expansion, so anything ambiguous answers "".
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
		"cd sub && go test":                  "cd",
		"(cd sub; make)":                     "cd",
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
