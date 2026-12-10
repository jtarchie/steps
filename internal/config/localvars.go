package config

// ((.:name)) references to what a run captured.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// localVarPattern matches a ((.:name)) or ((.:name.field...)) reference:
// Concourse's spelling for a build-local var, which here is a load_var:'s
// value or a get's facts. varPattern never matches one, since ':' is not in
// its alphabet, so --var substitution leaves these for the run.
var localVarPattern = regexp.MustCompile(`\(\(\.:([a-zA-Z0-9_\-]+(?:\.[a-zA-Z0-9_\-]+)*)\)\)`) //nolint:gochecknoglobals // compiled once, read-only

const localVarOpen = "((.:"

// LocalRef is one ((.:root.field...)) reference.
type LocalRef struct {
	Root   string
	Fields []string
}

func (r LocalRef) String() string {
	return localVarOpen + strings.Join(append([]string{r.Root}, r.Fields...), ".") + "))"
}

func parseLocalRef(path string) LocalRef {
	parts := strings.Split(path, ".")

	return LocalRef{Root: parts[0], Fields: parts[1:]}
}

// LocalRefs lists every well-formed ((.:name)) reference in a value, in order.
func LocalRefs(value string) []LocalRef {
	if !strings.Contains(value, localVarOpen) {
		return nil
	}

	matches := localVarPattern.FindAllStringSubmatch(value, -1)
	refs := make([]LocalRef, 0, len(matches))

	for _, match := range matches {
		refs = append(refs, parseLocalRef(match[1]))
	}

	return refs
}

// malformedLocalRef is the first ((.: that does not open a well-formed
// reference, or "". Without it a typo reaches a shell as literal text.
func malformedLocalRef(value string) string {
	for rest := value; ; {
		at := strings.Index(rest, localVarOpen)
		if at < 0 {
			return ""
		}

		rest = rest[at:]

		loc := localVarPattern.FindStringIndex(rest)
		if loc == nil || loc[0] != 0 {
			end, _, _ := strings.Cut(rest, "))")

			return end + "))"
		}

		rest = rest[loc[1]:]
	}
}

// withoutLocalRefs stands a plain word in for each ((.:name)), for a load-time
// check of the text around a value only the run will know: the reference's own
// ':' is not the author's.
func withoutLocalRefs(text string) string {
	return localVarPattern.ReplaceAllString(text, "v")
}

// RenderLocalVars substitutes every ((.:name)) in text with what lookup
// answers. A rendered value is never scanned again, so a captured value that
// itself spells a reference stays text.
func RenderLocalVars(text string, lookup func(LocalRef) (string, error)) (string, error) {
	if !strings.Contains(text, localVarOpen) {
		return text, nil
	}

	var firstErr error

	out := localVarPattern.ReplaceAllStringFunc(text, func(match string) string {
		value, err := lookup(parseLocalRef(localVarPattern.FindStringSubmatch(match)[1]))
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}

			return match
		}

		return value
	})

	return out, firstErr
}

// LocalRefs lists the ((.:name)) references a step's own fields make — not
// those of the steps nested in it.
func (s Step) LocalRefs() []LocalRef {
	fields := varFields(&s)
	refs := make([]LocalRef, 0, len(fields))

	for _, field := range fields {
		refs = append(refs, LocalRefs(*field.value)...)
	}

	for _, text := range stringsInValue(s.Params) {
		refs = append(refs, LocalRefs(text)...)
	}

	return refs
}

// RenderLocalVars returns s with every ((.:name)) in its var fields and
// params: substituted from lookup, failing on the first reference lookup
// cannot answer.
//
// Slices are cloned before rendering, never written through: s is a copy of
// the config's step, but a slice field still points at the config's own
// array — so rendering through it would substitute into the LOADED pipeline,
// and a long-lived process (steps web) hands that same config to every run.
// The second run would then find no placeholder left, send the first run's
// values, and — because the substituted text is what gets hashed — hash
// identically to it: a false cache hit.
func (s Step) RenderLocalVars(lookup func(LocalRef) (string, error)) (Step, error) {
	if len(s.Messages) > 0 {
		s.Messages = slices.Clone(s.Messages)
	}

	if s.Approval != nil {
		approval := *s.Approval
		s.Approval = &approval
	}

	for _, field := range varFields(&s) {
		rendered, err := RenderLocalVars(*field.value, lookup)
		if err != nil {
			return s, fmt.Errorf("%s: %w", field.name, err)
		}

		*field.value = rendered
	}

	// params: is where a captured version most often belongs — it is what a
	// put hands the resource. The literal text `((version))` used to reach the
	// out: command and publish a release by that name.
	rendered, err := mapStringLeaves("params", s.Params, func(_, text string) (string, error) { return RenderLocalVars(text, lookup) })
	if err != nil {
		return s, fmt.Errorf("params: %w", err)
	}

	s.Params, _ = rendered.(map[string]any)
	// A put's cache key carries params: even when empty, and has always been handed {} here, never null.
	if s.Params == nil {
		s.Params = map[string]any{}
	}

	return s, nil
}

// stringsInValue walks a decoded YAML value — a params: mapping, a nested
// list, a scalar — and returns every string in it.
func stringsInValue(value any) []string {
	var texts []string

	_, _ = mapStringLeaves("", value, func(_, leaf string) (string, error) {
		texts = append(texts, leaf)

		return leaf, nil
	})

	return texts
}

// LocalValue is the text ref names inside value: its fields followed through
// mappings, a string as itself and anything else as JSON — a number, true,
// null, or a whole mapping or list.
func LocalValue(value any, ref LocalRef) (string, error) {
	for i, field := range ref.Fields {
		fields, ok := value.(map[string]any)
		if !ok {
			return "", fmt.Errorf("%s: %s has no field %q; it is %s", ref, LocalRef{Root: ref.Root, Fields: ref.Fields[:i]}, field, describeLocal(value))
		}

		value, ok = fields[field]
		if !ok {
			return "", fmt.Errorf("%s: %s has no field %q", ref, LocalRef{Root: ref.Root, Fields: ref.Fields[:i]}, field)
		}
	}

	if text, ok := value.(string); ok {
		return text, nil
	}

	// Not json.Marshal: it writes & < > as \u0026 \u003c \u003e, which is not the text captured, and a masked string would no longer match it.
	var encoded strings.Builder

	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)

	err := encoder.Encode(value)
	if err != nil {
		return "", fmt.Errorf("%s: %w", ref, err)
	}

	return strings.TrimSuffix(encoded.String(), "\n"), nil
}

func describeLocal(value any) string {
	switch value.(type) {
	case string:
		return "plain text"
	case []any:
		return "a list"
	default:
		return "not a mapping"
	}
}

// LocalStrings is every string in a captured value: what masking hides of it.
// A number or a boolean is not hidden, as Concourse's tracker hides only
// strings — masking every 1 a run prints would hide nothing and garble all.
func LocalStrings(value any) []string {
	return stringsInValue(value)
}
