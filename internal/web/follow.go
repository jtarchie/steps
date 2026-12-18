package web

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/store"
	"github.com/labstack/echo/v5"
)

// handleFollow is the waiting room between enqueueing a job and its run
// existing. A queued job has no run id until a worker claims it, so the page
// reports what the queue is doing and forwards itself the moment the run
// appears.
func (s *Server) handleFollow(c *echo.Context) error {
	pipeline := pipelineOf(c)
	name := c.Param("job")

	_, err := pipeline.Config().FindJob(name)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, fmt.Sprintf("no job %q in this pipeline", name))
	}

	loc := s.renderer.localeOf(c)

	//nolint:wrapcheck // render errors surface through the shared error handler
	return c.Render(http.StatusOK, "follow", map[string]any{
		"Nav":   s.nav(c),
		"Title": name,
		"Crumbs": []crumb{
			{Label: loc.text("tab.jobs"), URL: "/p/" + pipeline.Slug},
			{Label: name, URL: "/p/" + pipeline.Slug + "/jobs/" + name + "/detail"},
			{Label: loc.text("status.queued")},
		},
		"Job":   name,
		"Bar":   barView{Abort: "/p/" + pipeline.Slug + "/jobs/" + name + "/queued/abort"},
		"Since": c.QueryParam("since"),
	})
}

// handleLatestRun answers the follow page: has a run of this job started
// since the given millisecond stamp, and what is the queue doing meanwhile.
func (s *Server) handleLatestRun(c *echo.Context) error {
	pipeline := pipelineOf(c)
	ctx := c.Request().Context()
	name := c.Param("job")

	// A missing or unparseable stamp means no run has been credited to this
	// page yet, so nothing that already exists can be the answer. Falling back
	// to zero would make FirstRunSince match the job's entire history and
	// forward to its OLDEST run, presenting an ancient transcript as the one
	// just triggered.
	//
	// The fallback is now+1ms, not now, because UnixMilli TRUNCATES: a run
	// started earlier in the current millisecond has a started_at greater than a
	// millisecond-floored "now", so it satisfies `>= since` and gets credited to
	// a page that never triggered anything. Rounding up is the direction that
	// matches the intent — a sentinel later than everything that already exists.
	//
	// It only surfaced when runs.started_at became zero-padded (see
	// store.sortableNano): before that, comparing '…123456789Z' against '…123Z'
	// as text rejected the run by accident of the trimming, not by design.
	millis, err := strconv.ParseInt(c.QueryParam("since"), 10, 64)
	if err != nil || millis <= 0 {
		millis = time.Now().UTC().UnixMilli() + 1
	}

	since := time.UnixMilli(millis).UTC()

	run, ok, findErr := pipeline.Store.FirstRunSince(ctx, name, since)
	if findErr != nil {
		return fmt.Errorf("web: %w", findErr)
	}

	if ok {
		//nolint:wrapcheck // echo's JSON error is returned verbatim
		return c.JSON(http.StatusOK, map[string]any{
			"run": run.ID,
			"url": fmt.Sprintf("/p/%s/runs/%s", pipeline.Slug, run.ID),
		})
	}

	// No run yet. Say why, so a job held by a serial group or sitting behind
	// a busy drainer reads as queued rather than as nothing happening.
	queue, queueErr := pipeline.Store.ListTriggerQueue(ctx, 25)
	if queueErr != nil {
		return fmt.Errorf("web: %w", queueErr)
	}

	state, inFlight, failErr := queuedState(queue, name, since)

	// A terminal row carries its own error line, so only a live one gets the preparing-checklist.
	var checks []followCheck

	if state == store.QueuePending || state == store.QueueRunning {
		checks, err = followChecksIn(ctx, s.renderer.localeOf(c), readsOf(c, pipeline), s.capacity, name, state == store.QueueRunning, inFlight)
		if err != nil {
			return err
		}
	}

	//nolint:wrapcheck // echo's JSON error is returned verbatim
	return c.JSON(http.StatusOK, map[string]any{"run": nil, "state": state, "checks": checks, "error": failErr})
}

// followWaiting is the state of a job with no queue row that counts: nothing queued, running, or ended since the page's stamp.
const followWaiting store.QueueStatus = "waiting"

// queuedState is a job's newest-row state, its running-build count, and the error that ended that row when a claim was finalized without a run for the page to forward to — a job the configuration no longer names.
func queuedState(queue []store.QueueRow, name string, since time.Time) (store.QueueStatus, int, string) {
	state := followWaiting
	inFlight := 0
	failErr := ""
	decided := false

	for _, row := range queue {
		if row.JobName != name {
			continue
		}

		if row.Status == store.QueueRunning {
			inFlight++
		}

		// Newest-first, so the first row for this job sets the state; later rows only still add to inFlight.
		if decided {
			continue
		}

		decided = true

		switch row.Status {
		case store.QueuePending, store.QueueRunning:
			state = row.Status
		case store.QueueFailed, store.QueueAborted:
			// Credit a terminal row only to a follow page (non-zero stamp) and only when it ended at/after that stamp, never a stale failure nor a board column that just asks "is anything queued".
			if !since.IsZero() && !row.FinishedAt.Before(since) {
				state = row.Status
				failErr = row.Error
			}
		case store.QueueSucceeded, store.QueueSkipped:
		}
	}

	return state, inFlight, failErr
}

// followCheck is one line of what a queued run waits on, as Concourse's "preparing build" lists them.
type followCheck struct {
	Text  string `json:"text"`
	Clear bool   `json:"clear"`
}

// followChecks asks only what the drain itself asks (admits, then ClaimNextJob's limits), so a line never blames something that is not holding the run back. The limits stop mattering once a worker has claimed it.
func followChecksIn(ctx context.Context, loc *locale, reads *pipelineReads, capacity Capacity, name string, claimed bool, inFlight int) ([]followCheck, error) {
	pipeline := reads.target

	paused, err := reads.PausedErr(ctx)
	if err != nil {
		return nil, fmt.Errorf("web: %w", err)
	}

	checks := []followCheck{{Text: loc.text("follow.check.notpaused"), Clear: true}}
	if paused {
		checks[0] = followCheck{Text: loc.text("follow.check.paused")}
	}

	if claimed {
		return append(checks, followCheck{Text: loc.text("follow.check.claimed"), Clear: true}), nil
	}

	job, err := pipeline.Config().FindJob(name)
	if err != nil {
		return nil, echo.NewHTTPError(http.StatusNotFound, fmt.Sprintf("no job %q in this pipeline", name))
	}

	checks, err = withJobPaused(ctx, loc, reads, name, checks)
	if err != nil {
		return nil, err
	}

	checks, err = withSerialGroup(ctx, loc, pipeline, job, checks)
	if err != nil {
		return nil, err
	}

	if check, limited := maxInFlightCheckIn(loc, job, inFlight); limited {
		checks = append(checks, check)
	}

	if check, limited := maxRunsCheckIn(loc, capacity); limited {
		checks = append(checks, check)
	}

	return append(checks, followCheck{Text: loc.text("follow.check.unclaimed")}), nil
}

// withSerialGroup adds the line for the job's serial group, when it has one.
func withSerialGroup(ctx context.Context, loc *locale, pipeline *Pipeline, job *config.Job, checks []followCheck) ([]followCheck, error) {
	if len(job.SerialGroups) == 0 {
		return checks, nil
	}

	holder, err := pipeline.Store.SerialGroupHolder(ctx, job.Name)
	if err != nil {
		return nil, fmt.Errorf("web: %w", err)
	}

	if holder != "" {
		return append(checks, followCheck{Text: loc.text("follow.check.serialheld", holder)}), nil
	}

	return append(checks, followCheck{Text: loc.text("follow.check.serialfree"), Clear: true}), nil
}

// withJobPaused adds the line for a job a person paused, only when it holds: unlike the pipeline's pause, most jobs are never paused, and a clear line per job would be noise.
func withJobPaused(ctx context.Context, loc *locale, reads *pipelineReads, name string, checks []followCheck) ([]followCheck, error) {
	byPerson, err := reads.PausedJobs(ctx)
	if err != nil {
		return nil, fmt.Errorf("web: %w", err)
	}

	if _, paused := byPerson[name]; paused {
		checks = append(checks, followCheck{Text: loc.text("follow.check.jobpaused")})
	}

	return checks, nil
}

// maxInFlightCheck is the follow line for the job's max_in_flight, and false when it has none.
func maxInFlightCheckIn(loc *locale, job *config.Job, inFlight int) (followCheck, bool) {
	limit := job.EffectiveMaxInFlight()
	if limit == config.UnlimitedInFlight {
		return followCheck{}, false
	}

	if inFlight >= limit {
		return followCheck{Text: loc.text("follow.check.mif.full", limit)}, true
	}

	return followCheck{Text: loc.text("follow.check.mif.room", limit), Clear: true}, true
}

// maxRunsCheck is the follow line for --max-runs, and false when the daemon has no such limit.
func maxRunsCheckIn(loc *locale, capacity Capacity) (followCheck, bool) {
	if capacity == nil {
		return followCheck{}, false
	}

	limit, active := capacity.RunCapacity()
	if limit <= 0 {
		return followCheck{}, false
	}

	if active >= limit {
		return followCheck{Text: loc.text("follow.check.maxruns.full", limit)}, true
	}

	return followCheck{Text: loc.text("follow.check.maxruns.room", limit), Clear: true}, true
}
