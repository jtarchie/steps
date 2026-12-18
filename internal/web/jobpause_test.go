package web

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

func jobPaused(t *testing.T, pipeline *Pipeline, job string) bool {
	t.Helper()

	paused, err := pipeline.Store.PausedJobs(t.Context())
	if err != nil {
		t.Fatalf("PausedJobs: %v", err)
	}

	_, is := paused[job]

	return is
}

// TestAJobsPageOffersItsOwnPause: the job's bar pauses that job and no other, and the page, the board and what queued for it then say so.
func TestAJobsPageOffersItsOwnPause(t *testing.T) {
	t.Parallel()

	server, pipeline := writableServerWithPipeline(t)

	_, page := get(t, server, "/p/demo/jobs/build/detail")
	if bar := actionBar(t, page); !strings.Contains(bar, `action="/p/demo/jobs/build/pause"`) {
		t.Fatalf("the job's bar offers no pause of the job:\n%s", bar)
	}

	code, where := postForm(t, server, "/p/demo/jobs/build/pause", nil)
	if code != http.StatusSeeOther || where != "/p/demo/jobs/build/detail" {
		t.Fatalf("pause answered %d to %q, want 303 back to the job", code, where)
	}

	if !jobPaused(t, pipeline, "build") {
		t.Fatal("the job is not paused after its pause was pressed")
	}

	pausedIs(t, pipeline, false)

	err := pipeline.Store.EnqueueJob(t.Context(), "build", "a new version", "")
	if err != nil {
		t.Fatalf("EnqueueJob: %v", err)
	}

	_, page = get(t, server, "/p/demo/jobs/build/detail")

	for _, want := range []string{
		`action="/p/demo/jobs/build/unpause"`,
		`disabled title="the job is paused"`,
		`<span class="st st-paused">paused</span>`,
		`</span>the job is paused</span>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("a paused job's page lacks %s:\n%s", want, page)
		}
	}

	if strings.Contains(actionBar(t, page), `action="/p/demo/jobs/build/pause"`) {
		t.Error("a paused job's bar still offers to pause it")
	}

	if _, board := get(t, server, "/p/demo"); !strings.Contains(board, `<tspan class="dagpaused"> · paused</tspan>`) {
		t.Error("the board's node for a paused job does not say paused")
	}
}

// TestAPausedJobRefusesAPersonsRuns: a trigger and a retry answer 409 naming the unpause, as a paused pipeline's do, until the job is unpaused.
func TestAPausedJobRefusesAPersonsRuns(t *testing.T) {
	t.Parallel()

	server, pipeline := writableServerWithPipeline(t)
	ctx := t.Context()

	err := errors.Join(
		pipeline.Store.StartRun(ctx, store.NewRun{ID: "r1", JobName: "build", Workspace: "/tmp/ws"}),
		pipeline.Store.FinishRun(ctx, "r1", store.RunFailed),
		pipeline.Store.PauseJob(ctx, "build"),
	)
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/p/demo/jobs/build/trigger", "/p/demo/runs/r1/rerun"} {
		if code := post(t, server, path, nil); code != http.StatusConflict {
			t.Errorf("POST %s on a paused job answered %d, want 409", path, code)
		}
	}

	if code := post(t, server, "/p/demo/jobs/build/unpause", nil); code != http.StatusSeeOther || jobPaused(t, pipeline, "build") {
		t.Fatalf("unpause answered %d and left the job paused or not", code)
	}

	if code := post(t, server, "/p/demo/jobs/build/trigger", nil); code != http.StatusSeeOther {
		t.Errorf("a trigger of an unpaused job answered %d, want 303", code)
	}
}

// TestPausingAJobTheConfigurationLacksIsRefused: the row would pause nothing and no page would show it.
func TestPausingAJobTheConfigurationLacksIsRefused(t *testing.T) {
	t.Parallel()

	server, pipeline := writableServerWithPipeline(t)

	if code := post(t, server, "/p/demo/jobs/nosuch/pause", nil); code != http.StatusNotFound {
		t.Errorf("pausing a job nobody declared answered %d, want 404", code)
	}

	if jobPaused(t, pipeline, "nosuch") {
		t.Error("a job nobody declared was paused")
	}
}

// TestAReadOnlyServerWithholdsAJobsPause: as it withholds the pipeline's.
func TestAReadOnlyServerWithholdsAJobsPause(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)

	if code := post(t, server, "/p/demo/jobs/build/pause", nil); code == http.StatusSeeOther {
		t.Errorf("a read-only server answered a job's pause with %d", code)
	}

	if jobPaused(t, pipeline, "build") {
		t.Error("a read-only server paused a job")
	}

	if _, page := get(t, server, "/p/demo/jobs/build/detail"); strings.Contains(page, "/jobs/build/pause") {
		t.Error("a read-only server draws a job's pause")
	}
}

// TestAPausedJobsCellIsBlueUnlessItIsWhyTheRowIsRed: Concourse draws a paused job blue; here a failed or held one stays red, because red is what the row is read for.
func TestAPausedJobsCellIsBlueUnlessItIsWhyTheRowIsRed(t *testing.T) {
	t.Parallel()

	chip := chipFor(jobView{Name: "build", Paused: true})
	if chip.Class != "st-paused" || chip.Word != "paused" || chip.Glyph == "" || chip.Red() {
		t.Errorf("a paused job's cell = %+v, want st-paused with a glyph and not red", chip)
	}

	if tick := chip.MapClass(); tick == "st-paused" {
		t.Errorf("a paused job's map tick is %q: ticks read apart by shape and paused has none", tick)
	}

	held := chipFor(jobView{Name: "build", Paused: true, Held: true})
	if held.Class != "st-held" {
		t.Errorf("a paused job the breaker also holds draws %q, want st-held", held.Class)
	}
}

// TestAPausedJobPromisesNoCronSlot: its cron still queues a row, which waits, so the row's Next must not name a time a build will not start at.
func TestAPausedJobPromisesNoCronSlot(t *testing.T) {
	t.Parallel()

	var asked []string

	server, pipelines := lanePipelines(t, []Option{WithCronNext(askedAbout(&asked, time.Now().Add(time.Hour)))},
		"cron", weeklyCron, "other", oneManualJob)

	err := pipelines[0].Store.PauseJob(t.Context(), "build")
	if err != nil {
		t.Fatalf("PauseJob: %v", err)
	}

	_, page := get(t, server, "/")

	row := pipelineRow(t, page, "cron")
	if cell := between(t, row, `<td class="next">`, "</td>"); strings.Contains(cell, "<time") || !strings.Contains(cell, "manual") {
		t.Errorf("a pipeline whose only cron job is paused promises a slot:\n%s", cell)
	}

	if !strings.Contains(row, `class="cell st-paused`) {
		t.Errorf("the overview's cell for a paused job is not drawn paused:\n%s", row)
	}
}

// TestAnAgentReadsWhichJobsArePaused: get_pipeline says paused apart from held, since only one of them a green run lifts.
func TestAnAgentReadsWhichJobsArePaused(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)

	err := pipeline.Store.PauseJob(t.Context(), "build")
	if err != nil {
		t.Fatalf("PauseJob: %v", err)
	}

	detail, err := readSource{server: server}.Pipeline(t.Context(), pipeline.Slug)
	if err != nil {
		t.Fatalf("Pipeline: %v", err)
	}

	for _, job := range detail.Jobs {
		if job.Paused != (job.Name == "build") || job.Held {
			t.Errorf("job %s reads paused=%v held=%v, want only build paused", job.Name, job.Paused, job.Held)
		}
	}
}

// TestAReadOnlyDaemonStillTakesAJobsPauseFromATerminal: --read-only withholds the browser's controls, not the CLI's switches, and the read-only job page names this command as the way out.
func TestAReadOnlyDaemonStillTakesAJobsPauseFromATerminal(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)

	err := pipeline.Store.PauseJob(t.Context(), "build")
	if err != nil {
		t.Fatalf("PauseJob: %v", err)
	}

	if _, page := get(t, server, "/p/demo/jobs/build/detail"); !strings.Contains(page, "steps jobs unpause build -p demo") {
		t.Errorf("a read-only page of a paused job does not say how to unpause it:\n%s", page)
	}

	if code := postJSON(t, server, "/api/pipelines/demo/jobs/build/unpause", ""); code != http.StatusNoContent || jobPaused(t, pipeline, "build") {
		t.Errorf("the CLI's unpause on a read-only daemon answered %d and left the job paused or not", code)
	}

	if code := postJSON(t, server, "/api/pipelines/demo/jobs/nosuch/pause", ""); code != http.StatusNotFound {
		t.Errorf("the CLI's pause of a job nobody declared answered %d, want 404", code)
	}
}

// TestAPausedJobsRetriesAreDisabledWhereverTheyAreDrawn: the run page's bar, the job's history and the runs list each draw a Retry, and one left live lands the reader on a 409.
func TestAPausedJobsRetriesAreDisabledWhereverTheyAreDrawn(t *testing.T) {
	t.Parallel()

	server, pipeline := writableServerWithPipeline(t)
	ctx := t.Context()

	err := errors.Join(
		pipeline.Store.StartRun(ctx, store.NewRun{ID: "r1", JobName: "build", Workspace: "/tmp/ws"}),
		pipeline.Store.FinishRun(ctx, "r1", store.RunFailed),
	)
	if err != nil {
		t.Fatal(err)
	}

	const disabled = "disabled title=\"the job is paused\""

	pages := []string{"/p/demo/runs/r1", "/p/demo/jobs/build/detail", "/p/demo/runs"}

	for _, path := range pages {
		if _, page := get(t, server, path); strings.Contains(page, disabled) {
			t.Fatalf("%s disables a button of a job nobody paused", path)
		}
	}

	err = pipeline.Store.PauseJob(ctx, "build")
	if err != nil {
		t.Fatalf("PauseJob: %v", err)
	}

	for _, path := range pages {
		_, page := get(t, server, path)

		retry := between(t, page, "action=\"/p/demo/runs/r1/rerun\"", "</form>")
		if !strings.Contains(retry, disabled) {
			t.Errorf("%s draws a live Retry for a paused job:\n%s", path, retry)
		}
	}
}

// TestARunsPageOffersItsJobsPause: the run page is where a reader decides a job should stop, and the button sends them back to the run they were reading.
func TestARunsPageOffersItsJobsPause(t *testing.T) {
	t.Parallel()

	server, pipeline := writableServerWithPipeline(t)
	ctx := t.Context()

	err := errors.Join(
		pipeline.Store.StartRun(ctx, store.NewRun{ID: "r1", JobName: "build", Workspace: "/tmp/ws"}),
		pipeline.Store.FinishRun(ctx, "r1", store.RunFailed),
		pipeline.Store.StartRun(ctx, store.NewRun{ID: "r2", JobName: "retired-job", Workspace: "/tmp/ws"}),
		pipeline.Store.FinishRun(ctx, "r2", store.RunFailed),
	)
	if err != nil {
		t.Fatal(err)
	}

	_, page := get(t, server, "/p/demo/runs/r1")

	form := between(t, actionBar(t, page), "action=\"/p/demo/jobs/build/pause\"", "</form>")
	if !strings.Contains(form, "name=\"return\" value=\"/p/demo/runs/r1\"") {
		t.Fatalf("the run's pause of its job does not say where to come back to:\n%s", form)
	}

	code, where := postForm(t, server, "/p/demo/jobs/build/pause", map[string]string{"return": "/p/demo/runs/r1"})
	if code != http.StatusSeeOther || where != "/p/demo/runs/r1" || !jobPaused(t, pipeline, "build") {
		t.Fatalf("pause from a run answered %d to %q, want 303 back to the run with the job paused", code, where)
	}

	if _, where = postForm(t, server, "/p/demo/jobs/build/pause", map[string]string{"return": "//evil.example/x"}); where != "/p/demo/jobs/build/detail" {
		t.Errorf("a return off this server was followed to %q", where)
	}

	if _, page = get(t, server, "/p/demo/runs/r1"); !strings.Contains(actionBar(t, page), "action=\"/p/demo/jobs/build/unpause\"") {
		t.Errorf("a paused job's run does not offer to unpause it:\n%s", actionBar(t, page))
	}

	if _, page = get(t, server, "/p/demo/runs/r2"); strings.Contains(actionBar(t, page), "/jobs/retired-job/") {
		t.Errorf("a run of a job the configuration dropped offers that job's pause:\n%s", actionBar(t, page))
	}
}
