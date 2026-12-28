package config

// Strict YAML decoding: unknown keys are load errors, everywhere. yaml.v4's
// KnownFields(true) covers every field the decoder walks itself, and
// rejectUnknownKeys covers the mappings this package decodes by hand.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// strictUnmarshal decodes YAML into out, rejecting any key that has no
// corresponding field. It replaces yaml.Unmarshal at every site that reads a
// user-authored document, so a typo (promt:, on_fail:, ressources:) fails the
// load instead of being silently dropped and changing what the pipeline does.
//
// An empty document decodes to the zero value rather than an error, matching
// what yaml.Unmarshal did: yaml.Decoder reports io.EOF where Unmarshal simply
// left the target untouched.
func strictUnmarshal(data []byte, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	err := dec.Decode(out)
	if err != nil && !errors.Is(err, io.EOF) {
		if strings.Contains(err.Error(), "field unfenced not found") {
			return fmt.Errorf("%w\n%s", err, unfencedRemoved)
		}

		if strings.Contains(err.Error(), "field fix not found") {
			return fmt.Errorf("%w\n%s", err, fixRemoved)
		}

		return err //nolint:wrapcheck // every caller adds its own file/context prefix
	}

	return nil
}

// unfencedRemoved answers a pipeline still carrying the opt-out fence: enforce once had, wherever the key sits, rather than leaving "field not found" to explain itself.
const unfencedRemoved = "unfenced: was removed: fence: enforce has no exceptions. Fence the command (image:, or sandbox: true where the OS sandbox exists), or set the pipeline on a daemon whose fence: is warn or off"

// fixRemoved answers a pipeline still carrying a task's repair agent, which no longer exists, with what does the same job.
const fixRemoved = "fix: was removed. Run the repair as an agent step of its own: route the task's failure to it with to: {failure: <agent step>} and back with max_visits:, or put the agent in the task's on_failure:"

// decodeSource types a resource's source: map strictly, so a misspelled key is a load error rather than a setting nobody reads. The built-in Go-backed types (webhook, cron) each have a typed source; this is the one door they decode through.
func decodeSource(raw map[string]any, out any) error {
	return decodeClosed("source", raw, out)
}

// decodeParams is decodeSource for a put's params:.
func decodeParams(raw map[string]any, out any) error {
	if raw == nil {
		raw = map[string]any{}
	}

	return decodeClosed("params", raw, out)
}

// decodeClosed decodes raw into out, refusing any key out has no field for; label is the field raw was written under.
func decodeClosed(label string, raw map[string]any, out any) error {
	allowed := yamlKeys(out)

	for _, key := range slices.Sorted(maps.Keys(raw)) {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("%s: unknown key %q%s (valid: %s)", label, key, suggestion(key, allowed), strings.Join(allowed, ", "))
		}
	}

	data, err := yaml.Marshal(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}

	err = strictUnmarshal(data, out)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}

	return nil
}

// yamlKeys is every key the struct out points to decodes, in field order: the closed key set of a built-in type's source: or params:.
func yamlKeys(out any) []string {
	structType := reflect.TypeOf(out)
	for structType.Kind() == reflect.Pointer {
		structType = structType.Elem()
	}

	keys := make([]string, 0, structType.NumField())

	for field := range structType.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		if name != "" && name != "-" {
			keys = append(keys, name)
		}
	}

	return keys
}

// rejectUnknownKeys fails when node, a mapping, carries a key outside allowed.
//
// It exists because KnownFields does not reach through a custom
// yaml.Unmarshaler: a type with its own UnmarshalYAML decodes its mapping via
// yaml.Node.Decode, which starts a fresh, non-strict decoder. Without this,
// the scalar-or-mapping fields (when:, message_files:, and every tools:
// entry) would be the one place in a pipeline where a misspelled key is
// silently ignored — precisely the fields whose mapping form a user reaches
// for when they want to be explicit.
func rejectUnknownKeys(node *yaml.Node, context string, allowed ...string) error {
	known := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		known[key] = struct{}{}
	}

	// A mapping node's Content alternates key, value, key, value...
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]

		var key string

		err := keyNode.Decode(&key)
		if err != nil {
			// A non-scalar key. Let the real Decode report it in its own terms.
			continue
		}

		_, ok := known[key]
		if ok {
			continue
		}

		return fmt.Errorf("%s at line %d: unknown key %q%s (valid: %s)",
			context, keyNode.Line, key, suggestion(key, allowed), strings.Join(allowed, ", "))
	}

	return nil
}
