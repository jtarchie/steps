package web

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/runview"
	"github.com/jtarchie/steps/internal/store"
)

const planConfig = `
resources:
- name: repo
  type: git
  source: {uri: /tmp/nowhere}
jobs:
- name: build
  ensure:
    task: tidy
    run: "true"
  plan:
  - get: repo
  - task: compile
    run: "true"
  - in_parallel:
    - task: unit
      run: "true"
    - task: lint
      run: "true"
  - task: review
    across:
    - var: file
      from_file: repo/items.json
    run: "true"
`

func planCfg(t *testing.T) *config.Config {
	t.Helper()

	path := filepath.Join(t.TempDir(), "plan.yml")
	writeFile(t, path, planConfig)

	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

// row is a recorded step: a get's children are the rest of the plan, indexed from the step after it.
func row(id int64, kind, name string, index int, children ...*stepView) *stepView {
	step := &stepView{ID: id, Kind: kind, Name: name, Index: index, Children: children}
	for _, child := range children {
		child.ParentID = id
	}

	return step
}

func flatten(roots ...*stepView) []*stepView {
	all := make([]*stepView, 0, len(roots))
	for _, root := range roots {
		all = append(all, root)
		all = append(all, flatten(root.Children...)...)
	}

	return all
}

func TestAttachPlanListsWhatTheRunHasNotReached(t *testing.T) {
	t.Parallel()

	cfg := planCfg(t)
	sha := cfg.Revision.SHA

	for _, tc := range []struct {
		name      string
		status    store.RunStatus
		sha       string
		roots     []*stepView
		unreached []string
		reached   int
	}{
		{
			name:   "a running run lists the steps past the one running, counted through the get that publishes them",
			status: store.RunRunning, sha: sha,
			roots:     []*stepView{row(1, "get", "repo", 0, row(2, "task", "compile", 0))},
			unreached: []string{"in_parallel  2 false", "task review 0 true"},
			reached:   2,
		},
		{
			name:   "a failed run lists what it never reached",
			status: store.RunFailed, sha: sha,
			roots:     []*stepView{row(1, "get", "repo", 0)},
			unreached: []string{"task compile 0 false", "in_parallel  2 false", "task review 0 true"},
			reached:   1,
		},
		{
			name:   "a running run does not list a step a route jumped",
			status: store.RunRunning, sha: sha,
			roots:   []*stepView{row(1, "get", "repo", 0, row(2, "task", "compile", 0), row(3, "task", "review", 2))},
			reached: 3,
		},
		{
			name:   "a finished run lists the step a route jumped as not reached",
			status: store.RunSucceeded, sha: sha,
			roots:     []*stepView{row(1, "get", "repo", 0, row(2, "task", "compile", 0), row(3, "task", "review", 2))},
			unreached: []string{"in_parallel  2 false"},
			reached:   3,
		},
		{
			name:   "a hook is not a plan position",
			status: store.RunFailed, sha: sha,
			roots:     []*stepView{row(1, "get", "repo", 0), row(5, "hook", "ensure · task tidy", 3)},
			unreached: []string{"task compile 0 false", "in_parallel  2 false", "task review 0 true"},
			reached:   1,
		},
		{
			name:   "a run of a configuration since replaced lists nothing",
			status: store.RunRunning, sha: "not-the-loaded-sha",
			roots: []*stepView{row(1, "get", "repo", 0)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			view := runView{Transcript: runview.Transcript{Run: store.RunRow{Status: tc.status}, Steps: flatten(tc.roots...)}}
			attachPlan(&view, cfg, "build", tc.sha)

			got := make([]string, 0, len(view.Unreached))
			for _, step := range view.Unreached {
				got = append(got, fmt.Sprintf("%s %s %d %v", step.Kind, step.Name, step.Steps, step.Expands))
			}

			if !slices.Equal(got, tc.unreached) {
				t.Errorf("unreached = %q, want %q", got, tc.unreached)
			}

			wantTotal := 4
			if tc.sha != sha {
				wantTotal = 0
			}

			if view.PlanReached != tc.reached || view.PlanTotal != wantTotal {
				t.Errorf("reached %d of %d, want %d of %d", view.PlanReached, view.PlanTotal, tc.reached, wantTotal)
			}
		})
	}
}

// The count and the pending list change as a run advances and neither is in the transcript the stream draws, so the run strip's poll has to name both, and the page it polls has to carry the next answer.
func TestTheRunStripsPollRedrawsThePlan(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)

	err := pipeline.Store.StartRun(t.Context(), store.NewRun{ID: "run-plan", JobName: "build", Workspace: "/tmp/ws", ConfigSHA: recordServed(t, pipeline)})
	if err != nil {
		t.Fatal(err)
	}

	appendEvents(t, pipeline.Store, "run-plan", []store.RunEventRow{
		{Type: events.TypeJobStarted, StepIndex: -1},
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "repo", StepKind: "get", StepID: 1},
	})

	_, before := get(t, server, "/p/demo/runs/run-plan")

	for _, entry := range []string{"#run-progress:outerMorph", "#run-pending:outerMorph"} {
		if !slices.Contains(oobEntries(before), entry) {
			t.Errorf("the run page's poll does not redraw %s: %q", entry, oobEntries(before))
		}
	}

	if !strings.Contains(before, "1 of 2 steps") || !strings.Contains(before, "1 step not yet run") {
		t.Errorf("while the get runs, the page does not say one of two with compile to come:\n%s", before)
	}

	appendEvents(t, pipeline.Store, "run-plan", []store.RunEventRow{
		{Type: events.TypeStepFinished, StepIndex: 0, StepName: "repo", StepKind: "get", StepID: 1, Status: "succeeded"},
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "compile", StepKind: "task", StepID: 2, ParentStepID: 1},
	})

	_, after := get(t, server, "/p/demo/runs/run-plan")

	if !strings.Contains(after, "2 of 2 steps") || strings.Contains(after, `class="plan"`) {
		t.Errorf("once compile starts, the page does not say two of two with nothing to come:\n%s", after)
	}
}
