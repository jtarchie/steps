package venue

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/jtarchie/steps/internal/dockerapi"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/treedigest"
)

// partsMount is where the trees being composed are mounted, one numbered directory each.
const partsMount = "/c"

// composeScript takes the digest script, then a digest and a directory per part, in mount order. Each part is re-hashed first, for the reason cached re-hashes one: a volume someone edited must not be filed under a new name.
const composeScript = `script=$1; shift; i=0
while [ $# -gt 0 ]; do
  mkdir -p "` + holderMount + `/$2" || exit 1
  if [ -n "$1" ]; then
    [ "$(sh -c "$script" sh ` + partsMount + `/$i)" = "$1" ] || { echo "part $2 is not the tree filed" >&2; exit 1; }
    cp -a "` + partsMount + `/$i/." "` + holderMount + `/$2/" || exit 1
    i=$((i+1))
  fi
  shift 2
done
sh -c "$script" sh ` + holderMount + ` && du -sk ` + holderMount

// Compose files on holder one tree made of others it already holds, each at its directory in parts, and pins it for run: a collecting matrix's cells become one artifact without crossing to this machine. An empty digest is an empty directory.
func Compose(ctx context.Context, holder, runID string, parts map[string]string) (string, error) {
	worker, err := ParseWorker(holder)
	if err != nil {
		return "", err
	}

	if !worker.dockerPlus() {
		return "", fmt.Errorf("worker %s: %w", worker.Address(), errHoldsNothing)
	}

	s, hangUp, err := dialOnly(ctx, worker)
	if err != nil {
		return "", fmt.Errorf("worker %s: %w", holderAddress(holder), err)
	}

	defer hangUp()

	s.runID = runID

	digest, err := s.composeTree(ctx, parts)
	if err != nil {
		return "", fmt.Errorf("worker %s: %w", holderAddress(holder), err)
	}

	return digest, nil
}

func (s *plusSession) composeTree(ctx context.Context, parts map[string]string) (string, error) {
	args, mounts, err := s.composeParts(ctx, parts)
	if err != nil {
		return "", err
	}

	labels := shell.OwnershipLabels()
	labels[cacheLabel] = "data"

	data, err := s.docker.CreateVolume(ctx, "steps-d-"+randomSuffix(), labels, nil)
	if err != nil {
		return "", fmt.Errorf("%w", err)
	}

	digest, size, err := s.composeInto(ctx, data.Name, args, mounts)
	if err == nil {
		// Pinned before it is findable, as a step's own output is.
		err = s.pin(ctx, digest)
	}

	if err == nil {
		_, err = s.publish(ctx, digest, data, size)
	}

	if err != nil {
		_ = s.docker.RemoveVolume(context.WithoutCancel(ctx), data.Name)

		return "", err
	}

	return digest, nil
}

// composeParts are the script's arguments and the mounts they number.
func (s *plusSession) composeParts(ctx context.Context, parts map[string]string) ([]string, []dockerapi.Bind, error) {
	args := []string{treedigest.Script}

	var mounts []dockerapi.Bind

	for _, dir := range slices.Sorted(maps.Keys(parts)) {
		digest := parts[dir]
		args = append(args, digest, dir)

		if digest == "" {
			continue
		}

		_, held, err := s.lookup(ctx, digest)
		if dockerapi.IsNotFound(err) {
			return nil, nil, fmt.Errorf("%s: %w", dir, errNotHeld)
		}

		if err != nil {
			return nil, nil, err
		}

		mounts = append(mounts, volumeMount(held.Name, path.Join(partsMount, strconv.Itoa(len(mounts))), true))
	}

	return args, mounts, nil
}

var errComposeFailed = errors.New("the worker could not put the trees together")

func (s *plusSession) composeInto(ctx context.Context, volume string, args []string, mounts []dockerapi.Bind) (string, int64, error) {
	code, stdout, stderr, err := s.docker.RunOnce(ctx, dockerapi.ContainerSpec{
		Image:   treedigest.Image,
		Cmd:     append([]string{"sh", "-c", composeScript, "sh"}, args...),
		Name:    "steps-compose-" + randomSuffix(),
		Labels:  shell.OwnershipLabels(),
		Network: "none",
		Mounts:  append([]dockerapi.Bind{volumeMount(volume, holderMount, false)}, mounts...),
	})
	if err != nil {
		return "", 0, fmt.Errorf("%w", err)
	}

	fields := strings.Fields(stdout)
	if code != 0 || len(fields) < 2 {
		return "", 0, fmt.Errorf("%w (exit %d): %s", errComposeFailed, code, stderr)
	}

	kib, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return "", 0, fmt.Errorf("%w: du said %q", errComposeFailed, stdout)
	}

	return fields[0], kib * 1024, nil
}
