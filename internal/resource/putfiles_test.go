package resource

import (
	"slices"
	"testing"

	"github.com/jtarchie/steps/internal/config"
)

// TestPutFilesNamesWhatAPutReadsHere: only a type whose every read its params name may leave its inputs on a worker.
func TestPutFilesNamesWhatAPutReadsHere(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		backend config.ResourceTypeConfig
		params  map[string]any
		files   []string
		known   bool
	}{
		"github":          {config.ResourceTypeConfig{GitHub: config.GitHubPRReviewType}, map[string]any{"body_file": "a/b.md", "comments_file": "a/c.json", "event": "x/y"}, []string{"a/b.md", "a/c.json"}, true},
		"reads nothing":   {config.ResourceTypeConfig{GitHub: config.GitHubLabelType}, map[string]any{"add": []any{"a"}}, nil, true},
		"github assignee": {config.ResourceTypeConfig{GitHub: config.GitHubAssigneeType}, map[string]any{"add": []any{"author"}}, nil, false},
		"linear":          {config.ResourceTypeConfig{Linear: config.LinearIssueType}, map[string]any{"title_file": "a/t"}, []string{"a/t"}, true},
		"mcp":             {config.ResourceTypeConfig{MCP: &config.MCPResourceConfig{}}, map[string]any{"text": map[string]any{"file": "a/t"}, "deep": []any{map[string]any{"file": "b/u"}}, "file": "c"}, []string{"a/t", "b/u"}, true},
		"shell":           {config.ResourceTypeConfig{Out: "cat"}, map[string]any{"body_file": "a/b.md"}, nil, false},
		"expr":            {config.ResourceTypeConfig{Expr: &config.ExprResourceConfig{}}, map[string]any{"body_file": "a/b.md"}, nil, false},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			files, known := PutFiles(config.ResourceType{Config: tc.backend}, tc.params)
			if known != tc.known || !slices.Equal(files, tc.files) {
				t.Errorf("PutFiles = %v, %v; want %v, %v", files, known, tc.files, tc.known)
			}
		})
	}
}
