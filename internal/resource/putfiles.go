package resource

import (
	"slices"

	"github.com/jtarchie/steps/internal/config"
)

// putFileParams are the params a github-* or linear-* publisher reads a file for.
var putFileParams = []string{"title_file", "body_file", "comments_file"} //nolint:gochecknoglobals // read-only list

// PutFiles are the files of its inputs a put of rt with params reads in this process; known is false for a type whose reads its params do not name, which needs its inputs whole.
func PutFiles(rt config.ResourceType, params map[string]any) (files []string, known bool) {
	switch rt.Config.Backend() { //nolint:exhaustive // every other backend runs an author's own command or expression over the tree
	case config.BackendGitHub:
		// assignee: author reads whichever of two files its input's get wrote.
		if rt.Config.GitHub == config.GitHubAssigneeType {
			return nil, false
		}
	case config.BackendLinear:
	case config.BackendMCP:
		return markedFiles(params), true
	default:
		return nil, false
	}

	for _, key := range putFileParams {
		if name, _ := params[key].(string); name != "" {
			files = append(files, name)
		}
	}

	return files, true
}

// markedFiles are the paths of the {file: <path>} markers resolveParamFiles replaces.
func markedFiles(value any) []string {
	var files []string

	switch typed := value.(type) {
	case map[string]any:
		if name, isMarker := paramFileMarker(typed); isMarker {
			return []string{name}
		}

		for _, inner := range typed {
			files = append(files, markedFiles(inner)...)
		}
	case []any:
		for _, inner := range typed {
			files = append(files, markedFiles(inner)...)
		}
	}

	slices.Sort(files)

	return files
}
