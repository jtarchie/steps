package pipeline

// steps clear-task-cache: Concourse's fly clear-task-cache, here and on the workers a step is placed on.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/venue"
	"github.com/jtarchie/steps/internal/workspace"
)

// ClearedCache is one cache a clear reached, or a Note on where none is kept.
type ClearedCache struct {
	// Path is the cache's cleaned path; empty for a Note about every path at Where.
	Path  string
	Where string
	Found bool
	Note  string
	Err   error
}

// ClearTaskCaches empties the caches of the task or agent step named step in job, on this machine under root and on every worker it is placed on; cachePath, when set, picks one. Refusals come back before anything is removed, so a refused clear removes nothing; per-cache failures are each result's Err.
func ClearTaskCaches(ctx context.Context, cfg *config.Config, root, jobName, step, cachePath string, start bool) ([]ClearedCache, error) {
	// ponytail: run from a terminal against the file and its --worker mappings only; a steps web route, clearing with the daemon's own pipelines and workers, is the upgrade.
	paths, tags, implicit, err := stepCaches(cfg, jobName, step, cachePath)
	if err != nil {
		return nil, err
	}

	workers := map[string]string{}
	missing := map[string][]string{}

	for _, tag := range tags {
		worker, ok := workersFrom(ctx)[tag]
		if !ok {
			missing[tag] = append(missing[tag], fmt.Sprintf("step %q", step))

			continue
		}

		if worker.Rung == venue.RungStopped && !start {
			return nil, fmt.Errorf("--worker %s: %w (pass --start to start it, clear, and stop it again)", tag, venue.ErrParked)
		}

		workers[tag] = worker.URL
	}

	if len(missing) > 0 {
		names := slices.Sorted(maps.Keys(missing))

		return nil, fmt.Errorf("job %q: no worker is registered for %s (%s) — map it with --worker %s=ssh://user@host, or the cache there stays",
			jobName, pluralTag(len(names)), describeMissing(missing, names), names[0])
	}

	keys := make([]string, 0, len(paths))
	for _, p := range paths {
		keys = append(keys, workspace.TaskCacheKey(cfg.Name, jobName, step, p))
	}

	cleared, err := clearLocal(root, paths, keys)
	if err != nil {
		return cleared, err
	}

	return append(cleared, clearOnWorkers(ctx, implicit, workers, paths, keys, start)...), nil
}

// clearOnWorkers clears every worker a step is placed on, and this machine's docker when an untagged image: step keeps its caches there on the implicit local: worker.
func clearOnWorkers(ctx context.Context, implicit bool, workers map[string]string, paths, keys []string, start bool) []ClearedCache {
	var cleared []ClearedCache

	if implicit {
		cleared = clearOnWorker(ctx, "this machine's docker", "local:", paths, keys, start)
	}

	for _, tag := range slices.Sorted(maps.Keys(workers)) {
		cleared = append(cleared, clearOnWorker(ctx, "worker "+tag, workers[tag], paths, keys, start)...)
	}

	return cleared
}

func clearLocal(root string, paths, keys []string) ([]ClearedCache, error) {
	const here = "this machine"

	if root == "" {
		return []ClearedCache{{Where: here, Note: "no --workspace-root was given, so there is no kept cache to clear here (a daemon's is workspace/ beside its state database)"}}, nil
	}

	found, err := workspace.ClearTaskCaches(&workspace.Settings{Root: root}, keys)
	if err != nil {
		return nil, fmt.Errorf("clearing the caches under %s: %w", root, err)
	}

	cleared := make([]ClearedCache, 0, len(paths))

	for i, p := range paths {
		cleared = append(cleared, ClearedCache{Path: p, Where: here, Found: found[keys[i]]})
	}

	return cleared, nil
}

func clearOnWorker(ctx context.Context, where, url string, paths, keys []string, start bool) []ClearedCache {
	removed, err := venue.ClearTaskCaches(ctx, url, keys, start)
	if errors.Is(err, venue.ErrKeepsNoCache) {
		return []ClearedCache{{Where: where, Note: "nothing to clear: " + err.Error()}}
	}

	if err != nil {
		return []ClearedCache{{Where: where, Err: err}}
	}

	cleared := make([]ClearedCache, 0, len(removed))

	for i, r := range removed {
		cleared = append(cleared, ClearedCache{Path: paths[i], Where: where, Found: r.Found, Err: r.Err})
	}

	return cleared
}

// stepCaches finds every step of the job the cache key names step (its task: or agent:), and returns their cache paths, the one asked for when cachePath is set, the tags they are placed by, and whether one is an untagged image: step.
func stepCaches(cfg *config.Config, jobName, step, cachePath string) ([]string, []string, bool, error) {
	job, err := cfg.FindJob(jobName)
	if err != nil {
		return nil, nil, false, err //nolint:wrapcheck // FindJob names the job and lists the others
	}

	found := matchedSteps{cfg: cfg, step: step}

	err = job.VisitSteps(found.visit)
	if err != nil {
		return nil, nil, false, fmt.Errorf("job %q: %w", jobName, err)
	}

	if !found.matched {
		return nil, nil, false, fmt.Errorf("job %q has no task or agent step named %q (it has: %s)", jobName, step, strings.Join(slices.Compact(slices.Sorted(slices.Values(found.names))), ", "))
	}

	if len(found.paths) == 0 {
		return nil, nil, false, fmt.Errorf("job %q: step %q declares no caches", jobName, step)
	}

	if cachePath == "" {
		return found.paths, found.tags, found.implicit, nil
	}

	want := path.Clean(cachePath)
	if !slices.Contains(found.paths, want) {
		return nil, nil, false, fmt.Errorf("job %q: step %q has no cache at %q (its caches: %s)", jobName, step, want, strings.Join(found.paths, ", "))
	}

	return []string{want}, found.tags, found.implicit, nil
}

// matchedSteps gathers, across every step a job runs under one name, what a clear of that name reaches.
type matchedSteps struct {
	cfg                *config.Config
	step               string
	matched, implicit  bool
	paths, tags, names []string
}

func (m *matchedSteps) visit(_ string, s *config.Step) error {
	caches, name, image, ok := cachesFor(m.cfg, *s)
	if !ok {
		return nil
	}

	m.names = append(m.names, name)
	if name != m.step {
		return nil
	}

	m.matched = true

	for _, p := range config.CachePaths(caches) {
		if !slices.Contains(m.paths, p) {
			m.paths = append(m.paths, p)
		}
	}

	tag := placementTag(*s)
	if tag != "" && !slices.Contains(m.tags, tag) {
		m.tags = append(m.tags, tag)
	}

	m.implicit = m.implicit || (tag == "" && image != "")

	return nil
}

// ReapDockerTaskCaches removes every cache volume labelled as pipeline's in this machine's docker, for the implicit local: worker and each local: one registered: what a pipeline nothing holds under this name any more left there, as Concourse's task_caches rows cascade off a destroyed pipeline's jobs. Each worker's reap is bounded on its own. Best effort: a cache left behind costs only disk. ponytail: a placed worker's (ssh, docker+ssh, cloud) copies stay until something reaches it with this name; reaching every worker on a destroy is the upgrade.
func ReapDockerTaskCaches(ctx context.Context, pipeline string) {
	locals := []string{"local:"}

	for _, worker := range workersFrom(ctx) {
		if worker.Scheme == venue.SchemeLocal {
			locals = append(locals, worker.URL)
		}
	}

	slices.Sort(locals)

	for _, raw := range slices.Compact(locals) {
		err := venue.ReapTaskCaches(ctx, raw, pipeline, nil)
		if err != nil {
			slog.WarnContext(ctx, "pipeline.task_cache_reap_failed", "pipeline", pipeline, "where", raw, "error", err)
		}
	}
}

// LiveTaskCacheKeys is every cache cfg declares, across all its jobs: what a worker keeps of this pipeline, and nothing else.
func LiveTaskCacheKeys(cfg *config.Config) []string {
	var keys []string

	for i := range cfg.Jobs {
		_ = cfg.Jobs[i].VisitSteps(func(_ string, s *config.Step) error {
			caches, name, _, _ := cachesFor(cfg, *s)
			keys = append(keys, slices.Collect(maps.Values(workspace.TaskCacheKeys(cfg.Name, cfg.Jobs[i].Name, name, caches)))...)

			return nil
		})
	}

	return keys
}

// LiveTaskCacheTTLs is the ttl of every cache cfg declares that sets one, by key.
func LiveTaskCacheTTLs(cfg *config.Config) map[string]time.Duration {
	ttls := map[string]time.Duration{}

	for i := range cfg.Jobs {
		_ = cfg.Jobs[i].VisitSteps(func(_ string, s *config.Step) error {
			caches, name, _, _ := cachesFor(cfg, *s)
			maps.Copy(ttls, workspace.TaskCacheTTLs(cfg.Name, cfg.Jobs[i].Name, name, caches))

			return nil
		})
	}

	return ttls
}

// cachesFor is a step's resolved caches, the name they are keyed by and its image, for a task or agent step.
func cachesFor(cfg *config.Config, s config.Step) ([]config.TaskCache, string, string, bool) {
	switch kind, _ := s.Kind(); kind {
	case config.StepKindTask:
		resolved, err := cfg.ResolveTask(s)
		if err != nil {
			return nil, s.Task, "", true
		}

		return resolved.Caches, s.Task, resolved.Image, true
	case config.StepKindAgent:
		resolved, err := cfg.ResolveAgentInvocation(s)
		if err != nil {
			return nil, s.Agent, "", true
		}

		return resolved.Caches, s.Agent, resolved.Image, true
	case config.StepKindGet, config.StepKindPut, config.StepKindTry, config.StepKindInParallel, config.StepKindRace,
		config.StepKindEnsemble, config.StepKindLoadVar, config.StepKindApproval, config.StepKindAsk, config.StepKindDo:
	}

	return nil, "", "", false
}
