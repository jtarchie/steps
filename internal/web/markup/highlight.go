package markup

import (
	"html/template"
	"iter"
	"strings"

	"github.com/alecthomas/chroma/v3"
	"github.com/alecthomas/chroma/v3/lexers"
)

// codeFormatter is shared by the page renderer and the live stream's flush goroutine; it holds no state, and RegexLexer guards its own lazy compilation with sync.Once. No <pre>, because the caller owns its own, so the block matches every other code block on the page.
var codeFormatter = classFormatter{}

// Highlight colors body as source in lang with chroma's lexer, or escapes it when no lexer has that name. Its input is model-authored or file-derived, so a panic anywhere below it is wrapped rather than left to propagate out of a template.Execute: a 500 on the page a person is triaging on, or a dead flush goroutine on the live stream.
func Highlight(body, lang string) (result template.HTML) {
	defer func() {
		if r := recover(); r != nil {
			//nolint:gosec // G203: escaped, no markup added
			result = template.HTML(template.HTMLEscapeString(body))
		}
	}()

	lexer := lexers.Get(lang)
	if lexer == nil {
		//nolint:gosec // G203: escaped, no markup added
		return template.HTML(template.HTMLEscapeString(body))
	}

	// Coalesce merges adjacent same-type tokens: lexers.Get returns an uncoalesced lexer, and markdown's inline rule falls back to one Text token per unmatched character, so a styled token type produced piecewise would fragment into one <span> per token without it. Coalesce(nil) panics, hence the nil check above.
	iterator, err := chroma.Coalesce(lexer).Tokenise(body)
	if err != nil {
		//nolint:gosec // G203: as above
		return template.HTML(template.HTMLEscapeString(body))
	}

	var out strings.Builder

	err = codeFormatter.Format(&out, codeStyle, iterator)
	if err != nil {
		//nolint:gosec // G203: as above
		return template.HTML(template.HTMLEscapeString(body))
	}

	//nolint:gosec // G203: classFormatter escapes token text; the markup is its own <span class=…>
	return template.HTML(out.String())
}

// Lexes is whether Highlight has a lexer for lang.
func Lexes(lang string) bool {
	return lexers.Get(lang) != nil
}

// Tokens yields source's tokens in lang as (class, text) pairs, class being the hl- suffix codeStyle colors it by or "" for bare text, for a caller that wraps tokens in markup of its own. Tokenising is lazy, so a lexer's panic surfaces in the caller's range loop.
func Tokens(lang, source string) (iter.Seq2[string, string], error) {
	tokens, err := chroma.Coalesce(lexers.Get(lang)).Tokenise(source)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller escapes the source instead and drops the error
	}

	return func(yield func(string, string) bool) {
		for token := range tokens {
			if !yield(styledClass(codeStyle, token.Type), token.Value) {
				return
			}
		}
	}, nil
}
