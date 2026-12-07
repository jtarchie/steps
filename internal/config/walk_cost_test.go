package config

import (
	"strconv"
	"testing"
)

// Run-time code walks a job per resource, per step and per poll, never reading the label a validator would: the label must stay one small string a plan step, not two Sprintf calls.
func TestWalkingAJobAllocatesOncePerPlanStep(t *testing.T) {
	job := Job{Name: "build"}
	for range 100 {
		job.Plan = append(job.Plan, Step{Task: "t", Line: 12})
	}

	allocs := testing.AllocsPerRun(20, func() {
		_ = job.GetsResource("repo")
	})
	if allocs > 110 {
		t.Fatalf("walking a 100-step job allocated %v times, want about one a step", allocs)
	}
}

// A task is no put, so the s3 rule has no resource to look up: looking up "" built a "did you mean" over every resource name for an error nobody read, once per task, which was a quarter of validating five thousand resources.
func TestTheS3RuleLooksUpNoResourceForATask(t *testing.T) {
	cfg := &Config{}
	for i := range 500 {
		cfg.Resources = append(cfg.Resources, Resource{Name: "r" + strconv.Itoa(i), Type: "git"})
	}

	step := &Step{Task: "t", Run: "true"}

	allocs := testing.AllocsPerRun(20, func() {
		err := cfg.checkS3Step("job step 0", step)
		if err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("the s3 rule allocated %v times for a task, want 0", allocs)
	}
}
