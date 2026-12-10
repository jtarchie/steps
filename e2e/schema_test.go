package e2e

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v4"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/webhook"
)

// loadSchema compiles steps.schema.json.
func loadSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()

	data, err := os.ReadFile(repoFile("steps.schema.json"))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}

	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(string(data)))
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}

	compiler := jsonschema.NewCompiler()

	err = compiler.AddResource("steps.schema.json", doc)
	if err != nil {
		t.Fatalf("add schema resource: %v", err)
	}

	schema, err := compiler.Compile("steps.schema.json")
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}

	return schema
}

// yamlAsJSONValue reads a YAML file into the plain any-typed value the schema
// validator expects.
func yamlAsJSONValue(t *testing.T, path string) any {
	t.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // path comes from this test's own glob over the repo
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	var doc any

	err = yaml.Unmarshal(data, &doc)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}

	// Round-trip through JSON so map keys are strings, as the validator wants.
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encode %s: %v", path, err)
	}

	var value any

	err = json.Unmarshal(encoded, &value)
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}

	return value
}

// The tested example corpus lives in docs/*.md; every extracted block is
// schema-validated by TestDocsExamples (docs_test.go), which is what keeps
// the hand-written schema honest against the loader.

// The schema rejects what the loader rejects. A schema that accepts everything
// would validate cleanly and be worth nothing.
func TestSchemaRejectsInvalidPipelines(t *testing.T) {
	t.Parallel()

	schema := loadSchema(t)

	tests := []struct {
		name     string
		pipeline string
	}{
		{
			name:     "unknown top-level key",
			pipeline: "ressources: []\njobs: [{name: j, plan: [{task: t, run: 'true'}]}]\n",
		},
		{
			name:     "unknown step key",
			pipeline: "jobs: [{name: j, plan: [{task: t, run: 'true', promt: x}]}]\n",
		},
		{
			name:     "misspelled hook",
			pipeline: "jobs: [{name: j, plan: [{task: t, run: 'true', on_fail: {task: c, run: 'true'}}]}]\n",
		},
		{
			name:     "job without a plan",
			pipeline: "jobs: [{name: j}]\n",
		},
		{
			name:     "a workspace block, which moved to the operator's flags",
			pipeline: "workspace: {root: /tmp/r}\njobs: [{name: j, plan: []}]\n",
		},
		{
			name:     "custom tool without a run",
			pipeline: "agents: [{name: a, tools: [{name: build}]}]\njobs: [{name: j, plan: []}]\n",
		},
		{
			name:     "inputs scalar that is not all",
			pipeline: "jobs: [{name: j, plan: [{task: t, run: 'true', inputs: repo}]}]\n",
		},
		{
			name:     "built-in git source key it does not read",
			pipeline: "resources: [{name: r, type: git, source: {uri: /x, fecth: true}}]\njobs: [{name: j, plan: [{get: r}]}]\n",
		},
		{
			name:     "built-in slack source key it does not read",
			pipeline: "resources: [{name: m, type: slack-mentions, source: {chanels: [C1]}}]\njobs: [{name: j, plan: [{get: m}]}]\n",
		},
		{
			name:     "registry-image tag YAML reads as a number",
			pipeline: "resource_types: [{name: t, type: registry-image, source: {repository: a/b, tag: 1.10}}]\njobs: [{name: j, plan: []}]\n",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writePipeline(t, t.TempDir(), test.pipeline)

			err := schema.Validate(yamlAsJSONValue(t, path))
			if err == nil {
				t.Errorf("schema accepted an invalid pipeline:\n%s", test.pipeline)
			}
		})
	}
}

// A pipeline that declares a type under a built-in's name replaces the built-in, so its source: is the type's own business, in the schema as in the loader.
func TestSchemaLeavesAReplacedBuiltinOpen(t *testing.T) {
	t.Parallel()

	schema := loadSchema(t)

	path := writePipeline(t, t.TempDir(), `
resource_types:
- name: git
  config:
    check: echo '[{"ref":"one"}]'
    in: "true"
resources:
- name: r
  type: git
  source: {depth: 1}
jobs:
- name: j
  plan: [{get: r}]
`)

	err := schema.Validate(yamlAsJSONValue(t, path))
	if err != nil {
		t.Errorf("schema refused a source: for a pipeline's own git type: %v", err)
	}

	_, err = config.LoadConfig(path)
	if err != nil {
		t.Errorf("loader refused a source: for a pipeline's own git type: %v", err)
	}
}

// schemaDefsByType maps a $defs entry in steps.schema.json to the config type
// it describes. Every entry is held key-for-key against the struct below.
//
// The three unlisted object defs are the ones with no struct to compare
// against: agentSource/fileRef/toolSpec and friends decode through
// hand-written UnmarshalYAML, so reflection reports no yaml tags for them.
func schemaDefsByType() map[string]reflect.Type {
	return map[string]reflect.Type{
		"step":              reflect.TypeOf(config.Step{}),
		"job":               reflect.TypeOf(config.Job{}),
		"buildLogRetention": reflect.TypeOf(config.BuildLogRetention{}),
		"task":              reflect.TypeOf(config.Task{}),
		"agent":             reflect.TypeOf(config.Agent{}),
		"resource":          reflect.TypeOf(config.Resource{}),
		"resourceType":      reflect.TypeOf(config.ResourceType{}),
		"mcpServer":         reflect.TypeOf(config.MCPServer{}),
		// Listed where mcpResourceConfig is not, because this one decodes
		// with plain yaml tags and so CAN be compared by reflection — the
		// unlisted defs are the ones whose members go through hand-written
		// UnmarshalYAML.
		"exprResourceConfig":   reflect.TypeOf(config.ExprResourceConfig{}),
		"assert":               reflect.TypeOf(config.Assert{}),
		"access":               reflect.TypeOf(config.Access{}),
		"mcpExport":            reflect.TypeOf(config.MCPExport{}),
		"rule":                 reflect.TypeOf(config.Rule{}),
		"toolHooks":            reflect.TypeOf(config.ToolHooks{}),
		"toolHook":             reflect.TypeOf(config.ToolHook{}),
		"paramSpec":            reflect.TypeOf(config.ParamSpec{}),
		"defaults":             reflect.TypeOf(config.Defaults{}),
		"stepMemory":           reflect.TypeOf(config.StepMemory{}),
		"taskCache":            reflect.TypeOf(config.TaskCache{}),
		"webhookSource":        reflect.TypeOf(config.WebhookSource{}),
		"webhookSignature":     reflect.TypeOf(config.WebhookSignature{}),
		"cronSource":           reflect.TypeOf(config.CronSource{}),
		"registryImageSource":  reflect.TypeOf(config.RegistryImageSource{}),
		"s3Source":             reflect.TypeOf(config.S3Source{}),
		"githubPrsSource":      reflect.TypeOf(config.GitHubPRsSource{}),
		"githubCommentsSource": reflect.TypeOf(config.GitHubCommentsSource{}),
		"githubIssuesSource":   reflect.TypeOf(config.GitHubIssuesSource{}),
		"githubReleaseSource":  reflect.TypeOf(config.GitHubReleaseSource{}),
		"githubPostSource":     reflect.TypeOf(config.GitHubPostSource{}),
		"linearIssuesSource":   reflect.TypeOf(config.LinearIssuesSource{}),
		"linearPostSource":     reflect.TypeOf(config.LinearPostSource{}),
		"linearIssueSource":    reflect.TypeOf(config.LinearIssueSource{}),
		"gitSource":            reflect.TypeOf(config.GitSource{}),
		"slackMentionsSource":  reflect.TypeOf(config.SlackMentionsSource{}),
		"slackReplySource":     reflect.TypeOf(config.SlackReplySource{}),
		"slackReactionSource":  reflect.TypeOf(config.SlackReactionSource{}),
	}
}

// The schema's properties must match the config structs' yaml tags, in both
// directions and for every type the pipeline format exposes. A field added to
// a struct without a property here leaves editors flagging valid pipelines as
// errors — a silent, annoying kind of wrong — and a property here with no
// field offers completion for a key the loader will reject.
func TestSchemaKeysMatchStructs(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(repoFile("steps.schema.json"))
	if err != nil {
		t.Fatal(err)
	}

	var doc struct {
		Properties map[string]any `json:"properties"`
		Defs       map[string]struct {
			Properties map[string]any `json:"properties"`
		} `json:"$defs"`
	}

	err = json.Unmarshal(data, &doc)
	if err != nil {
		t.Fatal(err)
	}

	for def, typ := range schemaDefsByType() {
		entry, ok := doc.Defs[def]
		if !ok {
			t.Errorf("steps.schema.json has no $defs/%s", def)

			continue
		}

		compareKeys(t, "$defs/"+def, typ, entry.Properties)
	}

	// The document root is config.Config itself, spelled as top-level
	// properties rather than a $defs entry.
	compareKeys(t, "the schema root", reflect.TypeOf(config.Config{}), doc.Properties)
}

// compareKeys holds one struct's yaml tags and one schema object's properties
// in agreement, reporting both directions of drift.
func compareKeys(t *testing.T, where string, structType reflect.Type, inSchema map[string]any) {
	t.Helper()

	inStruct := yamlTagNames(t, structType)

	for name := range inStruct {
		if _, ok := inSchema[name]; !ok {
			t.Errorf("%s: config.%s has yaml key %q with no property in steps.schema.json", where, structType.Name(), name)
		}
	}

	for name := range inSchema {
		if _, ok := inStruct[name]; !ok {
			t.Errorf("%s: steps.schema.json declares property %q that config.%s does not have", where, name, structType.Name())
		}
	}
}

// yamlTagNames collects the yaml key of every field on a struct, following
// `yaml:",inline"` fields (Hooks) into the parent's key space, and skipping
// `yaml:"-"` (computed, never written).
func yamlTagNames(t *testing.T, structType reflect.Type) map[string]struct{} {
	t.Helper()

	out := map[string]struct{}{}

	for i := range structType.NumField() {
		tag, declared := structType.Field(i).Tag.Lookup("yaml")
		if !declared && structType.Field(i).IsExported() {
			// yaml.v4 decodes an untagged exported field under its lowercased name, a key no schema, doc or hash table would know about.
			t.Errorf("config.%s.%s has no yaml tag; name its key, or yaml:\"-\" if it is never written", structType.Name(), structType.Field(i).Name)
		}

		if tag == "" || tag == "-" {
			continue
		}

		name, options, _ := strings.Cut(tag, ",")

		if strings.Contains(options, "inline") {
			field := structType.Field(i).Type
			for inlined := range yamlTagNames(t, field) {
				out[inlined] = struct{}{}
			}

			continue
		}

		if name != "" {
			out[name] = struct{}{}
		}
	}

	return out
}

// TestWebhookProviderEnumMatchesTheTable: the schema's provider enum is what an editor offers, and a provider missing from it is flagged as an error in a pipeline that loads fine.
func TestWebhookProviderEnumMatchesTheTable(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(repoFile("steps.schema.json"))
	if err != nil {
		t.Fatal(err)
	}

	var doc struct {
		Defs struct {
			WebhookSource struct {
				Properties struct {
					Provider struct {
						Enum []string `json:"enum"`
					} `json:"provider"`
				} `json:"properties"`
			} `json:"webhookSource"`
		} `json:"$defs"`
	}

	err = json.Unmarshal(data, &doc)
	if err != nil {
		t.Fatal(err)
	}

	got := doc.Defs.WebhookSource.Properties.Provider.Enum
	slices.Sort(got)

	if want := webhook.ProviderNames(); !slices.Equal(got, want) {
		t.Errorf("schema provider enum = %v, want the provider table %v", got, want)
	}
}
