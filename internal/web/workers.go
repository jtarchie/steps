package web

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/steps/internal/actor"
)

const workerFloorPath = "/workers/:tag/floor"

// ErrNoSuchWorker is a tag the daemon's --worker flags do not map.
var ErrNoSuchWorker = errors.New("no worker is mapped to that tag")

// ErrFloorRefused is a floor the worker it names cannot keep, which is the sender's to fix.
var ErrFloorRefused = errors.New("the floor was refused")

// FloorRequest is the body of a floor change.
type FloorRequest struct {
	Floor int `json:"floor"`
}

func (s *Server) handleAPIWorkerFloor(c *echo.Context) error {
	manager := s.held()
	if manager == nil {
		return echo.NewHTTPError(http.StatusForbidden, "this server is read-only")
	}

	var body FloorRequest

	err := c.Bind(&body)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "could not read the floor: "+err.Error())
	}

	ctx := c.Request().Context()
	tag := c.Param("tag")

	err = manager.SetWorkerFloor(ctx, tag, body.Floor)

	switch {
	case errors.Is(err, ErrNoSuchWorker):
		return echo.NewHTTPError(http.StatusNotFound, err.Error())
	case errors.Is(err, ErrFloorRefused):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		return echoError(err)
	}

	slog.InfoContext(ctx, "worker.floor_set", "tag", tag, "floor", body.Floor, "actor", actor.From(ctx).String())

	return c.NoContent(http.StatusNoContent) //nolint:wrapcheck // as the other API verbs
}
