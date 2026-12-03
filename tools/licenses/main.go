// Command licenses holds the shipped binary's dependencies to permissive licenses and keeps THIRD_PARTY_NOTICES.txt, which the release archives carry, in step with them. Run from the repo root: no flag checks, -w rewrites the file.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const noticesFile = "THIRD_PARTY_NOTICES.txt"

type module struct{ path, version, dir string }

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
	mods, err := modules(ctx)
	if err != nil {
		return err
	}

	var bad []string

	byText := map[string][]module{}

	for _, m := range mods {
		text, err := licenseText(m.dir)
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s %s: %v", m.path, m.version, err))

			continue
		}

		if kind := classify(text); kind != "permissive" {
			bad = append(bad, fmt.Sprintf("%s %s: %s license", m.path, m.version, kind))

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

// modules lists the non-main modules the root package's binary links, the same set `go build` ships.
func modules(ctx context.Context) ([]module, error) {
	out, err := exec.CommandContext(ctx, "go", "list", "-deps", "-f", `{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}`, ".").Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}

	seen := map[string]bool{}

	var mods []module

	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || seen[f[0]] {
			continue
		}

		seen[f[0]] = true
		mods = append(mods, module{f[0], f[1], f[2]})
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

// classify is a keyword scan of the license head, not an SPDX detector: copyleft names win over permissive ones, and anything unrecognised is refused so a person looks.
func classify(text string) string {
	head := text
	if len(head) > 3000 {
		head = head[:3000]
	}

	for _, copyleft := range []string{"GNU AFFERO", "GNU LESSER", "GNU GENERAL PUBLIC", "Mozilla Public License"} {
		if strings.Contains(head, copyleft) {
			return "copyleft"
		}
	}

	for _, permissive := range []string{
		"Apache License",
		"Permission is hereby granted, free of charge",
		"Redistribution and use in source and binary forms",
		"Permission to use, copy, modify, and/or distribute",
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
			b.WriteString(m.path + " " + m.version + "\n")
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
