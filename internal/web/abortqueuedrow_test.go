package web

import (
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/scheduler"
	"github.com/jtarchie/steps/internal/store"
)

func abortRowURL(jobName string, id int64) string {
	return "/p/demo/jobs/" + jobName + "/queued/" + strconv.FormatInt(id, 10) + "/abort"
}

// abortFixture is a served pipeline whose one job, build, appends to tally each time it runs, with its ordinary row already queued.
type abortFixture struct {
	server *Server
	runner *scheduler.LocalRunner
	target *Pipeline
	st     store.Store
	tally  string
}

func newAbortFixture(t *testing.T) abortFixture {
	t.Helper()

	dir := t.TempDir()
	tally := filepath.Join(dir, "ran.txt")

	runner, target, st := drainable(t, dir, `
jobs:
  - name: build
    plan:
      - task: append
        inputs: []
        run: echo ran >> `+tally+`
`)

	server, err := New([]*Pipeline{target}, runner)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return abortFixture{server: server, runner: runner, target: target, st: st, tally: tally}
}

func (f abortFixture) drain(t *testing.T) { f.runner.DrainOne(t.Context(), f.target.Pipeline) }

func (f abortFixture) pin(t *testing.T) int64 {
	t.Helper()

	id, err := f.st.EnqueuePinnedJob(t.Context(), "build", "trigger (web)", `{"n":"one"}`, "")
	if err != nil {
		t.Fatalf("EnqueuePinnedJob: %v", err)
	}

	return id
}

func (f abortFixture) enqueue(t *testing.T, jobName string) {
	t.Helper()

	err := f.st.EnqueueJob(t.Context(), jobName, "test", "")
	if err != nil {
		t.Fatalf("EnqueueJob: %v", err)
	}
}

// ordinary is build's pending row that is neither the pinned one nor any other id in except.
func (f abortFixture) ordinary(t *testing.T, except int64) int64 {
	t.Helper()

	rows, err := f.st.ListTriggerQueue(t.Context(), 25)
	if err != nil {
		t.Fatalf("ListTriggerQueue: %v", err)
	}

	for _, row := range rows {
		if row.JobName == "build" && row.Status == store.QueuePending && row.ID != except {
			return row.ID
		}
	}

	t.Fatalf("no ordinary pending row of build in %+v", rows)

	return 0
}

func (f abortFixture) status(t *testing.T, id int64) store.QueueStatus {
	t.Helper()

	row, found, err := f.st.FindQueueRow(t.Context(), id)
	if err != nil || !found {
		t.Fatalf("FindQueueRow(%d) = %v, %v", id, found, err)
	}

	return row.Status
}

func (f abortFixture) abort(t *testing.T, jobName string, id int64, want int) {
	t.Helper()

	if status := post(t, f.server, abortRowURL(jobName, id), nil); status != want {
		t.Errorf("POST %s = %d, want %d", abortRowURL(jobName, id), status, want)
	}
}

func assertOffersAbort(t *testing.T, f abortFixture, ids ...int64) {
	t.Helper()

	for _, page := range []string{"/p/demo", "/p/demo/jobs/build/detail"} {
		_, body := get(t, f.server, page)

		for _, id := range ids {
			if !strings.Contains(body, `action="`+abortRowURL("build", id)+`"`) {
				t.Errorf("%s offers no abort for queued row %d", page, id)
			}
		}
	}
}

// A job can hold several queued rows at once (its ordinary trigger, a pinned one, a retry), and aborting the one a person clicked must leave the others to run, as Concourse aborts one pending build by its id.
func TestAbortingOneQueuedRowLeavesItsSiblingsToRun(t *testing.T) {
	t.Parallel()

	f := newAbortFixture(t)
	pinned := f.pin(t)
	ordinary := f.ordinary(t, pinned)

	f.enqueue(t, "deploy")

	if _, detail := get(t, f.server, "/p/demo/jobs/build/detail"); strings.Contains(detail, "/jobs/deploy/queued/") {
		t.Error("build's page lists another job's queued run")
	}

	assertOffersAbort(t, f, ordinary, pinned)

	// Two rows of one job are told apart by their reason, so a screen reader must hear it too; and the word is Abort, as everywhere else steps stops something.
	for _, page := range []string{"/p/demo", "/p/demo/jobs/build/detail"} {
		_, body := get(t, f.server, page)
		for _, label := range []string{`aria-label="Abort queued build (test)"`, `aria-label="Abort queued build (trigger (web))"`} {
			if !strings.Contains(body, label) {
				t.Errorf("%s has no button named %s", page, label)
			}
		}
	}

	if _, detail := get(t, f.server, "/p/demo/jobs/build/detail"); !strings.Contains(detail, ">Trigger queue</h2>") {
		t.Error("the job page's queue is not headed as the board's is: it lists the running build too, so it is not only what is queued")
	}

	f.abort(t, "other", pinned, http.StatusConflict)
	f.abort(t, "build", pinned, http.StatusSeeOther)
	f.abort(t, "build", pinned, http.StatusConflict)

	if got := f.status(t, pinned); got != store.QueueAborted {
		t.Errorf("the aborted row is %q, want aborted", got)
	}

	if got := f.status(t, ordinary); got != store.QueuePending {
		t.Fatalf("its sibling is %q, want still pending", got)
	}

	f.drain(t)

	if lines := countLines(t, f.tally); lines != 1 {
		t.Errorf("tally = %d, want 1: the sibling the person did not abort should have run", lines)
	}

	if _, board := get(t, f.server, "/p/demo"); strings.Contains(board, "/jobs/build/queued/") {
		t.Error("the board still offers to abort build once nothing of it is queued")
	}
}

// The board's abort sends the reader back to the board, and the job page's back to the job page, so neither loses their place.
func TestAbortingAQueuedRowReturnsToThePageItWasClickedOn(t *testing.T) {
	t.Parallel()

	f := newAbortFixture(t)

	for from, want := range map[string]string{"board": "/p/demo", "": "/p/demo/jobs/build/detail", "https://evil.example": "/p/demo/jobs/build/detail"} {
		f.enqueue(t, "build")

		rec := postBody(t, f.server, abortRowURL("build", f.ordinary(t, 0)), "from="+url.QueryEscape(from))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want {
			t.Errorf("abort from %q = %d to %q, want 303 to %q", from, rec.Code, rec.Header().Get("Location"), want)
		}
	}
}

// The force flag is keyed by job and spent only by the job's ordinary row, so aborting that row drops it and aborting a pinned sibling must not.
func TestAbortingAQueuedRowDropsForceOnlyWithTheOrdinaryRow(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		pinned  bool
		wantRan int
	}{
		{name: "ordinary", pinned: false, wantRan: 1},
		{name: "pinned sibling", pinned: true, wantRan: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newAbortFixture(t)
			f.drain(t)

			if status := post(t, f.server, "/p/demo/jobs/build/trigger", map[string]string{"force": "all"}); status != http.StatusSeeOther {
				t.Fatalf("forced trigger = %d, want 303", status)
			}

			pinned := f.pin(t)

			target := f.ordinary(t, pinned)
			if tc.pinned {
				target = pinned
			}

			f.abort(t, "build", target, http.StatusSeeOther)

			if !tc.pinned {
				f.enqueue(t, "build")
			}

			f.drain(t)

			if lines := countLines(t, f.tally); lines != tc.wantRan {
				t.Errorf("tally = %d, want %d", lines, tc.wantRan)
			}
		})
	}
}
