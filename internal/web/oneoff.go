package web

// `steps run --target` (#283): a one-off handed to the daemon, and the reads a terminal follows any run through — this daemon's or one on another host — without the state file.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/jtarchie/steps/internal/store"
	"github.com/labstack/echo/v5"
)

// oneOffPath is outside /api/pipelines/:pipeline because the daemon names the pipeline, not the sender: a name the sender chose could be one already served, and a one-off must never replace it.
const oneOffPath = "/api/one-offs"

// maxAPIRuns bounds a run listing; a follower asks for one.
const maxAPIRuns = 50

func (s *Server) handleAPIOneOff(c *echo.Context) error {
	manager := s.held()
	if manager == nil {
		return echo.NewHTTPError(http.StatusForbidden, "this server is read-only")
	}

	req, err := readOneOff(c)

	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge, fmt.Sprintf("the configuration is over %d bytes", tooLarge.Limit))
	}

	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "could not read the uploaded configuration: "+err.Error())
	}

	if req.Source == "" && req.Pipeline == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "the uploaded configuration is empty")
	}

	if req.Source != "" && req.Pipeline != "" {
		return echo.NewHTTPError(http.StatusBadRequest, "a one-off is an uploaded configuration or a copy of a served pipeline, not both")
	}

	result, err := manager.OneOff(c.Request().Context(), req)
	if err != nil {
		return setError(err)
	}

	//nolint:wrapcheck // echo writes the response; an encoding failure is reported verbatim
	return c.JSON(http.StatusCreated, result)
}

// uploadPart prefixes the form name of each folder a one-off carries; what follows it is the get the folder replaces.
const uploadPart = "input:"

// readOneOff is the request alone as JSON, or as the first part of a multipart body whose later parts are the folders, which the daemon reads as it accepts them.
func readOneOff(c *echo.Context) (OneOffRequest, error) {
	var req OneOffRequest

	body := c.Request()
	if !strings.HasPrefix(body.Header.Get(echo.HeaderContentType), echo.MIMEMultipartForm) {
		body.Body = http.MaxBytesReader(c.Response(), body.Body, maxUploadSize)

		return req, c.Bind(&req) //nolint:wrapcheck // the caller says what could not be read
	}

	parts, err := body.MultipartReader()
	if err != nil {
		return req, err //nolint:wrapcheck // as above
	}

	first, err := parts.NextPart()
	if err != nil {
		return req, err //nolint:wrapcheck // as above
	}

	if first.FormName() != "request" {
		return req, fmt.Errorf("the first part is %q, want request", first.FormName())
	}

	err = json.NewDecoder(io.LimitReader(first, maxUploadSize)).Decode(&req)
	if err != nil {
		return req, err //nolint:wrapcheck // as above
	}

	req.Uploads = multipartUploads{parts}

	return req, nil
}

type multipartUploads struct{ parts *multipart.Reader }

func (m multipartUploads) Next() (string, io.Reader, error) {
	part, err := m.parts.NextPart()
	if err != nil {
		return "", nil, err //nolint:wrapcheck // io.EOF is the end the caller waits for
	}

	get, ok := strings.CutPrefix(part.FormName(), uploadPart)
	if !ok {
		return "", nil, fmt.Errorf("%w: a part named %q is not a folder for a get", ErrRefused, part.FormName())
	}

	return get, part, nil
}

// handleAPIRuns is the newest runs, of ?job= when given.
func (s *Server) handleAPIRuns(c *echo.Context) error {
	target := s.Lookup(c.Param("pipeline"))
	if target == nil {
		return s.notServed(c, c.Param("pipeline"))
	}

	limit, err := strconv.Atoi(c.QueryParam("limit"))
	if err != nil || limit < 1 || limit > maxAPIRuns {
		limit = 1
	}

	runs, err := target.Store.ListRuns(c.Request().Context(), c.QueryParam("job"), limit)
	if err != nil {
		return echoError(err)
	}

	answer := make([]RunJSON, 0, len(runs))
	for _, run := range runs {
		answer = append(answer, runJSON(run))
	}

	//nolint:wrapcheck // as above
	return c.JSON(http.StatusOK, answer)
}

func (s *Server) handleAPIRun(c *echo.Context) error {
	target := s.Lookup(c.Param("pipeline"))
	if target == nil {
		return s.notServed(c, c.Param("pipeline"))
	}

	run, found, err := target.Store.FindRunRow(c.Request().Context(), c.Param("run"))
	if err != nil {
		return echoError(err)
	}

	if !found {
		return echo.NewHTTPError(http.StatusNotFound, "no such run")
	}

	//nolint:wrapcheck // as above
	return c.JSON(http.StatusOK, runJSON(run))
}

// QueuedJSON is a queue row as a terminal that queued it waits on: Run once its claim starts one, and Status with Error if it ends without one.
type QueuedJSON struct {
	Job    string `json:"job"`
	Status string `json:"status"`
	Run    string `json:"run,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (s *Server) handleAPIQueued(c *echo.Context) error {
	target := s.Lookup(c.Param("pipeline"))
	if target == nil {
		return s.notServed(c, c.Param("pipeline"))
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "no such queued run")
	}

	row, found, err := target.Store.FindQueueRow(c.Request().Context(), id)
	if err != nil {
		return echoError(err)
	}

	if !found {
		return echo.NewHTTPError(http.StatusNotFound, "no such queued run")
	}

	//nolint:wrapcheck // as above
	return c.JSON(http.StatusOK, QueuedJSON{Job: row.JobName, Status: string(row.Status), Run: row.RunID, Error: row.Error})
}

// handleAPIChain is 404 for a pipeline with no chain, which a follower reads as nothing more being queued.
func (s *Server) handleAPIChain(c *echo.Context) error {
	target := s.Lookup(c.Param("pipeline"))
	if target == nil {
		return s.notServed(c, c.Param("pipeline"))
	}

	if target.Chain == nil {
		return echo.NewHTTPError(http.StatusNotFound, "this pipeline queues no chain")
	}

	//nolint:wrapcheck // as above
	return c.JSON(http.StatusOK, target.Chain())
}

// handleAPIRunEvents is one page of a run's events after ?after=, as recorded. Paged requests rather than a stream: each page passes the door again, so a revoked reader stops at the next poll with nothing to re-check mid-stream, and the follower's own end-of-run logic is the one `steps runs follow` already runs against a local file.
func (s *Server) handleAPIRunEvents(c *echo.Context) error {
	target := s.Lookup(c.Param("pipeline"))
	if target == nil {
		return s.notServed(c, c.Param("pipeline"))
	}

	after, _ := strconv.ParseInt(c.QueryParam("after"), 10, 64)

	limit, err := strconv.Atoi(c.QueryParam("limit"))
	if err != nil || limit < 1 || limit > liveBatch {
		limit = liveBatch
	}

	rows, err := target.Store.RunEvents(c.Request().Context(), c.Param("run"), after, limit)
	if err != nil {
		return echoError(err)
	}

	answer := make([]RunEventJSON, 0, len(rows))
	for _, row := range rows {
		answer = append(answer, runEventJSON(row))
	}

	//nolint:wrapcheck // as above
	return c.JSON(http.StatusOK, answer)
}

// runJSON leaves out the run's workspace, a path on the daemon's host that no API reader can use.
func runJSON(run store.RunRow) RunJSON {
	return RunJSON{
		ID:          run.ID,
		JobName:     run.JobName,
		Status:      string(run.Status),
		StartedAt:   run.StartedAt,
		FinishedAt:  run.FinishedAt,
		ParentRunID: run.ParentRunID,
		ConfigSHA:   run.ConfigSHA,
		RerunOf:     run.RerunOf,
		CreatedBy:   run.CreatedBy,
	}
}

// Row is the run as a follower reads it, with no workspace.
func (r RunJSON) Row() store.RunRow {
	return store.RunRow{
		ID:          r.ID,
		JobName:     r.JobName,
		Status:      store.RunStatus(r.Status),
		StartedAt:   r.StartedAt,
		FinishedAt:  r.FinishedAt,
		ParentRunID: r.ParentRunID,
		ConfigSHA:   r.ConfigSHA,
		RerunOf:     r.RerunOf,
		CreatedBy:   r.CreatedBy,
	}
}

func runEventJSON(row store.RunEventRow) RunEventJSON {
	return RunEventJSON{
		Seq:          row.Seq,
		RunID:        row.RunID,
		Type:         row.Type,
		StepIndex:    row.StepIndex,
		StepName:     row.StepName,
		StepKind:     row.StepKind,
		StepID:       row.StepID,
		ParentStepID: row.ParentStepID,
		Status:       row.Status,
		Hash:         row.Hash,
		Text:         row.Text,
		Name:         row.Name,
		Detail:       row.Detail,
		DurationMS:   row.DurationMS,
		Worker:       row.Worker,
		At:           row.At,
	}
}

// Row is the event as a follower reads it.
func (e RunEventJSON) Row() store.RunEventRow {
	return store.RunEventRow{
		Seq:          e.Seq,
		RunID:        e.RunID,
		Type:         e.Type,
		StepIndex:    e.StepIndex,
		StepName:     e.StepName,
		StepKind:     e.StepKind,
		StepID:       e.StepID,
		ParentStepID: e.ParentStepID,
		Status:       e.Status,
		Hash:         e.Hash,
		Text:         e.Text,
		Name:         e.Name,
		Detail:       e.Detail,
		DurationMS:   e.DurationMS,
		Worker:       e.Worker,
		At:           e.At,
	}
}
