package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ text, want string }{
		"mit":      {"MIT License\n\nPermission is hereby granted, free of charge, to any person", "permissive"},
		"apache":   {"Apache License\nVersion 2.0, January 2004", "permissive"},
		"bsd":      {"Redistribution and use in source and binary forms, with or without", "permissive"},
		"isc":      {"Permission to use, copy, modify, and/or distribute this software", "permissive"},
		"gpl":      {"GNU GENERAL PUBLIC LICENSE Version 3", "copyleft"},
		"agpl":     {"GNU AFFERO GENERAL PUBLIC LICENSE", "copyleft"},
		"mpl":      {"Mozilla Public License Version 2.0", "copyleft"},
		"copyleft": {"Permission is hereby granted, free of charge ... GNU LESSER GENERAL", "copyleft"},
		"unknown":  {"Do whatever you want", "unrecognised"},
		"mit caps": {"MIT License\n\nPERMISSION is hereby granted, free of charge, to any person", "permissive"},
		"dual gpl": {"/* SPDX-License-Identifier: BSD-3-Clause OR GPL-2.0-only */\nRedistribution and use in source and binary forms", "copyleft"},
	} {
		if got := classify(tc.text); got != tc.want {
			t.Errorf("%s: classify = %s, want %s", name, got, tc.want)
		}
	}
}

// The release ships four binaries, and the host's dependency set is one of them: go-landlock and psx link only into linux, and listing the host alone is how they shipped absent from the notices.
func TestTheLinuxBuildsDependenciesAreListed(t *testing.T) {
	t.Parallel()

	targets, err := releaseTargets("../../" + goreleaserFile)
	if err != nil {
		t.Fatal(err)
	}

	if len(targets) != 4 || !slices.Contains(targets, target{"linux", "arm64"}) || !slices.Contains(targets, target{"darwin", "amd64"}) {
		t.Fatalf("release targets = %v, want linux and darwin on amd64 and arm64", targets)
	}

	for _, tc := range []struct {
		goos string
		psx  bool
	}{{"linux", true}, {"darwin", false}} {
		mods, err := modules(t.Context(), "../..", []target{{tc.goos, "amd64"}})
		if err != nil {
			t.Fatal(err)
		}

		listed := slices.ContainsFunc(mods, func(m module) bool { return m.path == "kernel.org/pub/linux/libs/security/libcap/psx" })
		if listed != tc.psx {
			t.Errorf("GOOS=%s lists psx = %t, want %t", tc.goos, listed, tc.psx)
		}
	}
}

func TestAConfigWithNoTargetsIsRefused(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "goreleaser.yml")

	err := os.WriteFile(path, []byte("version: 2\nbuilds:\n  - id: steps\n    env: [CGO_ENABLED=0]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = releaseTargets(path)
	if err == nil {
		t.Fatal("a goreleaser config naming no targets was accepted; the check would vouch for no binary")
	}
}

func TestRenderListsSharedTextOnce(t *testing.T) {
	t.Parallel()

	out := render(map[string][]module{
		"SAME TEXT": {{path: "a/x", version: "v1"}, {path: "b/y", version: "v2"}},
		"OTHER":     {{path: "c/z", version: "v3"}},
	})

	if strings.Count(out, "SAME TEXT") != 1 || !strings.Contains(out, "a/x v1\nb/y v2\n") || !strings.Contains(out, "c/z v3") {
		t.Errorf("shared text not grouped:\n%s", out)
	}
}

// TestPublicFilesAgreeWithTheLicense keeps the places that state the license from drifting back: a stale "MIT" or "open source" on the site was found by hand once.
func TestPublicFilesAgreeWithTheLicense(t *testing.T) {
	t.Parallel()

	read := func(p string) string {
		b, err := os.ReadFile("../../" + p) //nolint:gosec // fixed repo paths from this test
		if err != nil {
			t.Fatal(err)
		}

		return string(b)
	}

	lic := read("LICENSE")
	if !strings.HasPrefix(lic, "Required Notice:") || !strings.Contains(lic, "PolyForm Noncommercial License 1.0.0") {
		t.Error("LICENSE must open with a Required Notice line and be PolyForm Noncommercial 1.0.0")
	}

	if !strings.Contains(read("LICENSE-MIT"), "MIT License") {
		t.Error("LICENSE-MIT must keep the MIT text that covers everything published before the change")
	}

	stale := regexp.MustCompile(`(?i)open[- ]source|\bMIT\b`)
	for _, p := range []string{"site/index.html", "PRODUCT.md"} {
		if m := stale.FindString(read(p)); m != "" {
			t.Errorf("%s says %q, but steps is source-available under PolyForm Noncommercial", p, m)
		}
	}
}
