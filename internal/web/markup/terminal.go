package markup

import (
	"fmt"
	"html/template"
	"strings"

	terminal "github.com/jtarchie/terminal-to-html/v3"
)

// Terminal renders output that may come from an untrusted branch: strict mode drops inline images and keeps only http(s) links, text is escaped by the library, and the control bytes it passes through (NUL, BEL, C1) are dropped here. The default 160x100 screen bounds what a cursor jump can allocate; it does not wrap long lines. An error means no screen, and the caller draws the text escaped instead.
func Terminal(raw string) (template.HTML, error) {
	screen, err := terminal.NewScreen(terminal.WithStrict())
	if err != nil {
		return "", fmt.Errorf("terminal: %w", err)
	}

	screen.Timestamps = false
	_, _ = screen.Write([]byte(raw))

	//nolint:gosec // G203: the library escapes text and emits only its own class spans and sanitized http(s) links
	return template.HTML(strings.Map(dropControl, screen.AsHTML())), nil
}

func dropControl(r rune) rune {
	if (r < 0x20 && r != '\t' && r != '\n') || (r >= 0x7f && r < 0xa0) {
		return -1
	}

	return r
}
