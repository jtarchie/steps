package cli

import (
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/config"
)

const copiedPipeline = `
resources:
- name: other
  type: git
  source: &shared
    uri: /origin
    branch: main
- name: repo
  type: git
  source: *shared
- name: tools
  type: git
  source: {uri: /tools}

jobs:
- name: prep
  plan:
  - get: tools
  - get: repo
- name: build
  plan:
  - in_parallel:
    - get: tools
      passed: [prep]
    - get: repo
- name: deploy
  plan:
  - get: repo
    passed: [build]
`

func TestEditOneOffSourceReplacesFieldsDropsJobsAndPinsWhatTheyPassed(t *testing.T) {
	t.Parallel()

	edited, err := editOneOffSource(copiedPipeline, oneOffEdit{
		jobs:     []string{"build"},
		sources:  map[string]map[string]string{"repo": {"branch": "cool", "uri": "/mine"}},
		versions: map[string]map[string]map[string]any{"build": {"tools": {"ref": "abc", "n": 2}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Parse([]byte(edited), "copy", config.Bundle(nil))
	if err != nil {
		t.Fatalf("the copy does not load: %v\n%s", err, edited)
	}

	if len(cfg.Jobs) != 1 || cfg.Jobs[0].Name != "build" {
		t.Errorf("the copy's jobs are %v, want build alone", cfg.Jobs)
	}

	if constraints := cfg.Jobs[0].PassedConstraints(); len(constraints) != 0 {
		t.Errorf("build still waits on %v in the copy, where nothing it names runs", constraints)
	}

	assertSources(t, cfg)

	for _, want := range []string{"ref: abc", `n: "2"`} {
		if !strings.Contains(edited, want) {
			t.Errorf("the copy lacks %q:\n%s", want, edited)
		}
	}
}

func TestEditOneOffSourceKeepsANamedUpstream(t *testing.T) {
	t.Parallel()

	edited, err := editOneOffSource(copiedPipeline, oneOffEdit{jobs: []string{"build", "deploy"}, versions: map[string]map[string]map[string]any{"build": {"tools": {"ref": "abc"}}}})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(edited, "passed: [build]") {
		t.Errorf("deploy's passed: on build, a named job, was dropped:\n%s", edited)
	}
}

func TestEditOneOffSourceRefusesAnUnknownResource(t *testing.T) {
	t.Parallel()

	_, err := editOneOffSource(copiedPipeline, oneOffEdit{jobs: []string{"build"}, sources: map[string]map[string]string{"nope": {"branch": "x"}}})
	if err == nil || !strings.Contains(err.Error(), `no resource named "nope"`) {
		t.Errorf("an override of a resource the pipeline lacks = %v, want refused naming it", err)
	}
}

func assertSources(t *testing.T, cfg *config.Config) {
	t.Helper()

	repo, _ := cfg.FindResource("repo")
	other, _ := cfg.FindResource("other")

	if repo.Source["branch"] != "cool" || repo.Source["uri"] != "/mine" {
		t.Errorf("repo's source is %v, want branch and uri replaced", repo.Source)
	}

	if other.Source["branch"] != "main" || other.Source["uri"] != "/origin" {
		t.Errorf("the override reached through the anchor into other, which shares it: %v", other.Source)
	}
}
