package pipeline

import (
	"context"
	"errors"
	"net"

	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/venue"
)

// The error.type values a span or metric carries, few by design: OpenTelemetry's conventions want a low-cardinality class, with _OTHER for what no class names.
const (
	ErrorTypeCanceled          = "canceled"
	ErrorTypeWorkerEvicted     = "worker_evicted"
	ErrorTypeWorkerTimeout     = "worker_timeout"
	ErrorTypeWorkerUnreachable = "worker_unreachable"
	ErrorTypeTimeout           = "timeout"
	ErrorTypeExitNonzero       = "exit_nonzero"
	ErrorTypeOther             = "_OTHER"
)

// ErrorType classes err for telemetry, "" for none; ctx is the caller's own, so work it stopped reads as canceled whatever the error says, as outcome.Classify reads an abort.
func ErrorType(ctx context.Context, err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, context.Canceled):
		return ErrorTypeCanceled
	case errors.Is(err, venue.ErrEvicted):
		return ErrorTypeWorkerEvicted
	case errors.Is(err, venue.ErrUnreachable) && timedOut(err):
		return ErrorTypeWorkerTimeout
	case errors.Is(err, venue.ErrUnreachable):
		return ErrorTypeWorkerUnreachable
	case timedOut(err):
		return ErrorTypeTimeout
	case shell.IsExitError(err):
		return ErrorTypeExitNonzero
	default:
		return ErrorTypeOther
	}
}

func timedOut(err error) bool {
	var netErr net.Error

	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}
