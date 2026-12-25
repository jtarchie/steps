package venue

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jtarchie/steps/internal/dockerapi"
)

//nolint:gochecknoglobals // test seams for a bound on another machine's disk
var (
	// cacheBytes bounds what a docker+ worker keeps, by size not age: a step's inputs are reused by content, however old.
	cacheBytes int64 = 8 << 30
	// orphanAge is how long a volume nothing names may sit before it is taken for a crashed session's: long past any session's first mount.
	orphanAge = time.Hour
	// evictEvery is how often a session outside any run tidies a worker. A resource poll is such a session, and every poll asking again for the volumes docker had just refused was 566k refused deletes in 14 days on one worker (#409).
	evictEvery = 10 * time.Minute
	// evictScope selects the volumes eviction may touch.
	evictScope = map[string]string{"steps.owner": "steps"}
)

// sessionPrefixes are the volumes a session or the cache makes; eviction never touches another name.
var sessionPrefixes = []string{"steps-d-", "steps-out-", "steps-work-", "steps-in-", "steps-upper-", "steps-ovl-"} //nolint:gochecknoglobals // a fact about the names this file mints

// evictedAt is when this process last tidied each worker for a session outside any run; per-process memory, like reaped.
var evictedAt sync.Map //nolint:gochecknoglobals // keyed by worker

// tidy evicts for a run's session every time, since a step is what fills the cache, and for any other at most once per evictEvery per worker.
func (s *plusSession) tidy(ctx context.Context) {
	if s.runID == "" && !evictDue(s.worker.String(), time.Now()) {
		return
	}

	s.evict(ctx)
}

// evictDue is true, and stamps worker, when now is evictEvery past its last stamp. Two polls racing here both evict, which costs one listing.
func evictDue(worker string, now time.Time) bool {
	last, _ := evictedAt.Load(worker)
	if at, seen := last.(time.Time); seen && now.Sub(at) < evictEvery {
		return false
	}

	evictedAt.Store(worker, now)

	return true
}

// evict keeps the cache under its bound and reclaims what crashed sessions left. Best effort: a worker that cannot be tidied still runs the step, and the next session tries again.
//
// ponytail: oldest-created first, not least-recently-used; a hit cannot restamp an immutable label.
// ponytail: an entry found by a concurrent session between its lookup and its overlay's creation can still be evicted under it, which fails that mount by name.
func (s *plusSession) evict(ctx context.Context) {
	volumes, err := s.docker.ListVolumes(ctx, evictScope)
	if err != nil {
		slog.WarnContext(ctx, "venue.docker.evict_failed", "worker", s.worker.Address(), "error", err)

		return
	}

	named, layered := map[string]bool{}, map[string]bool{}

	var aliases []dockerapi.Volume

	for _, volume := range volumes {
		if volume.Labels[cacheLabel] == "alias" {
			aliases = append(aliases, volume)
			named[volume.Labels[cacheData]] = true
		}

		for _, label := range []string{lowerLabel, upperLabel, ovlLabel} {
			if name := volume.Labels[label]; name != "" {
				layered[name] = true
			}
		}
	}

	// The listing stays cancellable, as SweepWorkers' does; the removals get their own bounded context, since a shutdown cancels sessions mid-connect and an orphan spared then sits on the worker until some later session evicts.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()

	pinned := s.pinned(ctx, volumes)
	s.reclaim(ctx, volumes, named, layered)
	s.trim(ctx, aliases, layered, pinned)
}

// reclaim drops session volumes nothing names or layers on, once past orphanAge.
func (s *plusSession) reclaim(ctx context.Context, volumes []dockerapi.Volume, named, layered map[string]bool) {
	for _, volume := range volumes {
		// A zero CreatedAt is a daemon that did not say, not an old volume: taking it would reap a live session's unmounted volumes on sight.
		if isSessionVolume(volume.Name) && !named[volume.Name] && !layered[volume.Name] && !volume.CreatedAt.IsZero() && time.Since(volume.CreatedAt) > orphanAge {
			// Refused while mounted, which is the protection a live session needs.
			_ = s.docker.RemoveVolume(ctx, volume.Name)
		}
	}
}

// trim leaves a pinned entry where it is, still counted: a run in flight needs it more than the bound does.
func (s *plusSession) trim(ctx context.Context, aliases []dockerapi.Volume, layered, pinned map[string]bool) {
	var total int64
	for _, alias := range aliases {
		total += sizeOf(alias)
	}

	slices.SortFunc(aliases, func(a, b dockerapi.Volume) int { return a.CreatedAt.Compare(b.CreatedAt) })

	for _, alias := range aliases {
		if total <= cacheBytes {
			return
		}

		data := alias.Labels[cacheData]
		if layered[data] || pinned[alias.Name] {
			continue
		}

		// The data first: refused while something mounts it, and then the alias must stay too.
		if s.docker.RemoveVolume(ctx, data) != nil {
			continue
		}

		_ = s.docker.RemoveVolume(ctx, alias.Name)
		total -= sizeOf(alias)
	}
}

func sizeOf(alias dockerapi.Volume) int64 {
	size, _ := strconv.ParseInt(alias.Labels[cacheSize], 10, 64)

	return size
}

func isSessionVolume(name string) bool {
	return slices.ContainsFunc(sessionPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}
