package config

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// TestMultiLineVarsLandOnlyWhereTextCanCarryThem pins each scalar style: a | block takes a multi-line value as the lines Concourse's structural substitution would give, every other context is refused by var and line, and a value with no newline substitutes byte for byte as it always did.
func TestMultiLineVarsLandOnlyWhereTextCanCarryThem(t *testing.T) {
	t.Parallel()

	vars := map[string]string{"note": "first\n\n  second\n", "one": "single", "tail": "folded\n"}

	for name, c := range map[string]struct {
		source string
		want   string
		err    string
	}{
		"a single-line value substitutes byte for byte in any style": {
			source: "a: ((one))\nb: \"((one))\"\nc: >\n  x ((one))\n((one)): k # ((one))\n",
			want:   "a: single\nb: \"single\"\nc: >\n  x single\nsingle: k # single\n",
		},
		"a trailing newline alone does not make a value multi-line": {
			source: "a: echo ((tail)) more\n",
			want:   "a: echo folded more\n",
		},
		"a literal block indents continuation lines to its content and drops the trailing newline": {
			source: "a:\n  run: |\n    echo ((note)) end\n    done\nb: 1\n",
			want:   "a:\n  run: |\n    echo first\n\n      second end\n    done\nb: 1\n",
		},
		"strip and keep chomping are literal blocks too": {
			source: "a: |-\n  ((note))\nb: |+\n  ((note))\n\n",
			want:   "a: |-\n  first\n\n    second\nb: |+\n  first\n\n    second\n\n",
		},
		"a blank line inside the block does not end it": {
			source: "a: |\n  x\n\n  ((note))\n",
			want:   "a: |\n  x\n\n  first\n\n    second\n",
		},
		"a more-indented line still continues at the block's own indentation": {
			source: "a: |\n  if x; then\n      ((note))\n  fi\n",
			want:   "a: |\n  if x; then\n      first\n\n    second\n  fi\n",
		},
		"an explicit indentation indicator sets the block's indentation": {
			source: "a: |4\n      lead\n    ((note))\n",
			want:   "a: |4\n      lead\n    first\n\n      second\n",
		},
		"a plain scalar is refused": {
			source: "a: 1\nb: echo ((note))\n",
			err:    `p.yml:2: var "note" has a multi-line value, used in a plain value`,
		},
		"a single-quoted string is refused": {
			source: "b: 'echo ((note))'\n",
			err:    `p.yml:1: var "note" has a multi-line value, used in a quoted string`,
		},
		"a double-quoted string is refused": {
			source: "b: [\"((note))\"]\n",
			err:    `p.yml:1: var "note" has a multi-line value, used in a quoted string`,
		},
		"a folded block is refused": {
			source: "b: >\n  x\n  ((note))\n",
			err:    `p.yml:3: var "note" has a multi-line value, used in a folded > block`,
		},
		"a mapping key is refused": {
			source: "b: 1\n((note)): x\n",
			err:    `p.yml:2: var "note" has a multi-line value, used in a mapping key`,
		},
		"a comment after a literal block has ended is refused": {
			source: "a: |\n  text\n# ((note))\n",
			err:    `p.yml:3: var "note" has a multi-line value, used outside any value`,
		},
		"a literal block's header line is refused": {
			source: "a: | # ((note))\n  text\n",
			err:    `p.yml:1: var "note" has a multi-line value, used outside any value`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := interpolateSource([]byte(c.source), "p.yml", vars, nil)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v, want it to contain %q", err, c.err)
				}

				return
			}

			if err != nil {
				t.Fatalf("interpolate: %v", err)
			}

			if string(got) != c.want {
				t.Errorf("got\n%q\nwant\n%q", got, c.want)
			}
		})
	}
}

// TestMultiLineVarInUnparsableSourceFallsBackToText: a source that does not parse before substitution has no structure to judge a var by, so it is substituted as text and left to the parse after.
func TestMultiLineVarInUnparsableSourceFallsBackToText(t *testing.T) {
	t.Parallel()

	got, err := interpolateSource([]byte("a: [((note))\n"), "p.yml", map[string]string{"note": "x\ny"}, nil)
	if err != nil {
		t.Fatalf("interpolate: %v", err)
	}

	if string(got) != "a: [x\ny\n" {
		t.Errorf("got %q", got)
	}
}

// TestASingleLineVarThatWouldChangeTheYAMLIsRefused: textual substitution is a deliberate divergence, so a value that would parse as more than the text it is (a comment, a mapping, an anchor, a flow item) in a plain landing, or that ends or escapes the quoted string it lands in, is refused by name and line; a block or a comment carries any text.
func TestASingleLineVarThatWouldChangeTheYAMLIsRefused(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		source, value, want, err string
	}{
		"a comment":            {source: "a: 1\nb: echo ((v)) end\n", value: "x # y", err: `p.yml:2: var "v" has a value YAML would read as more than text, used in a plain value`},
		"a mapping":            {source: "a: ((v))\n", value: "k: x", err: `p.yml:1: var "v" has a value YAML would read as more than text, used in a plain value`},
		"an anchor":            {source: "a: ((v))\n", value: "&x y", err: `p.yml:1: var "v"`},
		"an alias":             {source: "a: ((v))\n", value: "*x", err: `p.yml:1: var "v"`},
		"a flow sequence":      {source: "a: ((v))\n", value: "[1, 2]", err: `p.yml:1: var "v"`},
		"quotes":               {source: "a: ((v))\n", value: "'x'", err: `p.yml:1: var "v"`},
		"a tag":                {source: "a: ((v))\n", value: "!!int 5", err: `p.yml:1: var "v"`},
		"a second flow item":   {source: "a: [((v))]\n", value: "x, y", err: `p.yml:1: var "v"`},
		"a mapping key":        {source: "((v)): b\n", value: "k: x", err: `p.yml:1: var "v" has a value YAML would read as more than text, used in a mapping key`},
		"a reserved indicator": {source: "a: ((v))\n", value: "@x", err: `p.yml:1: var "v"`},
		"a plain word":         {source: "a: ((v))\n", value: "main", want: "a: main\n"},
		"a value YAML types":   {source: "a: ((v))\n", value: "true", want: "a: true\n"},
		"colons and hashes in a word": {
			source: "a: https://((v))/p#x\n", value: "host:8080#y", want: "a: https://host:8080#y/p#x\n",
		},
		"text in a quoted string":        {source: "a: \"((v))\"\n", value: "x # y: [z]", want: "a: \"x # y: [z]\"\n"},
		"text in a single-quoted string": {source: "a: '((v))'\n", value: `x # y: "z" \d`, want: "a: 'x # y: \"z\" \\d'\n"},
		"blanks kept in a quoted string": {source: "a: \" ((v)) \"\n", value: " x ", want: "a: \"  x  \"\n"},
		"a closing double quote":         {source: "a: 1\nb: \"echo ((v)) end\"\n", value: `x" # `, err: `p.yml:2: var "v" has a value YAML would read as more than text, used in a quoted string`},
		"a closing single quote":         {source: "a: 'echo ((v))'\n", value: `x' # `, err: `p.yml:1: var "v" has a value YAML would read as more than text, used in a quoted string`},
		"a key out of a flow mapping":    {source: "a: {b: \"((v))\"}\n", value: `x", c: "y`, err: `p.yml:1: var "v"`},
		"a lone single quote":            {source: "a: '((v))'\n", value: "it's", err: `p.yml:1: var "v"`},
		"a pre-escaped single quote":     {source: "a: '((v))'\n", value: "it''s", err: `p.yml:1: var "v"`},
		"a backslash escape in double":   {source: "a: \"((v))\"\n", value: `C:\temp`, err: `p.yml:1: var "v"`},
		"a quoted key":                   {source: "\"((v))\": b\n", value: `x": c`, err: `p.yml:1: var "v" has a value YAML would read as more than text, used in a mapping key`},
		"text in a literal block":        {source: "a: |\n  echo ((v))\n", value: "x # y: &z", want: "a: |\n  echo x # y: &z\n"},
		"text in a comment":              {source: "a: 1 # ((v))\n", value: "k: [x", want: "a: 1 # k: [x\n"},
		"an empty value":                 {source: "a: x ((v))\n", value: "", want: "a: x \n"},
		"twice in one value":             {source: "a: cp ((v))/a ((v))/b\n", value: "x", want: "a: cp x/a x/b\n"},
		"in the value and its comment": {
			source: "a: ((v)) # ((v))\n", value: "x", want: "a: x # x\n",
		}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := interpolateSource([]byte(c.source), "p.yml", map[string]string{"v": c.value}, nil)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v, want it to contain %q", err, c.err)
				}

				return
			}

			if err != nil {
				t.Fatalf("interpolate: %v", err)
			}

			if string(got) != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// A list or map from a vars file lands as that structure where its ((name)) is a whole plain value (or in a comment), and is refused by name anywhere it would be neither the structure nor text.
func TestInterpolateStructuredVar(t *testing.T) {
	t.Parallel()

	vars := map[string]string{"names": `["GH_TOKEN","GHCR_TOKEN"]`}
	structured := map[string]bool{"names": true}

	got, err := interpolateSource([]byte("env: ((names))\n# was ((names))\n"), "p.yml", vars, structured)
	if err != nil {
		t.Fatalf("a whole plain value: %v", err)
	}

	var doc struct {
		Env []string `yaml:"env"`
	}

	err = yaml.Unmarshal(got, &doc)
	if err != nil || len(doc.Env) != 2 || doc.Env[0] != "GH_TOKEN" {
		t.Errorf("env = %v (%v), want the two names as a list; source %q", doc.Env, err, got)
	}

	for _, source := range []string{
		`run: "echo ((names))"` + "\n",
		"run: echo ((names))\n",
		"((names)): x\n",
		"run: |\n  echo ((names))\n",
	} {
		_, err := interpolateSource([]byte(source), "p.yml", vars, structured)
		if err == nil || !strings.Contains(err.Error(), "is a list or map in the vars file") {
			t.Errorf("%q: err = %v, want the structured refusal", source, err)
		}
	}

	// The same text from a --var, or a quoted string in a vars file, is still refused as text.
	_, err = interpolateSource([]byte("env: ((names))\n"), "p.yml", vars, nil)
	if err == nil || !strings.Contains(err.Error(), "goes in a --vars-file unquoted") {
		t.Errorf("unstructured: err = %v, want the text refusal pointing at the unquoted form", err)
	}
}
