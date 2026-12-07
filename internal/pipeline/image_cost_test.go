package pipeline

import (
	"context"
	"testing"

	"github.com/jtarchie/steps/internal/config"
)

// Every non-get step of a build lands in resolveStepImage, and collecting the job's artifact names walks the whole job: a step that names no image must not pay for it, or a job's cost grows with the square of its steps.
func TestAStepWithNoImageDoesNotWalkItsJob(t *testing.T) {
	job := config.Job{Name: "big"}
	for range 200 {
		job.Plan = append(job.Plan, config.Step{Task: "t", Run: "true"})
	}

	cfg := &config.Config{Jobs: []config.Job{job}}
	ctx := context.Background()

	allocs := testing.AllocsPerRun(20, func() {
		_, _, err := resolveStepImage(ctx, cfg, "big", job.Plan[0])
		if err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 5 {
		t.Fatalf("resolving the image of a step that names none allocated %v times in a 200-step job, want none of the job's walk", allocs)
	}
}
