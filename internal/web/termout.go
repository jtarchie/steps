package web

import (
	"html/template"
	"strings"

	"github.com/jtarchie/steps/internal/runview"
	"github.com/jtarchie/steps/internal/web/markup"
)

// outputPre draws recorded process output. Only text a terminal would act on (an escape or a carriage return) goes through the emulator; the rest keeps jsonPre's JSON and diff highlighting.
func outputPre(raw string) template.HTML {
	if !strings.ContainsAny(raw, "\x1b\r") {
		return jsonPre(runview.Scrub(raw))
	}

	return terminalHTML(raw)
}

// outputChunk draws one live chunk. The emulator trims the line ending a chunk closes on, and the chunks are concatenated spans, so it goes back.
// ponytail: a fresh screen per chunk, so a colour left open across a chunk boundary is lost until the finished row re-renders the whole output; hold one screen per streaming step in the framer if that shows.
func outputChunk(raw string) template.HTML {
	if !strings.ContainsAny(raw, "\x1b\r") {
		//nolint:gosec // G203: escaped, no markup added
		return template.HTML(template.HTMLEscapeString(runview.Scrub(raw)))
	}

	html := terminalHTML(raw)
	if strings.HasSuffix(raw, "\n") || strings.HasSuffix(raw, "\r") {
		html += "\n"
	}

	return html
}

// terminalHTML draws output through markup.Terminal, falling back to the escaped text runview.Scrub leaves when no screen can be had.
func terminalHTML(raw string) template.HTML {
	html, err := markup.Terminal(raw)
	if err != nil {
		//nolint:gosec // G203: escaped, no markup added
		return template.HTML(template.HTMLEscapeString(runview.Scrub(raw)))
	}

	return html
}
