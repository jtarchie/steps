package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

// A declared built-in name with only image: is the built-in run there, still native (its source: is still checked); with commands of its own it replaces the built-in, as before.
func TestABuiltinTypeGivenAnImageIsTheBuiltinRunThere(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(`
resource_types:
- name: git
  image: alpine/git
  env: [EXTRA]
- name: github-comments
  image: alpine/git
- name: cron
  image: alpine:3
  config: {check: "true"}
`), "image", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	for name, want := range map[string]string{"git": gitType, "github-comments": GitHubCommentsType, "cron": ""} {
		if got := cfg.nativeType(name); got != want {
			t.Errorf("nativeType(%q) = %q, want %q", name, got, want)
		}
	}

	git, _ := cfg.FindResourceType("git")
	if git.Image != "alpine/git" || !slices.Equal(git.Env, []string{"EXTRA"}) {
		t.Errorf("git = image %q env %q, want alpine/git and EXTRA", git.Image, git.Env)
	}

	// The slack-* built-ins evaluate in this process, so an image is refused rather than ignored.
	_, err = Parse([]byte("resource_types:\n- {name: slack-reply, image: alpine:3}\n"), "image", nil)
	if err == nil || !strings.Contains(err.Error(), "image: cannot apply") {
		t.Errorf("slack-reply given an image = %v, want it refused as having nothing to run there", err)
	}

	_, err = Parse([]byte(`
resource_types:
- name: git
  image: alpine/git
resources:
- name: repo
  type: git
  source: {uri: https://example.com/a.git, fecth: true}
`), "image", nil)
	if err == nil || !strings.Contains(err.Error(), "fecth") {
		t.Errorf("a typo in a built-in-in-an-image's source loaded: %v", err)
	}
}

// The Go-backed built-ins with no command run in this process, as slack-* do; given an image, the built-in was dropped for an empty shell type that loaded with no check.
func TestABuiltinWithNoCommandIsRefusedAnImage(t *testing.T) {
	t.Parallel()

	for _, name := range []string{WebhookType, CronType, RegistryImageType, GitHubIssuesType, LinearTypes()[0]} {
		_, err := Parse([]byte("resource_types:\n- {name: "+name+", image: alpine:3}\n"), "image", nil)
		if err == nil || !strings.Contains(err.Error(), "image: cannot apply to "+name) {
			t.Errorf("%s given an image = %v, want it refused as having nothing to run there", name, err)
		}
	}

	_, err := Parse([]byte("resource_types:\n- {name: mine, image: alpine:3}\n"), "image", nil)
	if err == nil || !strings.Contains(err.Error(), `resource_type "mine": sets none of check/in/out`) {
		t.Errorf("a shell type with no commands = %v, want it refused", err)
	}
}

// A user entry for a built-in name supplies what it sets and inherits the
// rest. Built-in profiles carry no source: — only the user knows which model
// to call — so before this, naming @builtin/reviewer to supply one discarded
// the persona and tool grant that were the reason to reference it.
func TestBuiltinAgentPartialOverride(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, `
agents:
- name: "@builtin/reviewer"
  source: { model: lmstudio/qwen }
jobs:
- name: j
  plan: [{ agent: "@builtin/reviewer", messages: [review] }]
`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	agent, err := cfg.FindAgent("@builtin/reviewer")
	if err != nil {
		t.Fatal(err)
	}

	if agent.Source.Model != "lmstudio/qwen" {
		t.Errorf("Source.Model = %q, want the user's model", agent.Source.Model)
	}

	if agent.System == "" {
		t.Error("System is empty, want the built-in persona inherited")
	}

	if len(agent.Tools) == 0 {
		t.Error("Tools is empty, want the built-in tool grant inherited")
	}

	// The profile's dials come along too.
	if agent.MaxTurns == nil {
		t.Error("MaxTurns is unset, want the built-in value inherited")
	}
}

// TestBuiltinAgentDialsAreWellFormed holds every shipped profile to the shape
// the others rely on: a turn count to correlate against, and no dial set to a
// value that caps nothing.
func TestBuiltinAgentDialsAreWellFormed(t *testing.T) {
	t.Parallel()

	names, err := ListBuiltinAgentNames()
	if err != nil {
		t.Fatalf("ListBuiltinAgentNames: %v", err)
	}

	if len(names) == 0 {
		t.Fatal("no built-in agents, want the shipped profiles")
	}

	for _, name := range names {
		agent, err := ReadBuiltinAgent(name)
		if err != nil {
			t.Fatalf("ReadBuiltinAgent(%q): %v", name, err)
		}

		// Without a turn count there is nothing for the other two dials to be
		// correlated WITH, which is the whole reason a profile states them.
		if agent.MaxTurns == nil {
			t.Errorf("@builtin/%s sets no max_turns", name)
		}

		// A dial a profile does set must be a real value rather than the zero
		// one, which reads as "no cap" and is never what a role means.
		if agent.MaxContextBytes != nil && *agent.MaxContextBytes <= 0 {
			t.Errorf("@builtin/%s sets max_context_bytes: %d, which caps nothing", name, *agent.MaxContextBytes)
		}

		if agent.Timeout == "" {
			continue
		}

		_, err = ParseTimeout(agent.Timeout)
		if err != nil {
			t.Errorf("@builtin/%s sets timeout: %q, which does not parse: %v", name, agent.Timeout, err)
		}
	}
}

// TestBuiltinReadingRolesRaiseTheContextCeiling pins the finding the dials
// encode. A turn count on its own is not an opinion about a role: the default
// 100_000 bytes is the wrong ceiling for the roles whose whole job is to see
// something entire, and a profile that left it there would describe a workload
// nobody has.
func TestBuiltinReadingRolesRaiseTheContextCeiling(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"planner", "reviewer", "builder"} {
		agent, err := ReadBuiltinAgent(name)
		if err != nil {
			t.Fatalf("ReadBuiltinAgent(%q): %v", name, err)
		}

		if agent.MaxContextBytes == nil || *agent.MaxContextBytes <= DefaultMaxContextBytes {
			t.Errorf("@builtin/%s does not raise max_context_bytes above the %d default; its job is to read a lot",
				name, DefaultMaxContextBytes)
		}
	}
}

// Anything the entry sets still wins over the profile — the same "inline wins"
// rule a file: include follows.
func TestBuiltinAgentOverrideWins(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, `
agents:
- name: "@builtin/reviewer"
  source: { model: lmstudio/qwen }
  system: only mine
  tools: [read_file]
  max_turns: 3
jobs:
- name: j
  plan: [{ agent: "@builtin/reviewer", messages: [review] }]
`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	agent, err := cfg.FindAgent("@builtin/reviewer")
	if err != nil {
		t.Fatal(err)
	}

	if agent.System != "only mine" {
		t.Errorf("System = %q, want the entry's own value", agent.System)
	}

	if len(agent.Tools) != 1 {
		t.Errorf("Tools = %v, want only the entry's grant", agent.Tools)
	}

	if agent.MaxTurns == nil || *agent.MaxTurns != 3 {
		t.Errorf("MaxTurns = %v, want 3", agent.MaxTurns)
	}
}

// Every built-in is registered and carries a resolved persona, so referencing
// one never depends on a file the pipeline author has to supply.
func TestBuiltinAgentsRegistered(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, `
jobs:
- name: j
  plan: [{ task: t, run: "true" }]
`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	names, err := ListBuiltinAgentNames()
	if err != nil {
		t.Fatal(err)
	}

	if len(names) == 0 {
		t.Fatal("no built-in agents are embedded")
	}

	for _, name := range names {
		agent, findErr := cfg.FindAgent("@builtin/" + name)
		if findErr != nil {
			t.Errorf("built-in %q: %v", name, findErr)

			continue
		}

		if agent.System == "" {
			t.Errorf("built-in %q has no resolved system prompt", name)
		}

		if strings.HasPrefix(agent.SystemFile, "@builtin/") {
			t.Errorf("built-in %q left system_file unresolved", name)
		}
	}
}

// A tasks: entry named for a built-in task overrides what it sets and keeps the rest, so repinning BuildKit keeps oci-build's privileges, cache and declared params.
func TestBuiltinTaskPartialOverride(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(`
tasks:
- name: "@builtin/oci-build"
  image: moby/buildkit:newer
  params: {IMAGE_PLATFORM: linux/arm64}
jobs:
- name: j
  plan:
  - task: "@builtin/oci-build"
    params: {CONTEXT: src}
`), "override", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	task, err := cfg.FindTask("@builtin/oci-build")
	if err != nil {
		t.Fatalf("find: %v", err)
	}

	kept := fmt.Sprintf("%s %t %d %t", task.Image, task.Privileged, len(task.Caches), strings.Contains(task.Run, "buildctl-daemonless.sh"))
	if kept != "moby/buildkit:newer true 1 true" {
		t.Errorf("image, privileged, caches, run = %s; the override lost the built-in's fields", kept)
	}

	rt, err := cfg.ResolveTask(cfg.Jobs[0].Plan[0])
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	want := map[string]string{"CONTEXT": "src", "IMAGE_PLATFORM": "linux/arm64"}
	if !maps.Equal(rt.Params, want) {
		t.Errorf("params = %v, want %v (null defaults unset)", rt.Params, want)
	}
}

// Init is off for kaniko-build alone: kaniko lays each base image over its own root, which a mounted /sbin/docker-init blocks. A tasks: entry repinning its image is still the built-in, and a pipeline's own task, even one running kaniko's image, keeps its init.
func TestBuiltinKanikoBuildRunsWithoutInit(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		pipeline string
		noInit   bool
	}{
		"as shipped": {pipeline: `
jobs:
- name: j
  plan:
  - task: "@builtin/kaniko-build"
    params: {CONTEXT: src}
`, noInit: true},
		"repinned": {pipeline: `
tasks:
- name: "@builtin/kaniko-build"
  image: example.com/kaniko:newer
jobs:
- name: j
  plan:
  - task: "@builtin/kaniko-build"
    params: {CONTEXT: src}
`, noInit: true},
		"oci-build": {pipeline: `
jobs:
- name: j
  plan:
  - task: "@builtin/oci-build"
    params: {CONTEXT: src}
`},
		"a pipeline's own": {pipeline: `
tasks:
- name: kaniko
  image: ghcr.io/kaniko-build/dist/chainguard-forks-kaniko/executor:v1.25.25-debug
  run: /kaniko/executor
jobs:
- name: j
  plan:
  - task: kaniko
`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg, err := Parse([]byte(tc.pipeline), "init", nil)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}

			rt, err := cfg.ResolveTask(cfg.Jobs[0].Plan[0])
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}

			if rt.NoInit != tc.noInit || rt.Isolation().NoInit != tc.noInit {
				t.Errorf("NoInit = %t (isolation %t), want %t", rt.NoInit, rt.Isolation().NoInit, tc.noInit)
			}
		})
	}
}

// IMAGE_PLATFORM is oci-build's, and kaniko cannot honour it: refused by name from a step and from a tasks: entry declaring it for the built-in, rather than read as a typo.
func TestBuiltinKanikoBuildRefusesAPlatform(t *testing.T) {
	t.Parallel()

	for name, pipeline := range map[string]string{
		"step": `
jobs:
- name: j
  plan:
  - task: "@builtin/kaniko-build"
    params: {CONTEXT: src, IMAGE_PLATFORM: linux/amd64}
`,
		"tasks: entry": `
tasks:
- name: "@builtin/kaniko-build"
  params: {IMAGE_PLATFORM: linux/amd64}
jobs:
- name: j
  plan:
  - task: "@builtin/kaniko-build"
    params: {CONTEXT: src}
`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte(pipeline), "platform", nil)
			if err == nil || !strings.Contains(err.Error(), "params.IMAGE_PLATFORM: kaniko builds only for the platform of the machine it runs on") {
				t.Errorf("parse: err = %v, want IMAGE_PLATFORM refused by name", err)
			}
		})
	}
}

// CONTEXT has no default on either builder: the step root holds the builder's cache and image/, so a context of it, or above it, COPYs them into the image and no two builds share a digest. Refused by name at load, from the step's params or a tasks: entry's, and so is a context inside either; another builder's cache directory is only a name.
func TestBuiltinBuildersRefuseAContextHoldingTheirOwnTrees(t *testing.T) {
	t.Parallel()

	for builder, cache := range map[string]string{"@builtin/oci-build": "buildkit", "@builtin/kaniko-build": "kaniko"} {
		other := map[string]string{"buildkit": "kaniko", "kaniko": "buildkit"}[cache]

		for name, tc := range map[string]struct{ entry, step, want string }{
			"no params":                {want: "params.CONTEXT: required"},
			"null":                     {step: "{CONTEXT: null}", want: "params.CONTEXT: required"},
			"empty":                    {step: `{CONTEXT: ""}`, want: "params.CONTEXT: required"},
			"the step root":            {step: "{CONTEXT: .}", want: `params.CONTEXT: "." holds`},
			"spelled ./":               {step: "{CONTEXT: ./}", want: `params.CONTEXT: "./" holds`},
			"back to it":               {step: "{CONTEXT: src/..}", want: `params.CONTEXT: "src/.." holds`},
			"absolute":                 {step: "{CONTEXT: /}", want: `params.CONTEXT: "/" holds`},
			"above it":                 {step: "{CONTEXT: ../x}", want: `params.CONTEXT: "../x" holds`},
			"the cache":                {step: "{CONTEXT: " + cache + "/base}", want: `params.CONTEXT: "` + cache + `/base" holds`},
			"the output":               {step: "{CONTEXT: image}", want: `params.CONTEXT: "image" holds`},
			"from an entry":            {entry: "{CONTEXT: .}", want: `params.CONTEXT: "." holds`},
			"an input":                 {step: "{CONTEXT: src}"},
			"an input, spelled /":      {step: "{CONTEXT: /src}"},
			"an entry's own":           {entry: "{CONTEXT: src/app}"},
			"one named like":           {step: "{CONTEXT: images/app}"},
			"one named like its cache": {step: "{CONTEXT: " + cache + "-src}"},
			"the other's cache":        {step: "{CONTEXT: " + other + "}"},
		} {
			t.Run(builder+"/"+name, func(t *testing.T) {
				t.Parallel()

				_, err := Parse([]byte(builderPipeline(builder, tc.entry, tc.step)), "context", nil)

				switch {
				case tc.want == "" && err != nil:
					t.Errorf("parse: %v, want it accepted", err)
				case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "point CONTEXT at the source directory")):
					t.Errorf("parse: err = %v, want %q and where to point it", err, tc.want)
				}
			})
		}
	}
}

// A static matrix is expanded at load, so a cell whose CONTEXT renders to the step root or the builder's own trees is refused there, as a literal one is.
func TestBuiltinBuildersRefuseAnAcrossCellsContext(t *testing.T) {
	t.Parallel()

	for builder, cache := range map[string]string{"@builtin/oci-build": "buildkit", "@builtin/kaniko-build": "kaniko"} {
		for name, tc := range map[string]struct{ values, context, want string }{
			"a cell of the cache":    {values: "[src, " + cache + "]", context: `"{{ .vars.ctx }}"`, want: `"` + cache + `" holds`},
			"a cell of the output":   {values: "[src, image]", context: `"{{ .vars.ctx }}"`, want: `"image" holds`},
			"a template rendering .": {values: "[x]", context: "'{{ if .vars.ctx }}.{{ end }}'", want: `"." holds`},
			"every cell an input":    {values: "[src, app]", context: `"{{ .vars.ctx }}"`},
		} {
			t.Run(builder+"/"+name, func(t *testing.T) {
				t.Parallel()

				pipeline := "jobs:\n- name: j\n  plan:\n  - task: \"" + builder + "\"\n    across:\n    - var: ctx\n      values: " + tc.values + "\n    outputs: [image]\n    params: {CONTEXT: " + tc.context + "}\n"

				_, err := Parse([]byte(pipeline), "across", nil)

				switch {
				case tc.want == "" && err != nil:
					t.Errorf("parse: %v, want it accepted", err)
				case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "point CONTEXT at the source directory")):
					t.Errorf("parse: err = %v, want %q and where to point it", err, tc.want)
				}
			})
		}
	}
}

// The CONTEXT rule is the shipped script's: a tasks: entry replacing run: is a build of the pipeline's own, which the rule does not reach, while one repinning only the image keeps the script and the rule.
func TestBuiltinBuildersContextRuleFollowsTheScript(t *testing.T) {
	t.Parallel()

	for _, builder := range []string{"@builtin/oci-build", "@builtin/kaniko-build"} {
		for name, tc := range map[string]struct {
			entry  string
			refuse bool
		}{
			"its own run:":     {entry: "  run: echo mine\n"},
			"a repinned image": {entry: "  image: example.com/builder:newer\n", refuse: true},
		} {
			t.Run(builder+"/"+name, func(t *testing.T) {
				t.Parallel()

				pipeline := "tasks:\n- name: \"" + builder + "\"\n" + tc.entry + "jobs:\n- name: j\n  plan:\n  - task: \"" + builder + "\"\n"

				_, err := Parse([]byte(pipeline), "script", nil)

				switch {
				case !tc.refuse && err != nil:
					t.Errorf("parse: %v, want it accepted", err)
				case tc.refuse && (err == nil || !strings.Contains(err.Error(), "params.CONTEXT: required")):
					t.Errorf("parse: err = %v, want CONTEXT required", err)
				}
			})
		}
	}
}

// builderPipeline is one step of builder, with entry as its tasks: entry's params and step as its own, each left out when empty.
func builderPipeline(builder, entry, step string) string {
	pipeline := "jobs:\n- name: j\n  plan:\n  - task: \"" + builder + "\"\n"
	if step != "" {
		pipeline += "    params: " + step + "\n"
	}

	if entry != "" {
		pipeline = "tasks:\n- name: \"" + builder + "\"\n  params: " + entry + "\n" + pipeline
	}

	return pipeline
}

// BuildKit runs a Dockerfile's RUN in its own sandbox, so oci-build keeps env: and secrets: (a build secret is the reason to choose it), where kaniko-build refuses both.
func TestBuiltinOCIBuildKeepsEnvAndSecrets(t *testing.T) {
	t.Parallel()

	for name, extra := range map[string]string{
		"env:":     "    env: [TOKEN]\n",
		"secrets:": "    secrets: {TOKEN: ((op:token))}\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte("jobs:\n- name: j\n  plan:\n  - task: \"@builtin/oci-build\"\n    params: {CONTEXT: src}\n"+extra), "env", nil)
			if err != nil {
				t.Errorf("parse: %v, want it accepted", err)
			}
		})
	}
}

// The script's own backstop, for a CONTEXT that reaches it empty, and its context anchored to the step root as kaniko's is, so an absolute path is not a way around the load check.
func TestBuiltinOCIBuildScriptRequiresARelativeContext(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte("jobs:\n- name: j\n  plan:\n  - task: \"@builtin/oci-build\"\n    params: {CONTEXT: src}\n"), "script", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	task, err := cfg.FindTask("@builtin/oci-build")
	if err != nil {
		t.Fatalf("find: %v", err)
	}

	for _, want := range []string{`"${CONTEXT:?`, `--local "context=$ctx"`, `dockerfile=${DOCKERFILE:+$root/$DOCKERFILE}`} {
		if !strings.Contains(task.Run, want) {
			t.Errorf("oci-build's run: lacks %s", want)
		}
	}

	if task.Params["CONTEXT"] != nil {
		t.Errorf("oci-build's CONTEXT defaults to %v, want none", task.Params["CONTEXT"])
	}
}

// A Dockerfile's RUN runs in the step's own container, where BuildKit's runs in a sandbox: it can read the step's environment, so env: and secrets: are refused, from a step and from a tasks: entry.
func TestBuiltinKanikoBuildRefusesEnvAndSecrets(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ entry, step, want string }{
		"env: on the step":         {step: "    env: [TOKEN]\n", want: "env: a Dockerfile's RUN can read"},
		"secrets: on the step":     {step: "    secrets: {TOKEN: ((op:token))}\n", want: "secrets: a Dockerfile's RUN can read"},
		"env: on an entry":         {entry: "  env: [TOKEN]\n", want: "env: a Dockerfile's RUN can read"},
		"secrets: on an entry":     {entry: "  secrets: {TOKEN: ((op:token))}\n", want: "secrets: a Dockerfile's RUN can read"},
		"an entry's, emptied here": {entry: "  env: [TOKEN]\n", step: "    env: []\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pipeline := "jobs:\n- name: j\n  plan:\n  - task: \"@builtin/kaniko-build\"\n    params: {CONTEXT: src}\n" + tc.step
			if tc.entry != "" {
				pipeline = "tasks:\n- name: \"@builtin/kaniko-build\"\n" + tc.entry + pipeline
			}

			_, err := Parse([]byte(pipeline), "env", nil)

			switch {
			case tc.want == "" && err != nil:
				t.Errorf("parse: %v, want it accepted", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("parse: err = %v, want %q", err, tc.want)
			}
		})
	}
}

// The builders' caches expire after a month unused; a tasks: entry or a step redeclaring caches: replaces the default, and one with no ttl turns it off.
func TestBuiltinBuildCachesExpireUnlessRedeclared(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, entry, step, want string }{
		{"kaniko default", "", "", "kaniko 720h0m0s"},
		{"oci default", "", "", "buildkit 720h0m0s"},
		{"a tasks: entry's ttl", "caches: [{path: kaniko, ttl: 48h}]", "", "kaniko 48h0m0s"},
		{"a step's ttl", "", "caches: [{path: kaniko, ttl: 24h}]", "kaniko 24h0m0s"},
		{"a step turns it off", "", "caches: [{path: kaniko}]", "kaniko 0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			task := "@builtin/kaniko-build"
			if strings.HasPrefix(tc.want, "buildkit") {
				task = "@builtin/oci-build"
			}

			cfg, err := Parse([]byte(fmt.Sprintf(`
tasks:
- name: %[1]q
  %[2]s
jobs:
- name: j
  plan:
  - task: %[1]q
    params: {CONTEXT: src}
    %[3]s
`, task, tc.entry, tc.step)), "ttl", nil)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}

			rt, err := cfg.ResolveTask(cfg.Jobs[0].Plan[0])
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}

			if len(rt.Caches) != 1 {
				t.Fatalf("caches = %v, want one", rt.Caches)
			}

			if got := rt.Caches[0].Path + " " + rt.Caches[0].Expiry().String(); got != tc.want {
				t.Errorf("cache = %s, want %s", got, tc.want)
			}
		})
	}
}
