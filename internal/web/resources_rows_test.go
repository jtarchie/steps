package web

import (
	"fmt"
	"slices"
	"testing"

	"github.com/jtarchie/steps/internal/config"
)

func manyResources(n int) *config.Config {
	cfg := &config.Config{}

	for i := range n {
		name := fmt.Sprintf("r%d", i)
		cfg.Resources = append(cfg.Resources, config.Resource{Name: name, Type: "git"})
		cfg.Jobs = append(cfg.Jobs, config.Job{Name: fmt.Sprintf("j%d", i), Plan: []config.Step{{Get: name}, {Put: "r0"}}})
	}

	return cfg
}

func TestResourceRowsNameTheJobsUsingEachResourceInJobOrder(t *testing.T) {
	t.Parallel()

	rows := resourceRows(manyResources(3), nil, nil)

	if got, want := rows[0].UsedBy, []string{"j0", "j1", "j2"}; !slices.Equal(got, want) {
		t.Errorf("r0 used by %v, want %v", got, want)
	}

	if got, want := rows[2].UsedBy, []string{"j2"}; !slices.Equal(got, want) {
		t.Errorf("r2 used by %v, want %v", got, want)
	}
}

// The page polls itself, and walking every job once per resource made it 2s at a thousand resources: the cost must grow with the pipeline, not with its square.
func TestResourceRowsWalkEachJobOnce(t *testing.T) {
	const n = 200

	cfg := manyResources(n)

	allocs := testing.AllocsPerRun(3, func() {
		_ = resourceRows(cfg, nil, nil)
	})
	if allocs > 40*n {
		t.Fatalf("resourceRows allocated %v times for %d resources and jobs, want it linear (under %d)", allocs, n, 40*n)
	}
}
