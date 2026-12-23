package storetest

// The trigger queue, the breaker, and the job limits a claim honours.

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// TestTheBreakerCountsHoldsAndResets: consecutive failures up to the limit
// hold a job, a success releases it, and no limit never holds.
func (s suite) TestTheBreakerCountsHoldsAndResets(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	assertOutcome(t, st, "deploy", false, 2, false, 1)

	before := time.Now()

	assertOutcome(t, st, "deploy", false, 2, true, 2)

	held, err := st.HeldJobs(ctx)
	if err != nil || len(held) != 1 || held[0].Name != "deploy" || held[0].Consecutive != 2 {
		t.Fatalf("HeldJobs = %+v, %v; want deploy held after 2 failures", held, err)
	}

	assertStamped(t, "HeldAt", held[0].HeldAt, before, time.Now())

	assertOutcome(t, st, "deploy", true, 2, false, 0)
	assertNotHeld(t, st, "deploy")

	for failures := range 5 {
		assertOutcome(t, st, "unbounded", false, 0, false, failures+1)
	}

	assertNotHeld(t, st, "unbounded")
}

func assertOutcome(t *testing.T, st store.Store, job string, succeeded bool, maxFailures int, wantHeld bool, wantConsecutive int) {
	t.Helper()

	held, consecutive, err := st.RecordJobOutcome(ctxFor(t), job, succeeded, maxFailures)
	if err != nil || held != wantHeld || consecutive != wantConsecutive {
		t.Fatalf("RecordJobOutcome(%q, succeeded=%v) = held %v, %d in a row, %v; want held %v, %d in a row",
			job, succeeded, held, consecutive, err, wantHeld, wantConsecutive)
	}
}

func assertNotHeld(t *testing.T, st store.Store, job string) {
	t.Helper()

	held, err := st.IsJobHeld(ctxFor(t), job)
	if err != nil || held {
		t.Fatalf("IsJobHeld(%q) = %v, %v; want false", job, held, err)
	}
}

// TestSerialGroupHolderNamesWhoIsRunning: a job waiting on a lock can say
// whom it is waiting for, and nobody is named once the lock is free.
func (s suite) TestSerialGroupHolderNamesWhoIsRunning(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	err := st.SyncJobLimits(ctx, map[string][]string{"deploy-a": {"target"}, "deploy-b": {"target"}}, nil)
	if err != nil {
		t.Fatalf("SyncJobLimits: %v", err)
	}

	mustEnqueueJob(t, st, "deploy-a", "r")
	id, _ := mustClaimJob(t, st, "deploy-a")

	for job, want := range map[string]string{"deploy-b": "deploy-a", "unrelated": ""} {
		holder, err := st.SerialGroupHolder(ctx, job)
		if err != nil || holder != want {
			t.Errorf("SerialGroupHolder(%q) = %q, %v; want %q", job, holder, err, want)
		}
	}

	err = st.CompleteJob(ctx, id, "succeeded", nil)
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	holder, err := st.SerialGroupHolder(ctx, "deploy-b")
	if err != nil || holder != "" {
		t.Errorf("SerialGroupHolder after the holder finished = %q, %v; want nobody", holder, err)
	}
}

func (s suite) TestListTriggerQueue(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	err := st.EnqueueJob(ctx, "build", "resource repo changed", "")
	if err != nil {
		t.Fatal(err)
	}

	rows, err := st.ListTriggerQueue(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}

	if len(rows) != 1 {
		t.Fatalf("got %d queue rows, want 1", len(rows))
	}

	if rows[0].JobName != "build" || rows[0].Reason != "resource repo changed" {
		t.Errorf("got job=%q reason=%q, want build / resource repo changed", rows[0].JobName, rows[0].Reason)
	}

	if rows[0].Status != "pending" {
		t.Errorf("Status = %q, want pending", rows[0].Status)
	}

	// Never started, so those timestamps stay zero rather than being faked.
	if !rows[0].StartedAt.IsZero() {
		t.Errorf("StartedAt = %v, want zero for a pending row", rows[0].StartedAt)
	}
}

// TestAQueueRowKeepsTheInstantItWasEnqueued: the row's enqueue time is
// compared against runs.started_at to ask whether a run has started SINCE —
// the follow page and the run strip both ask it. A run that started earlier
// in the same second must not be that answer, which a whole-second stamp
// cannot promise.
func (s suite) TestAQueueRowKeepsTheInstantItWasEnqueued(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	err := st.StartRun(ctx, store.NewRun{ID: "run-before", JobName: "build"})
	if err != nil {
		t.Fatal(err)
	}

	mustEnqueueJob(t, st, "build", "poll")

	rows, err := st.ListTriggerQueue(ctx, 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListTriggerQueue: %v (%d rows)", err, len(rows))
	}

	_, found, err := st.FirstRunSince(ctx, "build", rows[0].EnqueuedAt)
	if err != nil || found {
		t.Errorf("a run started before the enqueue counts as started since it (found=%v, err=%v)", found, err)
	}
}

func (s suite) TestListTriggerQueueHonoursItsLimit(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	// Three jobs: a pending row is one per job, so three of one job is one row.
	for _, job := range []string{"build", "test", "deploy"} {
		mustEnqueueJob(t, st, job, "poll")
	}

	all, err := st.ListTriggerQueue(ctx, 0)
	if err != nil {
		t.Fatalf("ListTriggerQueue(0): %v", err)
	}

	if len(all) != 3 {
		t.Fatalf("ListTriggerQueue with limit 0 returned %d rows, want all 3", len(all))
	}

	two, err := st.ListTriggerQueue(ctx, 2)
	if err != nil {
		t.Fatalf("ListTriggerQueue(2): %v", err)
	}

	if len(two) != 2 {
		t.Fatalf("ListTriggerQueue with limit 2 returned %d rows", len(two))
	}
}

// TestAbortingAQueuedJobMeansItNeverRuns: Concourse's reading of an aborted pending build — it keeps its row, reads aborted, and is never claimed.
func (s suite) TestAbortingAQueuedJobMeansItNeverRuns(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	mustEnqueueJob(t, st, "build", "manual")

	if !mustAbortQueued(t, st) {
		t.Fatal("AbortQueuedJob found nothing to abort")
	}

	if mustClaimNext(t, st) {
		t.Fatal("an aborted row was claimed")
	}

	rows, err := st.ListTriggerQueue(ctxFor(t), 10)
	if err != nil || len(rows) != 1 || rows[0].Status != "aborted" || rows[0].FinishedAt.IsZero() {
		t.Fatalf("queue = %+v (%v), want the one row kept, aborted and finished", rows, err)
	}

	if mustAbortQueued(t, st) {
		t.Fatal("a second AbortQueuedJob found something to abort: nothing is queued")
	}
}

// TestAbortingAQueuedJobLeavesTheRunningBuildAlone: the pending slot frees for the next trigger, while a running build is stopped through its context and holds its serial slot until it ends.
func (s suite) TestAbortingAQueuedJobLeavesTheRunningBuildAlone(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	mustEnqueueJob(t, st, "build", "manual")
	mustAbortQueued(t, st)
	mustEnqueueJob(t, st, "build", "manual")

	if !mustClaimNext(t, st) {
		t.Fatal("the job's pending slot stayed taken after its queued run was aborted")
	}

	if mustAbortQueued(t, st) {
		t.Fatal("AbortQueuedJob flipped a running row")
	}
}

// TestAbortingOneQueuedRowLeavesItsSiblings: a job's ordinary and pinned rows are pending together, and aborting one by id answers which kind it was and leaves the other claimable.
func (s suite) TestAbortingOneQueuedRowLeavesItsSiblings(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")
	ctx := ctxFor(t)

	mustEnqueueJob(t, st, "build", "manual")

	pinned := mustQueued(t)(st.EnqueuePinnedJob(ctx, "build", "trigger (cli)", `{"n":"one"}`, ""))

	aborted, dropped := mustAbortRow(t, st, "build", pinned)
	if !dropped || aborted.ID != pinned || aborted.JobName != "build" || aborted.Pin != `{"n":"one"}` {
		t.Fatalf("aborted = %+v, %v; want the pinned row it was asked for", aborted, dropped)
	}

	if _, dropped := mustAbortRow(t, st, "build", pinned); dropped {
		t.Error("a second AbortQueuedRow found the same row pending")
	}

	claim, found, err := st.ClaimNextJob(ctx)
	if err != nil || !found || claim.Pin != "" {
		t.Fatalf("claim = %+v, %v, %v; want the ordinary sibling", claim, found, err)
	}
}

// TestAbortingOneQueuedRowTouchesOnlyItsOwn: a row of another pipeline, one named under another job, or one already claimed is not AbortQueuedRow's to touch.
func (s suite) TestAbortingOneQueuedRowTouchesOnlyItsOwn(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	pinned := mustQueued(t)(st.EnqueuePinnedJob(ctxFor(t), "build", "trigger (cli)", `{"n":"one"}`, ""))

	if _, dropped := mustAbortRow(t, s.open(t, "theirs"), "build", pinned); dropped {
		t.Error("another pipeline aborted this one's row")
	}

	if _, dropped := mustAbortRow(t, st, "lint", pinned); dropped {
		t.Error("a row was aborted under a job it does not belong to")
	}

	if !mustClaimNext(t, st) {
		t.Fatal("the pinned row was not claimable")
	}

	if _, dropped := mustAbortRow(t, st, "build", pinned); dropped {
		t.Error("AbortQueuedRow flipped a running row")
	}
}

func mustAbortRow(t *testing.T, st store.Queue, jobName string, id int64) (store.ClaimedJob, bool) {
	t.Helper()

	row, dropped, err := st.AbortQueuedRow(ctxFor(t), jobName, id)
	if err != nil {
		t.Fatalf("AbortQueuedRow: %v", err)
	}

	return row, dropped
}

func mustAbortQueued(t *testing.T, st store.Queue) bool {
	t.Helper()

	dropped, err := st.AbortQueuedJob(ctxFor(t), "build")
	if err != nil {
		t.Fatalf("AbortQueuedJob: %v", err)
	}

	return dropped
}

func mustClaimNext(t *testing.T, st store.Queue) bool {
	t.Helper()

	_, claimed, err := st.ClaimNextJob(ctxFor(t))
	if err != nil {
		t.Fatalf("ClaimNextJob: %v", err)
	}

	return claimed
}

// TestAManualEnqueueIsMarkedWhicheverArrivesFirst: the breaker holds back only automatic triggers, so the claim must know a person asked — and the one-pending-row dedup must not swallow that, in either order.
func (s suite) TestAManualEnqueueIsMarkedWhicheverArrivesFirst(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		manual []bool
		want   bool
	}{
		{"automatic only", []bool{false}, false},
		{"manual only", []bool{true}, true},
		{"automatic, then manual", []bool{false, true}, true},
		{"manual, then automatic", []bool{true, false}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			st := s.open(t, "test")

			for _, manual := range tc.manual {
				var err error
				if manual {
					_, err = st.EnqueueManualJob(ctxFor(t), "build", "trigger (web)", "")
				} else {
					err = st.EnqueueJob(ctxFor(t), "build", "a new version", "")
				}

				if err != nil {
					t.Fatalf("enqueue: %v", err)
				}
			}

			claim, claimed, err := st.ClaimNextJob(ctxFor(t))
			if err != nil || !claimed {
				t.Fatalf("ClaimNextJob = %v, %v", claimed, err)
			}

			if claim.Manual != tc.want {
				t.Errorf("ClaimNextJob = %+v, want manual %v", claim, tc.want)
			}
		})
	}
}

// TestARerunIsQueuedBesideAnOrdinaryTrigger: a retry of one build and a trigger of the job are two requests, as they are two pending builds in Concourse, so the one-pending-row dedup must not merge them; the same retry asked twice is still one row.
func (s suite) TestARerunIsQueuedBesideAnOrdinaryTrigger(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	err := st.StartRun(ctxFor(t), store.NewRun{ID: "ORIGINAL", JobName: "build", Workspace: "/tmp/o"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	mustEnqueueJob(t, st, "build", "a new version")

	for range 2 {
		err = st.EnqueueRerunJob(ctxFor(t), "build", "retry (web)", "ORIGINAL", "")
		if err != nil {
			t.Fatalf("EnqueueRerunJob: %v", err)
		}
	}

	rows, err := st.ListTriggerQueue(ctxFor(t), 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("queue = %+v (%v), want the trigger and one retry", rows, err)
	}

	var reruns []store.ClaimedJob

	for range 2 {
		if claim := claimAndComplete(t, st); claim.RerunOf != "" {
			reruns = append(reruns, claim)
		}
	}

	if len(reruns) != 1 || reruns[0] != (store.ClaimedJob{ID: reruns[0].ID, JobName: "build", Manual: true, RerunOf: "ORIGINAL"}) {
		t.Errorf("claimed reruns = %+v, want one manual rerun of all of ORIGINAL", reruns)
	}
}

// TestAPersonsEnqueueAnswersTheRowItMergedInto: a terminal that queued a run follows that row to its run, so a trigger merged into a waiting row must answer the waiting row.
func (s suite) TestAPersonsEnqueueAnswersTheRowItMergedInto(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	mustEnqueueJob(t, st, "build", "a new version")

	manual := mustQueued(t)(st.EnqueueManualJob(ctx, "build", "trigger (cli)", ""))
	merged := mustQueued(t)(st.EnqueueManualJob(ctx, "build", "trigger (cli)", ""))
	pinned := mustQueued(t)(st.EnqueuePinnedJob(ctx, "build", "trigger (cli)", `{"n":"one"}`, ""))
	again := mustQueued(t)(st.EnqueuePinnedJob(ctx, "build", "trigger (cli)", `{"n":"one"}`, ""))

	rows, err := st.ListTriggerQueue(ctx, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("queue = %+v (%v), want the ordinary row and one pinned row", rows, err)
	}

	if manual != rows[1].ID || merged != rows[1].ID {
		t.Errorf("manual enqueues answered %d and %d, want both the automatic row's id %d they merged into", manual, merged, rows[1].ID)
	}

	if pinned != rows[0].ID || again != rows[0].ID {
		t.Errorf("pinned enqueues answered %d and %d, want both the pinned row's id %d", pinned, again, rows[0].ID)
	}
}

// TestAQueueRowNamesItsRunOnceItStarts: the row a terminal waits on says which run it became, and only to its own pipeline.
func (s suite) TestAQueueRowNamesItsRunOnceItStarts(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")
	other := s.open(t, "other")

	id := mustQueued(t)(st.EnqueueManualJob(ctx, "build", "trigger (cli)", ""))
	mustClaimJob(t, st, "build")

	if got, want := seenRow(t, st, id), (rowSeen{true, "build", store.QueueRunning, ""}); got != want {
		t.Fatalf("before its run started the row reads %+v, want %+v", got, want)
	}

	err := st.StartRun(ctx, store.NewRun{ID: "STARTED", JobName: "build", Workspace: "/tmp/ws", QueueID: id})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	if got, want := seenRow(t, st, id), (rowSeen{true, "build", store.QueueRunning, "STARTED"}); got != want {
		t.Errorf("after its run started the row reads %+v, want %+v", got, want)
	}

	if got := seenRow(t, other, id); got.Found {
		t.Errorf("another pipeline reads the row as %+v, want not found", got)
	}
}

type rowSeen struct {
	Found  bool
	Job    string
	Status store.QueueStatus
	Run    string
}

func seenRow(t *testing.T, st store.Queue, id int64) rowSeen {
	t.Helper()

	row, found, err := st.FindQueueRow(ctxFor(t), id)
	if err != nil {
		t.Fatalf("FindQueueRow: %v", err)
	}

	return rowSeen{found, row.JobName, row.Status, row.RunID}
}

// mustQueued takes an enqueue's answer whole, failing the test on its error.
func mustQueued(t *testing.T) func(int64, error) int64 {
	t.Helper()

	return func(id int64, err error) int64 {
		t.Helper()

		if err != nil {
			t.Fatalf("enqueue: %v", err)
		}

		return id
	}
}

// TestAPinnedTriggerIsQueuedBesideAnOrdinaryOne: a trigger pinned to a version builds something the job's ordinary trigger does not, so the two are two rows; the same pin asked twice is one, a different pin another, and the claim hands the pin back.
func (s suite) TestAPinnedTriggerIsQueuedBesideAnOrdinaryOne(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	mustEnqueueJob(t, st, "build", "a new version")

	for _, pin := range []string{`{"n":"one"}`, `{"n":"one"}`, `{"n":"two"}`} {
		_, err := st.EnqueuePinnedJob(ctxFor(t), "build", "trigger (cli)", pin, "local:ops")
		if err != nil {
			t.Fatalf("EnqueuePinnedJob: %v", err)
		}
	}

	rows, err := st.ListTriggerQueue(ctxFor(t), 10)
	if err != nil || len(rows) != 3 {
		t.Fatalf("queue = %+v (%v), want the trigger and two pinned rows", rows, err)
	}

	pins := make([]string, 0, 3)

	for range 3 {
		claim := claimAndComplete(t, st)
		if claim.Pin != "" && !claim.Manual {
			t.Errorf("pinned claim %+v is not manual: the breaker would hold back a person's request", claim)
		}

		pins = append(pins, claim.Pin)
	}

	if got, want := strings.Join(pins, " "), ` {"n":"one"} {"n":"two"}`; got != want {
		t.Errorf("claimed pins = %q, want %q, oldest first", got, want)
	}
}

// TestARestartKeepsAPinnedRowApartFromTheOrdinaryOne: a claimed pinned row a dead daemon left goes back to pending still pinned, and is not dropped as superseded by the job's ordinary pending row.
func (s suite) TestARestartKeepsAPinnedRowApartFromTheOrdinaryOne(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	_, err := st.EnqueuePinnedJob(ctxFor(t), "build", "trigger (cli)", `{"n":"one"}`, "")
	if err != nil {
		t.Fatalf("EnqueuePinnedJob: %v", err)
	}

	claim, claimed, err := st.ClaimNextJob(ctxFor(t))
	if err != nil || !claimed || claim.Pin == "" {
		t.Fatalf("claim = %+v, %v, %v", claim, claimed, err)
	}

	mustEnqueueJob(t, st, "build", "a new version")

	err = st.ResetStaleRunning(ctxFor(t))
	if err != nil {
		t.Fatalf("ResetStaleRunning: %v", err)
	}

	pins := make([]string, 0, 3)

	for range 2 {
		pins = append(pins, claimAndComplete(t, st).Pin)
	}

	if got, want := strings.Join(pins, "|"), `{"n":"one"}|`; got != want {
		t.Errorf("claimed pins after a restart = %q, want %q", got, want)
	}
}

// claimAndComplete claims the next row and finishes it, so the job's one in-flight slot frees for the next claim.
func claimAndComplete(t *testing.T, st store.Queue) store.ClaimedJob {
	t.Helper()

	claim, claimed, err := st.ClaimNextJob(ctxFor(t))
	if err != nil || !claimed {
		t.Fatalf("ClaimNextJob = %v, %v", claimed, err)
	}

	err = st.CompleteJob(ctxFor(t), claim.ID, "succeeded", nil)
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	return claim
}

func mustEnqueueJob(t *testing.T, st store.Store, jobName, reason string) {
	t.Helper()

	err := st.EnqueueJob(ctxFor(t), jobName, reason, "")
	if err != nil {
		t.Fatalf("EnqueueJob(%q, %q): %v", jobName, reason, err)
	}
}

// mustClaimJob claims the next pending job and fails the test if the queue
// was empty or the claimed job doesn't match want (when want != "").
func mustClaimJob(t *testing.T, st store.Store, want string) (id int64, jobName string) {
	t.Helper()

	claim, found, err := st.ClaimNextJob(ctxFor(t))
	if err != nil {
		t.Fatalf("ClaimNextJob: %v", err)
	}

	if !found {
		t.Fatal("ClaimNextJob: expected a pending job, queue was empty")
	}

	if want != "" && claim.JobName != want {
		t.Fatalf("ClaimNextJob = %q, want %q", claim.JobName, want)
	}

	return claim.ID, claim.JobName
}

func assertQueueEmpty(t *testing.T, st store.Store) {
	t.Helper()

	_, found, err := st.ClaimNextJob(ctxFor(t))
	if err != nil {
		t.Fatalf("ClaimNextJob: %v", err)
	}

	if found {
		t.Fatal("expected the queue to be empty")
	}
}

func (s suite) TestStoreEnqueueJobDedupsOnlyWhilePending(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	// Two enqueues while nothing has claimed the row yet: one pending row.
	mustEnqueueJob(t, st, "build", "resource-a")
	mustEnqueueJob(t, st, "build", "resource-b")

	mustClaimJob(t, st, "build")
	assertQueueEmpty(t, st)

	// Enqueuing again while the job is running (not pending) creates a fresh
	// pending row — the partial unique index only covers status='pending'.
	mustEnqueueJob(t, st, "build", "resource-c")
}

// TestQueuedWithoutInputsIsABuildYetToTakeItsVersions: a queued or claimed row is Concourse's pending build until its run records the versions it was created with, so a trigger asking in that window must hear yes — and no once they are recorded or the row has ended.
func (s suite) TestQueuedWithoutInputsIsABuildYetToTakeItsVersions(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")
	other := s.open(t, "other")

	assertClaimed := func(handle store.Store, job string, want bool, when string) {
		t.Helper()

		got, err := handle.QueuedWithoutInputs(ctx, job)
		if err != nil || got != want {
			t.Fatalf("%s: QueuedWithoutInputs(%q) = %v, %v; want %v", when, job, got, err, want)
		}
	}

	mustEnqueueJob(t, st, "build", "trigger")
	assertClaimed(st, "build", true, "queued, not claimed")

	id, _ := mustClaimJob(t, st, "build")
	assertClaimed(st, "build", true, "claimed, no run yet")
	assertClaimed(st, "deploy", false, "another job")
	assertClaimed(other, "build", false, "another pipeline")

	err := st.StartRun(ctx, store.NewRun{ID: "r1", JobName: "build", Workspace: "/tmp/ws", QueueID: id})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	assertClaimed(st, "build", true, "run started, nothing recorded")

	err = st.RecordRunInput(ctx, "r1", store.RunInput{Input: "repo", Resource: "repo", Version: `{"ref":"a"}`})
	if err != nil {
		t.Fatalf("RecordRunInput: %v", err)
	}

	assertClaimed(st, "build", false, "its versions recorded")

	err = st.CompleteJob(ctx, id, store.QueueSucceeded, nil)
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	mustEnqueueJob(t, st, "build", "trigger")
	id, _ = mustClaimJob(t, st, "build")
	assertClaimed(st, "build", true, "a second claim")

	err = st.CompleteJob(ctx, id, store.QueueFailed, nil)
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	assertClaimed(st, "build", false, "the claim ended having taken nothing")
}

// TestStoreClaimSerializesSameJob asserts a pending row for a job that is
// already running is not claimable until the running build finishes — builds
// of one job never run concurrently, even with multiple workers.
func (s suite) TestStoreClaimSerializesSameJob(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	mustEnqueueJob(t, st, "build", "resource-a")

	id, _ := mustClaimJob(t, st, "build")

	// A change enqueued mid-run: a pending row exists, but it must not be
	// claimable while "build" is still running.
	mustEnqueueJob(t, st, "build", "resource-b")
	assertQueueEmpty(t, st)

	// Once the running build completes, the queued change becomes claimable.
	err := st.CompleteJob(ctxFor(t), id, store.QueueSucceeded, nil)
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	mustClaimJob(t, st, "build")
}

// TestStoreResetStaleRunningWithPendingSuccessor covers the case a running
// row and a pending row for the same job coexist at crash time: flipping the
// running row to pending would violate idx_trigger_queue_pending_job, so it
// is dropped in favor of the pending successor instead of erroring.
func (s suite) TestStoreResetStaleRunningWithPendingSuccessor(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	mustEnqueueJob(t, st, "build", "resource-a")
	mustClaimJob(t, st, "build")                 // now running
	mustEnqueueJob(t, st, "build", "resource-b") // pending successor

	err := st.ResetStaleRunning(ctxFor(t))
	if err != nil {
		t.Fatalf("ResetStaleRunning: %v", err)
	}

	// Exactly one claimable build remains (the pending successor); no
	// duplicate, no unique-constraint error.
	mustClaimJob(t, st, "build")
	assertQueueEmpty(t, st)
}

func (s suite) TestStoreClaimNextJobOrdering(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	jobNames := []string{"job-a", "job-b", "job-c", "job-d", "job-e"}

	for _, name := range jobNames {
		mustEnqueueJob(t, st, name, "resource")
	}

	// Claims must come back oldest-enqueued-first.
	for _, want := range jobNames {
		mustClaimJob(t, st, want)
	}
}

func (s suite) TestStoreClaimNextJobAtomicity(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	const jobCount = 5

	for i := range jobCount {
		mustEnqueueJob(t, st, fmt.Sprintf("job-%d", i), "resource")
	}

	// Concurrent claimers must never both come back with the same job.
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		claimed = map[string]int{}
	)

	for range jobCount {
		wg.Add(1)

		go func() {
			defer wg.Done()

			claim, found, err := st.ClaimNextJob(ctxFor(t))
			jobName := claim.JobName
			if err != nil {
				t.Errorf("ClaimNextJob: %v", err)

				return
			}

			if !found {
				t.Error("expected a job to be claimable")

				return
			}

			mu.Lock()
			claimed[jobName]++
			mu.Unlock()
		}()
	}

	wg.Wait()
	assertClaimedExactlyOnce(t, claimed, jobCount)
}

func assertClaimedExactlyOnce(t *testing.T, claimed map[string]int, wantDistinct int) {
	t.Helper()

	for name, count := range claimed {
		if count != 1 {
			t.Errorf("job %q claimed %d times, want exactly 1", name, count)
		}
	}

	if len(claimed) != wantDistinct {
		t.Errorf("claimed %d distinct jobs, want %d", len(claimed), wantDistinct)
	}
}

func (s suite) TestStoreResetStaleRunning(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	mustEnqueueJob(t, st, "build", "resource")
	mustClaimJob(t, st, "build")

	// Simulate a crash/interrupted run: the row is stuck "running". A fresh
	// watch startup must recover it, not leave it stranded forever.
	err := st.ResetStaleRunning(ctxFor(t))
	if err != nil {
		t.Fatalf("ResetStaleRunning: %v", err)
	}

	mustClaimJob(t, st, "build")
}

// TestStoreResetStaleRunningClosesRuns: the queue row is re-queued, but the
// run that held it is over — its process is gone — and a row left "running"
// keeps a live spinner on it forever. Scoped like the queue: another
// pipeline's run in the same state file may really be in flight.
func (s suite) TestStoreResetStaleRunningClosesRuns(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")
	neighbour := s.open(t, "neighbour")

	seedRuns(t, st, "build", "STALE001", "DONE0001")
	seedRuns(t, neighbour, "build", "OTHER001")

	err := st.FinishRun(ctx, "DONE0001", store.RunSucceeded)
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	err = st.ResetStaleRunning(ctx)
	if err != nil {
		t.Fatalf("ResetStaleRunning: %v", err)
	}

	for _, want := range []struct {
		st     store.Store
		id     string
		status store.RunStatus
	}{{st, "STALE001", store.RunAborted}, {st, "DONE0001", store.RunSucceeded}, {neighbour, "OTHER001", store.RunRunning}} {
		run, ok, err := want.st.FindRunRow(ctx, want.id)
		if err != nil || !ok {
			t.Fatalf("FindRunRow %s: %v (found %v)", want.id, err, ok)
		}

		if run.Status != want.status {
			t.Errorf("run %s is %q, want %q", want.id, run.Status, want.status)
		}

		if want.status == store.RunAborted && run.FinishedAt.IsZero() {
			t.Errorf("run %s was closed with no finish time", want.id)
		}
	}
}

// TestConformanceSerialGroupsBlockAcrossJobs verifies serial_groups: matches
// Concourse — two jobs sharing a group never run at the same time, while jobs
// sharing no group are unaffected.
//
// Concourse doc: concourse-ci.org/docs/jobs/ — serial_groups is "a list of
// tags" ensuring jobs with matching tags do not run simultaneously. Written
// spec page, not a source reading.
//
// steps claim under test: internal/config's SerialGroupsByJob, and
// ClaimNextJob's serial-group predicate.
//
// The third job is the control. Without it this would also pass against an
// implementation that simply refused to run any two jobs concurrently, which
// is a different (and much worse) product.
func (s suite) TestConformanceSerialGroupsBlockAcrossJobs(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	err := st.SyncJobLimits(ctxFor(t), map[string][]string{
		"deploy-staging": {"deploy"},
		"deploy-prod":    {"deploy"},
		// "lint" belongs to no group at all.
	}, nil)
	if err != nil {
		t.Fatalf("SyncJobLimits: %v", err)
	}

	mustEnqueueJob(t, st, "deploy-staging", "resource-a")
	mustEnqueueJob(t, st, "deploy-prod", "resource-a")
	mustEnqueueJob(t, st, "lint", "resource-a")

	id, first := mustClaimJob(t, st, "deploy-staging")

	// lint shares no group, so it is claimable while a deploy runs.
	_, third := mustClaimJob(t, st, "lint")
	if third != "lint" {
		t.Errorf("claimed %q, want lint — a job in no serial group must not be blocked by one that is", third)
	}

	// deploy-prod shares "deploy" with the running deploy-staging, so it is not.
	assertQueueEmpty(t, st)

	err = st.CompleteJob(ctxFor(t), id, store.QueueSucceeded, nil)
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	_, second := mustClaimJob(t, st, "deploy-prod")
	if second != "deploy-prod" {
		t.Errorf("claimed %q, want deploy-prod once %q finished", second, first)
	}
}

// TestConformanceMaxInFlightAdmitsUpToTheLimit verifies job-level
// max_in_flight matches Concourse: it caps how many builds of one job run at
// once, rather than the flat one-at-a-time this runner used to enforce.
//
// Concourse doc: concourse-ci.org/docs/jobs/ — "max_in_flight: Specifies a
// maximum number of concurrent builds", with serial:/serial_groups: taking
// precedence and forcing 1.
//
// steps claim under test: config.Job.EffectiveMaxInFlight, Store.SyncJobLimits,
// and ClaimNextJob's admission predicate.
//
// This test replaces the guarantee TestConformanceEveryJobIsSerialRegardlessOfConfig
// used to pin, which is why that one is gone: every job being serial was the
// divergence, not the design.
func (s suite) TestConformanceMaxInFlightAdmitsUpToTheLimit(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	err := st.SyncJobLimits(ctxFor(t), nil, map[string]int{"build": 2})
	if err != nil {
		t.Fatalf("SyncJobLimits: %v", err)
	}

	// Three changes queue up. Only one row may be PENDING per job at a time,
	// so each is claimed before the next is enqueued — which is exactly how a
	// real watcher reaches two concurrent builds of one job.
	mustEnqueueJob(t, st, "build", "resource-a")
	first, _ := mustClaimJob(t, st, "build")

	mustEnqueueJob(t, st, "build", "resource-b")
	mustClaimJob(t, st, "build")

	// Two running, limit is two: the third must wait.
	mustEnqueueJob(t, st, "build", "resource-c")
	assertQueueEmpty(t, st)

	// One finishes, so a slot opens.
	err = st.CompleteJob(ctxFor(t), first, store.QueueSucceeded, nil)
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	mustClaimJob(t, st, "build")
}

// TestConformanceSerialForcesOneInFlight pins the precedence rule: serial:
// wins over any max_in_flight, which is why config rejects setting both.
func (s suite) TestConformanceSerialForcesOneInFlight(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	// What EffectiveMaxInFlight produces for a serial job.
	err := st.SyncJobLimits(ctxFor(t), nil, map[string]int{"deploy": 1})
	if err != nil {
		t.Fatalf("SyncJobLimits: %v", err)
	}

	mustEnqueueJob(t, st, "deploy", "resource-a")
	mustClaimJob(t, st, "deploy")

	mustEnqueueJob(t, st, "deploy", "resource-b")
	assertQueueEmpty(t, st)
}

// TestMaxInFlightDefaultsToOneForAnUnknownJob covers the row that is not
// there: a job removed from the pipeline between enqueue and claim.
//
// COALESCE defaults it to 1 rather than to unlimited, because serializing
// something nobody can describe is the conservative reading — and because the
// alternative would turn a config typo into unbounded concurrency.
func (s suite) TestMaxInFlightDefaultsToOneForAnUnknownJob(t *testing.T) {
	t.Parallel()

	st := s.open(t, "test")

	// Nothing synced at all.
	mustEnqueueJob(t, st, "ghost", "resource-a")
	mustClaimJob(t, st, "ghost")

	mustEnqueueJob(t, st, "ghost", "resource-b")
	assertQueueEmpty(t, st)
}

// TestSyncJobLimitsClearsBothMirrors: the tables are a declarative mirror of
// the YAML, so a max_in_flight removed from it must stop applying — the same
// property the serial-group side has, and the one a shared sync can drop by
// clearing one table and refilling both.
//
// A stale limit is the dangerous direction: 2 left behind after the field is
// deleted admits a second concurrent build of a job whose pipeline now says
// nothing about concurrency, and default-1 is what the config means by
// silence.
func (s suite) TestSyncJobLimitsClearsBothMirrors(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	err := st.SyncJobLimits(ctx, nil, map[string]int{"build": 2})
	if err != nil {
		t.Fatalf("SyncJobLimits: %v", err)
	}

	// max_in_flight: gone from the pipeline, alongside a serial group that is
	// arriving — the shape of an ordinary edit, and what makes clearing only
	// one of the two tables look like it worked.
	err = st.SyncJobLimits(ctx, map[string][]string{"lint": {"slow"}}, nil)
	if err != nil {
		t.Fatalf("SyncJobLimits: %v", err)
	}

	mustEnqueueJob(t, st, "build", "resource-a")
	mustClaimJob(t, st, "build")

	mustEnqueueJob(t, st, "build", "resource-b")
	assertQueueEmpty(t, st)
}

// TestQueueStatusesMatchTheSQL: the drivers write 'pending', 'running' and 'aborted' as SQL literals, and CompleteJob stores what it is handed, so the constants are only the stored forms if a real row says so.
func (s suite) TestQueueStatusesMatchTheSQL(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	mustEnqueueJob(t, st, "build", "r")
	assertNewestQueueStatus(t, st, store.QueuePending)

	id, _ := mustClaimJob(t, st, "build")
	assertNewestQueueStatus(t, st, store.QueueRunning)

	err := st.CompleteJob(ctx, id, store.QueueSucceeded, nil)
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	assertNewestQueueStatus(t, st, store.QueueSucceeded)

	mustEnqueueJob(t, st, "lint", "r")

	aborted, err := st.AbortQueuedJob(ctx, "lint")
	if err != nil || !aborted {
		t.Fatalf("AbortQueuedJob = %v, %v; want true", aborted, err)
	}

	assertNewestQueueStatus(t, st, store.QueueAborted)
}

func assertNewestQueueStatus(t *testing.T, st store.Store, want store.QueueStatus) {
	t.Helper()

	rows, err := st.ListTriggerQueue(ctxFor(t), 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListTriggerQueue: %v (%d rows)", err, len(rows))
	}

	if rows[0].Status != want {
		t.Errorf("queue row status = %q, want %q", rows[0].Status, want)
	}
}

// TestQueueActiveIsAPendingOrRunningRow: a one-off's reaper asks whether anything is left to run; a finished or aborted row is not.
func (s suite) TestQueueActiveIsAPendingOrRunningRow(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")
	other := s.open(t, "other")

	assertActive := func(handle store.Store, job string, want bool, when string) {
		t.Helper()

		got, err := handle.QueueActive(ctx, job)
		if err != nil || got != want {
			t.Fatalf("%s: QueueActive(%q) = %v, %v; want %v", when, job, got, err, want)
		}
	}

	assertActive(st, "", false, "an empty queue")

	mustEnqueueJob(t, st, "build", "trigger")
	assertActive(st, "", true, "a pending row")
	assertActive(st, "build", true, "a pending row of the job")
	assertActive(st, "deploy", false, "another job")
	assertActive(other, "", false, "another pipeline")

	id, _ := mustClaimJob(t, st, "build")
	assertActive(st, "build", true, "a running row")

	err := st.CompleteJob(ctx, id, store.QueueSucceeded, nil)
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	assertActive(st, "", false, "every row finished")

	mustEnqueueJob(t, st, "late", "trigger")

	_, err = st.AbortQueuedJob(ctx, "late")
	if err != nil {
		t.Fatalf("AbortQueuedJob: %v", err)
	}

	assertActive(st, "", false, "an aborted row")
}

// TestSyncJobLimitsLeavesWhatElseAJobHolds: the limit is a column of the row that also holds the job's pause and its breaker, and that everything recorded under the job cascades off, so a sync clearing more than the limit would unpause a job, release a hold or take its queue on every reload.
func (s suite) TestSyncJobLimitsLeavesWhatElseAJobHolds(t *testing.T) {
	t.Parallel()

	ctx := ctxFor(t)
	st := s.open(t, "test")

	must(t, "PauseJob", st.PauseJob(ctx, "build"))
	assertOutcome(t, st, "build", false, 1, true, 1)
	mustEnqueueJob(t, st, "build", "a version")

	for _, limits := range []map[string]int{{"build": 2}, nil} {
		must(t, "SyncJobLimits", st.SyncJobLimits(ctx, nil, limits))
	}

	if got := pausedJobs(t, st); len(got) != 1 || got[0] != "build" {
		t.Errorf("PausedJobs after two syncs = %v, want build still paused", got)
	}

	held, err := st.IsJobHeld(ctx, "build")
	if err != nil || !held {
		t.Errorf("IsJobHeld(build) after two syncs = (%v, %v), want its hold kept", held, err)
	}

	active, err := st.QueueActive(ctx, "build")
	if err != nil || !active {
		t.Errorf("QueueActive(build) after two syncs = (%v, %v), want its pending row kept", active, err)
	}
}
