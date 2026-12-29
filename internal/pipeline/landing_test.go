package pipeline

import (
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/config"
)

// landingTask is a plan's task on tag, or on this machine for none; every worker but the ssh:// one needs an image:.
func landingTask(name, tag, rest string) string {
	placed := ""

	if tag != "" {
		placed = "    tags: [" + tag + "]\n"
		if tag != "bare" {
			placed += "    image: alpine:3\n"
		}
	}

	return "  - task: " + name + "\n" + placed + "    " + rest + "\n    run: \"true\"\n"
}

// TestLandingsNamesEachWayAWorkersFilesReachThisMachine: one line per copy a plan is certain to make, and none for a tree that stays where it was made.
func TestLandingsNamesEachWayAWorkersFilesReachThisMachine(t *testing.T) {
	t.Parallel()

	ctx, err := WithWorkers(t.Context(), map[string]string{
		"box": "docker+ssh://ci@one", "twin": "docker+ssh://ci@one", "other": "docker+ssh://ci@two", "bare": "ssh://ci@three", "here": "local:",
	})
	if err != nil {
		t.Fatal(err)
	}

	made := landingTask("make", "box", "outputs: [src]")

	for name, tc := range map[string]struct{ plan, want string }{
		"same worker":                          {made + landingTask("use", "box", "inputs: [src]"), ""},
		"same machine, two tags":               {made + landingTask("use", "twin", "inputs: [src]"), ""},
		"edited where it is":                   {made + landingTask("edit", "box", "inputs: [src]\n    outputs: [src]") + landingTask("use", "box", "inputs: [src]"), ""},
		"replaced here":                        {made + landingTask("again", "", "outputs: [src]") + landingTask("use", "", "inputs: [src]"), ""},
		"a local worker":                       {landingTask("make", "here", "outputs: [src]") + landingTask("use", "", "inputs: [src]"), ""},
		"read here":                            {made + landingTask("use", "", "inputs: [src]"), `reads "src" on this machine`},
		"read here, renamed":                   {made + landingTask("use", "", "inputs: [mine]\n    input_mapping: {mine: src}"), `reads "src" on this machine`},
		"read by a local worker":               {made + landingTask("use", "here", "inputs: [src]"), `reads "src" on this machine`},
		"another worker":                       {made + landingTask("use", "other", "inputs: [src]"), `reads "src" on worker "other"`},
		"an ssh worker's output":               {landingTask("make", "bare", "outputs: [src]"), "keeps nothing between steps"},
		"edits what is here":                   {landingTask("make", "", "outputs: [src]") + landingTask("edit", "box", "inputs: [src]\n    outputs: [src]") + landingTask("use", "box", "inputs: [src]"), ""},
		"a put that takes all":                 {made + "  - put: sink\n    inputs: all\n", `reads "src" on this machine`},
		"an untagged step's hook":              {made + "  - task: quiet\n    run: \"true\"\n    on_success:\n      task: use\n      inputs: [src]\n      run: \"true\"\n", `reads "src" on this machine`},
		"a cli agent with the repo's settings": {made + "  - agent: coder\n    tags: [box]\n    inputs: [src]\n", `reads "src" on this machine`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg, err := config.Parse([]byte(`
resource_types:
- name: shell
  config: {check: "echo []", out: "echo {}"}
resources:
- {name: sink, type: shell, source: {}}
agents:
- name: coder
  source: {model: "@claude/sonnet"}
  settings: project
  image: alpine:3
  tools: [run_shell]
jobs:
- name: build
  plan:
`+tc.plan), "app", config.Bundle(nil))
			if err != nil {
				t.Fatal(err)
			}

			lines := Landings(ctx, cfg)
			if tc.want == "" && len(lines) == 0 {
				return
			}

			if len(lines) != 1 || tc.want == "" || !strings.Contains(lines[0], tc.want) {
				t.Errorf("lists %q, want one line saying %q, or none for an empty one", lines, tc.want)
			}
		})
	}
}
