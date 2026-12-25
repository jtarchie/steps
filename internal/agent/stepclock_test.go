package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestStepClockNamesTheLongestWait(t *testing.T) {
	t.Parallel()

	ctx, clock := withStepClock(t.Context())

	clockWait(ctx, "")()

	done := clockWait(ctx, "run_shell")

	time.Sleep(20 * time.Millisecond)
	done()

	failed := errors.New("context deadline exceeded")

	err := clock.explain(ctx, failed, time.Second, time.Second)
	if !errors.Is(err, failed) || !strings.Contains(err.Error(), "run_shell ran ") || !strings.Contains(err.Error(), "of the step's 1s timeout") || strings.Contains(err.Error(), "had not returned") {
		t.Errorf("explain = %v, want the error with the finished run_shell call named", err)
	}

	// Short of the timeout the step failed for some other reason, and an aborted job did not time out.
	got := clock.explain(ctx, failed, time.Second, time.Millisecond)
	if !errors.Is(got, failed) || got.Error() != failed.Error() {
		t.Errorf("explain before the timeout = %v, want the error untouched", got)
	}

	aborted, cancel := context.WithCancel(ctx)
	cancel()

	got = clock.explain(aborted, failed, time.Second, time.Second)
	if got.Error() != failed.Error() {
		t.Errorf("explain for an aborted job = %v, want the error untouched", got)
	}
}

// A CLI child killed at the deadline leaves its bridged call open, and that call is the answer.
func TestStepClockCountsACallStillRunning(t *testing.T) {
	t.Parallel()

	ctx, clock := withStepClock(t.Context())

	_ = clockWait(ctx, "run_shell")

	time.Sleep(5 * time.Millisecond)

	err := clock.explain(ctx, errors.New("killed"), time.Millisecond, time.Second)
	if !strings.Contains(err.Error(), "run_shell ran ") || !strings.Contains(err.Error(), "had not returned") {
		t.Errorf("explain = %v, want the open run_shell call named as not returned", err)
	}
}

func TestStepClockSaysWhenTheModelWasTheWait(t *testing.T) {
	t.Parallel()

	ctx, clock := withStepClock(t.Context())

	done := clockWait(ctx, "")

	time.Sleep(5 * time.Millisecond)
	done()

	err := clock.explain(ctx, errors.New("deadline"), time.Millisecond, time.Second)
	if !strings.Contains(err.Error(), "its longest wait was a model request") {
		t.Errorf("explain = %v, want the model request named", err)
	}
}
