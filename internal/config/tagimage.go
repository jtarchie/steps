package config

// A step's image: tag, run as a hidden registry-image resource the step gets (steps#403): its versions are the digests the tag has named, kept in version_history like any resource's.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// ImageResourcePrefix begins every hidden image resource's name, and no pipeline may name a resource or a get with it (validateImageResourceNames).
const ImageResourcePrefix = "steps.image."

// imageResourceCheckTimeout bounds the hidden resource's check, so a registry that never answers costs a run its fallback, not an hour.
const imageResourceCheckTimeout = "30s"

var unsafeNameRunes = regexp.MustCompile(`[^A-Za-z0-9._-]+`) //nolint:gochecknoglobals // static, read-only

// ImageUse is one hidden image resource a job's steps run, the image as the pipeline wrote it, and whether any step using it runs on this machine.
type ImageUse struct {
	Resource string
	Image    string
	Local    bool
}

// LooksUpTag reports whether image is a tag a run looks up: not empty, not pinned with @, not a template or a ((.:name)) a load_var: fills in.
func LooksUpTag(image string) bool {
	return image != "" && !strings.Contains(image, "@") && !strings.Contains(image, "{{") && !strings.Contains(image, "((")
}

// ImageResourceName is the hidden resource an image: tag becomes: readable, and suffixed with a hash so two images the sanitizing folds together stay apart.
func ImageResourceName(image string) string {
	sum := sha256.Sum256([]byte(image))

	return ImageResourcePrefix + unsafeNameRunes.ReplaceAllString(image, "-") + "." + hex.EncodeToString(sum[:4])
}

// splitTag is image's repository and tag, "" for an image that names none; ok is false for a value no registry-image source can hold.
func splitTag(image string) (string, string, bool) {
	repository, tag := image, ""

	if colon := strings.LastIndex(image, ":"); colon > strings.LastIndex(image, "/") {
		repository, tag = image[:colon], image[colon+1:]
	}

	_, err := ParseRegistryImageSource(map[string]any{"repository": repository, "tag": tag})

	return repository, tag, err == nil && !strings.HasSuffix(image, ":")
}

// desugarTagImages turns each tag a task or agent step in a job's plan runs (after its tasks:/agents: entry) into a hidden registry-image resource, and points the step's image: at it, so the run checks the tag, gets its digest and runs that. A job-level hook keeps its tag: it is no build's step and has no get to name. Skipped when the pipeline replaces the built-in registry-image type, whose source the hidden resource would no longer mean.
func (c *Config) desugarTagImages() {
	if c.nativeType(RegistryImageType) != RegistryImageType {
		return
	}

	seen := map[string]bool{}

	for j := range c.Jobs {
		isArtifact := c.lazyImageArtifacts(c.Jobs[j])

		for i := range c.Jobs[j].Plan {
			_ = visitStepTree("", &c.Jobs[j].Plan[i], func(_ string, step *Step) error {
				image := c.SourceImage(*step)
				if !LooksUpTag(image) || isArtifact(image) {
					return nil
				}

				repository, tag, ok := splitTag(image)
				if !ok {
					return nil
				}

				name := ImageResourceName(image)
				step.Image = name

				if !seen[name] {
					seen[name] = true
					c.imageResources = append(c.imageResources, Resource{
						Name: name, Type: RegistryImageType, Source: map[string]any{"repository": repository, "tag": tag}, CheckTimeout: imageResourceCheckTimeout,
					})
				}

				return nil
			})
		}
	}
}

// SourceImage is the image step runs in as the pipeline wrote it: its own image:, else its tasks:/agents: entry's. "" for a step that runs none, or is no task or agent.
func (c *Config) SourceImage(step Step) string {
	switch kind, _ := step.Kind(); kind { //nolint:exhaustive // only a task or an agent runs in an image of its own
	case StepKindTask:
		rt, err := c.ResolveTask(step)
		if err != nil {
			return ""
		}

		return rt.Image
	case StepKindAgent:
		ri, err := c.ResolveAgentInvocation(step)
		if err != nil {
			return ""
		}

		return ri.Image
	default:
		return ""
	}
}

// ImageResources are the hidden resources the pipeline's image: tags became: in no resource list, graph or poll, but found by name like any resource.
func (c *Config) ImageResources() []Resource {
	return slices.Clone(c.imageResources)
}

// WrittenImage is the image: tag a hidden image resource stands for, as the pipeline wrote it; name itself for any other.
func (c *Config) WrittenImage(name string) string {
	for _, resource := range c.imageResources {
		if resource.Name != name {
			continue
		}

		repository, _ := resource.Source["repository"].(string)
		if tag, _ := resource.Source["tag"].(string); tag != "" {
			return repository + ":" + tag
		}

		return repository
	}

	return name
}

// ImageUses are the hidden image resources jobName's steps run, sorted by name.
func (c *Config) ImageUses(jobName string) []ImageUse {
	job, err := c.FindJob(jobName)
	if err != nil {
		return nil
	}

	local := map[string]bool{}

	_ = job.visitSteps(func(_ string, step *Step) error {
		if strings.HasPrefix(step.Image, ImageResourcePrefix) {
			local[step.Image] = local[step.Image] || len(step.Tags) == 0
		}

		return nil
	})

	uses := make([]ImageUse, 0, len(local))
	for _, name := range slices.Sorted(maps.Keys(local)) {
		uses = append(uses, ImageUse{Resource: name, Image: c.WrittenImage(name), Local: local[name]})
	}

	return uses
}

// validateImageResourceNames keeps the hidden resources' prefix out of every name a pipeline writes, so no resource or get of its own can be mistaken for one.
func (c *Config) validateImageResourceNames() error {
	for _, resource := range c.Resources {
		if strings.HasPrefix(resource.Name, ImageResourcePrefix) {
			return fmt.Errorf("resource %q: a name beginning %q is reserved for the resource steps makes of a step's image: tag", resource.Name, ImageResourcePrefix)
		}
	}

	for _, job := range c.Jobs {
		err := job.visitSteps(func(label string, step *Step) error {
			if strings.HasPrefix(step.Get, ImageResourcePrefix) {
				return fmt.Errorf("%s: get %q: a name beginning %q is reserved for the resource steps makes of a step's image: tag", label, step.Get, ImageResourcePrefix)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}
