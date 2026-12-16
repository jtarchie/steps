package markup

// What the /docs converter promises: the anchors the pages link each other by, and the highlighting they are read with.

import (
	"strings"
	"testing"
)

// renderDocs is what handleDocs itself calls, over source a test chooses rather than an embedded page.
func renderDocs(t *testing.T, source string) string {
	t.Helper()

	html, err := Docs([]byte(source))
	if err != nil {
		t.Fatalf("rendering docs markdown: %v", err)
	}

	return html
}

// TestDocHeadingsKeepTheirUnderscores: the pages cross-link each other by hand-written anchors, and a field name is the most common thing they point at — goldmark's own generator folds `_` into `-`, so every `#max_visits` link in the corpus resolves only while docs.Slug is the generator actually in use.
func TestDocHeadingsKeepTheirUnderscores(t *testing.T) {
	t.Parallel()

	html := renderDocs(t, "## `max_visits` and friends\n\ntext\n")

	if !strings.Contains(html, `id="max_visits-and-friends"`) {
		t.Errorf("the heading id is not the one docs.Slug spells:\n%s", html)
	}
}

// TestRepeatedDocHeadingsDedupePerPage: two sections can legitimately share a name, and two elements cannot share an id — the numbering is goldmark's own now rather than this package's map, so the thing worth asserting is that a repeat still gets one.
func TestRepeatedDocHeadingsDedupePerPage(t *testing.T) {
	t.Parallel()

	html := renderDocs(t, "## Caching\n\none\n\n## Caching\n\ntwo\n")

	if !strings.Contains(html, `id="caching"`) || !strings.Contains(html, `id="caching-1"`) {
		t.Errorf("a repeated heading did not get its own id:\n%s", html)
	}
}

// TestDocHeadingIDsDoNotLeakBetweenRenders: the set of ids already taken rides on the parse context, so a context reused across requests would number the second reader's first heading as a duplicate of the first reader's.
func TestDocHeadingIDsDoNotLeakBetweenRenders(t *testing.T) {
	t.Parallel()

	const page = "## Caching\n\none\n"

	first := renderDocs(t, page)
	second := renderDocs(t, page)

	if first != second {
		t.Errorf("two renders of one page differ:\n%s\n---\n%s", first, second)
	}

	if strings.Contains(second, `id="caching-1"`) {
		t.Errorf("the second render inherited the first render's ids:\n%s", second)
	}
}

// TestDocFencedCodeIsHighlightedInTheUIsOwnStyle: the highlighter is a decorator on the renderer (highlightDocsFence), and a page whose fences render as plain text is what an unwired one looks like — the YAML key's class is the assertion, because codeStyle exists precisely so the stock themes are not used, and TestCodeClassesFollowTheStyle holds that class to --blue.
func TestDocFencedCodeIsHighlightedInTheUIsOwnStyle(t *testing.T) {
	t.Parallel()

	html := renderDocs(t, "```yaml\njobs:\n  - name: build\n```\n")

	if !strings.Contains(html, "<span") {
		t.Errorf("the fenced block was not tokenised at all:\n%s", html)
	}

	if !strings.Contains(html, `<span class="hl-nt">jobs</span>`) {
		t.Errorf("the block was highlighted in something other than the UI's own palette:\n%s", html)
	}
}

// TestDocLinksLeavingTheDaemonOpenANewTab: a reader following a link out of the docs keeps the page they were reading; a link to another doc page stays in place.
func TestDocLinksLeavingTheDaemonOpenANewTab(t *testing.T) {
	t.Parallel()

	html := renderDocs(t, "[out](https://example.com/x) and [in](agents.md) and <https://example.com/auto>\n")

	if !strings.Contains(html, `<a href="https://example.com/x" target="_blank" rel="noopener">`) {
		t.Errorf("an external link opens in the same tab:\n%s", html)
	}

	if !strings.Contains(html, `<a href="https://example.com/auto" target="_blank" rel="noopener">`) {
		t.Errorf("an external autolink opens in the same tab:\n%s", html)
	}

	if strings.Contains(html, `<a href="agents.md" target`) {
		t.Errorf("a link to another doc page opens a new tab:\n%s", html)
	}
}
