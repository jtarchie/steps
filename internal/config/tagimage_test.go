package config

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// taggedPipeline is a job whose steps name their images every way a step can: inherited, own, pinned, an artifact, a load_var:, placed, a step's hook and the job's.
func taggedPipeline(t *testing.T) *Config {
	t.Helper()

	return loadOK(t, `
resources:
- name: toolchain
  type: registry-image
  source: {repository: example.com/toolchain}
tasks:
- name: inherited
  image: golang:1.23
  run: go version
jobs:
- name: build
  plan:
  - get: toolchain
  - task: inherited
  - task: own
    image: localhost:5000/tools/alpine:3
    run: "true"
  - task: pinned
    image: alpine:3@sha256:0000000000000000000000000000000000000000000000000000000000000000
    run: "true"
  - task: artifact
    image: toolchain
    run: "true"
  - load_var: version
    file: version.txt
  - task: captured
    image: "golang:((.:version))"
    run: "true"
  - task: placed
    image: busybox
    tags: [remote]
    run: "true"
  - task: hooked
    run: "true"
    on_success:
      task: hook
      image: golang:1.23
      run: "true"
  ensure:
    task: job-hook
    image: ubuntu:24.04
    run: "true"
`)
}

func TestATagAStepRunsBecomesAHiddenImageResourceItGets(t *testing.T) {
	t.Parallel()

	cfg := taggedPipeline(t)

	got := cfg.ImageUses("build")
	want := []ImageUse{
		{Resource: ImageResourceName("busybox"), Image: "busybox", Local: false},
		{Resource: ImageResourceName("golang:1.23"), Image: "golang:1.23", Local: true},
		{Resource: ImageResourceName("localhost:5000/tools/alpine:3"), Image: "localhost:5000/tools/alpine:3", Local: true},
		{Resource: ImageResourceName("ubuntu:24.04"), Image: "ubuntu:24.04", Local: true},
	}

	slices.SortFunc(want, func(a, b ImageUse) int { return strings.Compare(a.Resource, b.Resource) })

	if !slices.Equal(got, want) {
		t.Errorf("ImageUses = %+v, want %+v", got, want)
	}

	sources := map[string]map[string]any{}
	for _, resource := range cfg.ImageResources() {
		sources[resource.Name] = resource.Source
	}

	if source := sources[ImageResourceName("localhost:5000/tools/alpine:3")]; source["repository"] != "localhost:5000/tools/alpine" || source["tag"] != "3" {
		t.Errorf("the host:port image's source = %v, want its repository and its tag apart", source)
	}

	if source := sources[ImageResourceName("busybox")]; source["repository"] != "busybox" || source["tag"] != "" {
		t.Errorf("the untagged image's source = %v, want latest left to the check", source)
	}
}

func TestOnlyAPlanStepsOwnTagIsPointedAtItsHiddenResource(t *testing.T) {
	t.Parallel()

	cfg := taggedPipeline(t)
	golang := ImageResourceName("golang:1.23")

	plan := cfg.Jobs[0].Plan
	if plan[1].Image != golang || plan[8].Hooks.OnSuccess.Image != golang {
		t.Errorf("an inherited and a hook's tag = %q, %q; want both pointed at %q", plan[1].Image, plan[8].Hooks.OnSuccess.Image, golang)
	}

	for _, i := range []int{3, 4, 6} {
		if strings.HasPrefix(plan[i].Image, ImageResourcePrefix) {
			t.Errorf("step %s's image %q became a hidden resource; a pin, an artifact and a load_var: are not tags to check", plan[i].Task, plan[i].Image)
		}
	}

	if want := ImageResourceName("ubuntu:24.04"); cfg.Jobs[0].Hooks.Ensure.Image != want {
		t.Errorf("the job-level hook's image = %q, want it pointed at %q as a plan step's is (#404)", cfg.Jobs[0].Hooks.Ensure.Image, want)
	}
}

func TestAHiddenResourceIsFoundAndFiledButListedNowhere(t *testing.T) {
	t.Parallel()

	cfg := taggedPipeline(t)
	golang := ImageResourceName("golang:1.23")

	resource, err := cfg.FindResource(golang)
	if err != nil || resource.Type != RegistryImageType {
		t.Errorf("FindResource(hidden) = %+v, %v; want the registry-image resource", resource, err)
	}

	if slices.ContainsFunc(cfg.Resources, func(r Resource) bool { return strings.HasPrefix(r.Name, ImageResourcePrefix) }) {
		t.Errorf("a hidden resource is among the pipeline's resources, which every list, graph and poll reads")
	}

	hashes, err := cfg.ResourceConfigHashes()
	if err != nil || hashes[golang] == "" {
		t.Errorf("ResourceConfigHashes = %v, %v; want the hidden resource filed, or its history is retired", slices.Collect(maps.Keys(hashes)), err)
	}

	if cfg.WrittenImage(golang) != "golang:1.23" || cfg.WrittenImage("toolchain") != "toolchain" {
		t.Errorf("WrittenImage = %q, %q", cfg.WrittenImage(golang), cfg.WrittenImage("toolchain"))
	}
}

func TestAPipelineThatReplacesRegistryImageKeepsItsTags(t *testing.T) {
	t.Parallel()

	cfg := loadOK(t, `
resource_types:
- name: registry-image
  config:
    check: echo '[]'
jobs:
- name: build
  plan:
  - task: own
    image: alpine:3
    run: "true"
`)

	if image := cfg.Jobs[0].Plan[0].Image; image != "alpine:3" || len(cfg.ImageResources()) != 0 {
		t.Errorf("image = %q with %d hidden resources; want the tag kept, since registry-image is no longer the built-in", image, len(cfg.ImageResources()))
	}
}

func TestTheHiddenPrefixIsNoNameAPipelineMayWrite(t *testing.T) {
	t.Parallel()

	for name, yaml := range map[string]string{
		"resource": `
resources:
- name: steps.image.mine
  type: registry-image
  source: {repository: alpine}
jobs:
- name: build
  plan:
  - get: steps.image.mine
`,
		"get alias": `
resources:
- name: mine
  type: registry-image
  source: {repository: alpine}
jobs:
- name: build
  plan:
  - get: steps.image.mine
    resource: mine
`,
	} {
		_, err := parseSource([]byte(yaml), "test", "test", nil)
		if err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("%s: err = %v, want the prefix refused as reserved", name, err)
		}
	}
}

func TestImageResourceNamesStayApartAndArtifactSafe(t *testing.T) {
	t.Parallel()

	a, b := ImageResourceName("a/b:c"), ImageResourceName("a-b:c")
	if a == b {
		t.Errorf("two images share the hidden name %q", a)
	}

	for _, name := range []string{a, b, ImageResourceName("localhost:5000/x/y:1.2")} {
		err := ValidateArtifactName(name)
		if err != nil {
			t.Errorf("%q: %v; the get's directory is named after it", name, err)
		}
	}
}

// TestATypesTagIsCheckedByWhatUsesItAndKeepsItsResourcesHistory: a type's tag becomes a hidden resource its users check, and running the digest moves no resource's history, which belongs to the tag as written (#404).
func TestATypesTagIsCheckedByWhatUsesItAndKeepsItsResourcesHistory(t *testing.T) {
	t.Parallel()

	cfg := loadOK(t, `
resource_types:
- name: marked
  image: example.com/marked:1
  config: {check: "echo '[]'"}
- name: pinned
  image: example.com/pinned:1@sha256:0000000000000000000000000000000000000000000000000000000000000000
  config: {check: "echo '[]'"}
resources:
- {name: src, type: marked, source: {}}
- {name: fixed, type: pinned, source: {}}
- {name: unused, type: marked, source: {}}
jobs:
- name: build
  plan:
  - get: src
  - get: fixed
  - task: noop
    run: "true"
`)

	hidden := ImageResourceName("example.com/marked:1")
	want := []ImageUse{{Resource: hidden, Image: "example.com/marked:1", Local: true}}

	if got := cfg.ImageUses("build"); !slices.Equal(got, want) {
		t.Errorf("ImageUses(build) = %v, want only the tag its get's type runs: %v", got, want)
	}

	if got := cfg.TypeImageUses([]string{"fixed", "nope", ""}); len(got) != 0 {
		t.Errorf("TypeImageUses(a pinned type, no resource) = %v, want none to check", got)
	}

	before, err := cfg.ResourceConfigHashes()
	if err != nil {
		t.Fatal(err)
	}

	pinned := cfg.WithTypeImages(map[string]string{"example.com/marked:1": "example.com/marked@sha256:1111"})

	resourceType, err := pinned.FindResourceType("marked")
	if err != nil || resourceType.Image != "example.com/marked@sha256:1111" {
		t.Fatalf("the pinned type runs %v (%v), want the digest", resourceType, err)
	}

	if original, _ := cfg.FindResourceType("marked"); original.Image != "example.com/marked:1" {
		t.Errorf("pinning changed the loaded config's type to %q", original.Image)
	}

	after, err := pinned.ResourceConfigHashes()
	if err != nil || !maps.Equal(before, after) {
		t.Errorf("resource config hashes moved with the digest (%v): %v -> %v; want each history kept", err, before, after)
	}

	if cfg.WithTypeImages(map[string]string{"other:1": "other@sha256:2"}) != cfg {
		t.Error("a config no reference applies to was copied")
	}
}
