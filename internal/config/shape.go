package config

// assert.shape: the JSON Schema a task or agent step's JSON output must match. A file can exist, be non-empty, and still be the wrong document — the replanner that wrote {intents:[...]} where a bare [ids] was owed, and sailed past assert.files because the file was there.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// shapeURL names an inline schema to the compiler; a $ref inside it resolves against this and so reaches only the schema itself.
const shapeURL = "shape:///schema"

// maxShapeProblems bounds how many of a document's faults one message lists: a wrong element type repeats once per element, and the reader is often a model paying for each line.
const maxShapeProblems = 10

// compileShape builds the schema one assert.shape entry declares, refusing what is not one.
func compileShape(shape any) (*jsonschema.Schema, error) {
	if _, ok := shape.(map[string]any); !ok {
		return nil, fmt.Errorf("%v is not a JSON Schema: write a mapping, such as {type: array, items: {type: string}}", shape)
	}

	// Through JSON, because the compiler reads what a JSON decoder yields and YAML yields Go ints.
	encoded, err := json.Marshal(shape)
	if err != nil {
		return nil, fmt.Errorf("not a JSON Schema: %w", err)
	}

	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("not a JSON Schema: %w", err)
	}

	compiler := jsonschema.NewCompiler()
	// The default loader opens file:// — and a daemon compiles schemas other people upload.
	compiler.UseLoader(jsonschema.SchemeURLLoader{})

	err = compiler.AddResource(shapeURL, doc)
	if err != nil {
		return nil, fmt.Errorf("not a JSON Schema: %w", err)
	}

	schema, err := compiler.Compile(shapeURL)

	var refused *jsonschema.SchemaValidationError
	if errors.As(err, &refused) {
		return nil, fmt.Errorf("not a JSON Schema: %s", shapeProblems(refused.Err))
	}

	if err != nil {
		return nil, fmt.Errorf("not a JSON Schema: %w", err)
	}

	return schema, nil
}

// AssertShapeMismatch reports the first assert.shape entry not satisfied under
// dir, or nil when every one checks out.
func AssertShapeMismatch(shape map[string]any, dir string) error {
	unmet := AssertShapeMismatches(shape, dir)
	if len(unmet) == 0 {
		return nil
	}

	return fmt.Errorf("assert.shape: %s", unmet[0])
}

// AssertShapeMismatches reports EVERY unmet assert.shape entry — missing,
// empty, a directory, not valid JSON, or not matching its schema — each phrased
// as the reason alone so the agent path can hand them to the model one message
// at a time and the task path can join them. Keys are checked in sorted order
// so the reasons, and any nudge built from them, are deterministic.
func AssertShapeMismatches(shape map[string]any, dir string) []string {
	paths := make([]string, 0, len(shape))
	for rel := range shape {
		paths = append(paths, rel)
	}

	slices.Sort(paths)

	var unmet []string

	for _, rel := range paths {
		reason := shapeMismatch(rel, shape[rel], dir)
		if reason != "" {
			unmet = append(unmet, reason)
		}
	}

	return unmet
}

// shapeMismatch is the per-entry check: the reason one file fails its shape,
// or "" when it passes.
func shapeMismatch(rel string, shape any, dir string) string {
	info, err := os.Stat(filepath.Join(dir, rel))

	switch {
	case err != nil:
		return rel + " does not exist"
	case info.IsDir():
		return rel + " is a directory, not a file"
	case info.Size() == 0:
		return rel + " is empty"
	}

	data, err := os.ReadFile(filepath.Join(dir, rel)) //nolint:gosec // rel is a load-validated artifact-relative path, dir is the step workspace
	if err != nil {
		return rel + " could not be read"
	}

	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return rel + " is not valid JSON"
	}

	schema, err := compileShape(shape)
	if err != nil {
		return fmt.Sprintf("%s: its shape is %v", rel, err)
	}

	err = schema.Validate(doc)
	if err != nil {
		return rel + " does not match its schema: " + shapeProblems(err)
	}

	return ""
}

// shapeProblems is a validation failure on one line: where in the document, and what was wrong there.
func shapeProblems(err error) string {
	var invalid *jsonschema.ValidationError
	if !errors.As(err, &invalid) {
		return err.Error()
	}

	// The first line names the schema by shapeURL, which means nothing to a reader.
	said := strings.Split(invalid.Error(), "\n")[1:]
	lines := make([]string, 0, len(said))

	for _, line := range said {
		line = strings.TrimPrefix(strings.TrimSpace(line), "- ")

		// allOf only introduces the problems on the lines after it.
		if !strings.HasSuffix(line, ": 'allOf' failed") {
			lines = append(lines, strings.Replace(line, "at '':", "at the top level:", 1))
		}
	}

	if extra := len(lines) - maxShapeProblems; extra > 0 {
		lines = append(lines[:maxShapeProblems], fmt.Sprintf("and %d more", extra))
	}

	return strings.Join(lines, "; ")
}
