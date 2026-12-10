package web

// The /docs routes serve the embedded documentation (package docs — the same
// pages `steps docs` renders in a terminal) as HTML. Markdown is converted
// server-side by markup.Docs (goldmark); there is no client-side renderer to ship, and
// the pages stay readable with curl.

import (
	"fmt"
	"html/template"
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/steps/docs"
	"github.com/jtarchie/steps/internal/web/markup"
)

// handleDocsIndex lands /docs on the index page.
func (s *Server) handleDocsIndex(c *echo.Context) error {
	//nolint:wrapcheck // echo's redirect error is returned verbatim by every handler here
	return c.Redirect(http.StatusFound, "/docs/README.md")
}

// tocEntry is one h2 in the page's table of contents.
type tocEntry struct {
	Text string
	ID   string
}

// handleDocs renders one embedded doc page. The route keeps the .md suffix
// so the pages' own relative links (`[resources.md](resources.md)`) resolve
// with no rewriting.
func (s *Server) handleDocs(c *echo.Context) error {
	name := c.Param("page")

	body, err := docs.Page(name)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "no such doc page — /docs lists them all")
	}

	rendered, err := markup.Docs(body)
	if err != nil {
		return fmt.Errorf("web: could not render %s: %w", name, err)
	}

	// The in-page TOC is the h2s — section-level wayfinding for pages that
	// render tens of thousands of pixels tall. Fewer than three sections
	// isn't a page that needs a map.
	var toc []tocEntry

	for _, heading := range docs.Headings(string(body)) {
		if heading.Level == 2 {
			toc = append(toc, tocEntry{Text: heading.Text, ID: heading.ID})
		}
	}

	if len(toc) < 3 {
		toc = nil
	}

	return c.Render(http.StatusOK, "docs", map[string]any{ //nolint:wrapcheck // render errors surface through the shared error handler
		"Nav":    s.unscopedNav(c),
		"Title":  "docs: " + strings.TrimSuffix(name, ".md"),
		"Groups": docs.Groups(),
		"Name":   name,
		"TOC":    toc,
		//nolint:gosec // the HTML is rendered from this repo's own embedded docs, not user input
		"HTML": template.HTML(rendered),
	})
}
