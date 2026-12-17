package dockerapi

// Making sure an image is on the daemon.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/client"
)

// ImagePresent reports whether the daemon already holds image.
//
// A local call, which is what makes it worth asking before every pull: a warm
// daemon costs milliseconds and no network. It is also what keeps a
// locally-BUILT image working — one that exists in no registry is found here,
// so nothing is pulled and nothing 404s.
//
// Two answers mean absent, and the second is easy to miss: an image name that is not a reference at all ("--privileged", "NOT A REF") is decided HERE, with the daemon's own invalid-argument answer kept only as a backstop for a grammar stricter than this one. Reading that as present pushes the failure into whichever step first needs it, reported as a container that would not start; reading it as absent sends it to the pull, which names the value and fails startup. The docker CLI behaves the same way, because `docker image inspect` exits nonzero for both.
//
// Anything else — a daemon that is unreachable or unwell — is reported as
// present, deliberately. That is a problem the pull would hit too, and the
// pull says so far better than a message synthesised here would.
func (c *Client) ImagePresent(ctx context.Context, image string) bool {
	// Parsed here rather than left to the daemon's status code: dockerd calls an unparseable name a 400, podman's compat API calls it a 500, and a 500 is indistinguishable from the unwell daemon the rule below reads as present.
	_, err := reference.ParseAnyReference(image)
	if err != nil {
		return false
	}

	_, err = c.api.ImageInspect(ctx, image)
	if err == nil {
		return true
	}

	return !errdefs.IsNotFound(err) && !errdefs.IsInvalidArgument(err)
}

// ImageDigest is what image names on this daemon: the registry's content digest when it was pulled, the daemon's own image id when it was built here and exists in no registry. Empty when the daemon cannot say — a record of what ran, never a reason to fail it.
func (c *Client) ImageDigest(ctx context.Context, image string) string {
	inspected, err := c.api.ImageInspect(ctx, image)
	if err != nil {
		return ""
	}

	return pickDigest(image, inspected.RepoDigests, inspected.ID)
}

// RegistryDigest is the registry digest image was pulled under on this daemon, for the repository image names, and false for an image it holds none of (absent, or built here and never pulled).
func (c *Client) RegistryDigest(ctx context.Context, image string) (string, bool) {
	inspected, err := c.api.ImageInspect(ctx, image)
	if err != nil {
		return "", false
	}

	digest := ownDigest(image, inspected.RepoDigests)

	return digest, digest != ""
}

// ownDigest is the digest repoDigests holds for image's own repository: another repository's, written after image's name, names a manifest that repository need not hold.
func ownDigest(image string, repoDigests []string) string {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return ""
	}

	for _, entry := range repoDigests {
		held, err := reference.ParseNormalizedNamed(entry)
		if err != nil || held.Name() != named.Name() {
			continue
		}

		canonical, ok := held.(reference.Canonical)
		if ok {
			return canonical.Digest().String()
		}
	}

	return ""
}

// LocalID is the daemon's own id for image, "" when it holds none.
func (c *Client) LocalID(ctx context.Context, image string) string {
	inspected, err := c.api.ImageInspect(ctx, image)
	if err != nil {
		return ""
	}

	return inspected.ID
}

// pickDigest prefers a registry digest: the image id differs between daemons holding the same pulled image, the registry digest does not. One image id can carry digests from several repositories (a mirror, a re-push), which need not be the same manifest, so the repository the step named wins.
func pickDigest(image string, repoDigests []string, id string) string {
	want := ""

	named, err := reference.ParseNormalizedNamed(image)
	if err == nil {
		want = named.Name()
	}

	first := ""

	for _, entry := range repoDigests {
		named, err := reference.ParseNormalizedNamed(entry)
		if err != nil {
			continue
		}

		canonical, ok := named.(reference.Canonical)
		if !ok {
			continue
		}

		if want != "" && named.Name() == want {
			return canonical.Digest().String()
		}

		first = cmp.Or(first, canonical.Digest().String())
	}

	return cmp.Or(first, id)
}

// IsImageNotFound reports whether err is the daemon saying it does not have
// the image asked for.
//
// Exported because creating a container is the one place a caller has to act
// on it rather than report it: `docker run` pulled implicitly, and the engine
// API does not, so the caller restores that by pulling and asking again.
func IsImageNotFound(err error) bool {
	return errdefs.IsNotFound(err)
}

// IsNotFound reports a daemon answering that the thing asked about does not exist.
func IsNotFound(err error) bool { return errdefs.IsNotFound(err) }

// Pull fetches image, reporting the daemon's progress to progress.
//
// The reporting is not decoration. An image pull is minutes of silence
// otherwise, and it happens at startup where the operator is the only
// audience — the same reason the docker CLI draws one and the same reason this
// is not routed through a logger.
//
// The errors are the subtle part: a pull reports failure INSIDE the stream
// rather than on the HTTP call, so a caller that only checked what ImagePull
// returned would read "repository does not exist" as a successful pull and
// fail later, in a step, on an image that was never fetched.
func (c *Client) Pull(ctx context.Context, image string, progress io.Writer) error {
	_, login := pullLogins(ctx)[image]

	response, err := c.api.ImagePull(ctx, image, client.ImagePullOptions{
		RegistryAuth: registryAuth(ctx, image),
	})
	if err != nil {
		return fmt.Errorf("pulling image %q: %w%s", image, err, loginHint(err, login))
	}

	defer func() { _ = response.Close() }()

	err = reportPullProgress(response, progress)
	if err != nil {
		return fmt.Errorf("pulling image %q: %w%s", image, err, loginHint(err, login))
	}

	return nil
}

// loginHint says where the login goes when a registry refused one, because the habit it replaces (docker login) no longer reaches steps, and nothing else in the daemon's words says so.
func loginHint(err error, login bool) string {
	text := strings.ToLower(err.Error())
	if !strings.Contains(text, "auth") && !strings.Contains(text, "denied") {
		return ""
	}

	if login {
		return " — the registry refused the image's registry-image resource login (source.username, source.password_env)"
	}

	return " — steps does not read docker's config.json or credential helpers: pull a private image through a registry-image get that names a login (source.username, source.password_env), and name that get as the step's image:; a resource type's image: takes image_login:"
}

// pullMessage is one line of the daemon's pull stream.
type pullMessage struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Progress string `json:"progress"`
	Error    string `json:"error"`
}

// reportPullProgress writes the stream out as lines and returns whatever the
// daemon said went wrong.
//
// Lines, not a redrawn progress bar. The bar the CLI draws needs to own the
// cursor, and this output is interleaved with the rest of a run: the same
// information arrives as `<layer>: <status>`, which is also exactly what
// docker itself prints when its stdout is not a terminal.
//
// The byte-by-byte updates are dropped for the same reason docker drops them
// without a terminal — they are the same status repeated a thousand times,
// and only the transitions carry information.
func reportPullProgress(stream io.Reader, progress io.Writer) error {
	decoder := json.NewDecoder(stream)

	for {
		var message pullMessage

		err := decoder.Decode(&message)
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("reading the daemon's progress: %w", err)
		}

		if message.Error != "" {
			return pullRefusal(message.Error)
		}

		if message.Progress != "" || message.Status == "" {
			continue
		}

		if message.ID == "" {
			_, _ = fmt.Fprintf(progress, "%s\n", message.Status)

			continue
		}

		_, _ = fmt.Fprintf(progress, "%s: %s\n", message.ID, message.Status)
	}
}

// pullRefusal marks a failure the daemon reported inside the pull stream: the registry or daemon answered, so it is a refusal, unlike a stream that merely broke.
type pullRefusal string

func (e pullRefusal) Error() string { return string(e) }

// IsDaemonRefusal reports whether err is the daemon ANSWERING a create, start or pull with no, as opposed to the call never getting an answer (cancelled, deadline, an unreachable or dropped connection). Only an answer is data about the image; anything else is infrastructure and must not be read as the command saying no.
func IsDaemonRefusal(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	if _, ok := errors.AsType[pullRefusal](err); ok {
		return true
	}

	for _, is := range []func(error) bool{
		errdefs.IsNotFound, errdefs.IsInvalidArgument, errdefs.IsConflict, errdefs.IsUnauthorized,
		errdefs.IsPermissionDenied, errdefs.IsNotImplemented, errdefs.IsAlreadyExists,
		errdefs.IsFailedPrecondition, errdefs.IsInternal,
	} {
		if is(err) {
			return true
		}
	}

	return false
}
