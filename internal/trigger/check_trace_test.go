package trigger

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/events"
)

type checkTracer struct {
	events.Tracer

	started []events.Check
	ended   []error
	classes []string
	polled  []bool
}

type checkSpanKey struct{}

func (c *checkTracer) StartCheck(ctx context.Context, check events.Check) (context.Context, func(error, string)) {
	c.started = append(c.started, check)

	return context.WithValue(ctx, checkSpanKey{}, "00-check-of-"+check.Resource), func(err error, class string) {
		c.ended = append(c.ended, err)
		c.classes = append(c.classes, class)
	}
}

func (c *checkTracer) Carry(context.Context) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context { return ctx }
}

func (c *checkTracer) ChildUsage(context.Context, *os.ProcessState) {}

func (c *checkTracer) Measure(context.Context, string, int64, ...events.Measure) {}

func (c *checkTracer) CheckPolled(_ context.Context, foundNew bool) {
	c.polled = append(c.polled, foundNew)
}

func (c *checkTracer) Traceparent(ctx context.Context) string {
	parent, _ := ctx.Value(checkSpanKey{}).(string)

	return parent
}

// Not parallel: the tracer is process-wide.
func traceChecks(t *testing.T) *checkTracer {
	t.Helper()

	tracer := &checkTracer{}
	previous := events.SetTracer(tracer)
	t.Cleanup(func() { events.SetTracer(previous) })

	return tracer
}

// A check runs outside any run, so without a span of its own its container calls were roots with nothing above them: this carries the check's span across into the command the check runs.
func TestAPolledCheckRunsUnderItsOwnSpan(t *testing.T) {
	dir := t.TempDir()
	seen := filepath.Join(dir, "traceparent")
	cfg := loadConfig(t, dir, strings.Replace(pollFeed, "cat VERSIONS", `printf %s "$TRACEPARENT" > `+seen+` && echo '[{"n":"1"}]'`, 1))
	tracer := traceChecks(t)

	_, err := pollOnce(t.Context(), cfg, mustOpenStore(t, dir))
	if err != nil {
		t.Fatal(err)
	}

	if len(tracer.started) != 1 || tracer.started[0].Resource != "items" {
		t.Fatalf("checks started = %v, want one for items", tracer.started)
	}

	if len(tracer.ended) != 1 || tracer.ended[0] != nil {
		t.Errorf("checks ended = %v, want one that succeeded", tracer.ended)
	}

	got, _ := os.ReadFile(seen) //nolint:gosec // a t.TempDir()-scoped file the check under test wrote
	if string(got) != "00-check-of-items" {
		t.Errorf("the check's command ran under %q, want the check's span", got)
	}
}

func TestAFailedCheckEndsItsSpanWithTheError(t *testing.T) {
	dir := t.TempDir()
	cfg := loadConfig(t, dir, strings.Replace(pollFeed, "cat VERSIONS", "echo no feed >&2; exit 3", 1))
	tracer := traceChecks(t)

	_, _ = pollOnce(t.Context(), cfg, mustOpenStore(t, dir))

	if len(tracer.ended) != 1 || tracer.ended[0] == nil || !strings.Contains(tracer.ended[0].Error(), "items") {
		t.Errorf("checks ended = %v, want the failure naming items", tracer.ended)
	}

	if len(tracer.classes) != 1 || tracer.classes[0] != "exit_nonzero" {
		t.Errorf("checks classed %v, want one exit_nonzero: the command ran and said no", tracer.classes)
	}

	if len(tracer.started) != 1 || tracer.started[0].Type != "feed" || tracer.started[0].Worker != "" {
		t.Errorf("checks started = %+v, want one of type feed on this machine", tracer.started)
	}
}

// A check that re-reports a version the store already filed found nothing new: only the first poll counts as new, which is what makes the poll counter a steady-state signal for cursorless checks.
func TestARepeatedFeedIsOnlyNewOnce(t *testing.T) {
	dir := t.TempDir()
	cfg := loadConfig(t, dir, strings.Replace(pollFeed, "cat VERSIONS", `echo '[{"n":"1"}]'`, 1))
	st := mustOpenStore(t, dir)
	tracer := traceChecks(t)

	for range 2 {
		_, err := pollOnce(t.Context(), cfg, st)
		if err != nil {
			t.Fatal(err)
		}
	}

	if len(tracer.polled) != 2 || !tracer.polled[0] || tracer.polled[1] {
		t.Errorf("polls found new = %v, want [true false]", tracer.polled)
	}
}
