// Package markup owns every third-party HTML renderer the web UI uses — goldmark, chroma and terminal-to-html — so content a model, a program or a pull request wrote reaches HTML through one package. internal/web keeps routing and templates and calls in here; depguard keeps these modules out of every other package.
package markup

import (
	"cmp"
	"fmt"
	"html"
	"io"
	"iter"
	"slices"
	"strings"

	"github.com/alecthomas/chroma/v3"
)

// codeStyle colors fenced code with the UI's own palette (app.css's :root) instead of a stock chroma theme. The stock themes break the one rule this UI's design is built on — ANSI-16 semantics, where red means failure — by painting every YAML key red on a cool-gray ground. Here keys are blue (data), strings green, comments dim, on the panel the rest of the UI already uses.
var codeStyle = chroma.MustNewStyle("steps", chroma.StyleEntries{
	chroma.Background:        "#d8d5c9 bg:#171a16", // --fg on --panel
	chroma.Comment:           "italic #83887b",     // --dim
	chroma.Keyword:           "#b98fc8",            // --magenta
	chroma.NameTag:           "#4e93ff",            // --blue: YAML keys
	chroma.NameAttribute:     "#4e93ff",
	chroma.NameFunction:      "#75beb5", // --cyan
	chroma.LiteralString:     "#a4cb82", // --green
	chroma.LiteralNumber:     "#d6a43d", // --yellow
	chroma.KeywordType:       "#75beb5",
	chroma.NameConstant:      "#d6a43d",
	chroma.Operator:          "#83887b",
	chroma.Punctuation:       "#83887b",
	chroma.GenericSubheading: "#83887b",
	// The rest of Generic*, added for diff and markdown detection (internal/web/detect.go): without these a highlighted diff or heading rendered flat, one colour, which made the single most valuable detection buy nothing.
	chroma.GenericDeleted:  "#e0645a",      // --red: a removed line — the ANSI-16 reading this whole UI is built on
	chroma.GenericInserted: "#a4cb82",      // --green: an added line
	chroma.GenericHeading:  "bold #4e93ff", // --blue: `diff --git`/`Index:` lines, a markdown h1
	chroma.GenericStrong:   "bold",         // markdown **bold**, a diff's ! line
	chroma.GenericEmph:     "italic",       // markdown _emph_
})

// CSS writes codeStyle as app.css rules: one per styled token type, each color spelled by token. Its one caller is web's TestCodeClassesFollowTheStyle, which holds app.css's highlight block to it byte for byte.
func CSS(token func(hex string) string) string {
	background := codeStyle.Get(chroma.Background)

	var out strings.Builder

	fmt.Fprintf(&out, "pre.hl { color: %s; background: %s; }\n", token(background.Colour.String()), token(background.Background.String()))

	types := codeStyle.Types()
	slices.SortFunc(types, func(a, b chroma.TokenType) int { return cmp.Compare(chroma.StandardTypes[a], chroma.StandardTypes[b]) })

	for _, tokenType := range types {
		class := chroma.StandardTypes[tokenType]
		if tokenType == chroma.Background || class == "" {
			continue
		}

		entry := codeStyle.Get(tokenType)

		var decls []string
		if entry.Colour != background.Colour {
			decls = append(decls, "color: "+token(entry.Colour.String()))
		}

		if entry.Bold == chroma.Yes {
			decls = append(decls, "font-weight: bold")
		}

		if entry.Italic == chroma.Yes {
			decls = append(decls, "font-style: italic")
		}

		fmt.Fprintf(&out, ".hl-%s { %s; }\n", class, strings.Join(decls, "; "))
	}

	return out.String()
}

// classFormatter draws a token codeStyle styles as <span class="hl-…"> naming the style entry it inherits from, and any other token as bare escaped text, so app.css colors code from the theme's tokens. chroma's own class mode spans every token, styled or not (measured +21% on YAML and +48% on Go over inline styles), and its inline mode writes one theme's hex into the markup.
type classFormatter struct {
	pre bool
}

// Format recovers a lexer's panic into an error, as chroma's Formatter contract asks: the docs fence path has no recover of its own.
func (f classFormatter) Format(w io.Writer, style *chroma.Style, tokens iter.Seq[chroma.Token]) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("highlight: lexer panicked: %v", r)
		}
	}()

	if f.pre {
		_, err = io.WriteString(w, `<pre class="hl"><code>`)
		if err != nil {
			return fmt.Errorf("highlight: %w", err)
		}
	}

	for token := range tokens {
		text := html.EscapeString(token.Value)

		if class := styledClass(style, token.Type); class != "" {
			_, err = fmt.Fprintf(w, `<span class="hl-%s">%s</span>`, class, text)
		} else {
			_, err = io.WriteString(w, text)
		}

		if err != nil {
			return fmt.Errorf("highlight: %w", err)
		}
	}

	if f.pre {
		_, err = io.WriteString(w, `</code></pre>`)
		if err != nil {
			return fmt.Errorf("highlight: %w", err)
		}
	}

	return nil
}

// styledClass is chroma's short class for the nearest of tokenType and its parents that style has an entry for, or "" when none does.
func styledClass(style *chroma.Style, tokenType chroma.TokenType) string {
	for t := tokenType; t != 0; t = t.Parent() {
		if style.Has(t) {
			return chroma.StandardTypes[t]
		}
	}

	return ""
}
