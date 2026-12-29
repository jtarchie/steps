package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// findingsShape is a schema as YAML decodes it, ints and all.
func findingsShape() map[string]any {
	return map[string]any{
		"type": "array", "maxItems": 20,
		"items": map[string]any{
			"type": "object", "required": []any{"id", "severity"},
			"properties": map[string]any{"id": map[string]any{"$ref": "#/$defs/id"}, "severity": map[string]any{"enum": []any{"low", "high"}}},
		},
		"$defs": map[string]any{"id": map[string]any{"type": "string", "pattern": "^[a-z0-9-]+$"}},
	}
}

func TestAssertShapeMismatches(t *testing.T) {
	t.Parallel()

	const at = "f.json does not match its schema: "

	// Each case is a file's content and what is said about it (empty = a pass).
	cases := []struct{ name, body, want string }{
		{"a match", `[{"id":"a-1","severity":"high"}]`, ""},
		{"an empty array", `[]`, ""},
		{"the wrong kind at the top", `{"findings":[]}`, at + "at the top level: got object, want array"},
		{"a missing property, by where", `[{"id":"a","severity":"low"},{"id":"b"}]`, at + "at '/1': missing property 'severity'"},
		{"through a $ref", `[{"id":7,"severity":"low"}]`, at + "at '/0/id': got number, want string"},
		{"two problems", `[1,2]`, at + "at '/0': got number, want object; at '/1': got number, want object"},
		{"more than are worth saying", "[" + strings.Repeat("1,", 12) + "1]", "at '/9': got number, want object; and 3 more"},
		{"an empty file", "", "f.json is empty"},
		{"not JSON", "not json", "f.json is not valid JSON"},
		{"two documents", "[] []", "f.json is not valid JSON"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			err := os.WriteFile(filepath.Join(dir, "f.json"), []byte(tc.body), 0o600)
			if err != nil {
				t.Fatal(err)
			}

			got := AssertShapeMismatches(map[string]any{"f.json": findingsShape()}, dir)

			switch {
			case tc.want == "" && len(got) != 0:
				t.Fatalf("want no mismatch, got %v", got)
			case tc.want != "" && (len(got) != 1 || !strings.HasSuffix(got[0], tc.want)):
				t.Fatalf("want [%q], got %v", tc.want, got)
			}
		})
	}

	if got := AssertShapeMismatches(map[string]any{"gone.json": findingsShape()}, t.TempDir()); len(got) != 1 || got[0] != "gone.json does not exist" {
		t.Errorf("a missing file says %v", got)
	}
}

// TestAShapeReadsNoFileOfTheMachines: a daemon compiles the schemas of whoever uploads a pipeline, and the validator's own default follows a file:// $ref to its disk.
func TestAShapeReadsNoFileOfTheMachines(t *testing.T) {
	t.Parallel()

	onDisk := filepath.Join(t.TempDir(), "schema.json")

	err := os.WriteFile(onDisk, []byte(`{"type":"array"}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	for _, ref := range []string{"file://" + onDisk, onDisk, "http://127.0.0.1:1/schema.json"} {
		_, err = compileShape(map[string]any{"$ref": ref})
		if err == nil {
			t.Errorf("a shape followed $ref %q", ref)
		}
	}
}

func TestAssertShapeReject(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		pipeline string
		want     string
	}{
		{
			name: "the kind a shape used to be",
			pipeline: `
jobs:
- name: build
  plan:
  - task: work
    inputs: []
    outputs: [out]
    run: "true"
    assert:
      shape:
        out/f.json: array<string>
`,
			want: "array<string> is not a JSON Schema: write a mapping, such as {type: array, items: {type: string}}",
		},
		{
			name: "a mapping that is no schema",
			pipeline: `
jobs:
- name: build
  plan:
  - task: work
    inputs: []
    outputs: [out]
    run: "true"
    assert:
      shape:
        out/f.json: {type: list}
`,
			want: `assert.shape["out/f.json"]: not a JSON Schema: at '/type': 'anyOf' failed; at '/type': value must be one of`,
		},
		{
			name: "path names no declared output",
			pipeline: `
jobs:
- name: build
  plan:
  - task: work
    inputs: []
    outputs: [out]
    run: "true"
    assert:
      shape:
        nope/f.json: {type: array}
`,
			want: "which is not one of this step's outputs",
		},
		{
			name: "path is the whole output directory",
			pipeline: `
jobs:
- name: build
  plan:
  - task: work
    inputs: []
    outputs: [out]
    run: "true"
    assert:
      shape:
        out: {type: array}
`,
			want: "which is a directory",
		},
		{
			name: "shape on a pipeline assert",
			pipeline: `
assert:
  shape:
    out/f.json: {type: array}

jobs:
- name: build
  plan:
  - task: work
    inputs: []
    outputs: [out]
    run: "true"
`,
			want: "shape/nudge are only valid on task/agent step asserts",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := writeConfig(t, tt.pipeline)
			wantLoadError(t, path, tt.want)
		})
	}
}

func TestAssertShapeAccepts(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, `
jobs:
- name: build
  plan:
  - task: work
    inputs: []
    outputs: [out]
    run: "true"
    assert:
      shape:
        out/index.json: {type: array, minItems: 1, items: {type: string}}
`)

	_, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("a valid assert.shape should load, got: %v", err)
	}
}
