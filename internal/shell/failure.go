package shell

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/jtarchie/steps/internal/redact"
)

const (
	// maxNamedCommand is the longest command an error quotes. A script is in the pipeline already, and quoted whole it buried the reason the step failed.
	maxNamedCommand = 80
	// tailLines and tailBytes bound the output an error repeats, under store.MaxStoredErrorBytes with room for the wraps around it.
	tailLines = 5
	tailBytes = 1024
	// tailWindow is how much output is held to find those lines in.
	tailWindow = 4 * tailBytes
)

// ansiEscape is a terminal's color and cursor codes, noise once a line is quoted in an error.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`) //nolint:gochecknoglobals // a compiled constant

// CommandFailed is the error a runner's Exec reports for cmd: where it ran, how it ended, and the last lines it streamed, which is where a command says why. where is empty or reads after "failed", as ` in image "x"` does.
func CommandFailed(ctx context.Context, cmd Command, res Result, where string, err error) error {
	failed := fmt.Errorf("%s failed%s: %w", nameCommand(cmd.Script), where, wrapIfCanceled(ctx, err))
	if res.Tail == "" {
		return failed
	}

	return fmt.Errorf("%w\n%s", failed, res.Tail)
}

// CommandNotStarted is the error a runner's Exec reports for a cmd whose process never ran.
func CommandNotStarted(ctx context.Context, cmd Command, err error) error {
	return fmt.Errorf("%s failed to start: %w", nameCommand(cmd.Script), wrapIfCanceled(ctx, err))
}

// nameCommand quotes a command short enough to recognise, and only says "command" for a script.
func nameCommand(script string) string {
	script = strings.TrimSpace(script)
	if script == "" || len(script) > maxNamedCommand || strings.Contains(script, "\n") {
		return "command"
	}

	return fmt.Sprintf("command %q", redact.Command(script))
}

// outputTail holds the end of one stream. One each, because lines from two pipes arrive in no fixed order.
type outputTail struct {
	held []byte
	cut  bool
}

func (t *outputTail) Write(p []byte) (int, error) {
	t.held = append(t.held, p...)
	if over := len(t.held) - tailWindow; over > 0 {
		t.held = append(t.held[:0], t.held[over:]...)
		t.cut = true
	}

	return len(p), nil
}

func (t *outputTail) String() string {
	text := string(t.held)
	if t.cut {
		// The first line is partial, and a cut inside a URL leaves userinfo redact.Command no longer recognises.
		_, text, _ = strings.Cut(text, "\n")
	}

	return lastLines(redact.Command(text))
}

// failureTail is what a failed command's error repeats: its last stderr lines, or stdout's from a command that wrote no stderr, as test runners do.
func (o *Output) failureTail() string {
	if tail := o.errTail.String(); tail != "" {
		return tail
	}

	return o.outTail.String()
}

// lastLines is the last non-blank lines of masked text, as a terminal would have left them.
func lastLines(text string) string {
	var kept []string

	size := 0
	lines := strings.Split(ansiEscape.ReplaceAllString(text, ""), "\n")

	for i := len(lines) - 1; i >= 0 && len(kept) < tailLines; i-- {
		line := strings.TrimRight(lines[i], " \t\r")
		// A progress bar redraws its line behind carriage returns; the last drawing is the one that stood.
		line = line[strings.LastIndex(line, "\r")+1:]

		if strings.TrimSpace(line) == "" {
			continue
		}

		if size+len(line) > tailBytes {
			if len(kept) == 0 {
				kept = append(kept, strings.ToValidUTF8(line[:tailBytes], "")+"...")
			}

			break
		}

		kept = append([]string{line}, kept...)
		size += len(line)
	}

	return strings.Join(kept, "\n")
}
