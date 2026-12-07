package pipeline

import (
	"context"
	"slices"
	"testing"
)

// TestSiblingGetsInOneBlockRecordTheBuildsInputsAndGoGreen is the race detector's view of gets fetched side by side (./e2e runs without it): every one is recorded as an input of the run, and as passed once the build is green.
func TestSiblingGetsInOneBlockRecordTheBuildsInputsAndGoGreen(t *testing.T) {
	t.Parallel()

	cfg, job, st, provider := fixtureFrom(t, `
resource_types:
- name: listing
  config:
    check: printf '[{"n":"v1"}]'
    in: echo {{ .version.n | shellquote }} > n.txt
resources:
- {name: a, type: listing, source: {}}
- {name: b, type: listing, source: {}}
- {name: c, type: listing, source: {}}
- {name: d, type: listing, source: {}}
jobs:
- name: build
  plan:
  - in_parallel:
    - get: a
      version: every
    - get: b
    - in_parallel:
      - get: c
      - get: d
  - task: read
    inputs: [a, b, c, d]
    run: cat a/n.txt b/n.txt c/n.txt d/n.txt
`)

	defer func() { _ = st.Close() }()
	defer func() { _ = provider.Close() }()

	runID := NewRunID()

	err := RunJob(context.Background(), cfg, job, st, Run{ID: runID, Provider: provider})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	inputs, err := st.RunInputs(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(inputs))
	for _, input := range inputs {
		names = append(names, input.Input)
	}

	slices.Sort(names)

	if want := []string{"a", "b", "c", "d"}; !slices.Equal(names, want) {
		t.Errorf("the run recorded inputs %v, want %v", names, want)
	}

	for _, resource := range []string{"a", "b", "c", "d"} {
		green, err := st.GreenVersions(context.Background(), resource, []string{"build"})
		if err != nil {
			t.Fatal(err)
		}

		if len(green) != 1 {
			t.Errorf("resource %s has %d version(s) green in build, want 1", resource, len(green))
		}
	}
}
