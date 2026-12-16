package web

import (
	"bytes"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/runview"
)

var anchorTag = regexp.MustCompile(`<a [^>]*>`)

// externalAnchorsOpenANewTab fails for every anchor to an http(s) address without target="_blank", and for every app deep link with one: a link that leaves the daemon must not take the page being triaged with it, and a cursor: or vscode: link in a new tab leaves an empty tab behind.
func externalAnchorsOpenANewTab(t *testing.T, where, page string) {
	t.Helper()

	for _, anchor := range anchorTag.FindAllString(page, -1) {
		newTab := strings.Contains(anchor, `target="_blank"`)

		switch {
		case strings.Contains(anchor, `href="http`) && !newTab:
			t.Errorf("%s: an external link opens in the same tab: %s", where, anchor)
		case (strings.Contains(anchor, `href="cursor:`) || strings.Contains(anchor, `href="vscode:`)) && newTab:
			t.Errorf("%s: an app deep link opens an empty tab: %s", where, anchor)
		}
	}
}

func TestExternalLinksOpenInANewTab(t *testing.T) {
	t.Parallel()

	server, accounts := exportServer(t)
	connect(t, server, accounts)

	for _, path := range []string{"/p/ops", "/p/ops/mcp/exports/support", "/docs/web"} {
		page := serve(t, server, http.MethodGet, path, "", "alex").Body.String()
		if !strings.Contains(page, `href="http`) {
			t.Fatalf("%s draws no external link, so it tests nothing", path)
		}

		externalAnchorsOpenANewTab(t, path, page)
	}

	page := serve(t, server, http.MethodGet, "/p/ops/mcp/exports/support", "", "alex").Body.String()
	if !strings.Contains(page, `href="cursor:`) {
		t.Fatal("the export page draws no deep link, so the deep-link half tests nothing")
	}

	if link := string(extLink("https://example.com/authorize", "continue")); !strings.Contains(link, `target="_blank"`) {
		t.Errorf("extLink opens in the same tab: %s", link)
	}

	pages, err := parsedPages(englishLocale())
	if err != nil {
		t.Fatal(err)
	}

	var facts bytes.Buffer

	err = pages["run"].ExecuteTemplate(&facts, "facts", []runview.Fact{{Name: "url", Value: "https://github.com/o/r/pull/1"}})
	if err != nil {
		t.Fatal(err)
	}

	externalAnchorsOpenANewTab(t, "facts", facts.String())
}

// TestTheFooterLinksTheWall: the wall is a page nothing navigates to by design, so the footer on every page is how a person finds the address to put on a screen.
func TestTheFooterLinksTheWall(t *testing.T) {
	t.Parallel()

	server, _ := testPipeline(t)

	_, body := get(t, server, "/p/demo")

	_, foot, _ := strings.Cut(body, `<footer class="foot">`)
	foot, _, _ = strings.Cut(foot, "</footer>")
	if !strings.Contains(foot, `<a href="/wall">wall</a>`) {
		t.Errorf("the footer does not link the wall:\n%s", foot)
	}
}
