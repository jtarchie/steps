package config

import (
	"slices"
	"testing"
)

const buildGetResources = `
resource_types:
- name: t
  config:
    check: echo '[{"ref":"1"}]'
    in: "true"
    out: echo '{"ref":"2"}'
resources:
- {name: a, type: t, source: {}}
- {name: b, type: t, source: {}}
- {name: c, type: t, source: {}}
`

func TestBuildGetsReachIntoInParallelAndNowhereElse(t *testing.T) {
	t.Parallel()

	cfg, err := LoadConfig(writeConfig(t, buildGetResources+`
jobs:
- name: j
  plan:
  - get: a
  - in_parallel:
    - get: b
    - in_parallel:
        steps:
        - get: c
    - task: t
      run: "true"
  - put: a
  - in_parallel:
    - get: again
      resource: a
`))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	job := cfg.Jobs[0]

	gets := job.BuildGets()
	names := make([]string, 0, len(gets))

	for _, get := range gets {
		names = append(names, get.Get)
	}

	if want := []string{"a", "b", "c", "again"}; !slices.Equal(names, want) {
		t.Errorf("BuildGets = %v, want %v", names, want)
	}

	if _, bound := job.PutBindings()["again"]; !bound {
		t.Errorf("the get after the put, inside a block, is not bound to it: %v", job.PutBindings())
	}

	if job.Plan[0].HoldsBuildGet() || !job.Plan[1].HoldsBuildGet() || job.Plan[2].HoldsBuildGet() {
		t.Errorf("HoldsBuildGet is true for exactly the blocks with a get in them")
	}
}

func TestAGetTheBuildCannotFetchIsRefused(t *testing.T) {
	t.Parallel()

	for name, plan := range map[string]string{
		"a race": `
  - race:
      steps:
      - get: a
      - get: b`,
		"a do": `
  - do:
    - in_parallel:
      - get: a`,
		"a try": `
  - try:
      in_parallel:
      - get: a`,
	} {
		t.Run("inside "+name, func(t *testing.T) {
			t.Parallel()

			wantLoadError(t, writeConfig(t, buildGetResources+"\njobs:\n- name: j\n  plan:"+plan+"\n"), "where the build cannot fetch it")
		})
	}
}
