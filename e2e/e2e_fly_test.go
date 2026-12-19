package e2e

// A pipeline on a real Fly Machine, through the real CLI: opt-in, with STEPS_TEST_FLY_ORG naming the organization and an organization token exported as FLY_API_TOKEN; it creates one app, Machine and volume and deletes them.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRealFlyPipelineStepRunsOnALaunchedMachine(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	org := os.Getenv("STEPS_TEST_FLY_ORG")
	if org == "" || os.Getenv("FLY_API_TOKEN") == "" {
		t.Skip("no Fly fixture — export STEPS_TEST_FLY_ORG and an organization token as FLY_API_TOKEN")
	}

	dir := t.TempDir()
	path := writePipeline(t, dir, `
jobs:
- name: build
  plan:
  - task: prepare
    outputs: [data]
    run: echo seed > data/seed.txt
  - task: remote
    tags: [fly]
    image: public.ecr.aws/docker/library/alpine:3
    inputs: [data]
    outputs: [model]
    run: |
      cat data/seed.txt > model/report.txt
      uname -m >> model/report.txt
      echo "$STEPS_WORKER" >> model/report.txt
  - task: publish
    inputs: [model]
    run: cp model/report.txt `+filepath.Join(dir, "published.txt")+`
`)

	mustRun(t, path, "--worker", "fly=fly://launch/?size=performance-2x&disk=10&org="+org)

	published := readFileString(t, filepath.Join(dir, "published.txt"))

	for _, want := range []string{"seed", "x86_64", "fly"} {
		if !strings.Contains(published, want) {
			t.Errorf("published = %q, want it to contain %q", published, want)
		}
	}
}
