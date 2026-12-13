package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/store"
)

// fakeCompletedSteps is the Runs facet reduced to the one read a replay's done set makes.
type fakeCompletedSteps struct {
	store.Runs

	steps []store.RunStep
}

func (f fakeCompletedSteps) CompletedRunSteps(context.Context, string) ([]store.RunStep, error) {
	return f.steps, nil
}

// TestReplayIndexNamesTheStepsItCouldStartFrom: a --from that matches nothing lists what the plan does have, so the typo is fixable without opening the YAML.
func TestReplayIndexNamesTheStepsItCouldStartFrom(t *testing.T) {
	t.Parallel()

	job := &config.Job{Name: "build", Plan: []config.Step{{Task: "compile"}, {Task: "verify"}}}

	_, err := replayIndex(job, "compil")
	if err == nil || !strings.Contains(err.Error(), "(it has: compile, verify)") {
		t.Errorf("replayIndex = %v, want a refusal listing compile, verify", err)
	}
}

// TestReplayIndexRefusesANestedStep: --from is a position in the plan, so a step inside a block or a matrix has none of its own; the refusal says where it runs instead of claiming the job lacks it.
func TestReplayIndexRefusesANestedStep(t *testing.T) {
	t.Parallel()

	for name, block := range map[string]config.Step{
		"in_parallel:": {InParallel: &config.InParallel{Steps: []config.Step{{Task: "inner"}}}},
		"across:":      {Across: []config.AcrossVar{{Var: "x", Values: []string{"a"}}}, Do: []config.Step{{Task: "inner"}}},
	} {
		job := &config.Job{Name: "build", Plan: []config.Step{{Task: "compile"}, block}}

		_, err := replayIndex(job, "inner")
		if err == nil || !strings.Contains(err.Error(), `cannot replay from "inner": it runs inside step 1 of job "build"`) {
			t.Errorf("%s: replayIndex = %v, want a refusal saying inner runs inside step 1", name, err)
		}
	}
}

// TestReplayRefusesASkippedSender: a context: from: decision lives only in the run that made it, so a replay that restores the sender and runs the reader would hand the reader nothing.
func TestReplayRefusesASkippedSender(t *testing.T) {
	t.Parallel()

	sender := config.Step{Agent: "triager"}
	reader := config.Step{Task: "record", Context: &config.ContextSpec{From: map[string]config.FromLevel{"triager": config.FromVerdict}}}
	job := &config.Job{Name: "build", Plan: []config.Step{sender, reader}}
	st := fakeCompletedSteps{steps: []store.RunStep{{BuildID: "S", Index: 0, Visit: 1, Name: "triager"}}}

	_, err := replayDoneSteps(t.Context(), st, "S", "R", "record", job, 1)
	if err == nil || !strings.Contains(err.Error(), `"record" reads context from "triager"`) {
		t.Errorf("replayDoneSteps = %v, want a refusal naming record and triager", err)
	}

	_, err = replayDoneSteps(t.Context(), st, "S", "R", "triager", job, 0)
	if err != nil {
		t.Errorf("a replay from the sender itself was refused: %v", err)
	}
}
