package e2e

// End-to-end coverage for max_in_flight: on one across: variable (#350), as Concourse has it.

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every Go version at once, one OS at a time. Each cell waits until all three of its OS's have started, so a limit that ran fewer fails the run; the log's order is what says no second OS began before the first was done.
func TestAcrossLimitsOneVariable(t *testing.T) {
	t.Parallel()

	for name, versions := range map[string]string{
		"values":    "values: ['1', '2', '3']",
		"from_file": "from_file: matrix/go.json",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			log := filepath.Join(dir, "order.log")

			mustRun(t, writePipeline(t, dir, fmt.Sprintf(`
jobs:
- name: fan
  plan:
  - task: list
    outputs: [matrix]
    run: echo '["1", "2", "3"]' > matrix/go.json
  - across:
    - var: os
      values: [linux, mac]
    - var: go
      %[2]s
      max_in_flight: all
    task: build
    inputs: [matrix]
    run: |
      echo "start {{ .vars.os }}" >> %[1]s
      for _ in $(seq 1 300); do
        if [ "$(grep -c "start {{ .vars.os }}" %[1]s)" -ge 3 ]; then
          sleep 0.2
          echo "end {{ .vars.os }}" >> %[1]s
          exit 0
        fi
        sleep 0.1
      done
      exit 1
`, log, versions)))

			got := strings.Split(strings.TrimSpace(readFileString(t, log)), "\n")
			want := slices.Concat(
				slices.Repeat([]string{"start linux"}, 3), slices.Repeat([]string{"end linux"}, 3),
				slices.Repeat([]string{"start mac"}, 3), slices.Repeat([]string{"end mac"}, 3),
			)

			if !slices.Equal(got, want) {
				t.Errorf("order = %v, want all of linux and then all of mac", got)
			}
		})
	}
}
