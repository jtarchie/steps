package pipeline

import (
	"context"
	"testing"

	"github.com/jtarchie/steps/internal/config"
)

// A built-in git resource with no image: is placed on a docker+ worker in DefaultGitImage, and still refused where a declared type of its own brings no image.
func TestPlacedBuiltinGitFitsADockerWorker(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, types string
		refused     bool
	}{
		{"built-in git", "", false},
		{"a declared type with no image", "resource_types:\n  - {name: git, config: {check: echo, in: echo, out: echo}}\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, job, st, provider := fixtureFrom(t, tc.types+`
resources:
  - {name: repo, type: git, tags: [box], source: {uri: "https://example.invalid/acme/app.git"}}
jobs:
  - name: build
    plan:
      - get: repo
`)

			defer func() { _ = st.Close() }()
			defer func() { _ = provider.Close() }()

			ctx, err := WithWorkers(context.Background(), map[string]string{"box": "docker+ssh://nobody@127.0.0.1:1"})
			if err != nil {
				t.Fatalf("WithWorkers: %v", err)
			}

			err = ValidateWorkerPlacement(ctx, cfg, job)
			if (err != nil) != tc.refused {
				t.Fatalf("ValidateWorkerPlacement = %v, refused want %v", err, tc.refused)
			}
		})
	}
}

// A put's when: guard runs in the put's image, so a built-in git put's guard carries DefaultGitImage too: without it a docker+ worker refused the guard while the put itself was placed.
func TestPutGuardCarriesTheBuiltinGitImage(t *testing.T) {
	t.Parallel()

	cfg, _, st, provider := fixtureFrom(t, `
resources:
  - {name: repo, type: git, source: {uri: "https://example.invalid/acme/app.git", branch: main}}
jobs:
  - name: build
    plan:
      - get: repo
      - put: repo
        inputs: [repo]
        params: {repository: repo}
        when: test -s repo/changed
`)

	defer func() { _ = st.Close() }()
	defer func() { _ = provider.Close() }()

	var put config.Step

	for _, s := range cfg.Jobs[0].Plan {
		if s.PutResourceName() == "repo" {
			put = s
		}
	}

	spec, _, err := putGuardRuntime(cfg, put)
	if err != nil {
		t.Fatalf("putGuardRuntime: %v", err)
	}

	if spec.Image != "" || spec.ContainerImage != config.DefaultGitImage {
		t.Fatalf("guard spec Image=%q ContainerImage=%q, want empty and %q", spec.Image, spec.ContainerImage, config.DefaultGitImage)
	}
}
