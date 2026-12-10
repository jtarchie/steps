package depguardcover_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

type rule struct {
	Files []string `yaml:"files"`
	Allow []string `yaml:"allow"`
}

func TestEveryPackageHasADepguardRule(t *testing.T) {
	t.Parallel()

	rules := depguardRules(t)

	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	packages := packageFiles(t, root)
	if len(packages) < 10 {
		t.Fatalf("found %d packages under %s; the walk has stopped working, and none would pass for all covered", len(packages), root)
	}

	for _, want := range []string{".", "docs", "e2e", "internal/cli"} {
		if _, ok := packages[filepath.Join(root, want)]; !ok {
			t.Fatalf("the walk of %s did not reach %s; it has stopped seeing the repo, and a package it misses passes unchecked", root, want)
		}
	}

	for dir, file := range packages {
		if !allowListed(rules, file) {
			t.Errorf("%s matches no depguard rule with an allow: list, so it may import anything; add one to .golangci.yml", dir)
		}
	}
}

// depguard reads an allow entry as a string PREFIX unless it ends in $, so an unanchored internal/mcp also admits internal/mcpread and internal/web admits internal/webhook.
func TestEveryAllowedSiblingPackageIsAnchored(t *testing.T) {
	t.Parallel()

	rules := depguardRules(t)
	checked := 0

	for name, r := range rules {
		for _, entry := range r.Allow {
			if !strings.HasPrefix(entry, "github.com/jtarchie/steps/") {
				continue
			}

			checked++

			if !strings.HasSuffix(entry, "$") {
				t.Errorf("rule %s allows %q, which depguard reads as a prefix admitting every package whose path starts with it; anchor it with $ and list a subpackage that is actually needed on its own line", name, entry)
			}
		}
	}

	if checked < 50 {
		t.Fatalf("checked %d allow entries naming this module; the config read has stopped working", checked)
	}
}

func depguardRules(t *testing.T) map[string]rule {
	t.Helper()

	raw, err := os.ReadFile("../../.golangci.yml")
	if err != nil {
		t.Fatal(err)
	}

	var config struct {
		Linters struct {
			Settings struct {
				Depguard struct {
					Rules map[string]rule `yaml:"rules"`
				} `yaml:"depguard"`
			} `yaml:"settings"`
		} `yaml:"linters"`
	}

	err = yaml.Unmarshal(raw, &config)
	if err != nil {
		t.Fatal(err)
	}

	rules := config.Linters.Settings.Depguard.Rules
	if len(rules) < 10 {
		t.Fatalf("read %d depguard rules; the config walk has stopped working, and no rules would pass for every package covered", len(rules))
	}

	return rules
}

// packageFiles is one .go file per package directory, a non-test one when there is any, since that is what an allow-list governs.
func packageFiles(t *testing.T, root string) map[string]string {
	t.Helper()

	out := map[string]string{}

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.IsDir() {
			return dirVerdict(root, path, entry.Name())
		}

		if filepath.Ext(path) != ".go" {
			return nil
		}

		dir := filepath.Dir(path)
		if existing, ok := out[dir]; !ok || (strings.HasSuffix(existing, "_test.go") && !strings.HasSuffix(path, "_test.go")) {
			out[dir] = path
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return out
}

// exempt are the directories, relative to the repo root, no allow-list governs on purpose: tools/ holds build-time checkers that ship nothing, so their imports cannot reach a user.
var exempt = map[string]bool{"tools": true}

// dirVerdict skips what the go tool itself ignores (testdata, and names starting with . or _, which also keeps .claude/worktrees out) and the exempt list.
func dirVerdict(root, path, name string) error {
	if path == root {
		return nil
	}

	if name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return filepath.SkipDir
	}

	rel, err := filepath.Rel(root, path)
	if err == nil && exempt[filepath.ToSlash(rel)] {
		return filepath.SkipDir
	}

	return nil
}

// allowListed reports whether some rule with an allow: list applies to file, by depguard's reading of files: — any positive pattern matches and no negated one does.
func allowListed(rules map[string]rule, file string) bool {
	for _, r := range rules {
		if len(r.Allow) == 0 {
			continue
		}

		matched, excluded := false, false

		for _, pattern := range r.Files {
			negated := strings.HasPrefix(pattern, "!")
			if globMatches(strings.TrimPrefix(pattern, "!"), file) {
				if negated {
					excluded = true
				} else {
					matched = true
				}
			}
		}

		if matched && !excluded {
			return true
		}
	}

	return false
}

func globMatches(pattern, file string) bool {
	switch pattern {
	case "$all":
		return true
	case "$test":
		return strings.HasSuffix(file, "_test.go")
	}

	expr := regexp.QuoteMeta(pattern)
	expr = strings.ReplaceAll(expr, `\*\*`, "\x00")
	expr = strings.ReplaceAll(expr, `\*`, "[^/]*")
	expr = strings.ReplaceAll(expr, "\x00", ".*")

	return regexp.MustCompile("^" + expr + "$").MatchString(filepath.ToSlash(file))
}
