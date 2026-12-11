package config

// ((var)) interpolation.

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v4"
)

// varPattern matches a ((name)) reference. Concourse's spelling, kept because
// a pipeline moving between the two should not have to be rewritten.
var varPattern = regexp.MustCompile(`\(\(([a-zA-Z0-9_.\-]+)\)\)`) //nolint:gochecknoglobals // compiled once, read-only

// InterpolateVars substitutes ((name)) throughout a pipeline's YAML source,
// before it is parsed.
//
// Textual, not structural, and deliberately so: a var may appear anywhere a
// value does — inside a URI, in the middle of a command, as a whole mapping
// value — and a structural pass would have to enumerate every field that might
// contain one, which is the same list that goes stale every time a field is
// added.
//
// Unknown references are LEFT IN PLACE rather than blanked: blanking would
// turn a mistake into a silently empty string in a command, where leaving it
// lets validateVars name it.
func InterpolateVars(source []byte, vars map[string]string) []byte {
	if len(vars) == 0 {
		return source
	}

	return varPattern.ReplaceAllFunc(source, func(match []byte) []byte {
		name := varPattern.FindSubmatch(match)[1]

		value, ok := vars[string(name)]
		if !ok {
			return match
		}

		return []byte(value)
	})
}

// interpolateSource is InterpolateVars for a whole pipeline file: Concourse substitutes into the parsed document, and text reproduces that for a multi-line value only inside a literal | block (continuation lines indented to its content), so anywhere else it is refused by name and line rather than failing the parse later, as is a single-line value that a plain or quoted landing would read as more than text (landAsText); one trailing newline is dropped first, since a vars file's > or | adds it by default and kept it would end the line the ((name)) sits on.
func interpolateSource(source []byte, label string, vars map[string]string, structured map[string]bool) ([]byte, error) {
	values := make(map[string]string, len(vars))

	for name, value := range vars {
		values[name] = strings.TrimSuffix(value, "\n")
	}

	if len(values) == 0 {
		return source, nil
	}

	var doc yaml.Node

	err := yaml.Unmarshal(source, &doc)
	if err != nil {
		return InterpolateVars(source, values), nil //nolint:nilerr // a source with no structure to judge a var by is substituted as text, as it always was, and its parse after substitution reports the error
	}

	raw := rawSource{text: source, label: label, lines: lineStarts(source), doc: &doc}
	raw.nodes = sourceNodes(&doc, source, raw.lines)

	var out bytes.Buffer

	last := 0

	for _, match := range varPattern.FindAllSubmatchIndex(source, -1) {
		name := string(source[match[2]:match[3]])

		value, ok := values[name]
		if !ok {
			continue
		}

		if structured[name] {
			err = raw.landStructured(name, match[0])
		} else {
			value, err = raw.land(name, value, match[0], match[1])
		}

		if err != nil {
			return nil, err
		}

		out.Write(source[last:match[0]])
		out.WriteString(value)

		last = match[1]
	}

	out.Write(source[last:])

	return out.Bytes(), nil
}

// rawSource is a pipeline file before substitution, with where its lines and nodes start.
type rawSource struct {
	text  []byte
	label string
	lines []int
	nodes []sourceNode
	doc   *yaml.Node
}

// at is the line (1-based) holding offset and the innermost node there.
func (r rawSource) at(offset int) (int, sourceNode) {
	line := sort.Search(len(r.lines), func(i int) bool { return r.lines[i] > offset })
	at := sort.Search(len(r.nodes), func(i int) bool { return r.nodes[i].offset > offset }) - 1

	var held sourceNode
	if at >= 0 {
		held = r.nodes[at]
	}

	return line, held
}

// land is value as it goes in place of the ((name)) at start:end, or an error naming why it cannot.
func (r rawSource) land(name, value string, start, end int) (string, error) {
	if strings.Contains(value, "\n") {
		return r.landInBlock(name, value, start)
	}

	return value, r.landAsText(name, value, start, end)
}

// landStructured refuses a list or map from a vars file anywhere but a whole plain value: there its JSON is one flow collection, exactly what the operator wrote, and inside text, a quote, a key or a block it would be neither the structure nor the text. A comment carries it as it carries any single line.
func (r rawSource) landStructured(name string, offset int) error {
	line, held := r.at(offset)
	ref := "((" + name + "))"

	if held.node == nil || !strings.Contains(held.node.Value, ref) {
		return nil
	}

	if !held.key && held.node.Kind == yaml.ScalarNode && held.node.Style == 0 && held.node.Value == ref {
		return nil
	}

	return fmt.Errorf("%s:%d: var %q is a list or map in the vars file, used %s: a structured value lands only as a whole plain value (key: ((%s))); use it there, or give it a string value", r.label, line, name, held.describe(name), name)
}

// landAsText refuses a single-line value that, put in place of the ((name)) at start:end of a plain or quoted scalar, would parse as anything but that scalar with the text in it: Concourse's structural substitution keeps any value one scalar, and text only does when YAML reads it as text there. A quoted string reads its own quote (and, double-quoted, a backslash) as syntax, so it is judged too; a block or a comment carries any single line.
func (r rawSource) landAsText(name, value string, start, end int) error {
	line, held := r.at(start)

	ref := "((" + name + "))"
	if held.node == nil || held.node.Kind != yaml.ScalarNode || !strings.Contains(held.node.Value, ref) ||
		held.node.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		return nil
	}

	quoted := held.node.Style&(yaml.SingleQuotedStyle|yaml.DoubleQuotedStyle) != 0

	// The source splices this occurrence, so the value must too; one past the value's last is in a comment after it.
	nth := strings.Count(string(r.text[held.offset:start]), ref)

	parts := strings.Split(held.node.Value, ref)
	if nth >= len(parts)-1 {
		return nil
	}

	want := strings.Join(parts[:nth+1], ref) + value + strings.Join(parts[nth+1:], ref)
	if !quoted {
		// A plain scalar never keeps surrounding blanks, so an empty value or one ending in a space is still the same text.
		want = strings.Trim(want, " \t")
	}

	var after yaml.Node

	err := yaml.Unmarshal(slices.Concat(r.text[:start], []byte(value), r.text[end:]), &after)
	if err == nil && sameTree(r.doc, &after, held.node, want) {
		return nil
	}

	if quoted {
		return fmt.Errorf("%s:%d: var %q has a value YAML would read as more than text, used %s: substitution is textual, so the value's own quote or backslash is read as YAML; put the ((%s)) in a | block, or change the value", r.label, line, name, held.describe(name), name)
	}

	return fmt.Errorf("%s:%d: var %q has a value YAML would read as more than text, used %s: substitution is textual, so put the ((%s)) in quotes or a | block, or change the value; a list or map meant as one goes in a --vars-file unquoted", r.label, line, name, held.describe(name), name)
}

// sameTree reports whether after has before's shape and values, target's value being want.
func sameTree(before, after, target *yaml.Node, want string) bool {
	value := before.Value
	if before == target {
		value = want
	}

	if before.Kind != after.Kind || value != after.Value || len(before.Content) != len(after.Content) {
		return false
	}

	for i := range before.Content {
		if !sameTree(before.Content[i], after.Content[i], target, want) {
			return false
		}
	}

	return true
}

// landInBlock is a multi-line value indented for the | block holding the ((name)) at offset, or an error naming where it was used instead.
func (r rawSource) landInBlock(name string, value string, offset int) (string, error) {
	line, held := r.at(offset)

	indent, ok := literalIndent(held.node, r.text, r.lines, line)
	if !ok {
		return "", fmt.Errorf("%s:%d: var %q has a multi-line value, used %s: use it inside a | block, or give it a single-line value", r.label, line, name, held.describe(name))
	}

	parts := strings.Split(value, "\n")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.Repeat(" ", indent) + parts[i]
		}
	}

	return strings.Join(parts, "\n"), nil
}

// sourceNode is a node of the raw source and the byte offset it starts at.
type sourceNode struct {
	node   *yaml.Node
	key    bool
	offset int
}

// describe names the context a ((name)) sits in for an error, falling back to "outside any value" when the node nearest before it does not hold it, which is a comment.
func (n sourceNode) describe(name string) string {
	switch {
	case n.node == nil || !strings.Contains(n.node.Value, "(("+name+"))"):
		return "outside any value"
	case n.key:
		return "in a mapping key"
	case n.node.Style&yaml.FoldedStyle != 0:
		return "in a folded > block"
	case n.node.Style&(yaml.SingleQuotedStyle|yaml.DoubleQuotedStyle) != 0:
		return "in a quoted string"
	default:
		return "in a plain value"
	}
}

// lineStarts is the byte offset of each line of source; line n (1-based) starts at lines[n-1].
func lineStarts(source []byte) []int {
	lines := []int{0}

	for i, b := range source {
		if b == '\n' {
			lines = append(lines, i+1)
		}
	}

	return lines
}

// sourceNodes lists every node of doc in source order, a container before the first child that starts where it does, so the last node starting at or before a position is the innermost one there.
func sourceNodes(doc *yaml.Node, source []byte, lines []int) []sourceNode {
	var nodes []sourceNode

	var walk func(n *yaml.Node, key bool)

	walk = func(n *yaml.Node, key bool) {
		if n.Line > 0 && n.Line <= len(lines) {
			start := lines[n.Line-1]
			offset := start

			for col := 1; col < n.Column && offset < len(source); col++ {
				_, width := utf8.DecodeRune(source[offset:])
				offset += width
			}

			nodes = append(nodes, sourceNode{node: n, key: key, offset: offset})
		}

		for i, child := range n.Content {
			walk(child, n.Kind == yaml.MappingNode && i%2 == 0)
		}
	}

	walk(doc, false)

	return nodes
}

// literalIndent is the content indentation of the | block holding line, or false when line is not inside one's text: every line from the header down to it must be blank or indented at least that far, or the block ended before it.
func literalIndent(n *yaml.Node, source []byte, lines []int, line int) (int, bool) {
	if n == nil || n.Style&yaml.LiteralStyle == 0 {
		return 0, false
	}

	text := func(l int) string {
		end := len(source)
		if l < len(lines) {
			end = lines[l]
		}

		return strings.TrimRight(string(source[lines[l-1]:end]), "\r\n")
	}

	leading := func(s string) int { return len(s) - len(strings.TrimLeft(s, " ")) }

	indent := -1

	for l := n.Line + 1; l <= line; l++ {
		if strings.TrimSpace(text(l)) == "" {
			continue
		}

		if indent < 0 {
			first := ""

			for v := range strings.SplitSeq(n.Value, "\n") {
				if strings.TrimSpace(v) != "" {
					first = v

					break
				}
			}

			indent = leading(text(l)) - leading(first)
		}

		if leading(text(l)) < indent {
			return 0, false
		}
	}

	return indent, indent >= 0
}

// UnresolvedVars lists every ((name)) still present in a value, sorted.
func UnresolvedVars(value string) []string {
	matches := varPattern.FindAllStringSubmatch(value, -1)

	seen := map[string]bool{}
	names := make([]string, 0, len(matches))

	for _, match := range matches {
		if !seen[match[1]] {
			seen[match[1]] = true
			names = append(names, match[1])
		}
	}

	slices.Sort(names)

	return names
}

// RenderVars substitutes ((name)) in a single value from a var map, leaving
// unknown references in place.
func RenderVars(value string, vars map[string]string) string {
	if value == "" || !strings.Contains(value, "((") {
		return value
	}

	return string(InterpolateVars([]byte(value), vars))
}
