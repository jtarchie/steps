package storetest

import (
	"reflect"
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

// seedFacts gives a pipeline one of everything Facts reads: finished, failed, running and rerun builds, more queue rows than the limit asked for, a held job, a failing check, and a waiting and a settled approval and question.
func seedFacts(t *testing.T, st store.Store, prefix string) {
	t.Helper()

	ctx := ctxFor(t)

	seedRuns(t, st, "build", prefix+"B1", prefix+"B2")
	seedRuns(t, st, "deploy", prefix+"D1", prefix+"D2")
	seedRuns(t, st, "idle", prefix+"I1")
	finishRuns(t, st, prefix+"B1", prefix+"D1", prefix+"I1")
	must(t, "FinishRun", st.FinishRun(ctx, prefix+"B2", store.RunFailed))

	// A green rerun of an old build, which must not become the job's latest.
	seedRuns(t, st, "build", prefix+"B1-again")
	must(t, "RecordRunRerun", st.RecordRunRerun(ctx, prefix+"B1-again", prefix+"B1"))
	finishRuns(t, st, prefix+"B1-again")

	for _, job := range []string{"build", "deploy", "idle", "extra"} {
		mustEnqueueJob(t, st, job, "r")
	}

	_, _, err := st.RecordJobOutcome(ctx, "build", false, 1)
	must(t, "RecordJobOutcome", err)
	must(t, "RecordCheckError", st.RecordCheckError(ctx, "repo", "check exited 1"))

	_, err = st.RequestApproval(ctx, "deploy", "ship it?")
	must(t, "RequestApproval", err)

	settled, err := st.RequestApproval(ctx, "deploy", "ship the last one?")
	must(t, "RequestApproval", err)
	must(t, "DecideApproval", st.DecideApproval(ctx, settled, store.ApprovalApproved, "someone", "fine"))

	askBump(t, st, prefix+"D2")

	answered, _ := askBump(t, st, prefix+"B2")
	must(t, "AnswerQuestion", st.AnswerQuestion(ctx, answered.ID, "minor", "someone"))
}

// TestFactsAnswerWhatTheScopedReadsDo: a page listing pipelines fills each one's reads from Facts, so a field that drifts from its scoped twin shows one pipeline's state on a listing and another on its own page. And it answers for the named pipelines only, which is how a listing stays inside what its reader may see.
func (s suite) TestFactsAnswerWhatTheScopedReadsDo(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	busy, stopped, quiet, hidden := s.open(t, "busy"), s.open(t, "stopped"), s.open(t, "quiet"), s.open(t, "hidden")

	seedFacts(t, busy, "busy-")
	seedFacts(t, stopped, "stopped-")
	seedFacts(t, hidden, "hidden-")
	must(t, "Pause", stopped.Pause(ctx))
	must(t, "PauseJob", busy.PauseJob(ctx, "build"))
	must(t, "PauseJob", hidden.PauseJob(ctx, "build"))

	const limit, history = 3, 2

	facts, err := quiet.Reader().Facts(ctx, []string{"busy", "stopped", "quiet", "never-set"}, limit, history)
	must(t, "Facts", err)

	if len(facts) != 3 {
		t.Fatalf("Facts answered for %d pipelines, want the three named that exist: %v", len(facts), reflect.ValueOf(facts).MapKeys())
	}

	for name, st := range map[string]store.Store{"busy": busy, "stopped": stopped, "quiet": quiet} {
		want := scopedFacts(t, st, limit, history)

		if got := facts[name]; !reflect.DeepEqual(got, want) {
			t.Errorf("Facts[%q] differs from the scoped reads:\n got %+v\nwant %+v", name, got, want)
		}
	}

	exercised := store.PipelineFacts{Queue: make([]store.QueueRow, limit), Held: make([]store.HeldJob, 1), Approvals: make([]store.Approval, 1), Questions: make([]store.Question, 1)}
	if busy := facts["busy"]; len(busy.Queue) != len(exercised.Queue) || len(busy.Held)+len(busy.Approvals)+len(busy.Questions) != 3 || len(busy.Latest) != 3 || len(busy.History["build"]) != history {
		t.Errorf("the fixture no longer exercises every field: %+v", busy)
	}

	all, err := quiet.Reader().Facts(ctx, []string{"quiet"}, limit, history)
	must(t, "Facts", err)

	if _, leaked := all["hidden"]; leaked || len(all) != 1 {
		t.Errorf("Facts named one pipeline and answered for %v", reflect.ValueOf(all).MapKeys())
	}
}

func scopedFacts(t *testing.T, st store.Store, limit, history int) store.PipelineFacts {
	t.Helper()

	var (
		ctx  = ctxFor(t)
		want store.PipelineFacts
		err  error
	)

	want.Paused, err = st.Paused(ctx)
	must(t, "Paused", err)
	want.OwnPaused, err = st.PipelinePaused(ctx)
	must(t, "PipelinePaused", err)
	want.Held, err = st.HeldJobs(ctx)
	must(t, "HeldJobs", err)
	want.PausedJobs, err = st.PausedJobs(ctx)
	must(t, "PausedJobs", err)
	want.CheckErrors, err = st.CheckErrors(ctx)
	must(t, "CheckErrors", err)
	want.Approvals, err = st.Approvals(ctx, true, 0)
	must(t, "Approvals", err)
	want.Questions, err = st.Questions(ctx, true, 0)
	must(t, "Questions", err)
	want.Latest, err = st.LatestRunByJob(ctx)
	must(t, "LatestRunByJob", err)
	want.Finished, err = st.LatestFinishedRunByJob(ctx)
	must(t, "LatestFinishedRunByJob", err)
	want.Queue, err = st.ListTriggerQueue(ctx, limit)
	must(t, "ListTriggerQueue", err)

	want.History = map[string][]store.RunRow{}

	for job := range want.Latest {
		want.History[job], err = st.ListRuns(ctx, job, history)
		must(t, "ListRuns", err)
	}

	return want
}
