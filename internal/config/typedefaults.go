package config

// The operator's source: defaults by resource type, Concourse's CONCOURSE_BASE_RESOURCE_TYPE_DEFAULTS.

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// TypeDefaults is the source: fields each native type's resources take where they leave them out.
type TypeDefaults map[string]map[string]any

// nativeSource is the shape of a native type's source:, nil for a name that is not one.
//
//nolint:cyclop // one arm per shape
func nativeSource(name string) any {
	switch name {
	case gitType:
		return &GitSource{}
	case slackMentionsType:
		return &SlackMentionsSource{}
	case slackReplyType:
		return &SlackReplySource{}
	case slackReactionType:
		return &SlackReactionSource{}
	case WebhookType:
		return &WebhookSource{}
	case CronType:
		return &CronSource{}
	case RegistryImageType:
		return &RegistryImageSource{}
	case S3Type:
		return &S3Source{}
	case GitHubPRsType:
		return &GitHubPRsSource{}
	case GitHubCommentsType:
		return &GitHubCommentsSource{}
	case GitHubIssuesType:
		return &GitHubIssuesSource{}
	case GitHubReleaseType:
		return &GitHubReleaseSource{}
	case LinearIssuesType:
		return &LinearIssuesSource{}
	case LinearIssueType:
		return &LinearIssueSource{}
	}

	switch {
	case slices.Contains(GitHubTypes(), name):
		return &GitHubPostSource{}
	case slices.Contains(LinearTypes(), name):
		return &LinearPostSource{}
	default:
		return nil
	}
}

// nativeTypes is every type steps ships, sorted.
func nativeTypes() []string {
	names := slices.Concat(slices.Collect(maps.Values(goBackedTypes)), GitHubTypes(), LinearTypes())

	yamlBacked, err := ListBuiltinResourceTypeNames()
	if err == nil {
		names = append(names, yamlBacked...)
	}

	slices.Sort(names)

	return names
}

// Validate refuses a type steps does not ship and a field its source: has no room for, so a slip stops the daemon rather than refusing every pipeline that has such a resource.
func (d TypeDefaults) Validate() error {
	for _, name := range slices.Sorted(maps.Keys(d)) {
		shape := nativeSource(name)
		if shape == nil {
			known := nativeTypes()

			return fmt.Errorf("%q is not a resource type steps ships%s (they are: %s)", name, suggestion(name, known), strings.Join(known, ", "))
		}

		err := decodeSource(d[name], shape)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}

	return nil
}

// applyTypeDefaults runs before validate(), so a field the daemon supplies satisfies a rule that requires it, and into source: itself, so a changed default starts a new version history as it does in Concourse. A type the pipeline declared itself is not the one the defaults are about.
func (c *Config) applyTypeDefaults() {
	for i := range c.Resources {
		c.Resources[i].Source = withDefaults(c.typeDefaults[c.nativeType(c.Resources[i].Type)], c.Resources[i].Source)
	}
}

// imageDefaults is what a registry-image default says of an image: tag's lookup: how to trust a registry, never a login, which is one registry's and would go to whichever each image names.
func (c *Config) imageDefaults() map[string]any {
	trust := maps.Clone(c.typeDefaults[RegistryImageType])
	maps.DeleteFunc(trust, func(field string, _ any) bool { return field != "ca_certs" && field != "insecure" })

	return trust
}
