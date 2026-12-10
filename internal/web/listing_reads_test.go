package web

import (
	"context"
	"errors"
	"regexp"
	"sync/atomic"
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

// countsScopedReads counts the per-pipeline reads a listing used to make of every pipeline, and can make the one bulk read fail.
type countsScopedReads struct {
	store.Store

	scoped *atomic.Int64
	broken *atomic.Bool
}

type factsFail struct{ store.Reader }

func (factsFail) Facts(context.Context, []string, int, int) (map[string]store.PipelineFacts, error) {
	return nil, errors.New("facts unavailable")
}

func (c countsScopedReads) Reader() store.Reader {
	if c.broken.Load() {
		return factsFail{c.Store.Reader()}
	}

	return c.Store.Reader()
}

func (c countsScopedReads) Paused(ctx context.Context) (bool, error) {
	c.scoped.Add(1)

	return c.Store.Paused(ctx) //nolint:wrapcheck // a counting pass-through
}

func (c countsScopedReads) PipelinePaused(ctx context.Context) (bool, error) {
	c.scoped.Add(1)

	return c.Store.PipelinePaused(ctx) //nolint:wrapcheck // a counting pass-through
}

func (c countsScopedReads) HeldJobs(ctx context.Context) ([]store.HeldJob, error) {
	c.scoped.Add(1)

	return c.Store.HeldJobs(ctx) //nolint:wrapcheck // a counting pass-through
}

func (c countsScopedReads) CheckErrors(ctx context.Context) ([]store.CheckError, error) {
	c.scoped.Add(1)

	return c.Store.CheckErrors(ctx) //nolint:wrapcheck // a counting pass-through
}

func (c countsScopedReads) Approvals(ctx context.Context, pendingOnly bool, limit int) ([]store.Approval, error) {
	c.scoped.Add(1)

	return c.Store.Approvals(ctx, pendingOnly, limit) //nolint:wrapcheck // a counting pass-through
}

func (c countsScopedReads) Questions(ctx context.Context, pendingOnly bool, limit int) ([]store.Question, error) {
	c.scoped.Add(1)

	return c.Store.Questions(ctx, pendingOnly, limit) //nolint:wrapcheck // a counting pass-through
}

func (c countsScopedReads) LatestRunByJob(ctx context.Context) (map[string]store.RunRow, error) {
	c.scoped.Add(1)

	return c.Store.LatestRunByJob(ctx) //nolint:wrapcheck // a counting pass-through
}

func (c countsScopedReads) LatestFinishedRunByJob(ctx context.Context) (map[string]store.RunRow, error) {
	c.scoped.Add(1)

	return c.Store.LatestFinishedRunByJob(ctx) //nolint:wrapcheck // a counting pass-through
}

func (c countsScopedReads) ListTriggerQueue(ctx context.Context, limit int) ([]store.QueueRow, error) {
	c.scoped.Add(1)

	return c.Store.ListTriggerQueue(ctx, limit) //nolint:wrapcheck // a counting pass-through
}

func (c countsScopedReads) ListRuns(ctx context.Context, job string, limit int) ([]store.RunRow, error) {
	c.scoped.Add(1)

	return c.Store.ListRuns(ctx, job, limit) //nolint:wrapcheck // a counting pass-through
}

// An admin's every page cost nine store reads per pipeline they could see, and one more per job on the overview (steps#341): a second at 200 pipelines. A listing now asks once for all of them, and draws the page the per-pipeline reads draw.
func TestAListingReadsEveryPipelineAtOnceAndDrawsTheSamePage(t *testing.T) {
	t.Parallel()

	server, pipelines := testPipelines(t, "app", "infra", "ops")
	ctx := t.Context()

	for _, pipeline := range pipelines {
		job := pipeline.Slug + "-job"

		for _, id := range []string{"-1", "-2", "-3"} {
			seeded(t, pipeline.Store.StartRun(ctx, store.NewRun{ID: pipeline.Slug + id, JobName: job, Workspace: t.TempDir()}))
		}

		seeded(t, pipeline.Store.FinishRun(ctx, pipeline.Slug+"-1", store.RunSucceeded))
		seeded(t, pipeline.Store.EnqueueJob(ctx, job, "test", ""))
	}

	seeded(t, pipelines[1].Store.FinishRun(ctx, "infra-2", store.RunFailed))
	seeded(t, pipelines[1].Store.RecordCheckError(ctx, "repo", "check exited 1"))
	seeded(t, pipelines[2].Store.Pause(ctx))

	_, err := pipelines[0].Store.RequestApproval(ctx, "app-job", "ship it?")
	seeded(t, err)

	_, _, err = pipelines[1].Store.RecordJobOutcome(ctx, "infra-job", false, 1)
	seeded(t, err)

	var (
		scoped atomic.Int64
		broken atomic.Bool
	)

	for _, pipeline := range pipelines {
		pipeline.Store = countsScopedReads{Store: pipeline.Store, scoped: &scoped, broken: &broken}
	}

	code, listed := get(t, server, "/")
	if code != 200 {
		t.Fatalf("GET / = %d:\n%s", code, listed)
	}

	if made := scoped.Load(); made != 0 {
		t.Errorf("a listing of three pipelines made %d per-pipeline reads, want none: one read answers for all of them", made)
	}

	broken.Store(true)

	_, each := get(t, server, "/")

	if scoped.Load() == 0 {
		t.Fatal("with the bulk read failing, the page made no per-pipeline reads: nothing here compares the two")
	}

	// A running build's age is read off the clock at render.
	clock := regexp.MustCompile(`>\d+(\.\d+)?(ms|s)( ago)?<`)
	listed, each = clock.ReplaceAllString(listed, "><"), clock.ReplaceAllString(each, "><")

	// So is a finished one's: "now" on one render is "1 second ago" on the next when the machine is loaded.
	ago := regexp.MustCompile(`(<time datetime="[^"]*">).*?(</time>)`)
	listed, each = ago.ReplaceAllString(listed, "$1$2"), ago.ReplaceAllString(each, "$1$2")

	if listed != each {
		t.Errorf("the page drawn from one read differs from the page drawn from per-pipeline reads:\n--- one read\n%s\n--- per pipeline\n%s", listed, each)
	}
}

func seeded(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}
