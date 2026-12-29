package pipeline

// An image: tag runs as a hidden registry-image resource (config.ImageResources): checked once when a run starts, its digest filed in version_history, and got under each step that runs it (steps#403).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/merkle"
	rsrc "github.com/jtarchie/steps/internal/resource"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/store"
)

// ImageResolver says which digest an image's tag names right now.
type ImageResolver interface {
	ImageDigest(ctx context.Context, image string) (string, error)
}

// RegistryImageResolver runs the hidden image resource's own registry-image check.
type RegistryImageResolver struct{}

// ImageDigest runs the check the run handed it on ctx.
func (RegistryImageResolver) ImageDigest(ctx context.Context, image string) (string, error) {
	check, ok := ctx.Value(imageCheckKey{}).(func(context.Context) (string, error))
	if !ok {
		return "", fmt.Errorf("image %s: no check to run", image)
	}

	return check(ctx)
}

type (
	imageResolverKey struct{}
	imageCheckKey    struct{}
)

// WithImageResolver has every run under ctx check tags through resolver instead of the registry; a test's seam, never the network.
func WithImageResolver(ctx context.Context, resolver ImageResolver) context.Context {
	return context.WithValue(ctx, imageResolverKey{}, resolver)
}

func imageResolverFrom(ctx context.Context) ImageResolver {
	if resolver, ok := ctx.Value(imageResolverKey{}).(ImageResolver); ok {
		return resolver
	}

	return RegistryImageResolver{}
}

// localDaemon is what the fallback asks of this machine's daemon; a seam so the fallback is tested without one.
type localDaemon interface {
	LocalImage(ctx context.Context, image string) (digest string, registry bool, err error)
	Pull(ctx context.Context, image string) error
}

type shellDaemon struct{}

func (shellDaemon) LocalImage(ctx context.Context, image string) (string, bool, error) {
	return shell.LocalImage(ctx, image) //nolint:wrapcheck // LocalImage names the image
}

func (shellDaemon) Pull(ctx context.Context, image string) error {
	return shell.PrepareImages(ctx, []string{image}) //nolint:wrapcheck // the pull names the image
}

// tagImage is what one hidden image resource resolved to for this run.
type tagImage struct {
	fetched config.Fetched
	// reference is what its steps run, and shown what the transcript prints: the tag with its digest, so pinning is a copy-paste.
	reference, shown string
	notes            []string
	err              error
}

type tagImagesKey struct{}

func withTagImages(ctx context.Context, images map[string]tagImage) context.Context {
	fetched := make(map[string]config.Fetched, len(images))

	for name, image := range images {
		if image.err == nil {
			fetched[name] = image.fetched
		}
	}

	return merkle.WithImages(context.WithValue(ctx, tagImagesKey{}, images), fetched)
}

func tagImagesFrom(ctx context.Context) map[string]tagImage {
	images, _ := ctx.Value(tagImagesKey{}).(map[string]tagImage)

	return images
}

// checkTagImages checks every hidden image resource jobName runs, once for the whole run, and files what the check found. A check that fails never fails the run here: the step's own get row reports it. pull is false for a plan, which may ask but never fetches.
func checkTagImages(ctx context.Context, cfg *config.Config, st store.Versions, jobName string, daemon localDaemon, pull bool) context.Context {
	return checkImageUses(ctx, cfg, st, cfg.ImageUses(jobName), daemon, pull)
}

func checkImageUses(ctx context.Context, cfg *config.Config, st store.Versions, uses []config.ImageUse, daemon localDaemon, pull bool) context.Context {
	if len(uses) == 0 {
		return ctx
	}

	resolver := imageResolverFrom(ctx)
	images := make(map[string]tagImage, len(uses))

	for _, use := range uses {
		resource, err := cfg.FindResource(use.Resource)
		if err != nil {
			images[use.Resource] = tagImage{shown: use.Image, err: err}

			continue
		}

		image := checkTag(ctx, cfg, st, resolver, *resource, use)
		if image.err != nil {
			image = fallBack(ctx, cfg, st, daemon, *resource, use, image.err, pull)
		}

		images[use.Resource] = withReference(image)
	}

	return withTagImages(ctx, images)
}

// checkTag runs the resource's check, as Concourse checks a task's image_resource for every build, and files the digest it found.
func checkTag(ctx context.Context, cfg *config.Config, st store.Versions, resolver ImageResolver, resource config.Resource, use config.ImageUse) tagImage {
	checkCtx, cancel := context.WithTimeout(ctx, resource.CheckLimit())
	defer cancel()

	declared := resource.Source
	resource = withUseLogin(resource, use)

	checkCtx = context.WithValue(checkCtx, imageCheckKey{}, func(ctx context.Context) (string, error) {
		return registryCheck(ctx, cfg, resource)
	})

	digest, err := resolver.ImageDigest(checkCtx, use.Image)
	if err != nil {
		return tagImage{err: err}
	}

	version := map[string]any{"digest": digest}

	if st != nil {
		_, err = st.RecordVersions(ctx, resource.Name, []map[string]any{version}, cfg.VersionHistoryLimit())
		if err != nil {
			slog.WarnContext(ctx, "job.image.record_failed", "image", use.Image, "error", err)
		}
	}

	return tagImage{fetched: config.Fetched{Source: declared, Version: version}, shown: use.Image + "@" + digest}
}

// withUseLogin is resource asked for with the login of the type running it; the filed version keeps the source as declared, so a login moves no cache key.
func withUseLogin(resource config.Resource, use config.ImageUse) config.Resource {
	if use.Username == "" {
		return resource
	}

	resource.Source = maps.Clone(resource.Source)
	resource.Source["username"], resource.Source["password_env"] = use.Username, use.PasswordEnv

	return resource
}

func registryCheck(ctx context.Context, cfg *config.Config, resource config.Resource) (string, error) {
	resourceType, err := cfg.FindResourceType(resource.Type)
	if err != nil {
		return "", err //nolint:wrapcheck // names the type
	}

	versions, err := rsrc.CheckVersions(ctx, rsrc.Call{Config: cfg, Type: *resourceType, Resource: resource})
	if err != nil {
		return "", err //nolint:wrapcheck // the check names the resource
	}

	if len(versions) == 0 {
		return "", errors.New("the check found no digest")
	}

	digest, _ := versions[len(versions)-1]["digest"].(string)

	return digest, nil
}

// fallBack is a check that failed: the digest last filed, as a get builds from recorded history when its refresh fails; else the daemon's own copy, or what it pulls by tag, hashed by the registry digest an online run would use where the copy has one.
func fallBack(ctx context.Context, cfg *config.Config, st store.Versions, daemon localDaemon, resource config.Resource, use config.ImageUse, checkErr error, pull bool) tagImage {
	slog.WarnContext(ctx, "job.image.check_failed", "image", use.Image, "error", checkErr)

	failed := fmt.Sprintf("the registry could not say what %s names (%v)", use.Image, checkErr)

	if st != nil {
		recorded, err := checkedVersions(ctx, st, resource.Name)
		if err == nil && len(recorded) > 0 {
			version := recorded[len(recorded)-1]
			digest, _ := version["digest"].(string)

			return tagImage{fetched: config.Fetched{Source: resource.Source, Version: version}, shown: use.Image + "@" + digest, notes: []string{failed + "; running the digest it last named"}}
		}
	}

	// A worker's daemon cannot be asked before the step reaches it, so a placed-only image runs the tag as that daemon finds it.
	if !use.Local {
		return tagImage{fetched: config.Fetched{Source: resource.Source, Reference: use.Image}, shown: use.Image, notes: []string{failed + "; the worker's daemon pulls the tag"}}
	}

	username, password, err := rsrc.RegistryLogin(ctx, cfg, withUseLogin(resource, use))
	if err == nil && username != "" {
		ctx = shell.WithPullLogin(ctx, use.Image, username, password)
	}

	return localTag(ctx, daemon, resource, use.Image, failed, checkErr, pull)
}

func localTag(ctx context.Context, daemon localDaemon, resource config.Resource, image, failed string, checkErr error, pull bool) tagImage {
	digest, registry, err := daemon.LocalImage(ctx, image)
	if err != nil {
		return tagImage{shown: image, err: fmt.Errorf("image %s: the registry check failed (%w), and the daemon could not be asked: %w", image, checkErr, err)}
	}

	how := "the copy this machine holds"

	if digest == "" && pull {
		pullErr := daemon.Pull(ctx, image)
		if pullErr != nil {
			return tagImage{shown: image, err: fmt.Errorf("image %s: the registry check failed (%w), and the daemon's pull by tag failed too: %w", image, checkErr, pullErr)}
		}

		how = "what the daemon pulled by tag"
		digest, registry, err = daemon.LocalImage(ctx, image)
	}

	if err != nil || digest == "" {
		return tagImage{fetched: config.Fetched{Source: resource.Source, Reference: image}, shown: image, notes: []string{failed + "; running the tag as the daemon finds it"}}
	}

	fetched := config.Fetched{Source: resource.Source, Version: map[string]any{"digest": digest}}
	// An image built here is in no registry: its id is what runs, since no repository serves it by digest.
	if !registry {
		fetched.Reference = digest
	}

	return tagImage{fetched: fetched, shown: image + "@" + digest, notes: []string{failed + "; running " + how}}
}

// withReference fills in the reference the image's steps run, the one config.ResolveArtifactImage builds from what was fetched.
func withReference(image tagImage) tagImage {
	if image.err != nil {
		return image
	}

	image.reference = image.fetched.Reference
	if image.reference == "" {
		image.reference, image.err = config.ImageReference(image.fetched.Source, image.fetched.Version)
	}

	return image
}

// PinTypeImages checks the image: tag the type of each named resource runs from, as Concourse checks a type each time one of its resources is used, and answers cfg with those types running the digest found (steps#404).
func PinTypeImages(ctx context.Context, cfg *config.Config, st store.Versions, resources []string) *config.Config {
	return pinTypeImages(checkImageUses(ctx, cfg, st, cfg.TypeImageUses(resources), shellDaemon{}, true), cfg)
}

// PinServerImages checks the image: tag of each named mcp_servers: entry for a connection made outside a run (a probe, an export), and answers cfg with them running the digest found. It pulls nothing: starting the server does, inside the caller's own timeout.
func PinServerImages(ctx context.Context, cfg *config.Config, st store.Versions, servers ...config.MCPServer) *config.Config {
	var uses []config.ImageUse

	for _, server := range servers {
		if use, ok := cfg.ServerImageUse(server); ok && !slices.Contains(uses, use) {
			uses = append(uses, use)
		}
	}

	return pinTypeImages(checkImageUses(ctx, cfg, st, uses, shellDaemon{}, false), cfg)
}

// PinServerImage is PinServerImages for one server, answered as that server.
func PinServerImage(ctx context.Context, cfg *config.Config, st store.Versions, server config.MCPServer) config.MCPServer {
	pinned, err := PinServerImages(ctx, cfg, st, server).FindMCPServer(server.Name)
	if err != nil {
		return server
	}

	return *pinned
}

// pinTypeImages is cfg with its resource types running what ctx's checks resolved their tags to.
func pinTypeImages(ctx context.Context, cfg *config.Config) *config.Config {
	references := map[string]string{}

	for name, image := range tagImagesFrom(ctx) {
		if image.err == nil {
			references[cfg.WrittenImage(name)] = image.reference
		}
	}

	return cfg.WithTypeImages(references)
}

// recordedTagImages is what a plan knows of jobName's hidden image resources without checking: the digest each last named.
func recordedTagImages(ctx context.Context, cfg *config.Config, st store.Versions, jobName string) context.Context {
	images := map[string]tagImage{}

	for _, use := range cfg.ImageUses(jobName) {
		resource, err := cfg.FindResource(use.Resource)
		if err != nil {
			continue
		}

		recorded, err := checkedVersions(ctx, st, use.Resource)
		if err != nil || len(recorded) == 0 {
			continue
		}

		images[use.Resource] = withReference(tagImage{fetched: config.Fetched{Source: resource.Source, Version: recorded[len(recorded)-1]}})
	}

	return withTagImages(ctx, images)
}

// fetchTagImage is the get a step's image: tag hangs under the step's own row, as Concourse nests a task's image fetch under the task: the digest this run checked, and any fallback it took.
func fetchTagImage(ctx context.Context, cfg *config.Config, jobName string, step config.Step) error {
	if step.Try != nil || len(step.Across) > 0 {
		return nil
	}

	image, ok := tagImagesFrom(ctx)[step.Image]
	if !ok {
		return nil
	}

	written := cfg.WrittenImage(step.Image)

	// Logged as the image's get, not the step it serves, whose identity ctx carries.
	ctx = events.WithLogAttrs(ctx, "index", "", "step", written, "kind", string(config.StepKindGet), "image_for", executedStepName(step))
	started := time.Now()
	mark := publishStarted(ctx, jobName, -1, written, string(config.StepKindGet))
	rowCtx := events.WithStepID(withChildrenOf(ctx, mark), mark.id)

	if image.err == nil {
		notef(rowCtx, "image: %s", image.shown)

		for _, note := range image.notes {
			warnf(rowCtx, "%s", note)
		}
	}

	publishFinished(ctx, jobName, -1, written, string(config.StepKindGet), "", mark, "", started, image.err)

	if image.err != nil {
		return fmt.Errorf("job %q: %w", jobName, image.err)
	}

	return nil
}

// tagFetched is fetched with this run's hidden image resources added, which no get in the build recorded.
func tagFetched(ctx context.Context, fetched map[string]config.Fetched) map[string]config.Fetched {
	for name, image := range tagImagesFrom(ctx) {
		if image.err != nil {
			continue
		}

		if fetched == nil {
			fetched = map[string]config.Fetched{}
		}

		fetched[name] = image.fetched
	}

	return fetched
}

// writtenImage is the tag a run's checked reference came from, so a record of where a step ran names the image as its author wrote it; any other image is itself.
func writtenImage(ctx context.Context, cfg *config.Config, image string) string {
	for name, checked := range tagImagesFrom(ctx) {
		if checked.reference != "" && checked.reference == image {
			return cfg.WrittenImage(name)
		}
	}

	return image
}
