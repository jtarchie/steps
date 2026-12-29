package e2e

// A worker that stops answering is stalled: its checks are not attempted and its steps wait for it (#358).

import (
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store/sqlite"
	"github.com/jtarchie/steps/internal/testsshd"
)

const stalledPipeline = `
resource_types:
- name: probe
  config:
    check: echo '[{"n":"1"}]'
resources:
- name: feed
  type: probe
  tags: [box]
  source: {}
jobs:
- name: watch
  plan:
  - get: feed
    trigger: true
- name: build
  max_consecutive_failures: 1
  plan:
  - task: on-box
    tags: [box]
    run: echo ran
`

// TestEndToEndAStalledWorkerIsNotPolledAndItsStepWaits crosses the seam from refused dials to the poller and the scheduler: three checks that could not reach the worker stall it; once it answers again, the poller still sends it nothing until the probe says so; a step that needs it waits, says so, errors after --worker-wait, and is no failure the breaker counts.
func TestEndToEndAStalledWorkerIsNotPolledAndItsStepWaits(t *testing.T) {
	t.Parallel()

	worker := testsshd.New(t)
	worker.DropFor(time.Hour)

	path := writePipeline(t, t.TempDir(), stalledPipeline)
	served := startWebFor(t, path, "--interval", "50ms", "--worker", "box="+worker.URL, "--worker-wait", "1s")
	defer served.stop(t)

	name := cli.PipelineName(path)
	page := "/p/" + name + "/resources/feed"

	waitForStall(t, served, page)

	failedAt := checkFailedAt(t, served.state, name)

	// The outage ends; the probe's first ping is 15s off, so any exec from here on is a check sent to a stalled worker.
	worker.DropFor(0)
	time.Sleep(1500 * time.Millisecond)

	if got := worker.Execs.Load(); got != 0 {
		t.Fatalf("the worker ran %d commands while stalled: the poller kept checking it", got)
	}

	if got := checkFailedAt(t, served.state, name); !got.Equal(failedAt) {
		t.Errorf("the check error was filed again at %s (first %s): a poll recorded a check it did not attempt", got, failedAt)
	}

	served.trigger(t, name, "build")

	runID := startedRun(t, served, name, "build")

	waitForRunStatus(t, served.state, name, runID, "errored")

	_, run := served.get(t, "/p/"+name+"/runs/"+runID)
	if !strings.Contains(run, "waiting for worker box") {
		t.Errorf("the run never said it was waiting for its worker:\n%s", run)
	}

	if got := worker.Execs.Load(); got != 0 {
		t.Errorf("the step ran %d commands on a stalled worker", got)
	}

	st, err := sqlite.OpenExisting(served.state, name)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}

	defer func() { _ = st.Close() }()

	held, err := st.IsJobHeld(t.Context(), "build")
	if err != nil || held {
		t.Errorf("IsJobHeld(build) = %v, %v: a stalled worker counted toward max_consecutive_failures: 1", held, err)
	}
}

// TestEndToEndAOneShotRunDoesNotWaitForAStalledWorker: steps run has no daemon to probe the worker back, so once it stalls a step needing it errors at once rather than waiting out --worker-wait's 30 minutes.
func TestEndToEndAOneShotRunDoesNotWaitForAStalledWorker(t *testing.T) {
	t.Parallel()

	worker := testsshd.New(t)
	worker.DropFor(time.Hour)

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - try: {task: one, tags: [box], run: echo one}
  - try: {task: two, tags: [box], run: echo two}
  - try: {task: three, tags: [box], run: echo three}
  - task: four
    tags: [box]
    run: echo four
`)

	started := time.Now()
	err := stepsRun(t, []string{path, "--worker", "box=" + worker.URL})

	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("steps run = %v, want the fourth step refused on a stalled worker", err)
	}

	if took := time.Since(started); took > 2*time.Minute {
		t.Errorf("steps run took %s: it waited for a stalled worker", took)
	}
}

// checkFailedAt is when feed's check error was last filed.
func checkFailedAt(t *testing.T, state, name string) time.Time {
	t.Helper()

	st, err := sqlite.OpenExisting(state, name)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}

	defer func() { _ = st.Close() }()

	failing, err := st.CheckErrors(t.Context())
	if err != nil {
		t.Fatalf("CheckErrors: %v", err)
	}

	for _, row := range failing {
		if row.Name == "feed" {
			return row.FailedAt
		}
	}

	t.Fatal("feed has no check error filed: its worker stalled without a check failing")

	return time.Time{}
}

// waitForStall waits for a resource page to say its worker stalled, and fails if it still blames the resource.
func waitForStall(t *testing.T, served *webProcess, page string) {
	t.Helper()

	body := ""
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		_, body = served.get(t, page)
		if strings.Contains(body, "stalled since") {
			break
		}
	}

	if !strings.Contains(body, "not polled: worker <code>box</code> stalled since") {
		t.Fatalf("GET %s never said the worker stalled:\n%s", page, body)
	}

	if strings.Contains(body, `<div class="checkfail">`) {
		t.Errorf("GET %s still blames the resource while its worker is stalled:\n%s", page, body)
	}
}

// startedRun is the id of job's first run, once it has one.
func startedRun(t *testing.T, served *webProcess, name, job string) string {
	t.Helper()

	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if runs := listRuns(t, served.state, name, job); len(runs) > 0 {
			return runs[0].ID
		}
	}

	t.Fatal("the triggered build never started: a stalled worker held the job back rather than its step")

	return ""
}

// TestEndToEndAWorkerThatAnswersNeverStalls: only failing to reach the worker counts. A worker that answers every handshake and then fails the step's setup (here a root it cannot make) is failing the step, not going away, so the fourth step meets that failure rather than a stall.
func TestEndToEndAWorkerThatAnswersNeverStalls(t *testing.T) {
	t.Parallel()

	worker := testsshd.New(t)
	unmakeable := strings.Replace(worker.URL, worker.Root, "/dev/null/nope", 1)

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - try: {task: one, tags: [box], run: echo one}
  - try: {task: two, tags: [box], run: echo two}
  - try: {task: three, tags: [box], run: echo three}
  - task: four
    tags: [box]
    run: echo four
`)

	err := stepsRun(t, []string{path, "--worker", "box=" + unmakeable})
	if err == nil {
		t.Fatal("steps run succeeded with a worker root that cannot be made")
	}

	if strings.Contains(err.Error(), "stalled") {
		t.Errorf("steps run = %v: a worker that answered every handshake was stalled", err)
	}
}

// TestEndToEndAMatrixWaitsOnceForAStalledWorker: the job that visited 16 hosts through one dead worker took 10.9 hours to fail, a full --worker-wait a cell (#446).
func TestEndToEndAMatrixWaitsOnceForAStalledWorker(t *testing.T) {
	t.Parallel()

	worker := testsshd.New(t)
	worker.DropFor(time.Hour)

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - try: {task: one, tags: [box], run: echo one}
  - try: {task: two, tags: [box], run: echo two}
  - try: {task: three, tags: [box], run: echo three}
  - across:
    - {var: host, values: [a, b, c, d]}
    task: visit
    tags: [box]
    run: echo visiting
`)

	served := startWebFor(t, path, "--worker", "box="+worker.URL, "--worker-wait", "1s")
	defer served.stop(t)

	name := cli.PipelineName(path)
	served.trigger(t, name, "build")

	runID := startedRun(t, served, name, "build")
	waitForRunStatus(t, served.state, name, runID, "errored")

	st, err := sqlite.OpenExisting(served.state, name)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}

	defer func() { _ = st.Close() }()

	rows, err := st.RunEvents(t.Context(), runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	waits, refusals := 0, 0

	for _, row := range rows {
		if strings.Contains(row.Text, "waiting for worker box") {
			waits++
		}

		if row.Type == events.TypeStepFinished && strings.Contains(row.Text, "this run already waited for it") {
			refusals++
		}
	}

	if waits != 1 || refusals == 0 {
		t.Errorf("the run waited %d times and %d steps were refused at once; want one wait and the rest refused", waits, refusals)
	}
}

// TestEndToEndAFailureBesideAStalledWorkerStillCountsTowardTheBreaker: a run is the worker's doing only when nothing in it failed on its own. Here lint exits 1 while its sibling waits out a stalled worker, so the run is a failure the breaker counts.
func TestEndToEndAFailureBesideAStalledWorkerStillCountsTowardTheBreaker(t *testing.T) {
	t.Parallel()

	worker := testsshd.New(t)
	worker.DropFor(time.Hour)

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  max_consecutive_failures: 1
  plan:
  - try: {task: one, tags: [box], run: echo one}
  - try: {task: two, tags: [box], run: echo two}
  - try: {task: three, tags: [box], run: echo three}
  - in_parallel:
    - task: lint
      run: sleep 2; exit 1
    - task: on-box
      tags: [box]
      run: echo on-box
`)

	served := startWebFor(t, path, "--worker", "box="+worker.URL, "--worker-wait", "1s")
	defer served.stop(t)

	name := cli.PipelineName(path)
	served.trigger(t, name, "build")
	// Errored, not failed: a block one of whose branches errored outranks the branch that only said no. The breaker counts it all the same.
	waitForRunStatus(t, served.state, name, startedRun(t, served, name, "build"), "errored")

	waitForJobHeld(t, served.state, name, "build", "lint failing beside a stalled worker was not counted toward max_consecutive_failures: 1")
}

// TestEndToEndAJobTimeoutBoundsTheWaitForAStalledWorker: the job's timeout: still applies to a step waiting for its worker, though the plan walk reads it only between steps, so a 1s job is not left waiting out an hour of --worker-wait.
func TestEndToEndAJobTimeoutBoundsTheWaitForAStalledWorker(t *testing.T) {
	t.Parallel()

	worker := testsshd.New(t)
	worker.DropFor(time.Hour)

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  timeout: 1s
  plan:
  - try: {task: one, tags: [box], run: echo one}
  - try: {task: two, tags: [box], run: echo two}
  - try: {task: three, tags: [box], run: echo three}
  - task: on-box
    tags: [box]
    run: echo on-box
`)

	served := startWebFor(t, path, "--worker", "box="+worker.URL, "--worker-wait", "1h")
	defer served.stop(t)

	name := cli.PipelineName(path)
	served.trigger(t, name, "build")

	runID := startedRun(t, served, name, "build")
	waitForRunStatus(t, served.state, name, runID, "failed")

	_, run := served.get(t, "/p/"+name+"/runs/"+runID)
	if !strings.Contains(run, "stalled") {
		t.Errorf("the run did not end on its stalled worker:\n%s", run)
	}
}

// TestEndToEndAStalledResourceIsNotFailingAnywhere: the list, the jobs graph and the header all read a resource whose worker is stalled as not polled, not as failing its check.
func TestEndToEndAStalledResourceIsNotFailingAnywhere(t *testing.T) {
	t.Parallel()

	worker := testsshd.New(t)
	worker.DropFor(time.Hour)

	path := writePipeline(t, t.TempDir(), stalledPipeline)
	served := startWebFor(t, path, "--interval", "50ms", "--worker", "box="+worker.URL)
	defer served.stop(t)

	name := cli.PipelineName(path)
	waitForStall(t, served, "/p/"+name+"/resources/feed")

	_, list := served.get(t, "/p/"+name+"/resources")
	if !strings.Contains(list, "not polled: worker <code>box</code> stalled since") {
		t.Errorf("the resource list does not say feed's worker stalled:\n%s", list)
	}

	if strings.Contains(list, `<tr class="checkfail">`) || strings.Contains(list, "failing its check") {
		t.Errorf("the resource list still has feed failing its check:\n%s", list)
	}

	_, jobs := served.get(t, "/p/"+name+"/jobs")
	if strings.Contains(jobs, "check failing") || strings.Contains(jobs, "failing its check") {
		t.Errorf("the jobs page still has feed failing its check:\n%s", jobs)
	}

	_, overview := served.get(t, "/")
	if strings.Contains(overview, "failing its check") {
		t.Errorf("the overview still counts feed as failing its check:\n%s", overview)
	}
}

// TestEndToEndAJobTimeoutDuringAStallWaitIsTheJobsFailure: a job's timeout: is its verdict whatever it was waiting on, so a single step that runs it out waiting for a stalled worker fails the run and counts toward the breaker, as any other job timeout does.
func TestEndToEndAJobTimeoutDuringAStallWaitIsTheJobsFailure(t *testing.T) {
	t.Parallel()

	worker := testsshd.New(t)
	worker.DropFor(time.Hour)

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: prime
  plan:
  - try: {task: one, tags: [box], run: echo one}
  - try: {task: two, tags: [box], run: echo two}
  - try: {task: three, tags: [box], run: echo three}
- name: build
  timeout: 1s
  max_consecutive_failures: 1
  plan:
  - task: on-box
    tags: [box]
    run: echo on-box
`)

	served := startWebFor(t, path, "--worker", "box="+worker.URL, "--worker-wait", "1h")
	defer served.stop(t)

	name := cli.PipelineName(path)
	served.trigger(t, name, "prime")
	waitForRunStatus(t, served.state, name, startedRun(t, served, name, "prime"), "succeeded")

	served.trigger(t, name, "build")
	waitForRunStatus(t, served.state, name, startedRun(t, served, name, "build"), "failed")

	waitForJobHeld(t, served.state, name, "build", "a job timeout while waiting for a stalled worker was not counted toward max_consecutive_failures: 1")
}

// The runner records a run's status before its breaker outcome, so a hold read the moment the run reads failed can precede the write.
func waitForJobHeld(t *testing.T, state, name, job, why string) {
	t.Helper()

	st, err := sqlite.OpenExisting(state, name)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}

	defer func() { _ = st.Close() }()

	deadline := time.Now().Add(30 * time.Second)

	for {
		held, err := st.IsJobHeld(t.Context(), job)
		if err == nil && held {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("IsJobHeld(%s) = %v, %v: %s", job, held, err, why)
		}

		time.Sleep(50 * time.Millisecond)
	}
}
