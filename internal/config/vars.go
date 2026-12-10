package config

// The load_var: step.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"go.yaml.in/yaml/v4"
)

// The formats a load_var: reads its file in. Concourse also spells yaml as
// yml, which LoadVarFormat folds into LoadVarYAML.
const (
	LoadVarJSON = "json"
	LoadVarYAML = "yaml"
	LoadVarTrim = "trim"
	LoadVarRaw  = "raw"
)

func loadVarFormat(spelling string) (string, bool) {
	switch spelling {
	case "json":
		return LoadVarJSON, true
	case "yaml", "yml":
		return LoadVarYAML, true
	case "trim":
		return LoadVarTrim, true
	case "raw":
		return LoadVarRaw, true
	}

	return "", false
}

// LoadVarFormat is how a load_var: step reads its file: format: when set,
// otherwise the file's extension when it names a format (Concourse's
// fileFormat, so .trim and .raw count too), otherwise trim.
func (s Step) LoadVarFormat() string {
	if format, ok := loadVarFormat(s.Format); ok {
		return format
	}

	if format, ok := loadVarFormat(strings.TrimPrefix(path.Ext(s.VarFile), ".")); ok {
		return format
	}

	return LoadVarTrim
}

// validateLoadVarStep checks a load_var: step names a var and a file, and that
// its format:, if any, is one Concourse reads.
func validateLoadVarStep(label string, step *Step) error {
	if step.LoadVar == "" {
		return refuseLoadVarFields(label, step)
	}

	if step.VarFile == "" {
		return fmt.Errorf("%s: load_var %q needs a file: to read the value from", label, step.LoadVar)
	}

	if _, ok := loadVarFormat(step.Format); step.Format != "" && !ok {
		return fmt.Errorf("%s: load_var %q format %q is not one of json, yaml, yml, trim or raw", label, step.LoadVar, step.Format)
	}

	// The read happens on the orchestrator host, so a path leaving the step's
	// workspace names a file the pipeline does not own. One still carrying a
	// var is checked by the run once rendered.
	if len(UnresolvedVars(step.VarFile)) > 0 || strings.Contains(step.VarFile, localVarOpen) {
		return nil
	}

	if _, ok := ConfinedPath(".", step.VarFile); !ok {
		return fmt.Errorf("%s: load_var %q file %q escapes the workspace; it must be a path inside a declared input, like meta/version.txt", label, step.LoadVar, step.VarFile)
	}

	return nil
}

// refuseLoadVarFields refuses a load_var: field on a step that is not one.
func refuseLoadVarFields(label string, step *Step) error {
	switch {
	case step.VarFile != "":
		return fmt.Errorf("%s: file: without load_var: has no meaning here", label)
	case step.Format != "":
		return fmt.Errorf("%s: format: without load_var: has no meaning here", label)
	case step.Reveal:
		return fmt.Errorf("%s: reveal: without load_var: has no meaning here", label)
	}

	return nil
}

// ParseLoadVar reads a load_var: file's bytes in format: json and yaml as
// structured values whose fields ((.:name.field)) reaches, trim with its
// surrounding whitespace dropped — `git describe > version.txt` leaves a
// newline that would otherwise land mid-command — and raw exactly as written.
func ParseLoadVar(format string, body []byte) (any, error) {
	switch format {
	case LoadVarJSON:
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.UseNumber()

		var value any

		err := decoder.Decode(&value)
		if err != nil {
			return nil, fmt.Errorf("read as json: %w", err)
		}

		// More() answers false before a stray } or ], so only EOF proves the file held one value.
		_, err = decoder.Token()
		if !errors.Is(err, io.EOF) {
			return nil, errors.New("read as json: more than one value")
		}

		return value, nil
	case LoadVarYAML:
		var value any

		err := yaml.Unmarshal(body, &value)
		if err != nil {
			return nil, fmt.Errorf("read as yaml: %w", err)
		}

		return stringKeys(value), nil
	case LoadVarRaw:
		return string(body), nil
	default:
		return strings.TrimSpace(string(body)), nil
	}
}

// stringKeys spells every mapping key of a decoded YAML value as a string, as
// Concourse's YAML-to-JSON reading does: yaml.v4 decodes a mapping with any
// other key as map[any]any, which no field path, mask or encoder reaches.
func stringKeys(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, nested := range typed {
			typed[key] = stringKeys(nested)
		}

		return typed
	case map[any]any:
		return stringKeys(StringKeys(typed))
	case []any:
		for i, nested := range typed {
			typed[i] = stringKeys(nested)
		}

		return typed
	default:
		return value
	}
}
