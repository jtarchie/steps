package redact

import "testing"

func TestCommandMasksURLCredentials(t *testing.T) {
	t.Parallel()

	cases := map[string]string{ //nolint:gosec // fake credentials, the input under test
		"git clone https://u:secret@example.com/r.git":         "git clone https://u:***@example.com/r.git",
		"curl https://ghp_token@api.github.com/x":              "curl https://***@api.github.com/x",
		"psql 'postgres://admin:p4ss@db:5432/app' -c 'select'": "psql 'postgres://admin:***@db:5432/app' -c 'select'",
		"a https://x:1@h b git+ssh://y:2@g":                    "a https://x:***@h b git+ssh://y:***@g",
		"curl https://example.com:8443/path?q=a@b":             "curl https://example.com:8443/path?q=a@b",
		"echo plain words, no url":                             "echo plain words, no url",
		"mail user@example.com":                                "mail user@example.com",
		"curl https://u:p@ss@host/x":                           "curl https://u:***@host/x",
		"curl https://tok@en@host/x":                           "curl https://***@host/x",
		"curl https://u:p@host/a@b":                            "curl https://u:***@host/a@b",
		"curl https://u:p@host?x=a@b":                          "curl https://u:***@host?x=a@b",
		"curl https://u:p@host#a@b":                            "curl https://u:***@host#a@b",
		"a https://u:p@ss@h b https://v:q@rs@g":                "a https://u:***@h b https://v:***@g",
	}

	for in, want := range cases {
		got := Command(in)
		if got != want {
			t.Errorf("Command(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestQueryValuesMasksEveryValueAndKeepsTheKeys(t *testing.T) {
	t.Parallel()

	cases := map[string]string{ //nolint:gosec // fake tokens, the input under test
		"https://x/mcp?token=abc&page=2":             "https://x/mcp?token=***&page=***",
		"npx mcp-remote https://x/sse?key=s3cr3t -y": "npx mcp-remote https://x/sse?key=*** -y",
		"https://x/mcp?flag&k=v#frag":                "https://x/mcp?flag&k=***#frag",
		"https://x/mcp":                              "https://x/mcp",
		"echo a=b?c=d":                               "echo a=b?c=d",
	}

	for in, want := range cases {
		if got := QueryValues(in); got != want {
			t.Errorf("QueryValues(%q) = %q, want %q", in, got, want)
		}
	}
}
