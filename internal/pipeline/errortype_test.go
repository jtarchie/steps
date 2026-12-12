package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/venue"
)

func TestErrorTypeClassesEachFailureOnce(t *testing.T) {
	t.Parallel()

	live := context.Background()
	stopped, stop := context.WithCancel(context.Background())
	stop()

	unreachable := func(err error) error { return fmt.Errorf("check: %w %q: %w", venue.ErrUnreachable, "ssh://box", err) }

	for name, tc := range map[string]struct {
		stopped bool
		err     error
		want    string
	}{
		"none":                        {false, nil, ""},
		"refused dial":                {false, unreachable(errors.New("connect: connection refused")), ErrorTypeWorkerUnreachable},
		"holder create past deadline": {false, unreachable(fmt.Errorf("creating holder: %w", context.DeadlineExceeded)), ErrorTypeWorkerTimeout},
		"net timeout":                 {false, unreachable(os.ErrDeadlineExceeded), ErrorTypeWorkerTimeout},
		"volume create canceled":      {false, unreachable(fmt.Errorf("creating volume: %w", context.Canceled)), ErrorTypeCanceled},
		"caller stopped":              {true, unreachable(errors.New("EOF")), ErrorTypeCanceled},
		"evicted warm machine":        {false, fmt.Errorf("%w: %w", venue.ErrEvicted, unreachable(errors.New("EOF"))), ErrorTypeWorkerEvicted},
		"exit nonzero":                {false, fmt.Errorf("check: %w", &shell.ExitError{Code: 3}), ErrorTypeExitNonzero},
		"own timeout":                 {false, fmt.Errorf("check: %w", context.DeadlineExceeded), ErrorTypeTimeout},
		"invalid worker":              {false, fmt.Errorf("%w: unknown option", venue.ErrWorker), ErrorTypeOther},
		"anything else":               {false, errors.New("bad json"), ErrorTypeOther},
	} {
		ctx := live
		if tc.stopped {
			ctx = stopped
		}

		if got := ErrorType(ctx, tc.err); got != tc.want {
			t.Errorf("%s: ErrorType = %q, want %q", name, got, tc.want)
		}
	}
}
