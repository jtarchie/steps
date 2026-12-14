package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/lmittmann/tint"
	"golang.org/x/sys/unix"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/runview"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/telemetry"
)

// ProgressFlags chooses how a run is drawn on the terminal that started it.
type ProgressFlags struct {
	Progress string `default:"auto" enum:"auto,tty,plain" help:"how to draw the run: tty is a live view, plain one line per event; auto is tty on a terminal outside CI" name:"progress"`
}

// wantsLive is auto's answer too: a live region is only for a person at a terminal, and a CI log, a pipe or an agent calling steps gets lines it can read back.
func (p ProgressFlags) wantsLive(out io.Writer) bool {
	switch p.Progress {
	case "tty":
		return true
	case "plain":
		return false
	}

	return isTerminal(out) && os.Getenv("CI") == "" && os.Getenv("TERM") != "dumb"
}

// draw names the renderer RunJob draws the run with — the live view when one is wanted, else plain lines on ctx's stdout — and returns what takes it down.
func (p ProgressFlags) draw(ctx context.Context, out io.Writer, st store.Usage) (context.Context, func()) {
	if !p.wantsLive(out) {
		return events.WithRenderer(ctx, runview.Plain(events.Stdout(ctx))), func() {}
	}

	ctx, live, stop := newLive(ctx, out, st)

	ctx = events.WithRenderer(ctx, live.Event)
	ctx = events.WithOutput(ctx, events.Output{Step: live.Stream, Hold: live.Hold})

	return ctx, stop
}

// newLive starts a live view on out, sized to its terminal, and returns ctx with its log lines drawn above the region and what takes it down.
func newLive(ctx context.Context, out io.Writer, st store.Usage) (context.Context, *runview.Live, func()) {
	live := runview.NewLive(out)
	live.Width = func() int { return terminalSize(out, 80, func(size *unix.Winsize) uint16 { return size.Col }) }
	live.Height = func() int { return terminalSize(out, 24, func(size *unix.Winsize) uint16 { return size.Row }) }
	live.Color = os.Getenv("NO_COLOR") == ""
	// A daemon followed over HTTP serves no spend; nil leaves the header without it.
	if st != nil {
		live.Spend = func(runID string) string { return runSpend(ctx, st, runID) }
	}

	// Log records go above the region too, or the first warning a step logs tears it. Through ctx, not slog.SetDefault: the default is the process's, and swapping it took the lines of every invocation already running beside this one.
	// events outside telemetry, as logHandler has it: the export is a copy, and one taken before the run's scrub shipped what it masks.
	ctx = context.WithValue(ctx, logKey{}, events.LogHandler(telemetry.LogHandler(tint.NewTextHandler(live.Log(), &tint.Options{
		Level:     levelOf(ctx, slog.Default().Handler()),
		AddSource: true,
		NoColor:   !live.Color,
	}))))

	live.Start()

	return ctx, live, live.Stop
}

func levelOf(ctx context.Context, handler slog.Handler) slog.Level {
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn} {
		if handler.Enabled(ctx, level) {
			return level
		}
	}

	return slog.LevelError
}

// terminalSize is one dimension of out's window, or fallback when it is no terminal or will not say.
func terminalSize(out io.Writer, fallback int, dimension func(*unix.Winsize) uint16) int {
	file, ok := out.(*os.File)
	if !ok {
		return fallback
	}

	size, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ)

	return sizeOr(fallback, dimension, size, err)
}

// sizeOr is split from the ioctl because only a real terminal answers that, and a test has none to ask.
func sizeOr(fallback int, dimension func(*unix.Winsize) uint16, size *unix.Winsize, err error) int {
	if err != nil || dimension(size) == 0 {
		return fallback
	}

	return int(dimension(size))
}

// runSpend is the header's cost: tokens always, dollars when something reported a price.
func runSpend(ctx context.Context, st store.Usage, runID string) string {
	rows, err := st.RunUsage(context.WithoutCancel(ctx), runID)
	if err != nil || len(rows) == 0 {
		return ""
	}

	tokens, usd, priced := 0, 0.0, false

	for _, row := range rows {
		tokens += row.Total

		if row.CostUSD != nil {
			usd, priced = usd+*row.CostUSD, true
		}
	}

	if priced {
		return fmt.Sprintf("%d tokens · $%.2f", tokens, usd)
	}

	return fmt.Sprintf("%d tokens", tokens)
}
