package markup

import (
	"iter"
	"strings"
	"testing"

	"github.com/alecthomas/chroma/v3"
	"github.com/alecthomas/chroma/v3/lexers"
)

// panicLexer is a chroma.Lexer whose Tokenise always panics, used to prove
// Highlight's recover actually fires rather than merely existing.
type panicLexer struct{}

func (panicLexer) Config() *chroma.Config { return &chroma.Config{Name: "panic-test-lexer"} }

func (panicLexer) Tokenise(string, ...chroma.TokeniseOption) (iter.Seq[chroma.Token], error) {
	panic("boom")
}

func (l panicLexer) SetRegistry(*chroma.LexerRegistry) chroma.Lexer { return l }

func (l panicLexer) SetAnalyser(func(string) float32) chroma.Lexer { return l }

func (panicLexer) AnalyseText(string) float32 { return 0 }

// TestHighlightSurvivesAPanic is the resiliency hole a highlighter reachable
// from every message and payload opens: a panic inside a template func
// propagates out of ExecuteTemplate as a 500 on the page a person is
// triaging on, and kills the live stream's flush goroutine. The fallback
// must be escaped plain text, not a crash.
func TestHighlightSurvivesAPanic(t *testing.T) {
	// Registered here, NOT via t.Parallel(): this happens during the test
	// binary's strictly-sequential phase (every test's code before its own
	// call to t.Parallel() runs one at a time), before any other test's
	// parallel phase resumes concurrently — chroma's LexerRegistry has no
	// lock, so registering after t.Parallel() would race every other
	// parallel test's lexers.Get.
	lexers.Register(panicLexer{})

	t.Parallel()

	got := Highlight(`<script>still escaped</script>`, "panic-test-lexer")

	if strings.Contains(string(got), "<script") {
		t.Errorf("recovered output leaked markup: %s", got)
	}

	if !strings.Contains(string(got), "still escaped") {
		t.Errorf("recovered output dropped the text entirely: %s", got)
	}
}

// TestHighlightSpansOnlyStyledTokens: a token the style colors is one span naming its style entry, even when the lexer emitted a subtype of it; a token it does not is bare text. Spanning every token is what chroma's own class mode does, and it grew a highlighted Go file by half.
func TestHighlightSpansOnlyStyledTokens(t *testing.T) {
	t.Parallel()

	got := string(Highlight("package main // hi\n", "go"))

	for _, want := range []string{`<span class="hl-k">package</span>`, `<span class="hl-c">// hi`} {
		if !strings.Contains(got, want) {
			t.Errorf("highlighted Go lacks %s:\n%s", want, got)
		}
	}

	if strings.Contains(got, `class="hl-w"`) || strings.Contains(got, `class="hl-nx"`) || strings.Contains(got, "style=") {
		t.Errorf("an unstyled token got markup, or a style is inline:\n%s", got)
	}
}
