package web

import (
	"context"
	"sync"
	"time"

	"github.com/jtarchie/steps/internal/store"
	"github.com/labstack/echo/v5"
)

// pipelineReads is one request's view of a pipeline's store. The shell, the
// attention list, the mark and the page each ask the same few questions, and
// a board poll asked most of them twice or three times; here each is asked
// once per request, on first use, and never again. Request-scoped on purpose:
// a page reflects the store as of its own render, never a previous one's.
type pipelineReads struct {
	target *Pipeline

	paused      lazy[bool]
	own         lazy[bool]
	held        lazy[[]store.HeldJob]
	pausedJobs  lazy[map[string]time.Time]
	checkErrors lazy[[]store.CheckError]
	approvals   lazy[[]store.Approval]
	questions   lazy[[]store.Question]
	latest      lazy[map[string]store.RunRow]
	finished    lazy[map[string]store.RunRow]
	queue       lazy[[]store.QueueRow]
	// history is every job's newest laneRuns runs when a listing filled it, nil when each job asks for its own.
	history map[string][]store.RunRow
}

type lazy[T any] struct {
	once  sync.Once
	value T
	err   error
}

// fill answers before anyone asks; a read already made keeps its own answer.
func (l *lazy[T]) fill(value T) {
	l.once.Do(func() { l.value = value })
}

func (l *lazy[T]) get(read func() (T, error)) (T, error) {
	l.once.Do(func() { l.value, l.err = read() })

	return l.value, l.err
}

// requestReads holds a pipelineReads per pipeline the request touches.
type requestReads struct {
	mu  sync.Mutex
	per map[*Pipeline]*pipelineReads
}

const readsKey = "reads"

// readsOf is the request's reads of target, made on first ask.
func readsOf(c *echo.Context, target *Pipeline) *pipelineReads {
	all, ok := c.Get(readsKey).(*requestReads)
	if !ok {
		all = &requestReads{per: map[*Pipeline]*pipelineReads{}}
		c.Set(readsKey, all)
	}

	all.mu.Lock()
	defer all.mu.Unlock()

	reads, ok := all.per[target]
	if !ok {
		reads = newReads(target)
		all.per[target] = reads
	}

	return reads
}

// fillReads answers every listed pipeline's reads from one Facts call, so a page that lists N pipelines sends the store a fixed handful of statements instead of nine each (steps#341). A store that cannot answer leaves the reads to ask for themselves, as does a pipeline Facts did not name.
func fillReads(c *echo.Context, pipelines []*Pipeline) {
	// One pipeline's own reads are already that handful.
	if len(pipelines) < 2 {
		return
	}

	lender, names := sharingOneDatabase(pipelines)
	if lender == nil {
		return
	}

	facts, err := lender.Reader().Facts(c.Request().Context(), names, overviewLimit, laneRuns)
	if err != nil {
		return
	}

	for _, pipeline := range pipelines {
		known, ok := facts[pipeline.Slug]
		if !ok || pipeline.Store == nil || pipeline.Store.Description() != lender.Description() {
			continue
		}

		reads := readsOf(c, pipeline)
		reads.paused.fill(known.Paused)
		reads.own.fill(known.OwnPaused)
		reads.held.fill(known.Held)
		reads.pausedJobs.fill(known.PausedJobs)
		reads.checkErrors.fill(known.CheckErrors)
		reads.approvals.fill(known.Approvals)
		reads.questions.fill(known.Questions)
		reads.latest.fill(known.Latest)
		reads.finished.fill(known.Finished)
		reads.queue.fill(known.Queue)
		reads.history = known.History
	}
}

// sharingOneDatabase is the first pipeline's store and the names of every pipeline in the same database: one Reader answers for one database.
func sharingOneDatabase(pipelines []*Pipeline) (lender store.Store, names []string) {
	for _, pipeline := range pipelines {
		if pipeline.Store == nil {
			continue
		}

		if lender == nil {
			lender = pipeline.Store
		}

		if pipeline.Store.Description() == lender.Description() {
			names = append(names, pipeline.Slug)
		}
	}

	return lender, names
}

// newReads is a pipeline's reads outside any request's sharing.
func newReads(target *Pipeline) *pipelineReads {
	return &pipelineReads{target: target}
}

// paused is Paused for a caller with no request to share reads with.
func paused(ctx context.Context, target *Pipeline) bool {
	return newReads(target).Paused(ctx)
}

// Paused answers false when the store cannot say: a page that fails to draw
// is worse than a missing banner.
func (r *pipelineReads) Paused(ctx context.Context) bool {
	is, err := r.PausedErr(ctx)

	return err == nil && is
}

func (r *pipelineReads) PausedErr(ctx context.Context) (bool, error) {
	if r.target.Store == nil {
		return false, nil
	}

	return r.paused.get(func() (bool, error) { return r.target.Store.Paused(ctx) })
}

// PipelinePaused is its own pause alone, which picks the pause button's direction: under PauseAll the pipeline is stopped either way, and the button still says what it returns to.
func (r *pipelineReads) PipelinePaused(ctx context.Context) bool {
	if r.target.Store == nil {
		return false
	}

	is, err := r.own.get(func() (bool, error) { return r.target.Store.PipelinePaused(ctx) })

	return err == nil && is
}

func (r *pipelineReads) HeldJobs(ctx context.Context) ([]store.HeldJob, error) {
	return r.held.get(func() ([]store.HeldJob, error) { return r.target.Store.HeldJobs(ctx) })
}

// PausedJobs is the jobs a person paused, which is not the breaker's hold.
func (r *pipelineReads) PausedJobs(ctx context.Context) (map[string]time.Time, error) {
	return r.pausedJobs.get(func() (map[string]time.Time, error) { return r.target.Store.PausedJobs(ctx) })
}

// pausedJobSet is PausedJobs for a template, empty when the store cannot say: a button left enabled is still refused where it posts.
func (r *pipelineReads) pausedJobSet(ctx context.Context) map[string]bool {
	paused, _ := r.PausedJobs(ctx)
	set := make(map[string]bool, len(paused))

	for name := range paused {
		set[name] = true
	}

	return set
}

func (r *pipelineReads) CheckErrors(ctx context.Context) ([]store.CheckError, error) {
	rows, err := r.checkErrors.get(func() ([]store.CheckError, error) { return r.target.Store.CheckErrors(ctx) })

	return r.target.unstalled(rows), err
}

// PendingApprovals is every approval still waiting for a decision.
func (r *pipelineReads) PendingApprovals(ctx context.Context) ([]store.Approval, error) {
	return r.approvals.get(func() ([]store.Approval, error) { return r.target.Store.Approvals(ctx, true, 0) })
}

// PendingQuestions is every question still waiting for an answer.
func (r *pipelineReads) PendingQuestions(ctx context.Context) ([]store.Question, error) {
	return r.questions.get(func() ([]store.Question, error) { return r.target.Store.Questions(ctx, true, 0) })
}

func (r *pipelineReads) LatestRunByJob(ctx context.Context) (map[string]store.RunRow, error) {
	return r.latest.get(func() (map[string]store.RunRow, error) { return r.target.Store.LatestRunByJob(ctx) })
}

func (r *pipelineReads) LatestFinishedRunByJob(ctx context.Context) (map[string]store.RunRow, error) {
	return r.finished.get(func() (map[string]store.RunRow, error) { return r.target.Store.LatestFinishedRunByJob(ctx) })
}

// TriggerQueue is the newest limit rows of the trigger queue. Every caller
// asks for at most overviewLimit, and the queue is ordered by its unique id,
// so the first limit rows of one overviewLimit read are exactly what a read of
// limit would return.
func (r *pipelineReads) TriggerQueue(ctx context.Context, limit int) ([]store.QueueRow, error) {
	if limit <= 0 || limit > overviewLimit {
		return r.target.Store.ListTriggerQueue(ctx, limit) //nolint:wrapcheck // the caller wraps with its own context
	}

	rows, err := r.queue.get(func() ([]store.QueueRow, error) { return r.target.Store.ListTriggerQueue(ctx, overviewLimit) })
	if err != nil {
		return nil, err
	}

	return rows[:min(limit, len(rows)):min(limit, len(rows))], nil
}
