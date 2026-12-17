package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func pipelineOfTasks(t *testing.T, jobs int, image string) *Config {
	t.Helper()

	var source strings.Builder

	source.WriteString("jobs:\n")

	for i := range jobs {
		fmt.Fprintf(&source, "  - name: j%d\n    plan:\n      - task: t\n        run: 'true'\n", i)

		if image != "" {
			fmt.Fprintf(&source, "        image: %s\n", image)
		}
	}

	cfg, err := Parse([]byte(source.String()), "p", nil)
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

// Every build asks whether the pipeline uses images, and the answer is a walk of every job: asked per build it was a sixth of a daemon's CPU at a thousand jobs.
func TestALoadedConfigAnswersImageQuestionsOnce(t *testing.T) {
	cfg := pipelineOfTasks(t, 200, "")

	if cfg.UsesImages() {
		t.Fatal("a pipeline with no image: reported using images")
	}

	allocs := testing.AllocsPerRun(10, func() {
		_ = cfg.UsesImages()
		_ = cfg.Images()
	})
	if allocs > 5 {
		t.Fatalf("asking a loaded config about its images again allocated %v times, want the first answer kept", allocs)
	}
}

func TestImagesHandsEachCallerItsOwnList(t *testing.T) {
	t.Parallel()

	// Pinned, since a tag becomes a hidden resource the step gets, and is no image the pipeline pulls up front.
	const pinned = "alpine@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	cfg := pipelineOfTasks(t, 2, pinned)

	if !cfg.UsesImages() {
		t.Fatal("a pipeline with image: reported using none")
	}

	first := cfg.Images()
	first[0] = "scribbled"

	if got, want := cfg.Images(), []string{pinned}; !slices.Equal(got, want) {
		t.Fatalf("Images() = %v after a caller wrote to its copy, want %v", got, want)
	}
}

func TestAHandBuiltConfigStillAnswersImageQuestions(t *testing.T) {
	t.Parallel()

	cfg := &Config{Jobs: []Job{{Name: "j", Plan: []Step{{Task: "t", Run: "true", Image: "alpine:3"}}}}}

	if !cfg.UsesImages() || !slices.Equal(cfg.Images(), []string{"alpine:3"}) {
		t.Fatalf("UsesImages() = %v, Images() = %v", cfg.UsesImages(), cfg.Images())
	}
}
