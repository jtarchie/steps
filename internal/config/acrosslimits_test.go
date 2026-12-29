package config

import (
	"slices"
	"strings"
	"testing"
)

func acrossLimitsConfig(axisLimit, stepLimit string) string {
	return `
jobs:
- name: j
  plan:
  - task: t
    across:
    - var: a
      values: [x, y, z]` + axisLimit + `
    - var: b
      values: [p, q]` + stepLimit + `
    run: "true"
`
}

// TestAcrossPerVariableLimits: the axes multiply, an axis with none runs one value at a time once another is limited, and the step's own limit caps the product.
func TestAcrossPerVariableLimits(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		axis, step string
		limits     []int
		inFlight   int
	}{
		"neither":             {"", "", nil, 1},
		"only the step's":     {"", "\n    max_in_flight: 4", nil, 4},
		"a number":            {"\n      max_in_flight: 2", "", []int{2, 1}, 2},
		"all":                 {"\n      max_in_flight: all", "", []int{0, 1}, 3},
		"more than there are": {"\n      max_in_flight: 9", "", []int{9, 1}, 3},
		"both axes":           {"\n      max_in_flight: all", "\n      max_in_flight: 2", []int{0, 2}, 6},
		"and a cap":           {"\n      max_in_flight: all", "\n      max_in_flight: all\n    max_in_flight: 5", []int{0, 0}, 5},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg, err := LoadConfig(writeConfig(t, acrossLimitsConfig(tc.axis, tc.step)))
			if err != nil {
				t.Fatal(err)
			}

			step := cfg.Jobs[0].Plan[0]
			if got := step.AcrossLimits(); !slices.Equal(got, tc.limits) {
				t.Errorf("limits = %v, want %v", got, tc.limits)
			}

			if got := step.CellsInFlight(AcrossWidths(step, nil)); got != tc.inFlight {
				t.Errorf("in flight = %d, want %d", got, tc.inFlight)
			}
		})
	}
}

func TestAcrossPerVariableLimitRefused(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"0", "-1", "some", "1.5", "[2]"} {
		_, err := LoadConfig(writeConfig(t, acrossLimitsConfig("\n      max_in_flight: "+value, "")))
		if err == nil || !strings.Contains(err.Error(), "it must be all, or how many") {
			t.Errorf("max_in_flight: %s = %v, want a load error", value, err)
		}
	}
}

// TestReservePerCellCountsAxisLimits: a reservation decides something as soon as an axis lets two cells overlap, even one whose width is not known until the run.
func TestReservePerCellCountsAxisLimits(t *testing.T) {
	t.Parallel()

	step := Step{Across: []AcrossVar{{Var: "a", FromFile: "f/i.json", MaxInFlight: InFlightAll}}}
	if got := step.CellsInFlight(widestAcross(step)); got <= 1 {
		t.Errorf("a from_file: axis under all counts as %d in flight", got)
	}
}
