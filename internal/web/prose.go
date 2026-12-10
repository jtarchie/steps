package web

// Agent prose is untrusted; what it may become as HTML is markup/prose.go's boundary. This file wires this package's JSON renderer into it.

import (
	"html/template"

	"github.com/jtarchie/steps/internal/web/markup"
)

// agentProse is the prose converter in markup with this package's highlighter for its code blocks, so a ```json fence goes through jsonview.go's renderer like every other payload.
var agentProse = markup.NewProse(highlightCode)

// highlightCode colors one block: this package's renderer for a complete JSON document, markup.Highlight (chroma) for everything else — including a JSON fence cut off mid-object, which is not a document and which the lexer can color where the parser can only refuse it. It is on the path of every message and every payload (detect.go's callers), so a panic anywhere below it is wrapped rather than left to propagate out of a template.Execute.
func highlightCode(body, lang string) (result template.HTML) {
	defer func() {
		if r := recover(); r != nil {
			//nolint:gosec // G203: escaped, no markup added
			result = template.HTML(template.HTMLEscapeString(body))
		}
	}()

	if body == "" {
		return " "
	}

	if lang == "json" {
		if block, ok := jsonBlock(body); ok {
			return block
		}
	}

	return markup.Highlight(body, lang)
}

// renderProse renders one agent response to HTML through markup.Prose.
func renderProse(text string) template.HTML {
	return agentProse.Render(text)
}
