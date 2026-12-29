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
	// Username and PasswordEnv are the login of the resource type running the tag, for the check: a private type's tag asked for anonymously is never found.
	Username, PasswordEnv string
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

// desugarTagImages turns each tag a task or agent step in a job's plan runs (after its tasks:/agents: entry) into a hidden registry-image resource, and points the step's image: at it, so the run checks the tag, gets its digest and runs that. Skipped when the pipeline replaces the built-in registry-image type, whose source the hidden resource would no longer mean.
func (c *Config) desugarTagImages() {
	if c.nativeType(RegistryImageType) != RegistryImageType {
		return
	}

	// A type, a server and an export keep their tag as written, which names what a resource's history belongs to; a run, poll or call swaps in the digest.
	for _, image := range c.keptImages() {
		c.declareImage(image)
	}

	for j := range c.Jobs {
		point := c.pointAtHiddenImage(c.lazyImageArtifacts(c.Jobs[j]))

		for i := range c.Jobs[j].Plan {
			_ = visitStepTree("", &c.Jobs[j].Plan[i], point)
		}

		_ = c.Jobs[j].Hooks.Each(func(_ string, hook *Step) error { return visitStepTree("", hook, point) })
	}
}

func (c *Config) pointAtHiddenImage(isArtifact func(string) bool) func(string, *Step) error {
	return func(_ string, step *Step) error {
		if image := c.SourceImage(*step); !isArtifact(image) {
			if name, ok := c.declareImage(image); ok {
				step.Image = name
			}
		}

		return nil
	}
}

func (c *Config) keptImages() []string {
	images := make([]string, 0, len(c.ResourceTypes)+len(c.MCPServers)+len(c.MCPExports))

	for _, resourceType := range c.ResourceTypes {
		images = append(images, resourceType.Image)
	}

	for _, server := range c.MCPServers {
		images = append(images, server.Image)
	}

	for _, export := range c.MCPExports {
		images = append(images, export.Image)

		for _, spec := range export.Tools {
			agent, err := c.FindAgent(spec.Agent)
			if err == nil && agent != nil {
				images = append(images, agent.Image)
			}
		}
	}

	return images
}

// declareImage makes image's hidden resource, once, and answers its name; ok is false for an image no check looks up.
func (c *Config) declareImage(image string) (string, bool) {
	repository, tag, ok := splitTag(image)
	if !ok || !LooksUpTag(image) {
		return "", false
	}

	name := ImageResourceName(image)

	if !slices.ContainsFunc(c.imageResources, func(r Resource) bool { return r.Name == name }) {
		c.imageResources = append(c.imageResources, Resource{
			Name: name, Type: RegistryImageType, Source: withDefaults(c.imageDefaults(), map[string]any{"repository": repository, "tag": tag}), CheckTimeout: imageResourceCheckTimeout,
		})
	}

	return name, true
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

	var resources []string

	_ = job.visitSteps(func(_ string, step *Step) error {
		resources = append(resources, step.GetResourceName(), step.PutResourceName())

		return nil
	})

	logins := map[string]ImageUse{}

	for _, use := range c.TypeImageUses(resources) {
		local[use.Resource] = true
		logins[use.Resource] = use
	}

	for _, server := range c.MCPServers {
		if reached, _ := c.jobReachesMCPServer(*job, server.Name); reached && c.keptImage(server.Image) != "" {
			local[c.keptImage(server.Image)] = true
		}
	}

	uses := make([]ImageUse, 0, len(local))
	for _, name := range slices.Sorted(maps.Keys(local)) {
		login := logins[name]
		uses = append(uses, ImageUse{Resource: name, Image: c.WrittenImage(name), Local: local[name], Username: login.Username, PasswordEnv: login.PasswordEnv})
	}

	return uses
}

// TypeImageUses are the hidden image resources the types of the named resources run from, sorted by name; a name that is no resource, or whose type runs no looked-up tag, adds none.
func (c *Config) TypeImageUses(resources []string) []ImageUse {
	names := map[string]ImageUse{}

	for _, name := range resources {
		resource, err := c.FindResource(name)
		if name == "" || err != nil {
			continue
		}

		resourceType, err := c.FindResourceType(resource.Type)
		if err != nil {
			continue
		}

		c.addTypeImages(names, *resourceType)
	}

	uses := make([]ImageUse, 0, len(names))

	for _, name := range slices.Sorted(maps.Keys(names)) {
		use := names[name]
		use.Resource, use.Image, use.Local = name, c.WrittenImage(name), true
		uses = append(uses, use)
	}

	return uses
}

// addTypeImages adds the looked-up tags one type runs from to uses, keeping the first login a shared tag came with.
func (c *Config) addTypeImages(uses map[string]ImageUse, resourceType ResourceType) {
	if hidden := c.keptImage(resourceType.Image); hidden != "" {
		use := uses[hidden]
		if use.Username == "" {
			use.Username, use.PasswordEnv = resourceType.PullLogin()
		}

		uses[hidden] = use
	}

	if resourceType.Config.MCP == nil {
		return
	}

	server, err := c.FindMCPServer(resourceType.Config.MCP.Server)
	if err != nil {
		return
	}

	if hidden := c.keptImage(server.Image); hidden != "" {
		use := uses[hidden]
		uses[hidden] = use
	}
}

// keptImage is the hidden resource of a tag whose owner keeps it as written (a resource type, an mcp_servers: entry, an MCP export), or "" for an image no run looks up.
func (c *Config) keptImage(image string) string {
	hidden := ImageResourceName(image)
	if image == "" || !slices.ContainsFunc(c.imageResources, func(r Resource) bool { return r.Name == hidden }) {
		return ""
	}

	return hidden
}

// ServerImageUse is the hidden image resource an mcp_servers: entry's command runs in, if its image: is a tag a check looks up.
func (c *Config) ServerImageUse(server MCPServer) (ImageUse, bool) {
	return c.ExportImageUse(server.Image)
}

// ExportServers are the mcp_servers: entries an export's tools reach, itself or through the agents it hands work to.
func (c *Config) ExportServers(export MCPExport) []MCPServer {
	var agents []string

	for _, spec := range export.Tools {
		if spec.Agent != "" {
			agents = append(agents, spec.Agent)
		}
	}

	granted := slices.Clone(export.Tools)

	for _, name := range c.withSubAgents(agents) {
		agent, err := c.FindAgent(name)
		if err == nil && agent != nil {
			granted = append(granted, agent.Tools...)
		}
	}

	return slices.DeleteFunc(slices.Clone(c.MCPServers), func(server MCPServer) bool { return !grantsMCPServer(granted, server.Name) })
}

// ResourceTypeImage is the image: the named resource's type runs from as the pipeline wrote it, and the hidden resource filing the digests its tag has named; both empty for a type on no image, hidden alone for one nothing looks up.
func (c *Config) ResourceTypeImage(resource string) (image, hidden string) {
	found, err := c.FindResource(resource)
	if err != nil {
		return "", ""
	}

	resourceType, err := c.FindResourceType(found.Type)
	if err != nil {
		return "", ""
	}

	return resourceType.Image, c.keptImage(resourceType.Image)
}

// ExportImageUse is the hidden image resource an MCP export's commands run from, if its image: is a tag a check looks up.
func (c *Config) ExportImageUse(image string) (ImageUse, bool) {
	hidden := c.keptImage(image)

	return ImageUse{Resource: hidden, Image: image, Local: true}, hidden != ""
}

// WithTypeImages is c with each resource type and mcp_servers: entry whose image: tag is a key of references running that reference instead, a type's tag kept as what its resources' history belongs to; c itself when none is.
func (c *Config) WithTypeImages(references map[string]string) *Config {
	if !slices.ContainsFunc(c.ResourceTypes, func(rt ResourceType) bool { return references[rt.Image] != "" }) &&
		!slices.ContainsFunc(c.MCPServers, func(server MCPServer) bool { return references[server.Image] != "" }) {
		return c
	}

	pinned := *c
	pinned.ResourceTypes = slices.Clone(c.ResourceTypes)
	pinned.MCPServers = slices.Clone(c.MCPServers)

	for i, resourceType := range pinned.ResourceTypes {
		if reference := references[resourceType.Image]; reference != "" {
			pinned.ResourceTypes[i].ImageTag, pinned.ResourceTypes[i].Image = resourceType.Image, reference
		}
	}

	for i, server := range pinned.MCPServers {
		if reference := references[server.Image]; reference != "" {
			pinned.MCPServers[i].Image = reference
		}
	}

	return &pinned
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
