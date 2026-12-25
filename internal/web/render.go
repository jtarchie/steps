package web

// Templates, and the small formatting decisions they share.

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/runview"
	"github.com/jtarchie/steps/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

// renderer is echo's template bridge.
//
// One parsed set PER PAGE, rather than one set for everything: each page file
// defines a template literally named "page", which the layout invokes. Go
// templates can only invoke a name known at parse time, so a single shared
// set would leave every page fighting over that one name and the last file
// parsed would win — silently, and identically on every route.
type renderer struct {
	pages   map[string]*template.Template
	version string

	// resolve answers a request's locale; the server sets it, and a bare renderer is English.
	resolve func(*http.Request) *locale
	picked  func(*http.Request) bool

	mu     sync.Mutex
	others map[string]map[string]*template.Template
}

func newRenderer(version string) (*renderer, error) {
	english, err := loadLocale(englishTag)
	if err != nil {
		return nil, err
	}

	pages, err := parsedPages(english)
	if err != nil {
		return nil, err
	}

	if version == "" {
		version = "dev"
	}

	// The map is the server's own, the templates in it shared: a caller that drops a page must not drop it for every server.
	return &renderer{pages: maps.Clone(pages), version: version, others: map[string]map[string]*template.Template{}}, nil
}

// pagesFor is the template set whose funcs say loc's words. Each locale parses once, on first use, so production never pays for the pseudo-locale.
func (r *renderer) pagesFor(loc *locale) (map[string]*template.Template, error) {
	if loc == nil || loc.tag == englishTag {
		return r.pages, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if pages, ok := r.others[loc.tag]; ok {
		return pages, nil
	}

	pages, err := parsedPages(loc)
	if err != nil {
		return nil, err
	}

	r.others[loc.tag] = pages

	return pages, nil
}

// page is one template of loc's set.
func (r *renderer) page(loc *locale, name string) (*template.Template, bool) {
	pages, err := r.pagesFor(loc)
	if err != nil {
		return nil, false
	}

	tmpl, ok := pages[name]

	return tmpl, ok
}

var parsedByLocale sync.Map

// parsedPages parses every page against one locale, once per process and shared by every server: the templates are embedded and the only state in their funcs is the locale they were bound to, and an executed html/template is safe to share.
func parsedPages(loc *locale) (map[string]*template.Template, error) {
	once, _ := parsedByLocale.LoadOrStore(loc.tag, sync.OnceValues(func() (map[string]*template.Template, error) { return parseAll(loc) }))

	return once.(func() (map[string]*template.Template, error))()
}

func parseAll(loc *locale) (map[string]*template.Template, error) {
	layout, err := assets.ReadFile("templates/layout.html")
	if err != nil {
		return nil, fmt.Errorf("web: could not read layout: %w", err)
	}

	files, err := assets.ReadDir("templates")
	if err != nil {
		return nil, fmt.Errorf("web: could not list templates: %w", err)
	}

	pages := map[string]*template.Template{}

	for _, file := range files {
		name := strings.TrimSuffix(file.Name(), ".html")
		if name == "layout" {
			continue
		}

		body, readErr := assets.ReadFile("templates/" + file.Name())
		if readErr != nil {
			return nil, fmt.Errorf("web: could not read %q: %w", file.Name(), readErr)
		}

		tmpl, parseErr := template.New(name).Funcs(templateFuncs(loc)).Funcs(runFuncs(loc)).Parse(string(layout))
		if parseErr != nil {
			return nil, fmt.Errorf("web: could not parse layout for %q: %w", name, parseErr)
		}

		tmpl, parseErr = tmpl.Parse(string(body))
		if parseErr != nil {
			return nil, fmt.Errorf("web: could not parse %q: %w", file.Name(), parseErr)
		}

		pages[name] = tmpl
	}

	return pages, nil
}

// Render executes the named page inside the layout.
func (r *renderer) Render(c *echo.Context, w io.Writer, name string, data any) error {
	loc := r.localeOf(c)

	tmpl, ok := r.page(loc, name)
	if !ok {
		return fmt.Errorf("web: no template named %q", name)
	}

	values, isMap := data.(map[string]any)
	if !isMap {
		values = map[string]any{"Data": data}
	}

	values["Page"] = name
	values["Section"] = sectionOf(name)
	values["Version"] = r.version
	values["Lang"] = loc.tag
	values["LangPicked"] = c != nil && r.resolve != nil && r.picked(c.Request())

	if _, ok := values["Title"]; !ok {
		values["Title"] = ""
	}

	err := tmpl.ExecuteTemplate(w, "layout", values)
	if err != nil {
		return fmt.Errorf("web: could not render %q: %w", name, err)
	}

	return nil
}

// crumb is one segment of a detail page's breadcrumb trail. An empty URL
// marks the segment the reader is on.
type crumb struct{ Label, URL string }

// sectionOf maps a page template to the nav tab it lives under, so entering a
// detail page does not unlight the whole bar. Defaults to the template's own
// name, which is exactly what the collection pages are called.
func sectionOf(page string) string {
	switch page {
	case "job", "follow":
		return "jobs"
	case "resource":
		return "resources"
	case "export":
		return "mcp"
	case "run", "node", "config":
		// config is reached from a run page — the configuration THAT run
		// executed — so it belongs under the same tab rather than unlighting
		// the whole bar.
		return "runs"
	default:
		return page
	}
}

// assetHandler serves one embedded file with a validator, so a browser that already holds it asks and is told 304 instead of taking the ~80KB of stylesheet and library again on every navigation. The tag is the content's own hash, computed once because the embedded bytes cannot change, which is what lets `no-cache` be safe: a vendored bump changes the tag, and the next request after it gets the new bytes.
func assetHandler(path, contentType string) echo.HandlerFunc {
	type loaded struct {
		data []byte
		etag string
	}

	load := sync.OnceValues(func() (loaded, error) {
		data, err := assets.ReadFile(path)
		if err != nil {
			return loaded{}, fmt.Errorf("web: %w", err)
		}

		sum := sha256.Sum256(data)

		return loaded{data: data, etag: `"` + hex.EncodeToString(sum[:8]) + `"`}, nil
	})

	return func(c *echo.Context) error {
		asset, err := load()
		if err != nil {
			return err
		}

		header := c.Response().Header()
		header.Set(echo.HeaderContentType, contentType)
		header.Set("ETag", asset.etag)
		header.Set("Cache-Control", "no-cache")

		// A range ServeContent computes is offsets into the plain file, which a gzipped response makes wrong; assets are small enough to always send whole.
		c.Request().Header.Del("Range")
		http.ServeContent(c.Response(), c.Request(), path, time.Time{}, bytes.NewReader(asset.data))

		return nil
	}
}

// templateFuncs are the formatting decisions the templates share. They live
// here rather than in the templates because a duration rendered two ways on
// two pages is a bug that only ever gets noticed by the person comparing them.
func templateFuncs(loc *locale) template.FuncMap {
	return template.FuncMap{
		"t":           loc.text,
		"foreign":     loc.foreign,
		"enAttr":      loc.enAttr,
		"extLink":     extLink,
		"mcpStatus":   loc.mcpStatus,
		"followWords": loc.followWords,

		"languages":    languageChoices,
		"word":         loc.word,
		"tabsOf":       loc.tabsOf,
		"attemptPanel": attemptPanel,
		"join":         strings.Join,
		"redWords":     func(p overviewPipeline) string { return p.RedWordsIn(loc) },
		"mapTally":     func(p overviewPipeline) string { return p.MapTallyIn(loc) },
		"cellTitle":    func(c versionCell) string { return c.TitleIn(loc) },
		"budget":       func(d agentDialView) string { return d.BudgetIn(loc) },
		"markWords":    func(m mark) string { return m.WordsIn(loc) },
		"tn":           loc.count,
		"statusText":   func(raw reflect.Value) string { return loc.word("status", statusWord(raw.String())) },
		"code":         func(s string) template.HTML { return template.HTML("<code>" + html.EscapeString(s) + "</code>") }, //nolint:gosec // escaped
		"strong":       func(s string) template.HTML { return template.HTML("<b>" + html.EscapeString(s) + "</b>") },       //nolint:gosec // escaped
		"secs":         func(s float64) string { return formatDuration(time.Duration(s * float64(time.Second))) },
		"actorTag":     loc.actorTag,
		"actorLabel":   func(stored string) string { return loc.actorLabel(actor.Parse(stored)) },
		"th":           loc.html,
		"duration":     formatDuration,
		"ago":          func(t time.Time) string { return formatAgoIn(loc, t) },
		"agoTag":       func(t time.Time) template.HTML { return agoTagIn(loc, t) },
		"nextTag":      func(t time.Time) template.HTML { return nextTagIn(loc, t) },
		"agoCompact":   func(t time.Time) template.HTML { return agoCompactTagIn(loc, t) },
		"elapsedTag":   elapsedTag,
		"stamp":        formatStamp,
		"short":        shortID,
		"statusWord":   templateStatusWord,
		// A stored actor read back for the "actor" template, which is the one
		// place a who is drawn.
		"actorOf": actor.Parse,
		// The footer's copyright year, read at render so a daemon left running
		// over new year's eve does not print last year.
		"year": func() int { return time.Now().Year() },
		// JSON is parsed and highlighted rather than re-indented — see
		// jsonview.go. jsonValue folds a bulky payload behind a summary for a
		// transcript row; jsonPre is the same rendering for a page that gives
		// it a <pre> of its own.
		"jsonValue":    jsonValue,
		"lazyValue":    lazyValue,
		"messageValue": messageValue,
		"messageFold":  messageFold,
		"speaker":      speaker,
		// hx-get is a plain attribute to html/template: HTML-escaped, never
		// URL-encoded, so a name's `#` or `?` would end the path early.
		"pathseg":       url.PathEscape,
		"stepBodyURL":   stepBodyURL,
		"configurl":     configURL,
		"keptOutputURL": keptOutputURL,
		"jsonPre":       jsonPre,
		// Process output: colour codes are drawn, not shown as `[31m` garbage (termout.go). Applied at render, not record, so stored output stays raw for later steps and the kept full-output download.
		"outputPre":   outputPre,
		"outputChunk": outputChunk,
		// A version arrives as a store.VersionKey and a payload as a string;
		// a template refuses either for a func taking the other.
		"jsonLine": func(raw reflect.Value) template.HTML { return jsonLine(raw.String()) },
		"facts":    keptFacts,
		// prose resolves to the hybrid (detect.go) rather than to
		// renderProse directly: renderProse remains the fallback for text
		// that detection has nothing to say about, but "prosebody" — the one
		// template that draws an agent's answer on both the run and node
		// pages — must pick up highlighting with no template edit.
		"prose":     renderModelText,
		"message":   highlightMessage,
		"note":      highlightNote,
		"thousands": thousands,
		"compact":   compactCount,
		"lower":     strings.ToLower,
		"trimMD":    func(name string) string { return strings.TrimSuffix(name, ".md") },
		"sparkline": sparkline,
		// The sparkline's geometry: bars are 6 wide on an 8-unit pitch, drawn
		// from a 16-high baseline. Arithmetic in the template rather than
		// pre-baked coordinates in the model, so the chart stays a
		// presentation detail.
		"mul2":  func(n int) int { return n * 8 },
		"sub16": func(n int) int { return 16 - n },
		"slug":  runview.Slug,
		"mark":  statusMark[string],
		// The tab badges: one lookup into the list nav() already gathered,
		// rather than six count fields that could each be stale differently.
		"attentionOn":   attentionOn,
		"attentionTabs": attentionTabs,
		"sectionTab":    sectionTab,
		// The activity page narrowed by one more field: every name in a row is a link that filters by it.
		"filterURL": withQuery,
		"pathQuery": pathQuery,
		// The name a tool is offered under, the same one an agent's grant uses.
		"toolName": config.ToolSpecName,
		"rfc3339":  func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
		// The recursive step template needs both the page (for
		// pipeline-scoped links) and the step it is drawing; a Go template
		// passes exactly one argument, so they are paired here.
		"stepctx": func(page map[string]any, step *stepView) stepCtx {
			return stepCtx{Page: page, Step: step}
		},
		"turnctx": newTurnCtx,
		"waitctx": func(nav navData, item any) waitCtx { return waitCtx{Nav: nav, Item: item} },
		"listctx": func(nav navData, item any) waitCtx { return waitCtx{Nav: nav, Item: item, Listed: true} },
		"pendingctx": func(step *stepView) turnCtx {
			pending := newTurnCtx(nil, step, step.Unanswered())
			pending.Pending = true

			return pending
		},
		"mcpctx": func(page map[string]any, row mcpRow) mcpCtx {
			return mcpCtx{Page: page, Row: row}
		},
	}
}

// FormatUSD renders a dollar figure at the precision an agent run actually
// costs. Four decimals rather than two: a single cheap step lands in the
// fractions of a cent, and rounding those to $0.00 loses exactly the number
// the column exists to show — the same reading an unpriced run must never
// produce.
//
// Exported because the terminal report (`steps runs cost`) prints the same
// figures from the same rows, and two spellings of "how much" would disagree
// on exactly the cheap runs where the difference is the whole answer.
func FormatUSD(amount float64) string {
	if amount >= 1 {
		return fmt.Sprintf("$%.2f", amount)
	}

	return fmt.Sprintf("$%.4f", amount)
}

// formatDuration renders a duration the way a terminal would: whole seconds
// below a minute, m/s above, and a dash for nothing.
func formatDuration(d time.Duration) string {
	if d <= 0 {
		return "—"
	}

	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}

	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}

	minutes := int(d.Minutes())
	seconds := int(d.Seconds()) % 60

	if minutes < 60 {
		return fmt.Sprintf("%dm %02ds", minutes, seconds)
	}

	hours := minutes / 60
	if hours < 24 {
		return fmt.Sprintf("%dh %02dm", hours, minutes%60)
	}

	return fmt.Sprintf("%dd %02dh", hours/24, hours%24)
}

// formatAgoIn is formatAgo in loc's words. The duration inside keeps its spelling in every locale, so only the pattern around it moves.
func formatAgoIn(loc *locale, t time.Time) string {
	if t.IsZero() {
		return "—"
	}

	elapsed := time.Since(t)
	if elapsed < 0 {
		return loc.text("time.justnow")
	}

	return loc.text("time.ago", formatDuration(elapsed))
}

// formatStamp renders an absolute local timestamp.
func formatStamp(t time.Time) string {
	if t.IsZero() {
		return "—"
	}

	return t.Local().Format("2006-01-02 15:04:05")
}

// shortID abbreviates a run id or hash to the length a person actually reads.
func shortID(id string) string {
	const shortLen = 7
	if len(id) <= shortLen {
		return id
	}

	return id[:shortLen]
}

// statusWord maps a stored status to the word the UI shows. The vocabulary
// differs by table (a node says "succeeded", a run says "succeeded", a pending queue row "queued"), and a
// reader should not have to know which table they are looking at.
func statusWord[S ~string](status S) string {
	switch string(status) {
	case events.StatusSucceeded:
		return "passed"
	case "pending":
		return "queued"
	case "":
		return "running"
	default:
		return string(status)
	}
}

// templateStatusWord is statusWord for a template, which hands a field over
// as the type it has — a run's store.RunStatus, a step's plain string — and
// refuses, at render, an argument not assignable to the func's parameter.
func templateStatusWord(status reflect.Value) string {
	return statusWord(status.String())
}

// thousands groups a count the way the CLI's own usage summary does
// ("34,500 tokens"), so the two front ends do not report the same number in
// two spellings.
// compactCount is a token count as a row can afford it: exact below ten thousand, then three figures and a unit. The exact number stays one fold away, on the step's own spend line.
func compactCount(n int) string {
	if n < 10_000 {
		return thousands(n)
	}

	// The step up happens where the ROUNDED value would, as FormatBinaryBytes does: 999,500 prints "1.0M", never "1000k".
	size, unit := float64(n)/1000, 0
	for size >= 999.5 && unit < len(compactUnits)-1 {
		size, unit = size/1000, unit+1
	}

	decimals := 1
	if size >= 99.95 {
		decimals = 0
	}

	return strconv.FormatFloat(size, 'f', decimals, 64) + compactUnits[unit]
}

var compactUnits = [...]string{"k", "M", "B"}

func thousands(n int) string {
	digits := strconv.Itoa(n)

	// Grouped after the sign rather than by recursing on -n: negating
	// math.MinInt64 yields itself, so that guard never terminated.
	sign := ""
	if strings.HasPrefix(digits, "-") {
		sign, digits = "-", digits[1:]
	}

	var out strings.Builder

	out.WriteString(sign)

	for i, digit := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out.WriteByte(',')
		}

		out.WriteRune(digit)
	}

	return out.String()
}

// sparkBar is one bar of a duration sparkline.
type sparkBar struct {
	Height int
	Failed bool
	Title  string
	// Dur and Status say the same thing Title does, apart, so a template can translate the words around them.
	Dur, Status string
}

// sparkline turns a job's recent runs into bars scaled to the slowest, oldest
// first — so the trend reads left to right like every other timeline here.
func sparkline(runs []store.RunRow) []sparkBar {
	const (
		maxBars   = 16
		maxHeight = 14
	)

	if len(runs) > maxBars {
		runs = runs[:maxBars]
	}

	var slowest time.Duration

	for _, run := range runs {
		if d := run.Duration(); d > slowest {
			slowest = d
		}
	}

	bars := make([]sparkBar, 0, len(runs))

	// ListRuns is newest-first; walk backwards so the chart reads oldest to
	// newest.
	for i := len(runs) - 1; i >= 0; i-- {
		run := runs[i] //nolint:nilaway // i starts at len-1, so a nil slice never enters the loop
		height := 1

		if slowest > 0 {
			height = int(float64(run.Duration()) / float64(slowest) * maxHeight)
			if height < 1 {
				height = 1
			}
		}

		bars = append(bars, sparkBar{
			Height: height,
			Failed: run.Status.Unfinished(),
			Title:  fmt.Sprintf("%s — %s", formatDuration(run.Duration()), statusWord(run.Status)),
			Dur:    formatDuration(run.Duration()),
			Status: statusWord(run.Status),
		})
	}

	return bars
}

// transcriptEvent mirrors internal/agent's persisted transcript shape. It is
// re-declared rather than imported because internal/agent is an execution
// package the web layer must not depend on — and the shape is a stored JSON
// contract, which is exactly the kind of thing two packages may each know.
type transcriptEvent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	Name string `json:"name,omitempty"`
	// Args stays raw rather than decoding to a map and marshaling it again.
	// Not because that would restore an order — internal/agent already stored
	// these as a map[string]any (transcript.go), so the model's own ordering
	// was canonicalized away upstream and no consumer can get it back. It
	// stays raw because a second reshape can only lose: a non-object args
	// value would decode to nothing, and the run transcript reads the very
	// same recorded bytes, so both pages show one string rather than two
	// re-encodings of it.
	Args    json.RawMessage   `json:"args,omitempty"`
	Content string            `json:"content,omitempty"`
	Agent   string            `json:"agent,omitempty"`
	Request string            `json:"request,omitempty"`
	Events  []transcriptEvent `json:"events,omitempty"`
}

// ArgsJSON is a call's arguments as they were recorded.
func (e transcriptEvent) ArgsJSON() string { return string(e.Args) }

// transcriptEvents decodes a stored transcript, yielding nil when there is
// none or it will not parse.
func transcriptEvents(raw string, ok bool) []transcriptEvent {
	if !ok || strings.TrimSpace(raw) == "" {
		return nil
	}

	var decoded []transcriptEvent

	err := json.Unmarshal([]byte(raw), &decoded)
	if err != nil {
		return nil
	}

	return decoded
}

// statusMark is a run status as one glyph, the vocabulary every mark and
// status line here shares.
func statusMark[S ~string](status S) string {
	switch statusWord(status) {
	case "passed":
		return "✓"
	case "failed":
		return "✗"
	case "errored":
		return "!"
	case "aborted":
		return "■"
	case "superseded":
		return "»"
	case "running":
		return "◐"
	case "queued":
		return "○"
	default:
		return ""
	}
}

func agoTagIn(loc *locale, t time.Time) template.HTML {
	if t.IsZero() {
		return `<span class="dim">—</span>`
	}

	//nolint:gosec // G203: both interpolations are machine-formatted, not input
	return template.HTML(fmt.Sprintf(`<time data-ago=%q>%s</time>`,
		t.UTC().Format(time.RFC3339Nano), template.HTMLEscapeString(formatAgoIn(loc, t))))
}

// agoCompact is a relative time in one coarse unit ("5d"), for places where
// width is the constraint, plus the words a screen reader should say for it:
// an abbreviation is read unpredictably ("5 d", "21 meters").
func agoCompact(elapsed time.Duration) (short, spoken string) {
	return agoCompactIn(englishLocale(), elapsed)
}

func agoCompactIn(loc *locale, elapsed time.Duration) (short, spoken string) {
	count, abbr, unit, ok := compactUnit(elapsed)
	if !ok {
		return loc.text("time.now.short"), loc.text("time.justnow")
	}

	return fmt.Sprintf("%d%s", count, abbr), loc.count("time.ago."+unit, count)
}

// untilCompact is agoCompact looking forward.
func untilCompact(ahead time.Duration) (short, spoken string) {
	return untilCompactIn(englishLocale(), ahead)
}

func untilCompactIn(loc *locale, ahead time.Duration) (short, spoken string) {
	count, abbr, unit, ok := compactUnit(ahead)
	if !ok {
		return loc.text("time.now.short"), loc.text("time.now.spoken")
	}

	return loc.text("time.in.short", fmt.Sprintf("%d%s", count, abbr)), loc.count("time.in."+unit, count)
}

// compactUnit floors a duration to its largest whole unit; unit names the catalog family that says it in words.
func compactUnit(d time.Duration) (count int, abbr, unit string, ok bool) {
	units := []struct {
		size        time.Duration
		abbr, whole string
	}{
		{24 * time.Hour, "d", "day"},
		{time.Hour, "h", "hour"},
		{time.Minute, "m", "minute"},
		{time.Second, "s", "second"},
	}

	for _, candidate := range units {
		count = int(d / candidate.size)
		if count < 1 {
			continue
		}

		return count, candidate.abbr, candidate.whole, true
	}

	return 0, "", "", false
}

func agoCompactTagIn(loc *locale, t time.Time) template.HTML {
	if t.IsZero() {
		return `<span class="dim">—</span>`
	}

	short, spoken := agoCompactIn(loc, time.Since(t))

	//nolint:gosec // G203: every interpolation is escaped here; the words come from a translator's catalog
	return template.HTML(fmt.Sprintf(`<time datetime="%s"><span aria-hidden="true">%s</span><span class="visually-hidden">%s</span></time>`,
		html.EscapeString(t.UTC().Format(time.RFC3339Nano)), html.EscapeString(short), html.EscapeString(spoken)))
}

// elapsedTag renders a duration that is still accumulating: a finished run
// gets a fixed value, a running one gets the start instant for the ticker to
// count from.
func elapsedTag(run store.RunRow) template.HTML {
	if !run.FinishedAt.IsZero() || run.StartedAt.IsZero() {
		return template.HTML(template.HTMLEscapeString(formatDuration(run.Duration()))) //nolint:gosec // G203: escaped above
	}

	//nolint:gosec // G203: both interpolations are machine-formatted, not input
	return template.HTML(fmt.Sprintf(`<time data-elapsed-since=%q>%s</time>`,
		run.StartedAt.UTC().Format(time.RFC3339Nano), template.HTMLEscapeString(formatDuration(run.Duration()))))
}

func (r *renderer) localeOf(c *echo.Context) *locale {
	if c == nil || r.resolve == nil {
		return englishLocale()
	}

	if loc, ok := c.Get(localeKey).(*locale); ok {
		return loc
	}

	loc := r.resolve(c.Request())
	c.Set(localeKey, loc)

	return loc
}
