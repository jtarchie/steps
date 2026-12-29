package web

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/store"
	"github.com/labstack/echo/v5"
)

// handleResources shows what the watcher has seen, and the breaker state that
// stops it acting on what it sees.
func (s *Server) handleResources(c *echo.Context) error {
	pipeline := pipelineOf(c)
	ctx := c.Request().Context()

	checked, err := pipeline.Store.CheckedResources(ctx)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	// The header's "N resources are failing their checks" links HERE, so this
	// is the page that owes the reader the reason. Without it the banner sends
	// somebody to a table of timestamps that looks fine.
	failing, err := pipeline.Store.CheckErrors(ctx)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	failing = pipeline.unstalled(failing)

	loc := s.renderer.localeOf(c)
	cfg := pipeline.Config()
	list := newList("/p/"+pipeline.Slug+"/resources", c.Request().URL.Query(), loc.text("resources.search.hint"), loc.text("resources.search.label"))

	var types []string

	for _, res := range cfg.Resources {
		if !slices.Contains(types, res.Type) {
			types = append(types, res.Type)
		}
	}

	state := list.facet(loc, "status", resourceStates, func(v string) string { return loc.word("resstate", v) })
	kind := list.facet(loc, "type", types, identity)
	list.searched()

	rows := resourceRows(cfg, checkedByName(checked), failingByName(failing))
	for i := range rows {
		rows[i].Stalled = stalledOf(pipeline, rows[i].Name)
	}
	total := len(rows)

	rows = slices.DeleteFunc(rows, func(row resourceRow) bool {
		return (state != "" && row.State != state) || (kind != "" && row.Type != kind) ||
			!matches(list.Text, row.Name, row.Type, string(row.Checked.Version))
	})
	list.Shown, list.Total = len(rows), total

	//nolint:wrapcheck // render errors surface through the shared error handler
	return c.Render(http.StatusOK, "resources", map[string]any{
		"Nav":   s.nav(c),
		"Title": "resources",
		"Rows":  rows,
		"Total": total,
		"List":  list,
		// Only where a poller can take the request: a server nothing polls for draws no button that could only refuse.
		"CanCheck": pipeline.CheckNow != nil,
	})
}

// resourceStates are the status chips' values, in the order a reader triages them.
var resourceStates = []string{"failing", "unchecked", "ok"}

// resourceRow is one resource as the list draws it.
type resourceRow struct {
	Name, Type string
	// State is failing, unchecked (no check ever succeeded) or ok.
	State   string
	Checked store.CheckedResource
	Failing store.CheckError
	// Stalled is a resource not polled because its worker is stalled, nil otherwise.
	Stalled *stalledView
	// UsedBy is every job that gets or puts it, so a reader can go from what changed to what it moves.
	UsedBy []string
}

func resourceRows(cfg *config.Config, checked map[string]store.CheckedResource, failing map[string]store.CheckError) []resourceRow {
	rows := make([]resourceRow, 0, len(cfg.Resources))

	usedBy := map[string][]string{}

	for _, job := range cfg.Jobs {
		for _, name := range job.ResourceNames() {
			usedBy[name] = append(usedBy[name], job.Name)
		}
	}

	for _, res := range cfg.Resources {
		row := resourceRow{Name: res.Name, Type: res.Type, Checked: checked[res.Name], Failing: failing[res.Name], State: "ok"}

		switch {
		case row.Failing.Name != "":
			row.State = "failing"
		case row.Checked.Name == "":
			row.State = "unchecked"
		}

		row.UsedBy = usedBy[res.Name]

		rows = append(rows, row)
	}

	return rows
}

// handleResource shows one resource's full recorded history — every version
// a check has reported, not just the latest, which is all handleResources
// has room for on the collection page.
func (s *Server) handleResource(c *echo.Context) error {
	pipeline := pipelineOf(c)
	ctx := c.Request().Context()
	name := c.Param("resource")

	cfg := pipeline.Config()

	res, err := cfg.FindResource(name)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, fmt.Sprintf("no resource %q in this pipeline", name))
	}

	// The raw-JSON form, not decoded versions: jsonLine wants the same
	// string every other version field on this page already carries, and
	// this page never inspects a version's fields — decoding each one with
	// UseNumber only to re-encode it right back a moment later would be a
	// pointless round trip through this handler on every 2500ms self-poll.
	lines, err := pipeline.Store.ResourceVersionsJSON(ctx, res.Name)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	// Oldest-first (the order a check discovered them in); the newest
	// belongs at the top, matching the "Latest version" framing on the
	// collection page.
	slices.Reverse(lines)

	loc := s.renderer.localeOf(c)
	list := newList("/p/"+pipeline.Slug+"/resources/"+res.Name, c.Request().URL.Query(), loc.text("resource.search.hint"), loc.text("resource.search.label"))
	list.searched()

	// Before the rows are built, which costs a query per version: a narrowed page reads only what it shows.
	total, fields := len(lines), versionFields(lines)
	lines = slices.DeleteFunc(lines, func(line store.VersionKey) bool { return !matches(list.Text, string(line)) })
	list.Shown, list.Total = len(lines), total

	checked, _, err := pipeline.Store.LastChecked(ctx, res.Name)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	failing, err := pipeline.Store.CheckErrors(ctx)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	image, err := typeImage(ctx, pipeline.Store, cfg, res.Name)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	consumers := consumersOf(cfg, res.Name)

	rows, err := versionRows(ctx, pipeline.Store, res.Name, lines, consumers)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	nav := s.nav(c)

	span := len(consumers) + 1
	if !nav.ReadOnly && len(consumers) > 0 {
		span++ // the Action column
	}

	//nolint:wrapcheck // render errors surface through the shared error handler
	return c.Render(http.StatusOK, "resource", map[string]any{
		"TypeImage": image,
		"Consumers": consumers,
		"Rows":      rows,
		"Span":      span,
		"Nav":       nav,
		"Title":     res.Name,
		"Crumbs":    []crumb{{Label: s.renderer.localeOf(c).text("tab.resources"), URL: "/p/" + pipeline.Slug + "/resources"}, {Label: res.Name}},
		"Resource":  res,
		"SHA":       cfg.Revision.SHA,
		"Checked":   checked,
		"Failing":   failingByName(pipeline.unstalled(failing))[res.Name],
		"Stalled":   stalledOf(pipeline, res.Name),
		"List":      list,
		"Total":     total,
		"CanCheck":  pipeline.CheckNow != nil,
		"FromKeys":  fields,
	})
}

// stalledView is a resource's check not attempted because its worker is stalled.
type stalledView struct {
	Worker string
	At     string
}

func stalledOf(pipeline *Pipeline, resource string) *stalledView {
	if pipeline.Stalled == nil {
		return nil
	}

	worker, since, stalled := pipeline.Stalled(resource)
	if !stalled {
		return nil
	}

	since = since.Local()

	at := since.Format("15:04")
	if now := time.Now(); since.YearDay() != now.YearDay() || since.Year() != now.Year() {
		at = since.Format("Jan 2 15:04")
	}

	return &stalledView{Worker: worker, At: at}
}

// unstalled drops the check errors of resources whose worker is stalled: their checks are not being attempted, so they are not failing, and their pages say why instead.
func (p *Pipeline) unstalled(rows []store.CheckError) []store.CheckError {
	if p.Stalled == nil {
		return rows
	}

	return slices.DeleteFunc(slices.Clone(rows), func(row store.CheckError) bool {
		_, _, stalled := p.Stalled(row.Name)

		return stalled
	})
}

func checkedByName(rows []store.CheckedResource) map[string]store.CheckedResource {
	byName := map[string]store.CheckedResource{}
	for _, row := range rows {
		byName[row.Name] = row
	}

	return byName
}

// failingByName indexes check errors the way the templates ask for them: by
// resource, so a row can look up its own without walking the slice.
func failingByName(rows []store.CheckError) map[string]store.CheckError {
	byName := map[string]store.CheckError{}
	for _, row := range rows {
		byName[row.Name] = row
	}

	return byName
}

// handleCheck asks for one resource to be checked now, as Concourse's check button does, through the pipeline's own poller.
func (s *Server) handleCheck(c *echo.Context) error {
	err := s.requireControls()
	if err != nil {
		return err
	}

	from, err := checkedFrom(c)
	if err != nil {
		return err
	}

	name, err := requestCheck(c, from)
	if err != nil {
		return err
	}

	//nolint:wrapcheck // echo's redirect error is returned verbatim
	return c.Redirect(http.StatusSeeOther, returnTo(c, "/p/"+pipelineOf(c).Slug+"/resources/"+name))
}

// checkFromPrefix marks a form field naming one field of the version to check from.
const checkFromPrefix = "from."

// checkedFrom is the version the page's form checks from, nil for the plain button. A form sent with every field blank is refused: a plain check in its place would look like an answer.
func checkedFrom(c *echo.Context) (map[string]any, error) {
	spelled := versionFrom(c, checkFromPrefix)
	if spelled == nil {
		return nil, nil //nolint:nilnil // no version is the ordinary check
	}

	from := make(map[string]any, len(spelled))

	for field, value := range spelled {
		if value = strings.TrimSpace(value); value != "" {
			from[field] = value
		}
	}

	if len(from) == 0 {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "name the version to check from: every field was blank")
	}

	return from, nil
}

// versionFields are the fields of a resource's newest version, which the form asks for by name; none before its first check, when there is no older version to reach.
func versionFields(newestFirst []store.VersionKey) []string {
	if len(newestFirst) == 0 {
		return nil
	}

	return slices.Sorted(maps.Keys(versionRow{Version: newestFirst[0]}.Pin()))
}

// handleAPICheck is the check button for steps resources check. 202 because the poller was asked, not because the check ran.
func (s *Server) handleAPICheck(c *echo.Context) error {
	var asked CheckRequest

	// An empty body is the plain check: the command sends one only with --from.
	if c.Request().ContentLength != 0 {
		err := json.NewDecoder(http.MaxBytesReader(c.Response(), c.Request().Body, maxCheckRequestBytes)).Decode(&asked)
		if err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "the check request is not JSON: "+err.Error())
		}
	}

	_, err := requestCheck(c, asked.From)
	if err != nil {
		return err
	}

	return c.NoContent(http.StatusAccepted) //nolint:wrapcheck // echo's own response error
}

// CheckRequest is the body of POST /api/pipelines/<name>/resources/<resource>/check.
type CheckRequest struct {
	// From is the version to check from, Concourse's --from; absent for an ordinary check.
	From map[string]any `json:"from,omitempty"`
}

const maxCheckRequestBytes = 64 << 10

func requestCheck(c *echo.Context, from map[string]any) (string, error) {
	pipeline := pipelineOf(c)
	ctx := c.Request().Context()
	name := c.Param("resource")

	_, err := pipeline.Config().FindResource(name)
	if err != nil {
		return "", echo.NewHTTPError(http.StatusNotFound, fmt.Sprintf("no resource %q in this pipeline", name))
	}

	if pipeline.CheckNow == nil {
		return "", echo.NewHTTPError(http.StatusConflict, "nothing checks resources here: steps web is what polls")
	}

	stopped, err := pipeline.Store.Paused(ctx)
	if err != nil {
		return "", fmt.Errorf("web: %w", err)
	}

	if stopped {
		return "", pausedRefusal(ctx, pipeline)
	}

	ask := func() bool { return pipeline.CheckNow(name) }
	if len(from) > 0 {
		if pipeline.CheckFrom == nil {
			return "", echo.NewHTTPError(http.StatusConflict, "nothing checks resources from a version here: steps web is what polls")
		}

		ask = func() bool { return pipeline.CheckFrom(name, from) }
	}

	if !ask() {
		return "", echo.NewHTTPError(http.StatusTooManyRequests, "checks are already waiting; try again once they have run")
	}

	return name, nil
}
