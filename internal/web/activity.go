package web

// The activity log: what people did, recorded in one place as each mutating
// route succeeds, rather than by each handler remembering to.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"unicode/utf8"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/store"
)

// activityRoute is how one mutating route reads as an entry.
type activityRoute struct {
	action func(c *echo.Context) string
	target func(c *echo.Context, p *Pipeline) string
	detail func(c *echo.Context) map[string]string
	// role is what the route asks of the person calling it.
	role Role
	// before records ahead of the handler, for the one verb that leaves no handle to record through afterwards. A destroy that then fails leaves an entry for an attempt; the handler refuses an unknown pipeline before that can matter.
	before bool
}

func verb(name string) func(*echo.Context) string { return func(*echo.Context) string { return name } }

func param(name string) func(*echo.Context, *Pipeline) string {
	return func(c *echo.Context, _ *Pipeline) string { return c.Param(name) }
}

func numbered(noun, name string) func(*echo.Context, *Pipeline) string {
	return func(c *echo.Context, _ *Pipeline) string { return noun + " " + c.Param(name) }
}

func nothing(*echo.Context, *Pipeline) string { return "" }

// reasonDetail keeps what a person typed beside a decision, bounded: it is a note, and the approval row holds the whole of it.
func reasonDetail(c *echo.Context) map[string]string {
	reason := c.FormValue("reason")
	if reason == "" {
		return nil
	}

	const maxReason = 200
	if len(reason) > maxReason {
		reason = reason[:runeCut(reason, maxReason)] + "…"
	}

	return map[string]string{"reason": reason}
}

// runeCut is the largest cut point at or below limit that does not split a UTF-8 rune; s must be longer than limit.
func runeCut(s string, limit int) int {
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}

	return limit
}

func currentSHA(c *echo.Context, p *Pipeline) string {
	revision, found, err := p.Store.CurrentRevision(c.Request().Context())
	if err != nil || !found {
		return ""
	}

	return revision.SHA
}

// activityRoutes is every mutating route a person uses, by method and path. TestEveryMutatingRouteIsRecordedOrExcused holds it to the router, so a new one cannot ship unrecorded by accident.
var activityRoutes = map[string]activityRoute{
	"POST /p/:pipeline/jobs/:job/trigger": {role: RoleOperator, action: verb("trigger"), target: param("job"), detail: func(c *echo.Context) map[string]string {
		if c.FormValue("force") == forceAll {
			return map[string]string{"cache": "skipped"}
		}

		return nil
	}},
	"POST /p/:pipeline/runs/:run/rerun":  {role: RoleOperator, action: verb("rerun"), target: param("run")},
	"POST /p/:pipeline/runs/:run/resume": {role: RoleOperator, action: verb("resume"), target: param("run")},
	"POST /p/:pipeline/approvals/:id": {role: RoleOperator, action: func(c *echo.Context) string {
		if c.FormValue("decision") == "reject" {
			return "reject"
		}

		return "approve"
	}, target: numbered("approval", "id"), detail: reasonDetail},
	"POST /p/:pipeline/questions/:id":                         {role: RoleOperator, action: verb("answer"), target: numbered("question", "id")},
	"POST /p/:pipeline/jobs/:job/release":                     {role: RoleOperator, action: verb("release"), target: param("job")},
	"POST /p/:pipeline/jobs/:job/pause":                       {role: RoleOperator, action: verb("pause job"), target: param("job")},
	"POST /p/:pipeline/jobs/:job/unpause":                     {role: RoleOperator, action: verb("unpause job"), target: param("job")},
	"POST /p/:pipeline/resources/:resource/check":             {role: RoleOperator, action: verb("check"), target: param("resource")},
	"POST /p/:pipeline/pause":                                 {role: RoleOperator, action: verb("pause"), target: nothing},
	"POST /p/:pipeline/unpause":                               {role: RoleOperator, action: verb("unpause"), target: nothing},
	"POST /p/:pipeline/runs/:run/abort":                       {role: RoleOperator, action: verb("abort"), target: param("run")},
	"POST /p/:pipeline/jobs/:job/queued/abort":                {role: RoleOperator, action: verb("abort queued"), target: param("job")},
	"POST /p/:pipeline/jobs/:job/queued/:id/abort":            {role: RoleOperator, action: verb("abort queued"), target: param("job")},
	"POST /p/:pipeline/mcp/:server/connect":                   {role: RoleAdmin, action: verb("mcp connect"), target: param("server")},
	"POST /p/:pipeline/mcp/:server/test":                      {role: RoleAdmin, action: verb("mcp test"), target: param("server")},
	"PUT /api/pipelines/:pipeline":                            {role: RoleAdmin, action: verb("set"), target: currentSHA},
	"DELETE /api/pipelines/:pipeline":                         {role: RoleAdmin, action: verb("destroy"), target: nothing, before: true},
	"POST /api/pipelines/:pipeline/pause":                     {role: RoleOperator, action: verb("pause"), target: nothing},
	"POST /api/pipelines/:pipeline/unpause":                   {role: RoleOperator, action: verb("unpause"), target: nothing},
	"POST /api/pipelines/:pipeline/rename":                    {role: RoleAdmin, action: verb("rename"), target: param("pipeline")},
	"POST /api/pipelines/:pipeline/jobs/:job/trigger":         {role: RoleOperator, action: verb("trigger"), target: param("job")},
	"POST /api/pipelines/:pipeline/jobs/:job/pause":           {role: RoleOperator, action: verb("pause job"), target: param("job")},
	"POST /api/pipelines/:pipeline/jobs/:job/unpause":         {role: RoleOperator, action: verb("unpause job"), target: param("job")},
	"POST /api/pipelines/:pipeline/resources/:resource/check": {role: RoleOperator, action: verb("check"), target: param("resource")},
	"POST /api/pipelines/:pipeline/runs/:run/rerun":           {role: RoleOperator, action: verb("rerun"), target: param("run")},
	"POST /api/pipelines/:pipeline/runs/:run/resume":          {role: RoleOperator, action: verb("resume"), target: param("run")},
	"POST /api/pipelines/:pipeline/runs/:run/abort":           {role: RoleOperator, action: verb("abort"), target: param("run")},
	"POST /api/pipelines/:pipeline/jobs/:job/queued/abort":    {role: RoleOperator, action: verb("abort queued"), target: param("job")},
	"POST /api/pipelines/:pipeline/mcp/:server/login":         {role: RoleAdmin, action: verb("mcp connect"), target: param("server")},
}

// notRecorded are the mutating routes a person does not drive, with why.
var notRecorded = map[string]string{ //nolint:gosec // route keys and reasons, not credentials
	"POST /mcp/x/:pipeline/:export":     "an agent's call, recorded per tool by the export's own After hook as mcp call, or mcp refused when a rule turned it away",
	"DELETE /mcp/x/:pipeline/:export":   "ending an MCP session, which a stateless export never holds",
	"POST /mcp":                         "an agent reading, recorded per tool call by the read server itself as mcp read, against each pipeline the call read",
	"DELETE /mcp":                       "ending an MCP session, which the stateless read server never holds",
	"POST " + displaysPath:              "adding a wall display is about the daemon, not a pipeline, as a read connection is; the daemon's log line web.display_added records it",
	"POST /connections/revoke":          "recorded by handleRevoke itself as mcp disconnect, against the pipeline the connection was to — this route carries none in its path; a read connection names no pipeline, and the daemon's log line web.mcp_read_disconnected records it",
	"POST /login":                       "signing in is about the daemon, not a pipeline, and the log is written through a pipeline's handle; the daemon's log line web.signed_in records it",
	"POST /logout":                      "as POST /login: web.signed_out in the daemon's log",
	"POST /oauth/register":              "an agent registering itself is nobody acting; the person who later lets it connect is recorded then",
	"POST /oauth/token":                 "an agent exchanging what a person already granted; the grant was recorded when it was given",
	"POST /oauth/authorize":             "recorded by handleConsent itself, which knows the export the consent named — this route carries no pipeline in its path; a read consent names none, and the daemon's log line web.mcp_read_authorized records it",
	"POST " + pauseAllPath:              "recorded by setAllPausedFromPage itself, against every pipeline it paused — this route carries none in its path",
	"POST " + unpauseAllPath:            "as POST /pause-all",
	"POST " + oneOffPath:                "the run it queues records who started it, and the pipeline an entry would be written through is the one-off's own, forgotten with it once it falls out of the daemon's last finished one-offs",
	"POST /api" + workerFloorPath:       "a floor is the daemon's, not a pipeline's, and the log is written through a pipeline's handle; the daemon's log line worker.floor_set records it",
	"POST /p/:pipeline/hooks/:resource": "a webhook delivery is automatic: the run it starts already says webhook: <resource>",
}

// noEffectKey marks a request that succeeded without changing anything — a decision on an approval somebody else already decided — so the log does not record an act that never took effect.
const noEffectKey = "steps.no_effect"

// recordActivity writes an entry for a mutating route once it has succeeded, through the handle of the pipeline it acted on.
func (s *Server) recordActivity(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		route, recorded := activityRoutes[c.Request().Method+" "+c.Path()]
		if !recorded {
			return next(c)
		}

		name := c.Param("pipeline")
		target := s.Lookup(name)

		if route.before {
			if target != nil {
				s.writeActivity(c, target, route)
			}

			return next(c)
		}

		err := next(c)

		_, status := echo.ResolveResponseStatus(c.Response(), err)
		if status >= http.StatusBadRequest || c.Get(noEffectKey) == true {
			return err
		}

		// A set may have just created the pipeline it names.
		if target == nil {
			target = s.Lookup(name)
		}

		if target != nil {
			s.writeActivity(c, target, route)
		}

		return err
	}
}

// writeActivity never fails the request: the act already happened, and refusing to say so would be worse than a missing line, which is logged.
func (s *Server) writeActivity(c *echo.Context, p *Pipeline, route activityRoute) {
	entry := store.ActivityEntry{
		Actor:  actor.From(c.Request().Context()).String(),
		Action: route.action(c),
		Target: route.target(c, p),
	}

	if route.detail != nil {
		if detail := route.detail(c); len(detail) > 0 {
			encoded, err := json.Marshal(detail)
			if err == nil {
				entry.Detail = string(encoded)
			}
		}
	}

	// Under its own context: the act succeeded, and a client that hung up on the redirect must not take the record of it along.
	err := p.Store.RecordActivity(context.WithoutCancel(c.Request().Context()), entry, s.activityCap())
	if err != nil {
		slog.ErrorContext(c.Request().Context(), "web.activity_unrecorded", "pipeline", p.Slug, "action", entry.Action, "error", err)
	}
}

func (s *Server) activityCap() int {
	if s.activity.configured {
		return s.activity.cap
	}

	return store.DefaultActivityCap
}

// activityLog is the daemon-wide log's settings: how to read it when no pipeline is served to borrow a reader from, and how much of it to keep.
type activityLog struct {
	open       func() (store.Reader, error)
	cap        int
	configured bool
}

// WithActivityLog says how to open the database the log lives in, for when every pipeline is gone and the log still holds what was done to them, and how many entries it keeps (zero is the default).
func WithActivityLog(open func() (store.Reader, error), limit int) Option {
	return func(s *Server) { s.activity = activityLog{open: open, cap: limit, configured: true} }
}

// activityReader borrows a served pipeline's reader — one database holds them all — and opens one of its own only when nothing is served; release closes only what it opened.
func (s *Server) activityReader() (store.Reader, func()) {
	for _, p := range s.Served() {
		return p.Store.Reader(), func() {}
	}

	if s.activity.open == nil {
		return nil, func() {}
	}

	reader, err := s.activity.open()
	if err != nil {
		return nil, func() {}
	}

	return reader, func() { _ = reader.Close() }
}

const activityPage = 50

// activityRow is one entry as the page draws it.
type activityRow struct {
	store.ActivityEntry

	Reason string
	// Live is whether the pipeline still exists to link to.
	Live bool
	// TargetURL is where the target lives, empty when it has no page.
	TargetURL string
}

// activityFilter is one narrowing in force, and the URL without it.
type activityFilter struct {
	Label  string
	Value  string
	Remove string
}

func (s *Server) handleActivity(c *echo.Context) error {
	query := c.Request().URL.Query()
	filter := store.ActivityFilter{
		Pipeline: query.Get("pipeline"),
		Actor:    query.Get("actor"),
		Action:   query.Get("action"),
		Target:   query.Get("target"),
		Limit:    activityPage + 1,
	}

	filter.Before, _ = strconv.ParseInt(query.Get("before"), 10, 64)

	var entries []store.ActivityEntry

	reader, release := s.activityReader()
	defer release()

	if reader != nil {
		var err error

		entries, err = reader.Activity(c.Request().Context(), filter)
		if err != nil {
			return fmt.Errorf("web: %w", err)
		}
	}

	older := ""
	if len(entries) > activityPage {
		entries = entries[:activityPage]
		older = withQuery(query, "before", strconv.FormatInt(entries[len(entries)-1].ID, 10))
	}

	rows := make([]activityRow, 0, len(entries))
	for _, entry := range entries {
		rows = append(rows, s.activityRowFor(entry))
	}

	var filters []activityFilter

	for _, f := range []struct{ key, label, value string }{
		{"pipeline", "pipeline", filter.Pipeline},
		{"actor", "person", s.renderer.localeOf(c).actorLabel(actor.Parse(filter.Actor))},
		{"action", "action", filter.Action},
		{"target", "what", filter.Target},
	} {
		if query.Get(f.key) != "" {
			filters = append(filters, activityFilter{Label: f.label, Value: f.value, Remove: withQuery(query, f.key, "")})
		}
	}

	nav := s.globalNav(c)
	nav.Anchored = false

	//nolint:wrapcheck // render errors surface through the shared error handler
	return c.Render(http.StatusOK, "activity", map[string]any{
		"Nav":     nav,
		"Title":   s.renderer.localeOf(c).text("nav.activity"),
		"Section": "activity",
		"Rows":    rows,
		"Filters": filters,
		"Older":   older,
		"Paged":   filter.Before != 0,
		"Query":   query,
	})
}

func (s *Server) activityRowFor(entry store.ActivityEntry) activityRow {
	row := activityRow{ActivityEntry: entry, Live: s.Lookup(entry.Pipeline) != nil}

	var detail map[string]string
	if json.Unmarshal([]byte(entry.Detail), &detail) == nil {
		row.Reason = detail["reason"]
	}

	if !row.Live || entry.Target == "" {
		return row
	}

	if page, linked := targetPages[entry.Action]; linked {
		row.TargetURL = "/p/" + url.PathEscape(entry.Pipeline) + page(url.PathEscape(entry.Target))
	}

	return row
}

// targetPages is where each verb's target lives, under its pipeline.
var targetPages = map[string]func(target string) string{
	"trigger":        func(job string) string { return "/jobs/" + job },
	"release":        func(job string) string { return "/jobs/" + job },
	"pause job":      func(job string) string { return "/jobs/" + job },
	"unpause job":    func(job string) string { return "/jobs/" + job },
	"check":          func(resource string) string { return "/resources/" + resource },
	"abort queued":   func(job string) string { return "/jobs/" + job },
	"rerun":          func(run string) string { return "/runs/" + run },
	"resume":         func(run string) string { return "/runs/" + run },
	"abort":          func(run string) string { return "/runs/" + run },
	"set":            func(sha string) string { return "/config/" + sha },
	"approve":        func(string) string { return "/approvals" },
	"reject":         func(string) string { return "/approvals" },
	"answer":         func(string) string { return "/questions" },
	"mcp connect":    func(string) string { return "/mcp" },
	"mcp test":       func(string) string { return "/mcp" },
	"mcp call":       func(export string) string { return "/mcp/exports/" + export },
	"mcp refused":    func(export string) string { return "/mcp/exports/" + export },
	"mcp authorize":  func(export string) string { return "/mcp/exports/" + export },
	"mcp disconnect": func(export string) string { return "/mcp/exports/" + export },
}

// withQuery is the page's own URL with one parameter set, or removed when empty; paging always restarts, since an older-than cursor belongs to the filter it was read under.
func withQuery(query url.Values, key, value string) string {
	return pathQuery("/activity", query, key, value)
}

// pathQuery is path with query, key set to value (dropped when empty) and the page cursor dropped: a narrowing changes which rows exist, so a cursor into the old set would start the new one mid-way.
func pathQuery(path string, query url.Values, key, value string) string {
	next := url.Values{}

	for k, v := range query {
		if k != key && k != "before" {
			next[k] = v
		}
	}

	if value != "" {
		next.Set(key, value)
	}

	if len(next) == 0 {
		return path
	}

	return path + "?" + next.Encode()
}
