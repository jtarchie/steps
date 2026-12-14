package config

import (
	"strconv"
	"testing"
)

// pids: alone is a limit block that does something — raising or removing the default cap — so it loads.
func TestPidsAloneIsALimit(t *testing.T) {
	t.Parallel()

	for _, pids := range []int64{-1, 8192} {
		cfg := loadOK(t, `
tasks:
  - name: work
    image: alpine:3
    container_limits: {pids: `+strconv.FormatInt(pids, 10)+`}
    run: "true"
jobs:
  - name: build
    plan:
      - task: work
`)

		if got := cfg.Tasks[0].Limits.PidsLimit(); got != pids {
			t.Errorf("PidsLimit = %d, want %d", got, pids)
		}
	}
}
