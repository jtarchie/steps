package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/workspace"
)

type dirSpace string

func (d dirSpace) Dir() string                 { return string(d) }
func (dirSpace) Capture(context.Context) error { return nil }
func (dirSpace) Close() error                  { return nil }

// TestSpillDirGoesBeforeCaptureOnlyWhenCaptureWouldTakeIt: a spill dir inside a declared output would ride into the artifact, so it goes before Capture; anywhere else it stays, because --keep-workspace keeps it as the evidence the transcript's pointer messages name.
func TestSpillDirGoesBeforeCaptureOnlyWhenCaptureWouldTakeIt(t *testing.T) {
	t.Parallel()

	for name, spillUnder := range map[string]string{"inside an output": "built", "beside the outputs": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			spillDir := newToolOutputSpillDir(t.Context(), filepath.Join(dir, spillUnder), "test-agent")

			prepared := preparedAgentStep{step: config.Step{Outputs: []string{"built"}}, space: dirSpace(dir), spillDir: spillDir}
			prepared.removeSpillDirIfCaptured()

			_, err := os.Stat(spillDir)
			if removed := os.IsNotExist(err); removed != (spillUnder != "") {
				t.Errorf("spill dir %s removed = %v, want it removed only when an output holds it", spillDir, removed)
			}
		})
	}
}

// TestFilesReadHereStartInTheInputsThisProcessReads: each reader names the input its path starts in, under dir: where the path is the agent's; a path out of the step's directory names none, and a load-time message file is not read here.
func TestFilesReadHereStartInTheInputsThisProcessReads(t *testing.T) {
	t.Parallel()

	step := config.Step{
		Agent:        "hand",
		Dir:          "repo/sub",
		MessageFiles: []*config.FileRef{{Artifact: "brief", Path: "prompt.md"}, {Path: "load-time.md"}},
	}
	ri := config.ResolvedInvocation{ContextPaths: []string{"notes.md", "../../plans/plan.md", "../../../outside"}}

	got := make([]string, 0, 4)
	for _, file := range filesReadHere(step, ri) {
		got = append(got, workspace.TopInput(file))
	}

	want := []string{"repo", "plans", "", "brief"}
	if !slices.Equal(got, want) {
		t.Errorf("the files read here start in %q, want %q", got, want)
	}
}
