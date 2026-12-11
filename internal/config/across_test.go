package config

import (
	"strings"
	"testing"
)

// TestAcrossCellOverSharedTaskResolves is the regression: a matrix cell that
// references a reusable tasks: entry by name.
//
// The coordinates used to be appended to cell.Task, which is the field
// ResolveTask looks the shared task up by, so every such matrix died with
// `no task named "shared [shard=b]"`. Inline run: cells never hit it, because
// ResolveTask short-circuits on run: before the lookup — which is exactly why
// this went unnoticed.
func TestAcrossCellOverSharedTaskResolves(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, `
tasks:
- name: shared
  run: "true"
jobs:
- name: j
  plan:
  - across:
    - var: shard
      values: [a, b]
    task: shared
    inputs: []
`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	cells, err := ExpandAcross("job \"j\" step 0", cfg.Jobs[0].Plan[0])
	if err != nil {
		t.Fatalf("ExpandAcross: %v", err)
	}

	for i, cell := range cells {
		// The lookup key is untouched...
		if cell.Task != "shared" {
			t.Errorf("cell %d task = %q, want %q — the lookup key must not carry coordinates", i, cell.Task, "shared")
		}

		// ...and resolution therefore succeeds, which is the bug.
		_, err := cfg.ResolveTask(cell)
		if err != nil {
			t.Errorf("cell %d: ResolveTask: %v", i, err)
		}
	}

	// ...while the identities are still distinct.
	if a, b := cells[0].DisplayName(), cells[1].DisplayName(); a == b {
		t.Errorf("both cells are named %q; a matrix's cells must be tellable apart", a)
	}
}

// TestAcrossAgentCellsGetDistinctNames is what the split unblocks: an agent
// cell can finally be named, because the name no longer has to double as the
// FindAgent key. Every agent cell of a matrix used to answer to one name,
// which is why context: is rejected on across: steps.
func TestAcrossAgentCellsGetDistinctNames(t *testing.T) {
	t.Parallel()

	cells, err := ExpandAcross("job \"j\" step 0", Step{
		Across:   []AcrossVar{{Var: "shard", Values: []string{"a", "b"}}},
		Agent:    "reviewer",
		Messages: []string{"review it"},
	})
	if err != nil {
		t.Fatalf("ExpandAcross: %v", err)
	}

	for i, want := range []string{"reviewer [shard=a]", "reviewer [shard=b]"} {
		if got := cells[i].DisplayName(); got != want {
			t.Errorf("cell %d name = %q, want %q", i, got, want)
		}

		// The agent to invoke is untouched, or FindAgent would fail.
		if cells[i].Agent != "reviewer" {
			t.Errorf("cell %d agent = %q, want reviewer", i, cells[i].Agent)
		}
	}
}

// TestAcrossAuthorNamedCellsAreLeftAlone proves the naming defers to an author
// who distinguished the cells themselves, and that it decides that from the
// TEMPLATE rather than from the rendered text.
//
// The old check looked for a value as a substring of the rendered name, which
// is a coincidence detector: values [a, b] over a task named "shared" found
// the "a" in "shared" and left that cell unsuffixed while its sibling got one.
func TestAcrossAuthorNamedCellsAreLeftAlone(t *testing.T) {
	t.Parallel()

	cells, err := ExpandAcross("job \"j\" step 0", Step{
		Across: []AcrossVar{{Var: "shard", Values: []string{"a", "b"}}},
		Task:   "check-{{ .vars.shard }}",
		Run:    "true",
	})
	if err != nil {
		t.Fatalf("ExpandAcross: %v", err)
	}

	for i, want := range []string{"check-a", "check-b"} {
		if got := cells[i].DisplayName(); got != want {
			t.Errorf("cell %d name = %q, want %q (an author-named cell gets no suffix)", i, got, want)
		}

		if cells[i].Label != "" {
			t.Errorf("cell %d label = %q, want none", i, cells[i].Label)
		}
	}
}

// TestOrdinaryStepHasNoLabel pins the value-gating: a step outside a matrix
// carries no Label, so it hashes exactly as it did before the field existed.
func TestOrdinaryStepHasNoLabel(t *testing.T) {
	t.Parallel()

	step := Step{Task: "build", Run: "true"}
	if step.Label != "" {
		t.Errorf("Label = %q, want empty on an ordinary step", step.Label)
	}

	if got := step.DisplayName(); got != "build" {
		t.Errorf("DisplayName() = %q, want the task name", got)
	}
}

// TestValidateAcrossTemplatesOnRuntimeMatrix covers the one check a runtime
// matrix used to skip entirely (#40.3): its cells cannot expand at load, and
// template validation was a side effect of expanding.
//
// Parse-only, so the object case must still pass — there is no dummy value set
// that satisfies both a string axis and an object axis, which is why nothing is
// rendered here.
// TestAcrossRendersContextPaths covers the per-cell evidence pack: each cell
// arrives already holding the code it was assigned, rather than spending its
// first turns navigating to it.
func TestAcrossRendersContextPaths(t *testing.T) {
	t.Parallel()

	t.Run("static axis", func(t *testing.T) {
		t.Parallel()

		cells, err := ExpandAcross(`job "j" step 0`, Step{
			Across:       []AcrossVar{{Var: "pkg", Values: []string{"agent", "pipeline"}}},
			Agent:        "reviewer",
			Messages:     []string{"review {{ .vars.pkg }}"},
			ContextPaths: []string{"repo/internal/{{ .vars.pkg }}/step.go", "repo/CLAUDE.md"},
		})
		if err != nil {
			t.Fatalf("ExpandAcross: %v", err)
		}

		for i, want := range []string{"agent", "pipeline"} {
			got := cells[i].ContextPaths
			if len(got) != 2 {
				t.Fatalf("cell %d has %d context paths, want 2", i, len(got))
			}

			if got[0] != "repo/internal/"+want+"/step.go" {
				t.Errorf("cell %d context_paths[0] = %q, want the %s path", i, got[0], want)
			}

			// An entry with no template is left exactly as written; only the
			// entries that name a var differ per cell.
			if got[1] != "repo/CLAUDE.md" {
				t.Errorf("cell %d context_paths[1] = %q, want it untouched", i, got[1])
			}
		}
	})
}

// TestAcrossContextPathsDoNotAliasBetweenCells is the regression the slice
// clone in renderCell exists for.
//
// ExpandAcross builds a cell by assigning the step, which copies the struct
// but SHARES the array behind context_paths. Rendering the elements in place
// meant cell 1 consumed the template and every later cell found cell 1's
// already-rendered path — the same aliasing the Try pointer had, and silent
// rather than loud: every cell would read the FIRST cell's file and review it
// under its own name.
func TestAcrossContextPathsDoNotAliasBetweenCells(t *testing.T) {
	t.Parallel()

	step := Step{
		Across:       []AcrossVar{{Var: "pkg", Values: []string{"a", "b", "c"}}},
		Agent:        "reviewer",
		ContextPaths: []string{"repo/{{ .vars.pkg }}.go"},
	}

	cells, err := ExpandAcross(`job "j" step 0`, step)
	if err != nil {
		t.Fatalf("ExpandAcross: %v", err)
	}

	for i, want := range []string{"repo/a.go", "repo/b.go", "repo/c.go"} {
		if got := cells[i].ContextPaths[0]; got != want {
			t.Errorf("cell %d context_paths[0] = %q, want %q", i, got, want)
		}
	}

	// The step the caller passed in is not consumed either: validateAcross
	// expands a static matrix at load and the pipeline expands it again to run
	// it, off the same Step.
	if step.ContextPaths[0] != "repo/{{ .vars.pkg }}.go" {
		t.Errorf("source step context_paths[0] = %q, want the template untouched", step.ContextPaths[0])
	}
}

// TestAcrossRendersPutParams: every string leaf renders per cell; other leaves and the source step stay as written.
func TestAcrossRendersPutParams(t *testing.T) {
	t.Parallel()

	step := Step{
		Across: []AcrossVar{{Var: "child", Values: []string{"a", "b"}}},
		Put:    "issue",
		Params: map[string]any{
			"title_file": "children/{{ .vars.child }}.title",
			"labels":     []any{"factory", "{{ .vars.child }}"},
			"nested":     map[string]any{"body": "children/{{ .vars.child }}.md", "draft": true},
		},
	}

	cells, err := ExpandAcross(`job "j" step 0`, step)
	if err != nil {
		t.Fatalf("ExpandAcross: %v", err)
	}

	for i, want := range []string{"a", "b"} {
		params := cells[i].Params
		labels, _ := params["labels"].([]any)
		nested, _ := params["nested"].(map[string]any)

		if params["title_file"] != "children/"+want+".title" || len(labels) != 2 || labels[0] != "factory" || labels[1] != want ||
			nested["body"] != "children/"+want+".md" || nested["draft"] != true {
			t.Errorf("cell %d params = %#v, want every string leaf rendered for %s and draft left true", i, params, want)
		}
	}

	if step.Params["title_file"] != "children/{{ .vars.child }}.title" {
		t.Errorf("source step params = %#v, want the template untouched", step.Params)
	}
}

// TestAcrossPutParamsEdges: no params stays nil so the put's hash does not move, and a misspelled var names the entry it sits in.
func TestAcrossPutParamsEdges(t *testing.T) {
	t.Parallel()

	axes := []AcrossVar{{Var: "child", Values: []string{"a", "b"}}}

	bare, err := ExpandAcross(`job "j" step 0`, Step{Across: axes, Put: "issue"})
	if err != nil {
		t.Fatalf("ExpandAcross: %v", err)
	}

	if bare[0].Params != nil {
		t.Errorf("a put with no params expanded to %#v, want nil params", bare[0].Params)
	}

	_, err = ExpandAcross(`job "j" step 0`, Step{Across: axes, Put: "issue", Params: map[string]any{"labels": []any{"{{ .vars.chlid }}"}}})
	if err == nil || !strings.Contains(err.Error(), "params.labels[0]") {
		t.Errorf("error = %v, want it to name the offending params entry", err)
	}
}

// TestAcrossContextPathTemplateErrors proves a context path is checked exactly
// like a prompt is — as a side effect of expanding the matrix.
func TestAcrossContextPathTemplateErrors(t *testing.T) {
	t.Parallel()

	_, err := ExpandAcross(`job "j" step 0`, Step{
		Across:       []AcrossVar{{Var: "pkg", Values: []string{"a"}}},
		Agent:        "reviewer",
		ContextPaths: []string{"repo/{{ .vars.pgk }}.go"},
	})
	if err == nil || !strings.Contains(err.Error(), "context_paths[0]") {
		t.Fatalf("error = %v, want it to name the offending path entry", err)
	}
}

// TestAcrossOnHookLoads: a hook body is any step, as in Concourse (#260), and
// the hook runner expands a matrix like the plan does.
func TestAcrossOnHookLoads(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, `
jobs:
- name: j
  plan:
  - task: main
    run: echo hi
  on_failure:
    task: cleanup
    across:
    - var: shard
      values: [a, b]
    run: echo {{ .vars.shard }}
`)

	_, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
}

// TestTemplateReferencesAxisUnparseable pins the safe answer for a name no
// substitution touches (an agent name is not a rendered field, so a malformed
// {{ can reach naming): treat it as referencing nothing, so the cell gets its
// coordinate suffix rather than colliding with its siblings.
func TestTemplateReferencesAxisUnparseable(t *testing.T) {
	t.Parallel()

	if templateReferencesAxis("x-{{", map[string]string{"shard": "a"}) {
		t.Error("an unparseable template must not count as the author distinguishing cells")
	}
}

// TestMaxInFlightOffMatrixRejected: the concurrency dial describes a matrix;
// on a plain step it would be silently dead config.
func TestMaxInFlightOffMatrixRejected(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, `
jobs:
- name: j
  plan:
  - task: unit
    max_in_flight: 2
    run: echo hi
`)

	wantLoadError(t, path, "max_in_flight is only valid on an across: step")
}

// TestFailFastOffMatrixRejected: fail_fast: beside a plain step would be silently dead config, while a parallelism: step is a matrix underneath and keeps it.
func TestFailFastOffMatrixRejected(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, `
jobs:
- name: j
  plan:
  - task: unit
    fail_fast: true
    run: echo hi
`)

	wantLoadError(t, path, "fail_fast is only valid on an across: step")

	path = writeConfig(t, `
jobs:
- name: j
  plan:
  - task: unit
    parallelism: 2
    fail_fast: true
    run: echo hi
`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	if !cfg.Jobs[0].Plan[0].AcrossFailsFast() {
		t.Error("a parallelism: step lost its fail_fast: through desugaring")
	}
}

// TestNameCellNeedsANameAndVars: nothing to suffix without both.
func TestNameCellNeedsANameAndVars(t *testing.T) {
	t.Parallel()

	unnamed := Step{}
	nameCell(&unnamed, "", map[string]string{"shard": "a"})

	if unnamed.Label != "" {
		t.Errorf("Label = %q, want none for a nameless cell", unnamed.Label)
	}

	named := Step{Task: "unit"}
	nameCell(&named, "unit", nil)

	if named.Label != "" {
		t.Errorf("Label = %q, want none outside a matrix", named.Label)
	}
}
