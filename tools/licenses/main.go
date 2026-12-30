// Command licenses holds the shipped binary's dependencies to permissive licenses and keeps THIRD_PARTY_NOTICES.txt, which the release archives carry, in step with them. Run from the repo root: no flag checks, -w rewrites the file.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v4"
)

const (
	noticesFile    = "THIRD_PARTY_NOTICES.txt"
	goreleaserFile = ".goreleaser.yml"
)

type module struct{ path, version, dir, note string }

// target is one binary the release ships: its dependency set differs by platform (go-landlock and psx link only into linux), so the host's alone is not what ships.
type target struct{ goos, goarch string }

// dualLicensed are modules offered under a choice of licenses, one of them outside the allowlist, with the one steps elects. The SPDX expression must appear verbatim in the module's license, so a relicense refuses instead of riding the election.
var dualLicensed = map[string]struct{ spdx, elected, reason string }{ //nolint:gochecknoglobals // a fixed table
	"kernel.org/pub/linux/libs/security/libcap/psx": {
		spdx:    "BSD-3-Clause OR GPL-2.0-only",
		elected: "BSD-3-Clause",
		reason:  "go-landlock's thread-wide syscalls (the linux sandbox) link it; the license is BSD-3-Clause OR GPL-2.0-only, and steps takes it under BSD-3-Clause, which the allowlist admits",
	},
}

func main() {
	write := len(os.Args) == 2 && os.Args[1] == "-w"
	if len(os.Args) > 2 || len(os.Args) == 2 && !write {
		fmt.Fprintln(os.Stderr, "usage: licenses [-w]")
		os.Exit(2)
	}

	err := run(context.Background(), write)
	if err != nil {
		fmt.Fprintf(os.Stderr, "licenses: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, write bool) error {
	targets, err := releaseTargets(goreleaserFile)
	if err != nil {
		return err
	}

	mods, err := modules(ctx, ".", targets)
	if err != nil {
		return err
	}

	var bad []string

	byText := map[string][]module{}

	for _, m := range mods {
		text, refusal := admit(&m)
		if refusal != "" {
			bad = append(bad, fmt.Sprintf("%s %s: %s", m.path, m.version, refusal))

			continue
		}

		byText[text] = append(byText[text], m)
	}

	if len(bad) > 0 {
		return fmt.Errorf("dependencies outside the permissive allowlist (MIT, Apache-2.0, BSD, ISC):\n  %s", strings.Join(bad, "\n  "))
	}

	want := render(byText)
	if write {
		err := os.WriteFile(noticesFile, []byte(want), 0o644) //nolint:gosec // the notices file ships in public release archives, 0600 would be wrong
		if err != nil {
			return fmt.Errorf("write %s: %w", noticesFile, err)
		}

		return nil
	}

	got, err := os.ReadFile(noticesFile)
	if err != nil || string(got) != want {
		return errors.New(noticesFile + " is stale: run `go run ./tools/licenses -w` and commit it")
	}

	return nil
}

// admit is m's license text, or why it is refused; a dual-licensed module's election is noted on m for the notices.
func admit(m *module) (string, string) {
	text, err := licenseText(m.dir)
	if err != nil {
		return "", err.Error()
	}

	if dual, ok := dualLicensed[m.path]; ok {
		if !strings.Contains(text, "SPDX-License-Identifier: "+dual.spdx) {
			return "", fmt.Sprintf("elected %s from %q, which its license no longer states; look again", dual.elected, dual.spdx)
		}

		m.note = fmt.Sprintf("(used under %s, of %s)", dual.elected, dual.spdx)

		return text, ""
	}

	if kind := classify(text); kind != "permissive" {
		return "", kind + " license"
	}

	return text, ""
}

// releaseTargets is every goos x goarch goreleaser builds. A config it cannot read is an error rather than "the host only", which is how two linux-only dependencies shipped unlisted.
func releaseTargets(path string) ([]target, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the repo's own goreleaser config
	if err != nil {
		return nil, fmt.Errorf("reading the release targets: %w", err)
	}

	var config struct {
		Builds []struct {
			Env    []string `yaml:"env"`
			Goos   []string `yaml:"goos"`
			Goarch []string `yaml:"goarch"`
		} `yaml:"builds"`
	}

	err = yaml.Unmarshal(raw, &config)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}

	var targets []target

	for _, build := range config.Builds {
		// ponytail: the dependency set is listed with CGO_ENABLED=0, which every build sets today; a cgo build would need its env passed through.
		if !contains(build.Env, "CGO_ENABLED=0") {
			return nil, fmt.Errorf("%s has a build without CGO_ENABLED=0, whose dependency set this tool does not list", path)
		}

		for _, goos := range build.Goos {
			for _, goarch := range build.Goarch {
				targets = append(targets, target{goos, goarch})
			}
		}
	}

	if len(targets) == 0 {
		return nil, fmt.Errorf("%s names no goos x goarch, so no shipped binary's dependencies would be checked", path)
	}

	return targets, nil
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}

	return false
}

// modules lists the non-main modules the root package's binary links on any of targets, the union of what the release ships.
func modules(ctx context.Context, root string, targets []target) ([]module, error) {
	seen := map[string]bool{}

	var mods []module

	for _, tgt := range targets {
		cmd := exec.CommandContext(ctx, "go", "list", "-deps", "-f", `{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}`, ".")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOOS="+tgt.goos, "GOARCH="+tgt.goarch, "CGO_ENABLED=0")
		cmd.Stderr = os.Stderr // go list says why there; its error is only an exit status

		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("go list for %s/%s: %w", tgt.goos, tgt.goarch, err)
		}

		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) != 3 || seen[f[0]] {
				continue
			}

			seen[f[0]] = true
			mods = append(mods, module{path: f[0], version: f[1], dir: f[2]})
		}
	}

	sort.Slice(mods, func(i, j int) bool { return mods[i].path < mods[j].path })

	return mods, nil
}

func licenseText(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("read module dir: %w", err)
	}

	for _, e := range entries {
		n := strings.ToLower(e.Name())
		if e.IsDir() || !strings.HasPrefix(n, "license") && !strings.HasPrefix(n, "licence") && !strings.HasPrefix(n, "copying") {
			continue
		}

		b, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // dir comes from go list's module cache path
		if err != nil {
			return "", fmt.Errorf("read license: %w", err)
		}

		return strings.TrimSpace(string(b)), nil
	}

	return "", errors.New("no license file")
}

var spdxCopyleft = regexp.MustCompile(`spdx-license-identifier:.*\b(a|l)?gpl-|spdx-license-identifier:.*\bmpl-`)

// classify is a keyword scan of the license head, case folded (go-landlock's MIT says "PERMISSION is hereby granted"), not an SPDX detector beyond refusing an SPDX line that names a copyleft license: copyleft names win over permissive ones, and anything unrecognised is refused so a person looks.
func classify(text string) string {
	head := strings.ToLower(text)
	if len(head) > 3000 {
		head = head[:3000]
	}

	if spdxCopyleft.MatchString(head) {
		return "copyleft"
	}

	for _, copyleft := range []string{"gnu affero", "gnu lesser", "gnu general public", "mozilla public license"} {
		if strings.Contains(head, copyleft) {
			return "copyleft"
		}
	}

	for _, permissive := range []string{
		"apache license",
		"permission is hereby granted, free of charge",
		"redistribution and use in source and binary forms",
		"permission to use, copy, modify, and/or distribute",
	} {
		if strings.Contains(head, permissive) {
			return "permissive"
		}
	}

	return "unrecognised"
}

// render groups modules that share identical license text so the Apache text, which most carry verbatim, appears once.
func render(byText map[string][]module) string {
	type group struct {
		text string
		mods []module
	}

	groups := make([]group, 0, len(byText))
	for text, mods := range byText {
		groups = append(groups, group{text, mods})
	}

	sort.Slice(groups, func(i, j int) bool { return groups[i].mods[0].path < groups[j].mods[0].path })

	var b strings.Builder

	b.WriteString("This product includes third-party software. Each license below applies to the modules listed above it.\n")

	for _, g := range groups {
		b.WriteString("\n" + strings.Repeat("=", 80) + "\n")

		for _, m := range g.mods {
			b.WriteString(strings.TrimSpace(m.path+" "+m.version+" "+m.note) + "\n")
		}

		b.WriteString(strings.Repeat("-", 80) + "\n" + g.text + "\n")
	}

	for _, p := range ported {
		b.WriteString("\n" + strings.Repeat("=", 80) + "\n" + p.source + "\n" + strings.Repeat("-", 80) + "\nMIT License\n\nCopyright (c) " + p.holders + "\n\n" + mitBody + "\n")
	}

	return b.String()
}

// ported lists MIT sources ported into this repo rather than imported, which go.mod cannot see; keep in step with the "(MIT," credits in internal/venue/ssmdial/protocol.go and internal/resource/semisemantic.go.
var ported = []struct{ source, holders string }{
	{"github.com/alexbacchin/ssm-session-client (ported into internal/venue/ssmdial)", "2020 Mike Morris, 2026 Alex Bacchin"},
	{"github.com/cppforlife/go-semi-semantic (ported into internal/resource)", "2016 Dmitriy Kalinin"},
}

const mitBody = `Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.`
