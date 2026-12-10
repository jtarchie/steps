package web

// What highlighting may become once it is HTML; the prose boundary's own tests live in markup.
//
// Every input here is text a model could write, and every assertion is a
// boundary rather than a formatting preference: the rendering ones say the
// review is readable, the refusal ones say it cannot act on the page it is
// rendered into.

import (
	"strings"
	"sync"
	"testing"
)

// TestHighlightEscapes is the security contract for the highlighting path,
// mirroring TestRenderProseRefusesToActOnThePage for prose: none of these
// entry points may let model- or file-authored content act on the page.
func TestHighlightEscapes(t *testing.T) {
	t.Parallel()

	const payload = `<script>alert(1)</script>`

	for name, got := range map[string]string{
		"highlightMessage": string(highlightMessage(payload)),
		"highlightPayload": string(highlightPayload(payload)),
		"renderModelText":  string(renderModelText(payload)),
	} {
		if strings.Contains(got, "<script") {
			t.Errorf("%s(%q) leaked a raw <script>: %s", name, payload, got)
		}
	}
}

// TestHighlightIsSafeForConcurrentRenders exercises the package-level
// formatter and lexer registry from many goroutines at once — the page
// renderer and the live stream's flush goroutine are exactly this shape.
// -race is what actually catches a regression here.
func TestHighlightIsSafeForConcurrentRenders(t *testing.T) {
	t.Parallel()

	const goroutines = 16

	inputs := []string{
		"package main\n\nfunc main() {}\n",
		"--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n",
		"just an ordinary sentence about the weather",
		`{"a": 1, "b": [1, 2, 3]}`,
	}

	var wg sync.WaitGroup

	for i := range goroutines {
		wg.Add(1)

		go func(n int) {
			defer wg.Done()

			text := inputs[n%len(inputs)]
			_ = highlightMessage(text)
			_ = highlightPayload(text)
			_ = renderModelText(text)
		}(i)
	}

	wg.Wait()
}
