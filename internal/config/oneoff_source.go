package config

// steps#345: the one-off copy of a set pipeline, as source text, because the revision's source is what a restart parses again; an edit made to the parsed Config would be gone after one.

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"go.yaml.in/yaml/v4"
)

// OneOffEdit is what a copy changes: the jobs it keeps, the source: fields it replaces, and per kept job the version a get of a resource takes in place of a passed: on a job the copy dropped.
type OneOffEdit struct {
	Jobs     []string
	Sources  map[string]map[string]string
	Versions map[string]map[string]map[string]any
}

// EditOneOffSource applies edit to a pipeline's source text, which is what a copied one-off's revision holds.
func EditOneOffSource(source string, edit OneOffEdit) (string, error) {
	var doc yaml.Node

	err := yaml.Unmarshal([]byte(source), &doc)
	if err != nil {
		return "", fmt.Errorf("could not read the pipeline: %w", err)
	}

	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return "", errors.New("the pipeline is not a mapping")
	}

	root := doc.Content[0]

	err = overrideSources(root, edit.Sources)
	if err != nil {
		return "", err
	}

	keepJobs(root, edit)

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return "", fmt.Errorf("could not write the one-off: %w", err)
	}

	return string(out), nil
}

func overrideSources(root *yaml.Node, sources map[string]map[string]string) error {
	found := map[string]bool{}

	for _, resource := range entries(mapValue(root, "resources")) {
		name := scalar(mapValue(resource, "name"))

		fields, ok := sources[name]
		if !ok {
			continue
		}

		found[name] = true

		src := ownMapValue(resource, "source")
		if src == nil {
			src = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setMapValue(resource, "source", src)
		}

		if src.Kind != yaml.MappingNode {
			return fmt.Errorf("resource %q: its source: is not a mapping, so it has no field to replace", name)
		}

		// A plain string, as fly's -v is: a branch named 123 must stay a string, and a resource reads every field as text anyway.
		for _, field := range slices.Sorted(maps.Keys(fields)) {
			setMapValue(src, field, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fields[field]})
		}
	}

	for _, name := range slices.Sorted(maps.Keys(sources)) {
		if !found[name] {
			return fmt.Errorf("--source %s: the pipeline has no resource named %q", name, name)
		}
	}

	return nil
}

func keepJobs(root *yaml.Node, edit OneOffEdit) {
	jobs := mapValue(root, "jobs")
	if jobs == nil || jobs.Kind != yaml.SequenceNode {
		return
	}

	kept := jobs.Content[:0]

	for _, job := range jobs.Content {
		name := scalar(mapValue(job, "name"))
		if !slices.Contains(edit.Jobs, name) {
			continue
		}

		repointGets(job, edit.Jobs, edit.Versions[name])

		kept = append(kept, job)
	}

	jobs.Content = kept
}

// repointGets walks every mapping under a job, since a get may sit in any block or hook, and takes each passed: job the copy dropped off the get, pinning the get to the version that job passed instead.
func repointGets(node *yaml.Node, keep []string, versions map[string]map[string]any) {
	for _, child := range node.Content {
		repointGets(child, keep, versions)
	}

	if node.Kind != yaml.MappingNode || mapValue(node, "get") == nil || !dropUpstreams(node, keep) {
		return
	}

	resource := scalar(mapValue(node, "resource"))
	if resource == "" {
		resource = scalar(mapValue(node, "get"))
	}

	version, ok := versions[resource]
	if own := mapValue(node, "version"); !ok || (own != nil && own.Kind == yaml.MappingNode) {
		return
	}

	pinned := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for _, field := range slices.Sorted(maps.Keys(version)) {
		pinned.Content = append(pinned.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: field},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprint(version[field])})
	}

	setMapValue(node, "version", pinned)
}

// dropUpstreams takes the jobs not kept off a get's passed:, the key too once none is left, and reports whether it took any.
func dropUpstreams(get *yaml.Node, keep []string) bool {
	passed := ownMapValue(get, "passed")
	if passed == nil || passed.Kind != yaml.SequenceNode {
		return false
	}

	kept := slices.DeleteFunc(slices.Clone(passed.Content), func(upstream *yaml.Node) bool { return !slices.Contains(keep, scalar(upstream)) })
	if len(kept) == len(passed.Content) {
		return false
	}

	passed.Content = kept
	if len(kept) == 0 {
		deleteMapKey(get, "passed")
	}

	return true
}

func entries(node *yaml.Node) []*yaml.Node {
	if node == nil || node.Kind != yaml.SequenceNode {
		return nil
	}

	return node.Content
}

func scalar(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.ScalarNode {
		return ""
	}

	return node.Value
}

func resolveAlias(node *yaml.Node) *yaml.Node {
	for node != nil && node.Kind == yaml.AliasNode {
		node = node.Alias
	}

	return node
}

func mapValue(node *yaml.Node, key string) *yaml.Node {
	node = resolveAlias(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}

	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return resolveAlias(node.Content[i+1])
		}
	}

	return nil
}

// ownMapValue is mapValue for a node about to be edited: an alias is copied in place first, so the edit lands on this entry and not on every other the anchor is shared with.
func ownMapValue(node *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value != key {
			continue
		}

		if node.Content[i+1].Kind == yaml.AliasNode {
			node.Content[i+1] = deepCopy(resolveAlias(node.Content[i+1]))
		}

		return node.Content[i+1]
	}

	return nil
}

func deepCopy(node *yaml.Node) *yaml.Node {
	var copied yaml.Node
	if node != nil {
		copied = *node
	}

	copied.Anchor = ""
	children := copied.Content
	copied.Content = make([]*yaml.Node, len(children))

	for i, child := range children {
		copied.Content[i] = deepCopy(resolveAlias(child))
	}

	return &copied
}

func setMapValue(node *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			node.Content[i+1] = value

			return
		}
	}

	node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

func deleteMapKey(node *yaml.Node, key string) {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			node.Content = slices.Delete(node.Content, i, i+2)

			return
		}
	}
}

// SourceFields is each resource's source: keys as the pipeline's text sets them, anchors followed; a source that does not parse sets none.
func SourceFields(source string) map[string]map[string]bool {
	var doc yaml.Node

	_ = yaml.Unmarshal([]byte(source), &doc)

	set := map[string]map[string]bool{}

	if len(doc.Content) == 0 {
		return set
	}

	for _, resource := range entries(mapValue(doc.Content[0], "resources")) {
		fields := map[string]bool{}

		if src := mapValue(resource, "source"); src != nil && src.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(src.Content); i += 2 {
				fields[src.Content[i].Value] = true
			}
		}

		set[scalar(mapValue(resource, "name"))] = fields
	}

	return set
}
