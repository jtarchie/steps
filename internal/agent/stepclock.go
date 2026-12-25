package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// stepClock is what an agent step waited on and for how long, kept so a step that runs out of its timeout: can say where the time went (#431): the request that fails at the deadline is the model's, and it is rarely what spent the budget.
type stepClock struct {
	mu      sync.Mutex
	next    int
	open    map[int]clockedWait
	longest clockedWait
}

// clockedWait is one tool call, or one model request when tool is "".
type clockedWait struct {
	tool    string
	since   time.Time
	lasted  time.Duration
	running bool
}

type stepClockKey struct{}

func withStepClock(ctx context.Context) (context.Context, *stepClock) {
	clock := &stepClock{open: map[int]clockedWait{}}

	return context.WithValue(ctx, stepClockKey{}, clock), clock
}

// clockWait starts timing a tool call (a model request when tool is "") on ctx's step clock; the func ends it. Both do nothing outside a step that has one.
func clockWait(ctx context.Context, tool string) func() {
	clock, _ := ctx.Value(stepClockKey{}).(*stepClock)
	if clock == nil {
		return func() {}
	}

	clock.mu.Lock()
	defer clock.mu.Unlock()

	id := clock.next
	clock.next++
	clock.open[id] = clockedWait{tool: tool, since: time.Now()}

	return func() {
		clock.mu.Lock()
		defer clock.mu.Unlock()

		wait := clock.open[id]
		delete(clock.open, id)

		wait.lasted = time.Since(wait.since)
		if wait.lasted > clock.longest.lasted {
			clock.longest = wait
		}
	}
}

// longestWait is the longest wait so far, one still open included: a CLI child killed at the deadline leaves its bridged call running.
func (c *stepClock) longestWait() clockedWait {
	c.mu.Lock()
	defer c.mu.Unlock()

	longest := c.longest

	for _, wait := range c.open {
		if lasted := time.Since(wait.since); lasted > longest.lasted {
			longest = clockedWait{tool: wait.tool, lasted: lasted, running: true}
		}
	}

	return longest
}

// explain adds where the time went to the error of a step that spent its whole timeout, and puts the same on the span ctx is under. Any other error, and an aborted job's, passes through.
func (c *stepClock) explain(ctx context.Context, err error, timeout, elapsed time.Duration) error {
	if err == nil || timeout == noAgentDeadline || elapsed < timeout || ctx.Err() != nil {
		return err
	}

	wait := c.longestWait()
	if wait.lasted == 0 {
		return err
	}

	lasted := wait.lasted.Round(time.Second)
	waitedOn, said := "tool", fmt.Sprintf("%s ran %s of the step's %s timeout", wait.tool, lasted, timeout)

	if wait.tool == "" {
		waitedOn, said = "model", fmt.Sprintf("its longest wait was a model request, %s of the step's %s timeout", lasted, timeout)
	}

	if wait.running {
		said += ", and had not returned"
	}

	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("steps.agent.timeout.waited_on", waitedOn),
		attribute.String("steps.agent.timeout.tool", wait.tool),
		attribute.Float64("steps.agent.timeout.waited_seconds", wait.lasted.Seconds()),
	)

	return fmt.Errorf("%w; %s", err, said)
}
