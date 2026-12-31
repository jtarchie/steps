package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/venue"
)

// workersKey types the context value carrying the tag-to-worker mapping.
type workersKey struct{}

// WithWorkers records the --worker mappings for this invocation, rejecting any
// that cannot be reached as written.
//
// Parsed here rather than at first use so a typo in a worker URL is reported
// before a run starts, alongside every other thing that is wrong with the
// invocation, rather than mid-plan when a step happens to reach for it.
func WithWorkers(ctx context.Context, mappings map[string]string) (context.Context, error) {
	if len(mappings) == 0 {
		return ctx, nil
	}

	workers := make(map[string]venue.Worker, len(mappings))

	for _, tag := range slices.Sorted(maps.Keys(mappings)) {
		worker, err := venue.ParseWorker(mappings[tag])
		if err != nil {
			return nil, fmt.Errorf("--worker %s: %w", tag, err)
		}

		// The key logs in to the worker, and a fenced step beside this process runs as the user who can read it.
		if worker.Identity != "" {
			err = shell.HideFile(worker.Identity)
			if err != nil {
				return nil, fmt.Errorf("--worker %s: %w", tag, err)
			}
		}

		workers[tag] = worker
	}

	return context.WithValue(ctx, workersKey{}, workers), nil
}

func workersFrom(ctx context.Context) map[string]venue.Worker {
	workers, _ := ctx.Value(workersKey{}).(map[string]venue.Worker)

	return workers
}

// leasesKey types the context value carrying one job's venue leases.

// registryKey types the context value carrying the process's shared machines.
type registryKey struct{}

// WithWorkerRegistry makes the last of a daemon's jobs, polls and webhooks out give a machine back, rather than the first; its release belongs after every loop that could hold one has stopped.
func WithWorkerRegistry(ctx context.Context, owner string) (context.Context, func()) {
	registry := venue.NewRegistry(owner)

	if wait, ok := ctx.Value(workerWaitKey{}).(time.Duration); ok {
		registry.SetStalledWait(wait)
	}

	return withRegistry(ctx, registry)
}

// workerWaitKey types the context value carrying --worker-wait.
type workerWaitKey struct{}

// WithWorkerWait is how long a step waits for its stalled worker under the registry WithWorkerRegistry makes from ctx.
func WithWorkerWait(ctx context.Context, wait time.Duration) context.Context {
	return context.WithValue(ctx, workerWaitKey{}, wait)
}

// ResourceStalled names the stalled worker a resource's check is placed on, and since when; false when it is in service, or the check is not placed.
func ResourceStalled(ctx context.Context, cfg *config.Config, name string) (string, time.Time, bool) {
	registry, _ := ctx.Value(registryKey{}).(*venue.Registry)
	tag := placementTag(resourceStep(cfg, name))

	if registry == nil || tag == "" {
		return "", time.Time{}, false
	}

	since, stalled := registry.Stalled(tag)

	return tag, since, stalled
}

// WorkerHealth is every worker tag the daemon's registry has dialed, for telemetry; nil with no registry.
func WorkerHealth(ctx context.Context) []venue.WorkerHealth {
	registry, _ := ctx.Value(registryKey{}).(*venue.Registry)
	if registry == nil {
		return nil
	}

	return registry.Health()
}

// SharesWorkers is what a daemon has to arrange, and what its test asserts: without it every scope owns its machine outright again.
func SharesWorkers(ctx context.Context) bool {
	_, shared := ctx.Value(registryKey{}).(*venue.Registry)

	return shared
}

// WorkerOwner is the id the daemon's registry stamps on the machines it starts, empty with no registry.
func WorkerOwner(ctx context.Context) string {
	registry, _ := ctx.Value(registryKey{}).(*venue.Registry)
	if registry == nil {
		return ""
	}

	return registry.Owner()
}

// SweepWorkers gives back what a previous life of this daemon left running, so it belongs before any loop starts: nothing can be using a machine yet.
func SweepWorkers(ctx context.Context) {
	registry, _ := ctx.Value(registryKey{}).(*venue.Registry)
	if registry == nil {
		return
	}

	// Cancellable, unlike a release: a listing interrupted by shutdown gives nothing back, and each give-back already runs on its own context.
	sweepCtx, cancel := context.WithTimeout(ctx, WorkerReleaseTimeout)
	defer cancel()

	err := registry.Sweep(sweepCtx, workersFrom(ctx))
	if err != nil {
		slog.ErrorContext(ctx, "worker.sweep_failed", "error", err,
			"consequence", "a machine this daemon started before it restarted may still be running and billing")
	}
}

// WarmWorkers launches every exclusive mapping's ?min= floor and keeps it launched until the registry closes. After SweepWorkers, which would give back what this launches.
func WarmWorkers(ctx context.Context) {
	registry, _ := ctx.Value(registryKey{}).(*venue.Registry)
	if registry == nil {
		return
	}

	registry.Warm(workersFrom(ctx))
}

// ErrNoSuchWorker is a tag no --worker maps.
var ErrNoSuchWorker = errors.New("no worker is mapped to that tag")

// ErrWorkerFloor is a floor the worker a tag maps to cannot keep.
var ErrWorkerFloor = venue.ErrFloor

// SetWorkerFloor replaces the floor of the pool a tag maps to, until the daemon restarts and its --worker ?min= applies again.
func SetWorkerFloor(ctx context.Context, tag string, floor int) error {
	registry, _ := ctx.Value(registryKey{}).(*venue.Registry)

	worker, ok := workersFrom(ctx)[tag]
	if registry == nil || !ok {
		return fmt.Errorf("%w: %q", ErrNoSuchWorker, tag)
	}

	return registry.SetFloor(ctx, worker, floor) //nolint:wrapcheck // the venue's error names the worker
}

func withRegistry(ctx context.Context, registry *venue.Registry) (context.Context, func()) {
	return context.WithValue(registry.ShareSSH(ctx), registryKey{}, registry), func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), WorkerReleaseTimeout)
		defer cancel()

		err := registry.Close(releaseCtx)
		if err != nil {
			slog.ErrorContext(ctx, "worker_release_failed", "error", err)
			warnf(ctx, "a worker acquired by this process could not be released: %v", err)
		}
	}
}
