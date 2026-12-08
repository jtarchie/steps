package web

// Two routes per verb because a browser is sent back to a page and a terminal wants a status; the refusals are one function each so the two cannot drift.

import (
	"context"
	"net/http"
	"strconv"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/steps/internal/store"
)

// abortRun is nil when the run was told to stop.
func (s *Server) abortRun(ctx context.Context, target *Pipeline, runID string) error {
	err := s.requireControls()
	if err != nil {
		return err
	}

	if s.runner.Abort(target.Pipeline, runID) {
		return nil
	}

	run, found, err := target.Store.FindRunRow(ctx, runID)
	if err != nil {
		return echoError(err)
	}

	if !found {
		return echo.NewHTTPError(http.StatusNotFound, "no such run")
	}

	// Started by a `steps run` against this file, or by a daemon that died mid-build — either way there is no context here to cancel.
	if run.Status == store.RunRunning {
		return echo.NewHTTPError(http.StatusConflict, "this run is not running on this daemon")
	}

	return echo.NewHTTPError(http.StatusConflict, "this run already "+statusWord(run.Status))
}

// abortQueued is nil when the job's queued run was dropped.
func (s *Server) abortQueued(ctx context.Context, target *Pipeline, jobName string) error {
	err := s.requireControls()
	if err != nil {
		return err
	}

	dropped, err := s.runner.AbortQueued(ctx, target.Pipeline, jobName)
	if err != nil {
		return echoError(err)
	}

	if !dropped {
		return echo.NewHTTPError(http.StatusConflict, "nothing is queued for "+jobName)
	}

	return nil
}

// handleAbortQueuedRow aborts one row of the trigger queue. from=board sends the reader back to the board they clicked on; anything else, to the job's page, so the form cannot name a redirect of its own.
func (s *Server) handleAbortQueuedRow(c *echo.Context) error {
	target := pipelineOf(c)
	jobName := c.Param("job")

	err := s.requireControls()
	if err != nil {
		return err
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "no such queued run")
	}

	dropped, err := s.runner.AbortQueuedRow(c.Request().Context(), target.Pipeline, jobName, id)
	if err != nil {
		return echoError(err)
	}

	if !dropped {
		return echo.NewHTTPError(http.StatusConflict, "that queued run of "+jobName+" has already started or ended")
	}

	back := "/p/" + target.Slug + "/jobs/" + jobName + "/detail"
	if c.FormValue("from") == "board" {
		back = "/p/" + target.Slug
	}

	//nolint:wrapcheck // as above
	return c.Redirect(http.StatusSeeOther, back)
}

func (s *Server) handleAbortRun(c *echo.Context) error {
	target := pipelineOf(c)

	err := s.abortRun(c.Request().Context(), target, c.Param("run"))
	if err != nil {
		return err
	}

	// Back to the run, which reads aborted once its hooks have finished — the page's closing reload shows it.
	//nolint:wrapcheck // echo's redirect error is returned verbatim
	return c.Redirect(http.StatusSeeOther, "/p/"+target.Slug+"/runs/"+c.Param("run"))
}

func (s *Server) handleAbortQueued(c *echo.Context) error {
	target := pipelineOf(c)

	err := s.abortQueued(c.Request().Context(), target, c.Param("job"))
	if err != nil {
		return err
	}

	//nolint:wrapcheck // as above
	return c.Redirect(http.StatusSeeOther, "/p/"+target.Slug+"/jobs/"+c.Param("job"))
}

// handleAPIAbortRun answers 202, not 204: the run is still unwinding through its hooks when this returns.
func (s *Server) handleAPIAbortRun(c *echo.Context) error {
	target := s.Lookup(c.Param("pipeline"))
	if target == nil {
		return s.notServed(c, c.Param("pipeline"))
	}

	err := s.abortRun(c.Request().Context(), target, c.Param("run"))
	if err != nil {
		return err
	}

	return c.NoContent(http.StatusAccepted) //nolint:wrapcheck // as above
}

func (s *Server) handleAPIAbortQueued(c *echo.Context) error {
	target := s.Lookup(c.Param("pipeline"))
	if target == nil {
		return s.notServed(c, c.Param("pipeline"))
	}

	err := s.abortQueued(c.Request().Context(), target, c.Param("job"))
	if err != nil {
		return err
	}

	return c.NoContent(http.StatusNoContent) //nolint:wrapcheck // as above
}
