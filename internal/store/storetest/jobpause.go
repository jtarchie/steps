package storetest

// A person's pause of one job (Queue.PauseJob): what Concourse's pause-job does to a job's pending builds, at the claim.

import (
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

func pausedJobs(t *testing.T, st store.Queue) []string {
	t.Helper()

	paused, err := st.PausedJobs(ctxFor(t))
	if err != nil {
		t.Fatalf("PausedJobs: %v", err)
	}

	names := make([]string, 0, len(paused))

	for name, at := range paused {
		if at.IsZero() {
			t.Errorf("%s is paused at the zero time, want when it was paused", name)
		}

		names = append(names, name)
	}

	return names
}

// TestAPausedJobsRowsWaitWhileTheRestAreClaimed: the row is neither claimed nor finalized, so unpausing builds it; a later job's row is claimed past it.
func (s suite) TestAPausedJobsRowsWaitWhileTheRestAreClaimed(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	// Twice, because a second press must not fail on the row the first wrote.
	for range 2 {
		must(t, "PauseJob", st.PauseJob(ctx, "build"))
	}

	mustEnqueueJob(t, st, "build", "a version")
	mustEnqueueJob(t, st, "deploy", "a version")

	mustClaimJob(t, st, "deploy")
	assertQueueEmpty(t, st)

	if got := pausedJobs(t, st); len(got) != 1 || got[0] != "build" {
		t.Errorf("PausedJobs = %v, want build alone", got)
	}

	active, err := st.QueueActive(ctx, "build")
	if err != nil || !active {
		t.Errorf("QueueActive(build) = (%v, %v), want its row still pending: a pause that finalized it would build nothing on unpause", active, err)
	}

	must(t, "UnpauseJob", st.UnpauseJob(ctx, "build"))
	mustClaimJob(t, st, "build")

	if got := pausedJobs(t, st); len(got) != 0 {
		t.Errorf("PausedJobs after UnpauseJob = %v, want none", got)
	}
}

// TestAJobPauseIsScopedToItsPipeline: two pipelines in one database each have a job named build.
func (s suite) TestAJobPauseIsScopedToItsPipeline(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	mine := s.open(t, "test")
	theirs := s.open(t, "other")

	must(t, "PauseJob", theirs.PauseJob(ctx, "build"))
	mustEnqueueJob(t, mine, "build", "a version")
	mustEnqueueJob(t, theirs, "build", "a version")

	if got := pausedJobs(t, mine); len(got) != 0 {
		t.Errorf("PausedJobs = %v, want none: the pause was another pipeline's", got)
	}

	mustClaimJob(t, mine, "build")
	assertQueueEmpty(t, theirs)

	must(t, "UnpauseJob", mine.UnpauseJob(ctx, "build"))
	assertQueueEmpty(t, theirs)
}

// TestAGreenRunDoesNotUnpauseAJob: the breaker's hold is cleared by any success, which is why a person's pause is not kept there — a build in flight when the job was paused would lift it.
func (s suite) TestAGreenRunDoesNotUnpauseAJob(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	must(t, "PauseJob", st.PauseJob(ctx, "build"))

	_, _, err := st.RecordJobOutcome(ctx, "build", true, 2)
	must(t, "RecordJobOutcome", err)
	must(t, "ResetJobFailures", st.ResetJobFailures(ctx, "build"))

	if got := pausedJobs(t, st); len(got) != 1 {
		t.Errorf("PausedJobs after a green run = %v, want build still paused", got)
	}
}

// TestAPausedJobsInterruptedBuildIsStillResumed: Concourse lets a paused job's in-flight builds finish, and a restart's re-queue of one is that build, not a new one.
func (s suite) TestAPausedJobsInterruptedBuildIsStillResumed(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	startClaimedRun(t, st, "INFLIGHT")
	must(t, "PauseJob", st.PauseJob(ctx, "build"))
	must(t, "ResetStaleRunning", st.ResetStaleRunning(ctx))

	if got := claimResume(t, st); got != "INFLIGHT" {
		t.Errorf("the claim resumes %q, want INFLIGHT", got)
	}
}

// TestRetiringAJobTakesItsPause: a job the configuration drops and later declares again is a new job, not one still paused.
func (s suite) TestRetiringAJobTakesItsPause(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	must(t, "PauseJob", st.PauseJob(ctx, "build"))
	must(t, "PauseJob", st.PauseJob(ctx, "keep"))
	must(t, "RetireAbsent", st.RetireAbsent(ctx, []string{"keep"}, nil))

	if got := pausedJobs(t, st); len(got) != 1 || got[0] != "keep" {
		t.Errorf("PausedJobs = %v, want keep alone", got)
	}
}

// TestAPausedJobsQueuedRowCanStillBeAborted: Concourse walks a paused job's pending builds for exactly this, so a build nobody wants is not waiting to start the moment the job is unpaused.
func (s suite) TestAPausedJobsQueuedRowCanStillBeAborted(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	must(t, "PauseJob", st.PauseJob(ctx, "build"))
	mustEnqueueJob(t, st, "build", "a version")

	aborted, err := st.AbortQueuedJob(ctx, "build")
	if err != nil || !aborted {
		t.Fatalf("AbortQueuedJob = (%v, %v), want the pending row aborted", aborted, err)
	}

	must(t, "UnpauseJob", st.UnpauseJob(ctx, "build"))
	assertQueueEmpty(t, st)
}

// TestAPauseAndAHoldAreToldApart: a person's pause and the breaker's hold are two columns of one row, and each is lifted only by its own undo. A green run releasing the pause is the bug the two were kept apart for.
func (s suite) TestAPauseAndAHoldAreToldApart(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	assertOutcome(t, st, "held", false, 1, true, 1)
	must(t, "PauseJob", st.PauseJob(ctx, "paused"))

	if got := pausedJobs(t, st); len(got) != 1 || got[0] != "paused" {
		t.Errorf("PausedJobs = %v, want paused alone: a held job is not a paused one", got)
	}

	held, err := st.HeldJobs(ctx)
	if err != nil || len(held) != 1 || held[0].Name != "held" {
		t.Errorf("HeldJobs = %+v (%v), want held alone: a paused job is not a held one", held, err)
	}

	must(t, "PauseJob", st.PauseJob(ctx, "held"))
	assertOutcome(t, st, "held", true, 1, false, 0)
	assertNotHeld(t, st, "held")

	if got := pausedJobs(t, st); len(got) != 2 {
		t.Errorf("PausedJobs after a green run = %v, want both: a green run lifts the breaker's hold, never a person's pause", got)
	}

	assertOutcome(t, st, "paused", false, 1, true, 1)
	must(t, "UnpauseJob", st.UnpauseJob(ctx, "paused"))

	stillHeld, err := st.IsJobHeld(ctx, "paused")
	if err != nil || !stillHeld {
		t.Errorf("IsJobHeld(paused) after UnpauseJob = (%v, %v), want the breaker's hold kept", stillHeld, err)
	}

	must(t, "ResetJobFailures", st.ResetJobFailures(ctx, "never-seen"))
	assertNotHeld(t, st, "never-seen")
}
