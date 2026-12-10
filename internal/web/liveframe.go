package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// frameLines cuts a fragment into the data lines one SSE message carries.
//
// html/template escapes the five HTML metacharacters and NOT the carriage
// return, but SSE ends a line on CRLF, CR *or* LF — so a lone CR in a step's
// output (every progress bar writes them) ends the data line early and the
// markup after it is read as SSE fields. `\r\revent: done\rdata: 0\r\r` on a
// task's stdout is a forged run-completion frame: it closes the reader's
// stream and paints the tab red on a job that is still running.
//
// Every line ending becomes a data line, and a lone CR is a line ending too —
// not because SSE says so but because HTML does: the parser turns every CR
// in a page's bytes into LF before it tokenizes, so on reload a progress
// bar's overwrites are three lines. Sent as the entity instead, the CR
// survived into the live DOM as U+000D, which CSS draws as a space, and the
// reader watched one run-on line become three at the closing reload.
func frameLines(html string) []string {
	normalized := strings.ReplaceAll(html, "\r\n", "\n")

	return strings.Split(strings.ReplaceAll(normalized, "\r", "\n"), "\n")
}

// writeFrame emits one HTML fragment as an unnamed SSE message, which is the
// shape hx-sse swaps. Named messages dispatch a DOM event instead, which is
// what `done` is for.
func writeFrame(response http.ResponseWriter, timeout time.Duration, id int64, html string) error {
	var frame strings.Builder

	_, _ = fmt.Fprintf(&frame, "id: %d\n", id)

	// One data: line per line of markup. SSE rejoins them with newlines, so a
	// <pre> block arrives with its whitespace intact — the whole point of
	// sending markup the server already escaped.
	for _, line := range frameLines(html) {
		_, _ = fmt.Fprintf(&frame, "data: %s\n", line)
	}

	frame.WriteString("\n")

	return send(response, timeout, frame.String())
}

// writeSSE emits one named event carrying JSON. A marshal failure is skipped
// rather than killing the stream: one unrenderable event must not end the
// run's live view.
func writeSSE(response http.ResponseWriter, timeout time.Duration, name string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil //nolint:nilerr // see above: skipped, not fatal
	}

	return send(response, timeout, fmt.Sprintf("event: %s\ndata: %s\n\n", name, data))
}

// liveWriteTimeout is a server's default bound on one frame's write. The idle and recheck timers only run BETWEEN flushes, so without it a reader who stopped reading — a frozen tab, a proxy that stopped draining — blocks the handler in Write for as long as the connection stays up, holding its poller and its fold.
const liveWriteTimeout = time.Minute

// errReaderStalled is a frame the reader did not take within the write timeout, or a connection that failed under it: the stream ends, and there is nothing of ours to report.
var errReaderStalled = errors.New("the reader stopped taking frames")

// send writes one frame and pushes it to the reader now rather than when the buffer fills, which is the whole of what makes the stream live, under a fresh write deadline.
//
// A writer that cannot take a deadline or a flush (a test's recorder) is written to all the same: every connection a reader holds can.
func send(response http.ResponseWriter, timeout time.Duration, frame string) error {
	control := http.NewResponseController(response)

	err := control.SetWriteDeadline(time.Now().Add(timeout))
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return fmt.Errorf("%w: %w", errReaderStalled, err)
	}

	_, err = io.WriteString(response, frame)
	if err == nil {
		err = control.Flush()
	}

	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return fmt.Errorf("%w: %w", errReaderStalled, err)
	}

	return nil
}
