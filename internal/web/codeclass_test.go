package web

import (
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/web/markup"
)

// TestCodeClassesFollowTheStyle: markup's code style decides which tokens are colored and how; app.css's highlight block is that decision written as rules on the theme's tokens. The block is generated here from the style — each hex mapped to the dark token it equals — and must match app.css byte for byte, so a style entry added, recolored or dropped fails until the CSS says the same thing. A color with no token fails too: code may only be drawn in the palette.
func TestCodeClassesFollowTheStyle(t *testing.T) {
	t.Parallel()

	css, err := assets.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}

	const begin, end = "/* hl:begin", "/* hl:end */"

	from, to := strings.Index(string(css), begin), strings.Index(string(css), end)
	if from < 0 || to < from {
		t.Fatalf("app.css has no %q … %q block", begin, end)
	}

	have := string(css[strings.Index(string(css[from:]), "\n")+from+1 : to])

	want := highlightCSS(t, themeTokens(t, css)[1])

	if have != want {
		t.Errorf("app.css's highlight block does not match markup's code style; replace it with:\n%s", want)
	}
}

// highlightCSS writes markup's code style as app.css rules, each color named by the dark token it equals.
func highlightCSS(t *testing.T, dark map[string]string) string {
	t.Helper()

	byHex := map[string]string{}
	for _, name := range []string{"cyan", "magenta", "blue", "yellow", "red", "green", "dim", "fg", "panel", "code-bg", "bg"} {
		byHex[dark[name]] = name
	}

	return markup.CSS(func(hex string) string {
		name, ok := byHex[hex]
		if !ok {
			t.Errorf("the code style draws %s, which is no token in app.css", hex)
		}

		return "var(--" + name + ")"
	})
}
