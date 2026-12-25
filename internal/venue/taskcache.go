package venue

// Reaping the task caches a pipeline's current config no longer names, what Concourse's set-pipeline does to its task_caches rows.

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jtarchie/steps/internal/dockerapi"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/shell"
)

const (
	taskCacheLabel         = "steps.task-cache"
	taskCachePipelineLabel = "steps.task-cache.pipeline"
)

type liveCachesKey struct{}

type liveCaches struct {
	pipeline string
	keys     []string
	// ttls is each live key's ttl, only those that set one.
	ttls map[string]time.Duration
}

// WithLiveTaskCaches names every cache pipeline's current config declares (workspace.TaskCacheKey); a worker a step under ctx connects to drops that pipeline's others. Concourse reaps when the pipeline is set; a worker is only reachable when a step is placed on it, so here is when. A run of an older config still in flight can reap a cache the newer one just made, which costs that cache one cold run.
func WithLiveTaskCaches(ctx context.Context, pipeline string, keys []string, ttls map[string]time.Duration) context.Context {
	return context.WithValue(ctx, liveCachesKey{}, liveCaches{pipeline: pipeline, keys: keys, ttls: ttls})
}

// liveTaskCachesFrom is false with nothing to judge by: no pipeline means no scope, and reaping without one would reach every pipeline's caches.
func liveTaskCachesFrom(ctx context.Context) (liveCaches, bool) {
	live, ok := ctx.Value(liveCachesKey{}).(liveCaches)

	return live, ok && live.pipeline != ""
}

// reapTaskCaches removes this pipeline's cache volumes its config no longer names. Best effort: a cache left behind only costs disk.
func (s *plusSession) reapTaskCaches(ctx context.Context) {
	live, ok := liveTaskCachesFrom(ctx)
	if !ok || !reapDue(s.worker.String()+"\x00"+s.namespace, live) {
		return
	}

	err := s.reapVolumes(ctx, live)
	if err != nil {
		slog.WarnContext(ctx, "venue.docker.task_cache_reap_failed", "worker", s.worker.Address(), "error", err)
	}
}

// ReapTaskCaches removes, from the docker+ worker raw names, every cache volume of pipeline that live does not name; nil live is every one, for a pipeline the daemon no longer holds. A volume a container mounts is refused and kept.
func ReapTaskCaches(ctx context.Context, raw, pipeline string, live []string) error {
	if pipeline == "" {
		return nil
	}

	worker, err := ParseWorker(raw)
	if err != nil {
		return err
	}

	s, hangUp, err := dialOnly(ctx, worker)
	if err != nil {
		return reachFailure(worker, err)
	}

	defer hangUp()

	return s.reapVolumes(ctx, liveCaches{pipeline: pipeline, keys: live})
}

// taskCacheReapBound holds one worker's reap: a docker that never answers costs this, not a daemon shutdown waiting on it.
const taskCacheReapBound = 30 * time.Second

func (s *plusSession) reapVolumes(ctx context.Context, live liveCaches) error {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(s.reapBound, taskCacheReapBound))
	defer cancel()

	volumes, err := s.docker.ListVolumes(ctx, map[string]string{taskCachePipelineLabel: live.pipeline})
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	for _, volume := range volumes {
		key := volume.Labels[taskCacheLabel]
		// A name that is not this namespace's for its key is another local: worker's cache on the same daemon. A stamp goes with its cache.
		if slices.Contains(live.keys, key) || (volume.Name != taskCacheVolume(s.namespace, key) && volume.Name != taskCacheStamp(s.namespace, key)) {
			continue
		}

		// Refused while mounted, which is what keeps a step still running an older config whole.
		err = s.docker.RemoveVolume(ctx, volume.Name)
		if err == nil {
			slog.InfoContext(ctx, "venue.docker.task_cache_reaped", "worker", s.worker.Address(), "volume", volume.Name)
			events.MeasureStep(ctx, events.IntMeasure("steps.task_cache.reaped", 1))
		}
	}

	return nil
}

// reaped remembers which worker has been reaped against which config, so a job's every step does not pay a daemon round trip (over a tunnel, for a cloud worker) for an answer that only a new config changes.
var reaped sync.Map //nolint:gochecknoglobals // per-process memory, like swept

// reapDue is true the first time this process reaps worker for this pipeline's set of live caches. An orphan left by a run of an older config still in flight waits for the next config, which costs only disk.
func reapDue(worker string, live liveCaches) bool {
	keys := slices.Sorted(slices.Values(live.keys))
	_, done := reaped.LoadOrStore(worker+"\x00"+live.pipeline+"\x00"+strings.Join(keys, " "), true)

	return !done
}

func taskCacheLabels(ctx context.Context, key string) map[string]string {
	labels := shell.OwnershipLabels()
	labels[taskCacheLabel] = key

	if pipeline := shell.MetadataFrom(ctx).PipelineName; pipeline != "" {
		labels[taskCachePipelineLabel] = pipeline
	}

	return labels
}

// reapScript is the shell that removes this pipeline's kept cache directories its config no longer names, judged by the .pipeline file each one is filed with; empty with nothing to judge by.
func reapScript(ctx context.Context, root string) string {
	live, ok := liveTaskCachesFrom(ctx)
	if !ok {
		return ""
	}

	// The keys are hex digests, so the space-joined list needs no quoting inside the case word.
	var script strings.Builder

	script.WriteString(`c=` + root + `/steps-task-caches; for f in "$c"/*.pipeline; do [ -f "$f" ] && [ "$(cat "$f")" = ` + shellQuote(live.pipeline) +
		` ] || continue; k=${f##*/}; k=${k%.pipeline}; case " ` + strings.Join(live.keys, " ") + ` " in *" $k "*) ;; *) rm -rf "$c/$k" "$f" "$c/$k.used" ;; esac; done; `)

	// A live cache past its ttl goes too. A running step has moved its cache into its own directory, so this never reaches one in use.
	for _, key := range slices.Sorted(maps.Keys(live.ttls)) {
		kept := `"$c"/` + shellQuote(key)
		script.WriteString(staleTest(kept, live.ttls[key]) + `; if [ -n "$stale" ]; then rm -rf ` + kept + ` ` + kept + `.pipeline ` + kept + `.used; fi; `)
	}

	return script.String()
}

// taskCacheBoundEvery spaces a worker's sizing passes, and taskCacheBoundTimeout holds one: the daemon walks every volume to size them, which a step should pay rarely and never wait on for long. Variables so a test can shorten them.
var ( //nolint:gochecknoglobals // test seams, as evictEvery is
	taskCacheBoundEvery   = 10 * time.Minute
	taskCacheBoundTimeout = time.Minute
	taskCachesBoundAt     sync.Map
)

// boundTaskCaches keeps this worker's task caches under ?task_cache_max= (#422), least recently mounted first: the reaps above reach only a pipeline a daemon serves, and a hand-run one's caches stayed forever. Only from a step's session, so a poll never pays the sizing and what was freed lands on a span. Best effort: a cache left behind only costs disk.
func (s *plusSession) boundTaskCaches(ctx context.Context) {
	if s.worker.TaskCacheMax <= 0 || s.runID == "" {
		return
	}

	now := time.Now()
	if last, seen := taskCachesBoundAt.Load(s.worker.String()); seen && now.Sub(last.(time.Time)) < taskCacheBoundEvery { //nolint:forcetypeassert // only this function stores, and it stores a time
		return
	}

	taskCachesBoundAt.Store(s.worker.String(), now)

	ctx, cancel := context.WithTimeout(ctx, taskCacheBoundTimeout)
	defer cancel()

	volumes, err := s.docker.VolumeUsage(ctx)
	if err != nil {
		slog.WarnContext(ctx, "venue.docker.task_cache_bound_failed", "worker", s.worker.Address(), "error", err)

		return
	}

	caches, total := s.sizedTaskCaches(volumes)

	var freed, evicted int64

	for _, cache := range caches {
		if total-freed <= s.worker.TaskCacheMax {
			break
		}

		// Never forced: a cache a container mounts is refused, and the next oldest goes instead.
		err = s.docker.RemoveVolume(ctx, cache.Name)
		if err != nil {
			continue
		}

		_ = s.docker.RemoveVolume(ctx, taskCacheStamp(s.namespace, cache.Labels[taskCacheLabel]))

		freed += cache.Bytes
		evicted++

		slog.InfoContext(ctx, "venue.docker.task_cache_evicted", "worker", s.worker.Address(), "volume", cache.Name,
			"pipeline", cache.Labels[taskCachePipelineLabel], "bytes", cache.Bytes, "last_used", cache.used)
	}

	events.MeasureStep(ctx,
		events.IntMeasure("steps.task_cache.bytes", total-freed),
		events.IntMeasure("steps.task_cache.evicted", evicted),
		events.IntMeasure("steps.task_cache.evicted_bytes", freed))
}

type sizedTaskCache struct {
	dockerapi.SizedVolume

	// used is the last mount's stamp, zero for a cache nothing stamped: one from before the bound, which is therefore the oldest.
	used time.Time
}

// sizedTaskCaches is this namespace's caches the daemon measured, least recently used first, and their total bytes. Named as taskCacheVolume names them, so a spoofed label or another namespace's cache is neither counted nor removed.
func (s *plusSession) sizedTaskCaches(volumes []dockerapi.SizedVolume) ([]sizedTaskCache, int64) {
	stamps := map[string]time.Time{}

	for _, volume := range volumes {
		if key := volume.Labels[taskCacheLabel]; key != "" && volume.Name == taskCacheStamp(s.namespace, key) {
			stamps[key] = volume.CreatedAt
		}
	}

	var (
		caches []sizedTaskCache
		total  int64
	)

	for _, volume := range volumes {
		key := volume.Labels[taskCacheLabel]
		if key == "" || volume.Name != taskCacheVolume(s.namespace, key) || volume.Bytes < 0 {
			continue
		}

		caches = append(caches, sizedTaskCache{SizedVolume: volume, used: stamps[key]})
		total += volume.Bytes
	}

	slices.SortStableFunc(caches, func(a, b sizedTaskCache) int { return a.used.Compare(b.used) })

	return caches, total
}
