package markup

import (
	"bytes"
	"fmt"
	"io"
	"strings"

	"github.com/alecthomas/chroma/v3"
	"github.com/alecthomas/chroma/v3/lexers"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/extension"
	"github.com/yuin/goldmark/v2/parser"
	gmrender "github.com/yuin/goldmark/v2/renderer"
	"github.com/yuin/goldmark/v2/renderer/html"
	"github.com/yuin/goldmark/v2/text"
	"github.com/yuin/goldmark/v2/util"

	"github.com/jtarchie/steps/docs"
)

// docsParser and docsRenderer are the docs converter: GFM for the docs' tables, heading ids so the pages' #anchor cross-links resolve, and server-side chroma highlighting in the UI's own style. Two values rather than one, because goldmark has no combined Markdown type any more — an extension declares its parser half and its renderer half separately.
var docsParser = parser.New(
	parser.WithExtensions(extension.NewGFMParser()),
	parser.WithAutoHeadingID(),
	parser.WithASTTransformers(util.Prioritized[parser.ASTTransformer](newTabLinks{}, 100)),
)

var docsRenderer = html.New(
	html.WithExtensions(extension.NewGFMHTMLRenderer()),
	html.WithNodeRendererDecorator(ast.KindCodeBlock, highlightDocsFence),
)

// newTabLinks opens a link that leaves the daemon in a tab of its own, so following one does not lose the page being read; a relative link to another doc page stays in place.
type newTabLinks struct{}

func (newTabLinks) Transform(doc *ast.Document, reader text.Reader, _ parser.Context) {
	source := reader.Source()

	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		var destination string

		switch link := node.(type) {
		case *ast.Link:
			destination = link.Destination.Value(source)
		case *ast.AutoLink:
			destination = link.Destination.Value(source)
		default:
			return ast.WalkContinue, nil
		}

		if entering && (strings.HasPrefix(destination, "https://") || strings.HasPrefix(destination, "http://")) {
			node.SetAttribute("target", text.NewMultiLineValueFromString("_blank", nil))
			node.SetAttribute("rel", text.NewMultiLineValueFromString("noopener", nil))
		}

		return ast.WalkContinue, nil
	})
}

// docsFormatter draws its own <pre>, unlike highlight.go's codeFormatter.
var docsFormatter = classFormatter{pre: true}

// highlightDocsFence is the slice of goldmark-highlighting the docs used — a fence whose language chroma knows, in codeStyle — and nothing else: that extension linked chroma's styles package, whose registry of stock themes was a fifth of every invocation's startup heap and which no page here draws in.
func highlightDocsFence(next html.NodeRenderer) html.NodeRenderer {
	return html.NodeRendererFunc(func(w io.Writer, source []byte, node ast.Node, entering bool, rc gmrender.Context) (ast.WalkStatus, error) {
		block, ok := node.(*ast.CodeBlock)
		if !ok || block.CodeBlockKind != ast.CodeBlockKindFenced {
			return next.Render(w, source, node, entering, rc)
		}

		if !entering {
			return ast.WalkContinue, nil
		}

		if language, found := block.Language(source); found {
			if lexer := lexers.Get(language); lexer != nil {
				iterator, err := chroma.Coalesce(lexer).Tokenise(block.Value.Str(source))
				if err == nil {
					_ = docsFormatter.Format(w, codeStyle, iterator)

					return ast.WalkContinue, nil
				}
			}
		}

		_, _ = next.Render(w, source, node, true, rc)

		return next.Render(w, source, node, false, rc)
	})
}

// githubIDs generates heading ids with docs.Slug — GitHub's algorithm — instead of goldmark's default, which folds "_" into "-" and strands every hand-written anchor containing a field name like max_visits. Only the BASE id: goldmark's own parser.IDs appends the -1, -2 suffix for a repeated heading, which is what this type used to carry a map to do and is the same numbering either way. Uniqueness is per parse context, so it is per page render — see Docs.
type githubIDs struct{}

func (githubIDs) Generate(value []byte, _ ast.NodeKind) []byte {
	slug := docs.Slug(string(value))
	if slug == "" {
		slug = "heading"
	}

	return []byte(slug)
}

// Docs converts one of this repo's own embedded doc pages, which it may trust. The anchors and the highlighting are the whole contract of this file. A fresh context per render, which is what carries the set of ids already taken: duplicate headings dedupe within the page and never across requests.
func Docs(body []byte) (string, error) {
	var rendered bytes.Buffer

	ctx := parser.NewContext(parser.WithIDGenerator(githubIDs{}))

	err := docsRenderer.Render(&rendered, body, docsParser.Parse(body, parser.WithContext(ctx)))
	if err != nil {
		return "", fmt.Errorf("rendering markdown: %w", err)
	}

	return rendered.String(), nil
}
