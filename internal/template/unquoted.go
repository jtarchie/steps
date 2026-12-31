package template

import (
	"regexp"
	"slices"
	"strings"
	"text/template"
	"text/template/parse"
)

// UnquotedRefs reports each action in tmpl that prints a value derived from
// one of roots (".version", ".args", ...) without ending in shellquote — the
// spots where a value reaches `sh -c` as shell syntax rather than as a word.
// Each is returned once, as text/template prints the action. An unparsable
// template reports nothing: rendering it fails louder than this could.
//
// A value is derived from a root when it is reached through a field of it,
// through a dot rebound by with/range over it, or through a variable assigned
// from it. The whole data — a root-level "." or a bare "$" — holds every root,
// so handing it anywhere (index . "args" "x", printf, a variable) counts as
// derived, and a define's body is scanned as if its "." were derived, since
// any {{ template }} call may pass it a root value. ponytail: variables are
// tracked by name across the whole template, not by scope — a shadowing $x can
// be over- or under-reported.
func UnquotedRefs(tmpl string, roots ...string) []string {
	parsed, err := template.New("scan").Funcs(funcMap).Parse(tmpl)
	if err != nil {
		return nil
	}

	scan := &refScan{roots: roots, tainted: map[string]bool{}}

	scan.walkAll(parsed)

	return scan.found
}

// QuotedRefs reports each root-derived action that IS piped through shellquote but sits inside a quoted string of the surrounding command: shellquote makes a word, and a word written inside "…" or '…' is no longer one — "$(id)" still substitutes, and '{{ x }}' closes the quote around a value holding one. Inside a # comment is refused too: a value's newline ends the comment, and what follows it runs. Each is returned once, as text/template prints the action.
//
// Quoting is followed through the template's text in document order, as sh reads it. ponytail: it does not know which branch of an if ran, so a template that opens a quote in one branch and closes it in another can be over- or under-reported.
func QuotedRefs(tmpl string, roots ...string) []string {
	parsed, err := template.New("scan").Funcs(funcMap).Parse(tmpl)
	if err != nil {
		return nil
	}

	// Two passes: the first only learns whether the command's text uses anything that expands a value a second time, which condemns every value in it, before or after.
	scan := &refScan{roots: roots, tainted: map[string]bool{}, trackQuotes: true}
	scan.walkAll(parsed)

	scan.hazard = scan.sawHazard
	scan.found, scan.tainted = nil, map[string]bool{}
	scan.walkAll(parsed)

	return scan.found
}

// OptionArgs is the names of root's fields (.args.name) that tmpl prints as the whole start of a word with no -- before it, where the command would read a value beginning with - as one of its options: shellquote keeps a value one word, and an option is one word. "" stands for a value reached some other way (a variable, with/range), whose name the scan cannot tell. ponytail: a redirect's target counts too.
func OptionArgs(tmpl, root string) []string {
	parsed, err := template.New("scan").Funcs(funcMap).Parse(tmpl)
	if err != nil {
		return nil
	}

	scan := &refScan{roots: []string{root}, tainted: map[string]bool{}, trackQuotes: true}
	scan.walkAll(parsed)

	return scan.options
}

// optionArg is the field of the root a pipe starts from, or "".
func optionArg(pipe *parse.PipeNode, d dot) string {
	field, ok := pipe.Cmds[0].Args[0].(*parse.FieldNode)
	if !ok || d != dotRoot || len(pipe.Cmds[0].Args) != 1 || len(field.Ident) != 2 {
		return ""
	}

	return field.Ident[1]
}

func (s *refScan) walkAll(parsed *template.Template) {
	for _, t := range parsed.Templates() {
		if t.Tree == nil {
			continue
		}

		s.quote, s.comment, s.word, s.operands = 0, false, "", false

		if t.Name() == parsed.Name() {
			s.walk(t.Root, dotRoot)
		} else {
			s.walk(t.Root, dotDerived)
		}
	}
}

// dot is what "." holds where the scan stands.
type dot int

const (
	// dotClean is a value no root reaches: with/range over a field outside the roots.
	dotClean dot = iota
	// dotDerived is a root-derived value.
	dotDerived
	// dotRoot is the whole data: its fields are roots only by name, but the dot itself carries all of them.
	dotRoot
)

func rebind(tainted bool) dot {
	if tainted {
		return dotDerived
	}

	return dotClean
}

// expandsTwice matches command text in which sh reads a value again after shellquote has quoted it: a heredoc body (where $(…) runs inside '…'), a backtick or $'…' string, eval, and a nested sh -c.
//
//nolint:gochecknoglobals // compiled once, read-only
var expandsTwice = regexp.MustCompile("<<|`|\\$'|\\beval\\b|\\b(?:ba|z|da|k)?sh\\s+-[a-z]*c\\b")

type refScan struct {
	roots   []string
	tainted map[string]bool
	found   []string
	// trackQuotes switches the scan to QuotedRefs: it reports quoted shellquote'd values instead of unquoted ones.
	trackQuotes bool
	// quote is the quote sh is inside as text is read: 0 none, ' or ".
	quote byte
	// comment is whether sh is inside a # comment, where a quote opens nothing.
	comment bool
	// word is the word read so far, empty between words; operands is whether a -- has already ended this command's options.
	word     string
	operands bool
	// options is the args OptionArgs found where a command reads its options.
	options []string
	// sawHazard is whether any text matched expandsTwice; hazard is that answer, known in advance on the second pass.
	sawHazard, hazard bool
}

// feed advances the quote state, and the word being read, over literal command text.
func (s *refScan) feed(text string) {
	if expandsTwice.MatchString(text) {
		s.sawHazard = true
	}

	for i := 0; i < len(text); i++ {
		c := text[i]

		switch {
		case s.comment && c != '\n':
			// Nothing in a comment opens anything.
		case s.quote != 0:
			i += s.quoted(c)
		case c == '\\':
			i++
			s.escaped(text[min(i, len(text)):])
		case strings.IndexByte(" \t\n;&|()<>", c) >= 0:
			s.endWord(c)
		default:
			s.open(c)
		}
	}
}

// escaped reads what an unquoted backslash came before: a newline joins two lines and leaves the word whatever it was.
func (s *refScan) escaped(rest string) {
	if rest != "" && rest[0] != '\n' {
		s.word += "\\"
	}
}

// open reads one unquoted character of a word, which may start a quote or, where a word would begin, a comment.
func (s *refScan) open(c byte) {
	if c == '#' && s.word == "" {
		s.comment = true

		return
	}

	s.word += string(c)

	if c == '\'' || c == '"' {
		s.quote = c
	}
}

// quoted reads one character inside a quote, answering how many after it a backslash took with it.
func (s *refScan) quoted(c byte) int {
	s.word += string(c)

	if c == '\\' && s.quote == '"' {
		return 1
	}

	if c == s.quote {
		s.quote = 0
	}

	return 0
}

// endWord ends the word being read at sep: a -- makes every later word of this command an operand, and a separator starts another command.
func (s *refScan) endWord(sep byte) {
	s.comment = false

	if s.word == "--" {
		s.operands = true
	}

	s.word = ""

	if strings.IndexByte("\n;&|()", sep) >= 0 {
		s.operands = false
	}
}

// walk visits node with "." holding d.
func (s *refScan) walk(node parse.Node, d dot) {
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}

		for _, child := range n.Nodes {
			s.walk(child, d)
		}
	case *parse.TextNode:
		if s.trackQuotes {
			s.feed(string(n.Text))
		}
	case *parse.ActionNode:
		s.action(n, d)
	case *parse.IfNode:
		s.declare(n.Pipe, d)
		s.walk(n.List, d)
		s.walk(n.ElseList, d)
	case *parse.WithNode:
		s.declare(n.Pipe, d)
		s.walk(n.List, rebind(s.pipeTainted(n.Pipe, d)))
		s.walk(n.ElseList, d)
	case *parse.RangeNode:
		s.declare(n.Pipe, d)
		s.walk(n.List, rebind(s.pipeTainted(n.Pipe, d)))
		s.walk(n.ElseList, d)
	}
}

func (s *refScan) action(n *parse.ActionNode, d dot) {
	if len(n.Pipe.Decl) > 0 {
		s.declare(n.Pipe, d)

		return
	}

	if s.trackQuotes && s.word == "" && !s.operands && s.pipeTainted(n.Pipe, d) {
		s.options = append(s.options, optionArg(n.Pipe, d))
	}

	// Whatever it prints, the text after it carries on the word.
	s.word += "x"

	if s.trackQuotes {
		s.quotedAction(n, d)

		return
	}

	if endsInShellquote(n.Pipe) || !s.pipeTainted(n.Pipe, d) {
		return
	}

	expr := n.String()
	if !slices.Contains(s.found, expr) {
		s.found = append(s.found, expr)
	}
}

// quotedAction records a shellquote'd root-derived value the shell would read as more than one word, or expand a second time.
func (s *refScan) quotedAction(n *parse.ActionNode, d dot) {
	if !endsInShellquote(n.Pipe) || (s.quote == 0 && !s.comment && !s.hazard) || !s.pipeTainted(n.Pipe, d) {
		return
	}

	if !slices.Contains(s.found, n.String()) {
		s.found = append(s.found, n.String())
	}
}

// declare marks the variables a pipe assigns as tainted when its value is.
func (s *refScan) declare(pipe *parse.PipeNode, d dot) {
	if pipe == nil || !s.pipeTainted(pipe, d) {
		return
	}

	for _, v := range pipe.Decl {
		s.tainted[v.Ident[0]] = true
	}
}

func endsInShellquote(pipe *parse.PipeNode) bool {
	if len(pipe.Cmds) == 0 {
		return false
	}

	last := pipe.Cmds[len(pipe.Cmds)-1]
	if len(last.Args) == 0 {
		return false
	}

	ident, ok := last.Args[0].(*parse.IdentifierNode)

	return ok && ident.Ident == "shellquote"
}

func (s *refScan) pipeTainted(pipe *parse.PipeNode, d dot) bool {
	if pipe == nil {
		return false
	}

	for _, cmd := range pipe.Cmds {
		for _, arg := range cmd.Args {
			if s.argTainted(arg, d) {
				return true
			}
		}
	}

	return false
}

func (s *refScan) argTainted(arg parse.Node, d dot) bool {
	switch a := arg.(type) {
	case *parse.DotNode:
		return d != dotClean
	case *parse.FieldNode:
		return d == dotDerived || slices.Contains(s.roots, a.Ident[0])
	case *parse.ChainNode:
		return s.argTainted(a.Node, d)
	case *parse.VariableNode:
		if a.Ident[0] == "$" {
			return len(a.Ident) == 1 || slices.Contains(s.roots, a.Ident[1])
		}

		return s.tainted[a.Ident[0]]
	case *parse.PipeNode:
		return s.pipeTainted(a, d)
	}

	return false
}
