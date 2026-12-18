package web

import (
	"context"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/store"
)

// The root, when this process serves more than one pipeline.
//
// Everything else in this package is scoped to a pipeline by a route
// parameter, and deliberately: `/p/<slug>/...` is the whole UI, and a
// `Pipeline` handle is what a handler reads through. The overview is the one
// view above that, so it is the one place that reads through store.Reader —
// which crosses pipelines by construction and therefore has to name them.
//
// It exists because `--db shared.db` made "what does this file hold" a
// real question, and because the previous root answered a question nobody
// asked: it redirected to whichever slug sorted first, silently picking one
// of several.

// overviewLimit bounds the global feed. Smaller than historyLimit because
// this is the glance-at-it page: an operator who wants a pipeline's whole
// history opens that pipeline.
const overviewLimit = 50

// feedLength is how much of that feed the root draws until ?runs= asks for
// more: the newest few are what a glance is for.
const feedLength = 10

// feedLimit reads ?runs=, clamped to [feedLength, overviewLimit]; anything
// that is not a number is the default rather than an error page.
func feedLimit(asked string) int {
	n, err := strconv.Atoi(asked)
	if err != nil {
		return feedLength
	}

	return min(max(n, feedLength), overviewLimit)
}

// overviewRun is one row of the global feed: a run, plus the slug that makes
// it reachable.
type overviewRun struct {
	store.RunRow

	Pipeline string
}

// overviewPipeline is one served pipeline, with what the state file records
// about it alongside what this process knows.
//
// The last three fields are the answer to "is it moving, and if not, why" —
// the question this table could not answer at all. A paused pipeline's board
// says so on every one of its own pages, but the root is where an operator
// looks first, and there it read as a quiet one.
type overviewPipeline struct {
	Slug   string
	Jobs   int
	Paused bool
	// Latest is the run that made the row red, else its newest run across every job; zero when it has never run.
	Latest store.RunRow
	HasRun bool
	// Mark, Attention and InFlight are the switcher's own reading of the
	// pipeline, handed over rather than asked again, so the row and the
	// switcher cannot disagree. InFlight is what the trigger queue still owes
	// — the difference between a pipeline with nothing to do and one that is
	// not being drained.
	Mark      mark
	Attention int
	InFlight  int
	// Held is how many of its jobs the circuit breaker holds.
	Held int
	// Chips are the pipeline's jobs upstream first, otherwise in its own order, each colored by its
	// latest run — the answer to "which job is red" that a last-run column
	// cannot give, and each the link to that job's transcript.
	Chips []jobChip
	// Broken is why the daemon holds this pipeline and does not serve it; every other field is zero then.
	Broken string
	Next   nextView
}

// nextView is what makes the pipeline move next without a person: the earliest cron slot, and the other resources whose new versions trigger it.
type nextView struct {
	At time.Time
	On []string
}

// Lead is the trigger named on the row; the rest are counted, since a list of names pushed the table sideways.
func (n nextView) Lead() string {
	if len(n.On) == 0 {
		return ""
	}

	return n.On[0]
}

// Rest is the triggers after Lead.
func (n nextView) Rest() []string {
	if len(n.On) < 2 {
		return nil
	}

	return n.On[1:]
}

// stripJobs is the widest pipeline whose every job gets a run strip; past it a strip per job wraps the row, so only red jobs keep theirs.
const stripJobs = 4

// laneRuns is how many of a job's runs its strip shows.
const laneRuns = 10

// mapJobs is the widest pipeline drawn as named cells; past it the cells wrapped a row to a screenful, so every job is a tick and only the jobs that want a person keep a name.
const mapJobs = 6

// mapNamed is how many jobs a map row names before it counts the rest.
const mapNamed = 3

// Mapped is a row past mapJobs, drawn as a job map rather than named cells.
func (p overviewPipeline) Mapped() bool { return len(p.Chips) > mapJobs }

func (p overviewPipeline) wanting() []jobChip {
	var chips []jobChip

	for _, chip := range p.Chips {
		if chip.Red() || chip.Running {
			chips = append(chips, chip)
		}
	}

	return chips
}

// Named is what a map row names: the jobs that are red or running, the first mapNamed of them in upstream-first order.
func (p overviewPipeline) Named() []jobChip {
	chips := p.wanting()

	return chips[:min(len(chips), mapNamed)]
}

// NamedRest is how many wanting jobs a map row counts rather than names.
func (p overviewPipeline) NamedRest() int { return max(len(p.wanting())-mapNamed, 0) }

// MapTallyIn says in words what a map row's ticks draw, so the ticks are never the only carrier.
func (p overviewPipeline) MapTallyIn(loc *locale) string {
	var failed, errored, running, held, never int

	for _, chip := range p.Chips {
		switch {
		case chip.Held:
			held++
		case chip.Class == "st-failed":
			failed++
		case chip.Class == "st-errored":
			errored++
		}

		if chip.Running {
			running++
		} else if chip.Class == "st-none" {
			never++
		}
	}

	parts := []string{loc.count("overview.map.jobs", len(p.Chips))}

	for _, part := range []struct {
		key string
		n   int
	}{{"overview.map.failed", failed}, {"overview.map.errored", errored}, {"overview.map.running", running}, {"overview.map.held", held}, {"overview.map.never", never}} {
		if part.n > 0 {
			parts = append(parts, loc.text(part.key, part.n))
		}
	}

	if len(parts) == 1 {
		parts = append(parts, loc.text("overview.map.allpassed"))
	}

	return strings.Join(parts, " · ")
}

// Red is a row that wants a person: a job failed or errored, the breaker holds one, or the daemon cannot serve it. Read off the mark with the header tally's own >= discFailed, so the stripe, the glyph and the "failing" count agree; a paused pipeline that is also failing is red, as its mark is.
func (p overviewPipeline) Red() bool {
	return p.Broken != "" || p.Held > 0 || p.Mark.Disc >= discFailed
}

// RedWords is what the root's live region says of a red row: the jobs that
// made it red, or that it is not being served at all.
func (p overviewPipeline) RedWords() string { return p.RedWordsIn(englishLocale()) }

func (p overviewPipeline) RedWordsIn(loc *locale) string {
	if p.Broken != "" {
		return loc.text("overview.notserved")
	}

	words := []string{}

	for _, chip := range p.Chips {
		if chip.Red() {
			words = append(words, loc.text("overview.red.chip", chip.Name, loc.word("status", chip.Word)))
		}
	}

	return strings.Join(words, loc.text("list.sep"))
}

// overviewTally is the overview header's count of rows that want a person.
// Failing is read off the mark, so it agrees with the glyph on each row.
type overviewTally struct {
	Paused  int
	Failing int
	Broken  int
}

func tallyOverview(rows []overviewPipeline) overviewTally {
	var tally overviewTally

	for _, row := range rows {
		if row.Broken != "" {
			tally.Broken++

			continue
		}

		if row.Paused {
			tally.Paused++
		}

		if row.Mark.Disc >= discFailed {
			tally.Failing++
		}
	}

	return tally
}

// jobChip is one job on an overview row: a cell colored the way the graph
// colors the same node — by its latest FINISHED run, so a red job being
// rebuilt stays red with a running bar under it, the rule the pipeline's
// mark folds by.
// Held outranks the run: the breaker is why it will not move on its own.
type jobChip struct {
	// Slug is the pipeline's, for the cell's link.
	Slug  string
	Name  string
	Class string
	// Glyph is the cell's whole visible content; Word is what the cell says
	// to a reader who cannot see it.
	Glyph   string
	Word    string
	Running bool
	Held    bool
	// ranClass is the class its run gave it, kept when a pause took Class.
	ranClass string
	// Fed is a job that gets a resource passed: by the job drawn before it, which is what earns the arrow between them.
	Fed bool
	// Run is the finished run the cell is colored by, for Latest to follow on a red row.
	Run    store.RunRow
	HasRun bool
	// History is the job's last laneRuns runs, oldest first.
	History []store.RunRow
}

// Empty is how many of the strip's laneRuns slots no run fills yet, drawn before the oldest so the newest always sits at the right edge.
func (c jobChip) Empty() int {
	if len(c.History) == 0 {
		return 0
	}

	return max(laneRuns-len(c.History), 0)
}

// MapClass is the chip's tick on a map: a running job that is not red reads as running, since a map has no bar to draw under it. A paused job keeps its run's tick: ticks read apart by shape, and paused has none of its own.
func (c jobChip) MapClass() string {
	if c.Running && !c.Red() {
		return "st-running"
	}

	if c.Class == "st-paused" {
		return c.ranClass
	}

	return c.Class
}

// Red is a chip whose run Latest reports and whose strip survives the wide-pipeline cap.
func (c jobChip) Red() bool {
	return c.Held || c.Class == "st-failed" || c.Class == "st-errored"
}

// jobChips reads a pipeline's jobs through the board's own view of them, so the root and the graph cannot color one job two ways. Every read here but the strips' is one the pipeline's mark already made, memoized on reads.
func jobChips(ctx context.Context, reads *pipelineReads) []jobChip {
	pipeline := reads.target

	latest, err := reads.LatestRunByJob(ctx)
	if err != nil {
		latest = nil
	}

	// A read that fails leaves every cell unheld rather than failing the row.
	held, err := reads.HeldJobs(ctx)
	if err != nil {
		held = nil
	}

	heldBy := map[string]store.HeldJob{}
	for _, job := range held {
		heldBy[job.Name] = job
	}

	byPerson, err := reads.PausedJobs(ctx)
	if err != nil {
		byPerson = nil
	}

	jobs := pipeline.Config().Jobs
	views := make([]jobView, 0, len(jobs))

	for _, job := range jobs {
		view := buildJobView(job, latest, heldBy)
		_, view.Paused = byPerson[job.Name]
		views = append(views, view)
	}

	withLastFinished(ctx, reads, views)

	views = upstreamFirst(views)

	chips := make([]jobChip, 0, len(views))

	for i, view := range views {
		chip := chipFor(view)
		chip.Slug = pipeline.Slug
		chip.Fed = i > 0 && fedBy(view, views[i-1].Name)

		if view.HasRun && strips(len(views), chip) {
			chip.History = jobHistory(ctx, reads, view.Name)
		}

		chips = append(chips, chip)
	}

	return chips
}

// strips is whether a job draws its run strip: every job up to stripJobs, only red ones up to mapJobs, and none on a map, which has no strips to fill.
func strips(jobs int, chip jobChip) bool {
	return jobs <= mapJobs && (jobs <= stripJobs || chip.Red())
}

func chipFor(view jobView) jobChip {
	chip := jobChip{
		Name:    view.Name,
		Class:   finishedClass(view),
		Running: view.HasRun && statusWord(view.Latest.Status) == "running",
		Held:    view.Held,
	}

	chip.Run, chip.HasRun = lastFinished(view)

	chip.Word = strings.TrimPrefix(chip.Class, "st-")
	if chip.Word == "none" {
		chip.Word = "never ran"
	}

	if chip.Held {
		chip.Class, chip.Word = "st-held", "held"
	}

	// A person's pause is blue, as Concourse draws a paused job, but never over red: why the row is red is what the cell is for.
	if view.Paused && !chip.Red() {
		chip.ranClass, chip.Class, chip.Word, chip.Glyph = chip.Class, "st-paused", "paused", "⏸"
	}

	// The row's mark is its one glyph; a cell adds one only when it is why the row is red.
	if chip.Red() {
		chip.Glyph = statusMark(chip.Word)
		if chip.Held {
			chip.Glyph = "⊘"
		}
	}

	return chip
}

// upstreamFirst orders jobs so each comes after every job it gets a resource passed: by, config order otherwise, so the arrow does not depend on which job the author happened to write first.
func upstreamFirst(views []jobView) []jobView {
	remaining := slices.Clone(views)
	ordered := make([]jobView, 0, len(views))

	waiting := func(view jobView) bool {
		for _, other := range remaining {
			if other.Name != view.Name && fedBy(view, other.Name) {
				return true
			}
		}

		return false
	}

	for len(remaining) > 0 {
		// A cycle the load let through takes its first job in config order, so nothing is dropped.
		next := 0

		for i, view := range remaining {
			if !waiting(view) {
				next = i

				break
			}
		}

		ordered = append(ordered, remaining[next])
		remaining = slices.Delete(remaining, next, next+1)
	}

	return ordered
}

func fedBy(view jobView, upstream string) bool {
	for _, input := range view.Inputs {
		if slices.Contains(input.Passed, upstream) {
			return true
		}
	}

	return false
}

// jobHistory is a job's newest runs, oldest first: from the listing's one read when it made one, else the job page's own ListRuns. A read that fails draws no strip rather than failing the row.
func jobHistory(ctx context.Context, reads *pipelineReads, job string) []store.RunRow {
	if reads.history != nil {
		runs := slices.Clone(reads.history[job])
		slices.Reverse(runs)

		return runs
	}

	runs, err := reads.target.Store.ListRuns(ctx, job, laneRuns)
	if err != nil {
		return nil
	}

	slices.Reverse(runs)

	return runs
}

// newestRun is the pipeline's most recent run of any job: the newest head of the listing's histories when it read them, else the store's own answer.
func newestRun(ctx context.Context, reads *pipelineReads) (store.RunRow, bool) {
	if reads.history == nil {
		runs, err := reads.target.Store.ListRuns(ctx, "", 1)
		if err != nil || len(runs) == 0 {
			return store.RunRow{}, false
		}

		return runs[0], true
	}

	var (
		newest store.RunRow
		found  bool
	)

	// Two runs started in the same instant are told apart by id, so the row does not flicker between them.
	for _, runs := range reads.history {
		if head := runs[0]; !found || head.StartedAt.After(newest.StartedAt) || (head.StartedAt.Equal(newest.StartedAt) && head.ID > newest.ID) {
			newest, found = head, true
		}
	}

	return newest, found
}

// redRun is the run that made a red row red, so Latest cannot report a later green run of another job beside a red mark. With several red jobs it is the newest, not the first in config order: a days-old failure would otherwise stand as Latest beside a fresh one.
func redRun(chips []jobChip) (store.RunRow, bool) {
	var (
		newest store.RunRow
		found  bool
	)

	for _, chip := range chips {
		if chip.Red() && chip.HasRun && (!found || chip.Run.StartedAt.After(newest.StartedAt)) {
			newest, found = chip.Run, true
		}
	}

	return newest, found
}

// nextFor reads the pipeline's triggers off its config: cron resources become a time through cronNext, the rest are named. A cron that cannot answer is named instead, so the cell never claims manual for a triggered pipeline. A job the breaker holds is skipped: its automatic triggers are dropped at dispatch, so only a person moves it.
func nextFor(cfg *config.Config, held map[string]bool, cronNext CronNext, now time.Time) nextView {
	var (
		next nextView
		seen []string
	)

	for _, job := range cfg.Jobs {
		if held[job.Name] {
			continue
		}

		for _, input := range job.Inputs() {
			// A passed: input is handed over by an upstream job, not something the pipeline waits on from outside.
			if !input.Trigger || len(input.Passed) > 0 || slices.Contains(seen, input.Resource) {
				continue
			}

			seen = append(seen, input.Resource)

			at, ok := cronAt(cfg, input.Resource, cronNext, now)
			if !ok {
				next.On = append(next.On, input.Resource)

				continue
			}

			if next.At.IsZero() || at.Before(next.At) {
				next.At = at
			}
		}
	}

	return next
}

func cronAt(cfg *config.Config, name string, cronNext CronNext, now time.Time) (time.Time, bool) {
	res, err := cfg.FindResource(name)
	if err != nil || !cfg.IsCron(*res) || cronNext == nil {
		return time.Time{}, false
	}

	at, err := cronNext(*res, now)

	return at, err == nil && !at.IsZero()
}

// nextTagIn is how long until a cron slot, with the clock time for a pointer and both for a screen reader. Relative because a clock time needed a day beside it to mean anything, and named the wrong day a week out.
func nextTagIn(loc *locale, at time.Time) template.HTML {
	short, spoken := untilCompactIn(loc, time.Until(at))
	clock := at.Format("Mon Jan 2 15:04 MST")

	//nolint:gosec // G203: every interpolation is escaped here; the words come from a translator's catalog
	return template.HTML(fmt.Sprintf(`<time datetime="%s" title="%s"><span aria-hidden="true">%s</span><span class="visually-hidden">%s, %s</span></time>`,
		html.EscapeString(at.UTC().Format(time.RFC3339)), html.EscapeString(clock), html.EscapeString(short), html.EscapeString(spoken), html.EscapeString(clock)))
}

// handleIndex answers the bare root, and its answer depends on how many
// pipelines this process serves.
//
// One — the overwhelmingly common case — redirects straight through to that
// pipeline's board, so nobody pays a click for a list of one. Several render
// the overview, because with several there is no defensible pipeline to pick.
// None renders the empty page: a daemon holds nothing until somebody sets a
// pipeline into it, and the page that says how is the whole of its UI.
func (s *Server) handleIndex(c *echo.Context) error {
	served := s.servedTo(c)

	// A broken pipeline stops the shortcuts: redirected past, or shown the empty page, nobody would learn the daemon holds one it is not serving.
	broken := len(s.brokenTo(c)) > 0

	if len(served) == 0 && !broken {
		//nolint:wrapcheck // render errors surface through the shared error handler
		return c.Render(http.StatusOK, "empty", map[string]any{"Nav": s.globalNav(c)})
	}

	if len(served) == 1 && !broken {
		//nolint:wrapcheck // echo's redirect error is returned verbatim by every handler here
		return c.Redirect(http.StatusFound, "/p/"+served[0].Slug)
	}

	limit := feedLimit(c.QueryParam("runs"))

	// One past the limit, so "more" is drawn only when there is more.
	runs, err := s.recentRunsAcross(c.Request().Context(), served, limit+1)
	if err != nil {
		return err
	}

	more := len(runs) > limit && limit < overviewLimit
	runs = runs[:min(len(runs), limit)]

	// The shell gathered every served pipeline's attention already, to mark
	// the switcher; handing those counts to the table is what stops the root
	// asking the same six questions of the same databases twice per render.
	nav := s.globalNav(c)
	nav.Fleet = true

	pipelines := s.overviewPipelines(c, nav)

	//nolint:wrapcheck // render errors surface through the shared error handler
	return c.Render(http.StatusOK, "overview", map[string]any{
		"Nav":       nav,
		"Title":     "pipelines",
		"Pipelines": pipelines,
		"Tally":     tallyOverview(pipelines),
		"Runs":      runs,
		"More":      more,
		"MoreURL":   fmt.Sprintf("/?runs=%d", overviewLimit),
		"MoreCount": overviewLimit,
	})
}

// overviewPipelines describes what this process serves, sorted by slug.
//
// A few reads per pipeline, plus one per job strip, rather than one cross-pipeline query: a daemon holds a handful, they need not share a database, and a Reader can only answer what it can name. A read that fails leaves its field zero rather than failing the page — a root that will not render says less about a pipeline than a row missing one column.
func (s *Server) overviewPipelines(c *echo.Context, nav navData) []overviewPipeline {
	ctx := c.Request().Context()
	served := s.servedTo(c)

	summaries := make(map[string]pipelineSummary, len(nav.Pipelines))
	for _, summary := range nav.Pipelines {
		summaries[summary.Slug] = summary
	}

	out := make([]overviewPipeline, 0, len(served))

	for _, pipeline := range served {
		summary := summaries[pipeline.Slug]
		reads := readsOf(c, pipeline)
		row := overviewPipeline{
			Slug: pipeline.Slug,
			Jobs: len(pipeline.Config().Jobs),
			// Its own pause, not Paused: under PauseAll every row would say paused, and the row is where a reader sees what each returns to.
			Paused:    reads.PipelinePaused(ctx),
			Mark:      summary.Mark,
			Attention: summary.Attention,
			InFlight:  summary.InFlight,
			Chips:     jobChips(ctx, reads),
		}

		heldJob := map[string]bool{}

		held, err := reads.HeldJobs(ctx)
		if err == nil {
			row.Held = len(held)

			for _, job := range held {
				heldJob[job.Name] = true
			}
		}

		// A paused job's triggers queue and wait, so it promises no time either.
		byPerson, err := reads.PausedJobs(ctx)
		if err == nil {
			for name := range byPerson {
				heldJob[name] = true
			}
		}

		row.Next = nextFor(pipeline.Config(), heldJob, s.cronNext, time.Now())

		row.Latest, row.HasRun = redRun(row.Chips)
		if !row.HasRun {
			row.Latest, row.HasRun = newestRun(ctx, reads)
		}

		out = append(out, row)
	}

	for _, broken := range s.brokenTo(c) {
		out = append(out, overviewPipeline{Slug: broken.Name, Broken: broken.Reason, Mark: summaries[broken.Name].Mark})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })

	return out
}

// recentRunsAcross reads the newest runs of every SERVED pipeline, newest
// first.
//
// Grouped by state FILE rather than queried per pipeline, because served
// pipelines need not share one: one daemon holding several pipelines gives each its
// own `.steps/<name>.db` unless --db says otherwise. Within a file, one
// ordered query does the interleaving; across files there is nothing to do
// but merge, and each group returns its own top `limit` so the merge cannot
// be short of rows it should have had.
//
// Only pipelines this process serves are named, so a file shared with a
// pipeline nobody here loaded contributes nothing — a row with no route
// behind it is worse than a missing one, and the feed is bounded, so it would
// crowd out rows that do have one.
func (s *Server) recentRunsAcross(ctx context.Context, served []*Pipeline, limit int) ([]overviewRun, error) {
	var (
		handles = map[string]store.Store{}
		names   = map[string][]string{}
		// The store scopes itself by pipeline NAME and the URL is built from
		// the slug. They are the same string today — both come from
		// resolvePipelineName — but they are assigned in two places, and a
		// feed that assumed it would link every row somewhere wrong the day
		// that stopped being true.
		slugByName = map[string]string{}
	)

	for _, pipeline := range served {
		database := pipeline.Store.Description()
		name := pipeline.Store.Pipeline()

		handles[database] = pipeline.Store
		names[database] = append(names[database], name)
		slugByName[name] = pipeline.Slug
	}

	var runs []overviewRun

	for database, handle := range handles {
		rows, err := handle.Reader().RecentRuns(ctx, names[database], limit)
		if err != nil {
			return nil, fmt.Errorf("web: %w", err)
		}

		for _, row := range rows {
			runs = append(runs, overviewRun{RunRow: row.RunRow, Pipeline: slugByName[row.Pipeline]})
		}
	}

	sort.SliceStable(runs, func(i, j int) bool {
		return runs[i].StartedAt.After(runs[j].StartedAt)
	})

	if len(runs) > limit {
		runs = runs[:limit]
	}

	return runs, nil
}
