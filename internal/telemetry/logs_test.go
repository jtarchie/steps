package telemetry

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

// bridgeTo stands in for a Start with logs on: what LogHandler exports lands in the returned buffer as text.
func bridgeTo(t *testing.T) *bytes.Buffer {
	t.Helper()

	var out bytes.Buffer

	var handler slog.Handler = slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})

	previous := bridge.Swap(&handler)
	t.Cleanup(func() { bridge.Store(previous) })

	return &out
}

// Debug is where rendered commands and their output are logged, so it is shown when asked for and never exported.
func TestLogHandlerExportsNothingBelowInfo(t *testing.T) {
	exported := bridgeTo(t)

	var shown bytes.Buffer

	logger := slog.New(LogHandler(slog.NewTextHandler(&shown, &slog.HandlerOptions{Level: slog.LevelDebug})))
	logger.DebugContext(context.Background(), "shell.run", "command", "curl -u admin:hunter2")
	logger.InfoContext(context.Background(), "job.done")

	if !strings.Contains(shown.String(), "shell.run") {
		t.Fatalf("the terminal was not shown the debug line:\n%s", shown.String())
	}

	if got := exported.String(); strings.Contains(got, "shell.run") || !strings.Contains(got, "job.done") {
		t.Errorf("exported %q, want job.done and no debug line", got)
	}
}

// The warning that an export failed is not itself exported, or a collector that is down is sent a record about every record it missed.
func TestLogHandlerDoesNotExportItsOwnFailureWarning(t *testing.T) {
	exported := bridgeTo(t)

	logger := slog.New(LogHandler(slog.NewTextHandler(new(bytes.Buffer), nil)))
	logger.WarnContext(context.Background(), errorMessage, "signal", "logs")
	logger.WarnContext(context.Background(), "worker.lost")

	if got := exported.String(); strings.Contains(got, errorMessage) || !strings.Contains(got, "worker.lost") {
		t.Errorf("exported %q, want worker.lost and no %s", got, errorMessage)
	}
}

// A logger derived before any Start still exports what it was derived with.
func TestLogHandlerExportsALoggersOwnAttributes(t *testing.T) {
	logger := slog.New(LogHandler(slog.NewTextHandler(new(bytes.Buffer), nil))).With("pipeline", "infra").WithGroup("step")

	exported := bridgeTo(t)

	logger.InfoContext(context.Background(), "step.done", "name", "build")

	if got := exported.String(); !strings.Contains(got, "pipeline=infra") || !strings.Contains(got, "step.name=build") {
		t.Errorf("exported %q, want pipeline=infra and step.name=build", got)
	}
}

// With logs off there is nothing to export to, and a record is only shown.
func TestLogHandlerWithLogsOffOnlyShows(t *testing.T) {
	var shown bytes.Buffer

	slog.New(LogHandler(slog.NewTextHandler(&shown, nil))).InfoContext(context.Background(), "job.done")

	if !strings.Contains(shown.String(), "job.done") {
		t.Errorf("shown %q, want job.done", shown.String())
	}
}
