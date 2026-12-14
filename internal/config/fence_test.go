package config

import (
	"slices"
	"strings"
	"testing"
)

// Every row of #263's table, as the place each would be named.
const fencePipeline = `
mcp_servers:
- name: notes
  command: notes-mcp

mcp_exports:
- name: bare
  access: "true"
  tools: [{name: hello, description: say hi, run: echo hi}]
- name: boxed
  access: "true"
  image: alpine:3
  tools: [{name: hello, description: say hi, run: echo hi}]
- name: root
  access: "true"
  image: alpine:3
  privileged: true
  tools: [{name: hello, description: say hi, run: echo hi}]
- name: helpers
  access: "true"
  tools:
  - {agent: reader, description: d}
  - {agent: boxed-reader, description: d}
  - {agent: rooted-reader, description: d}
  - {agent: fenced-reader, description: d}

resource_types:
- name: boxed
  image: alpine:3
  config: {check: "true", in: "true"}
- name: rooted
  image: alpine:3
  privileged: true
  config: {check: "true", in: "true"}
- name: fenced
  sandbox: true
  config: {check: "true", in: "true"}
- name: counters
  config:
    expr:
      check: '[{"n": "1"}]'
      in: '{"n.txt": version.n}'

resources:
- name: repo
  type: git
  source: {uri: https://example.com/acme/app.git}
- name: boxed-thing
  type: boxed
  source: {}
- name: rooted-thing
  type: rooted
  source: {}
- name: fenced-thing
  type: fenced
  source: {}
- name: tick
  type: counters
  source: {}

agents:
- name: reader
  source: {model: openai/gpt-4o-mini}
- name: boxed-reader
  source: {model: openai/gpt-4o-mini}
  image: alpine:3
- name: rooted-reader
  source: {model: openai/gpt-4o-mini}
  image: alpine:3
  privileged: true
- name: fenced-reader
  source: {model: openai/gpt-4o-mini}
  sandbox: true
- name: hooked
  source: {model: "@claude/sonnet"}
  image: alpine:3
  settings: project
- name: chat
  source: {model: openai/gpt-4o-mini}
  tools: [web_fetch]

jobs:
- name: build
  plan:
  - get: boxed-thing
  - get: fenced-thing
  - get: tick
  - task: loose
    run: make
  - task: boxed
    image: alpine:3
    run: make
  - task: rooted
    image: alpine:3
    privileged: true
    run: make
  - task: fenced
    sandbox: true
    run: make
  - agent: reader
  - agent: boxed-reader
  - agent: rooted-reader
  - agent: hooked
  - agent: chat
  - load_var: n
    file: tick/n.txt
  ensure:
    task: notify
    run: echo done
`

func TestUnfencedNamesEveryCommandNothingFences(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(fencePipeline), "fence", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	where := func(sandboxHere bool) []string {
		found := cfg.Unfenced(sandboxHere)
		names := make([]string, 0, len(found))

		for _, host := range found {
			names = append(names, host.Where)
		}

		return names
	}

	always := []string{
		`mcp_servers "notes"`, `mcp_exports "bare"`, `mcp_exports "root"`,
		`resource "repo"`, `resource "rooted-thing"`,
		`task "loose"`, `task "rooted"`, `task "notify"`,
		`agent "reader"`, `agent "rooted-reader"`, `agent "hooked"`,
		`mcp_exports "helpers" agent "reader"`, `mcp_exports "helpers" agent "rooted-reader"`,
	}
	never := []string{
		`mcp_exports "boxed"`, `resource "boxed-thing"`, `resource "tick"`, `task "boxed"`, `agent "boxed-reader"`, `agent "chat"`,
		`mcp_exports "helpers" agent "boxed-reader"`,
	}
	sandboxed := []string{`resource "fenced-thing"`, `task "fenced"`, `mcp_exports "helpers" agent "fenced-reader"`}

	for _, tc := range []struct {
		name        string
		sandboxHere bool
		want, not   []string
	}{
		{"darwin", true, always, append(slices.Clone(never), sandboxed...)},
		{"elsewhere", false, append(slices.Clone(always), sandboxed...), never},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := where(tc.sandboxHere)

			for _, want := range tc.want {
				if !slices.ContainsFunc(got, func(w string) bool { return strings.HasPrefix(w, want) }) {
					t.Errorf("%s is not listed as unfenced: %q", want, got)
				}
			}

			for _, not := range tc.not {
				if slices.ContainsFunc(got, func(w string) bool { return strings.HasPrefix(w, not) }) {
					t.Errorf("%s is listed as unfenced, and it is fenced or runs no command: %q", not, got)
				}
			}
		})
	}
}

// One entry per place: a sandboxed CLI agent with settings: project is one hole, not two lines.
func TestUnfencedNamesAPlaceOnce(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(`
agents:
- name: hooked
  source: {model: "@claude/sonnet"}
  sandbox: true
  settings: project

jobs:
- name: build
  plan:
  - agent: hooked
`), "fence", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	for _, sandboxHere := range []bool{true, false} {
		if got := cfg.Unfenced(sandboxHere); len(got) != 1 {
			t.Errorf("sandboxHere=%v: %d entries, want the one agent: %+v", sandboxHere, len(got), got)
		}
	}
}

// A when: guard runs where its step would, so one on a step with no command of its own, or on an agent whose tools touch nothing, is a host command nothing else names.
func TestUnfencedNamesAGuardNothingElseDoes(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(`
resource_types:
- name: counters
  config:
    expr:
      check: '[{"n": "1"}]'
      in: '{"n.txt": version.n}'

resources:
- name: tick
  type: counters
  source: {}

agents:
- name: chat
  source: {model: openai/gpt-4o-mini}
  tools: [web_fetch]
- name: boxed
  source: {model: openai/gpt-4o-mini}
  image: alpine:3

jobs:
- name: build
  plan:
  - get: tick
  - do:
    - load_var: n
      file: tick/n.txt
    when: "true"
  - agent: chat
    when: "true"
  - agent: boxed
    when: "true"
  - task: boxed
    image: alpine:3
    run: make
    when: "true"
`), "fence", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	// Where the OS sandbox exists, the default fence (fenceGuards) holds both guards with nowhere of their own: nothing is listed.
	if found := cfg.Unfenced(true); len(found) != 0 {
		t.Errorf("with a sandbox, want nothing listed, got %+v", found)
	}

	// Where it does not, the two run on the host and say why, without asking for a sandbox: nobody wrote.
	found := cfg.Unfenced(false)
	got := make([]string, 0, len(found))

	for _, host := range found {
		got = append(got, host.Where)

		if !strings.Contains(host.Why, "no OS sandbox to run it under") {
			t.Errorf("%s: Why = %q, want the default fence's reason", host.Where, host.Why)
		}
	}

	for _, want := range []string{`when: guard of job "build" step 1`, `when: guard of job "build" step 2`} {
		if !slices.ContainsFunc(got, func(w string) bool { return strings.HasPrefix(w, want) }) {
			t.Errorf("%s is not listed as unfenced: %q", want, got)
		}
	}

	if len(got) != 2 {
		t.Errorf("want only the two host guards listed, got %q", got)
	}
}

// A host sub-agent builds its own runner from its own entry, so a sandboxed parent step does not fence it: the step stays listed until the helper asks too.
func TestUnfencedFollowsAHostSubAgentOutOfTheParentsFence(t *testing.T) {
	t.Parallel()

	pipeline := func(helperSandbox string) string {
		return `
agents:
- name: writer
  source: {model: openai/gpt-4o-mini}
  tools: [run_shell, { agent: helper, description: d }]
- name: helper
  source: {model: openai/gpt-4o-mini}
  tools: [run_shell]
` + helperSandbox + `
jobs:
- name: build
  plan:
  - agent: writer
    sandbox: true
`
	}

	for _, tc := range []struct {
		name, helper string
		listed       bool
	}{
		{"helper unfenced", "", true},
		{"helper fenced", "  sandbox: true\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := Parse([]byte(pipeline(tc.helper)), "fence", nil)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}

			if got := len(cfg.Unfenced(true)) == 1; got != tc.listed {
				t.Errorf("writer listed = %v, want %v: %+v", got, tc.listed, cfg.Unfenced(true))
			}
		})
	}
}

// A stdio server is fenced by image: (#263); one that runs docker itself is listed, since steps cannot see into the container it starts, and says why.
func TestUnfencedFencesAStdioServerByItsImage(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(`
mcp_servers:
- {name: boxed, image: node:24-alpine, command: npx, args: [server]}
- {name: loose, command: npx, args: [server]}
- {name: by-hand, command: /usr/local/bin/docker, args: [run, -i, --rm, server]}
`), "fence", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	got := map[string]string{}
	for _, host := range cfg.Unfenced(true) {
		got[host.Name] = host.Why
	}

	if _, listed := got["boxed"]; listed || len(got) != 2 {
		t.Errorf("want loose and by-hand listed and boxed not: %q", got)
	}

	if !strings.Contains(got["by-hand"], "runs docker itself") || strings.Contains(got["loose"], "docker") {
		t.Errorf("the by-hand docker server is not told apart: %q", got)
	}
}

// A built-in type given only image: runs in it (#263), so its resources are fenced, checkout: git's clone included.
func TestUnfencedCountsABuiltinRunInAnImage(t *testing.T) {
	t.Parallel()

	pipeline := func(types string) string {
		return types + `
resources:
- name: repo
  type: git
  source: {uri: https://example.com/acme/app.git}
- name: pr
  type: github-prs
  source: {repo: acme/app, checkout: git}

jobs:
- name: build
  plan:
  - get: repo
  - get: pr
`
	}

	for _, tc := range []struct {
		name, types string
		want        int
	}{
		{"on the host", "", 2},
		{"in an image", "resource_types:\n- {name: git, image: alpine/git}\n- {name: github-prs, image: alpine/git}\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := Parse([]byte(pipeline(tc.types)), "fence", nil)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}

			if got := cfg.Unfenced(false); len(got) != tc.want {
				t.Errorf("%d unfenced, want %d: %+v", len(got), tc.want, got)
			}
		})
	}
}

// A sandboxed block's fence reaches the guards inside it, a put's included, which runs under its type and takes the block's fence when the type has none.
func TestUnfencedTrustsABlockSandboxOverTheGuardsInside(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(`
resource_types:
- name: sink
  config: {check: "true", out: "true"}

resources:
- name: drop
  type: sink
  source: {}

jobs:
- name: build
  plan:
  - do:
    - task: make
      outputs: [out]
      run: "true"
    - load_var: n
      file: out/n.txt
      inputs: [out]
      when: "true"
    - put: drop
      inputs: []
      when: "true"
    sandbox: true
`), "fence", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	for _, host := range cfg.Unfenced(true) {
		if strings.HasPrefix(host.Where, "when: guard") {
			t.Errorf("a guard inside a sandboxed block is listed: %+v", host)
		}
	}
}

// A container sharing the host's network, or another container's, is no more a fence than a privileged one, wherever an image: can be given.
func TestUnfencedNamesEveryContainerOnTheHostsNetwork(t *testing.T) {
	t.Parallel()

	for _, network := range []string{`"host"`, `"container:sidecar"`} {
		cfg, err := Parse([]byte(strings.ReplaceAll(fencePipeline, "privileged: true", "network: "+network)), "fence", nil)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}

		var got []string
		for _, host := range cfg.Unfenced(true) {
			got = append(got, host.Where+": "+host.Why)
		}

		for _, want := range []string{`mcp_exports "root"`, `resource "rooted-thing"`, `task "rooted"`, `agent "rooted-reader"`, `mcp_exports "helpers" agent "rooted-reader"`} {
			if !slices.ContainsFunc(got, func(w string) bool {
				return strings.HasPrefix(w, want) && strings.Contains(w, "network: "+strings.Trim(network, `"`))
			}) {
				t.Errorf("network: %s: %s is not listed for its network: %q", network, want, got)
			}
		}
	}
}

// A script runs in the daemon's process, so no image: fences it: the agent is listed wherever run_js is reachable, through its own grant, a sub-agent's or an export.
func TestUnfencedNamesAnAgentThatCanRunAScript(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(`
agents:
- name: scripter
  source: {model: openai/gpt-4o-mini}
  image: alpine:3
  tools: [read_file, run_js]
- name: lead
  source: {model: openai/gpt-4o-mini}
  image: alpine:3
  tools:
  - agent: scripter
    description: Scripts.
- name: plain
  source: {model: openai/gpt-4o-mini}
  image: alpine:3
  tools: [read_file, run_shell]

mcp_exports:
- name: helpers
  access: "true"
  tools:
  - agent: scripter
    description: Scripts.
  - agent: plain
    description: Reads.

jobs:
- name: build
  plan:
  - agent: scripter
  - agent: lead
  - agent: plain
`), "fence", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	unfenced := cfg.Unfenced(true)
	got := make([]string, 0, len(unfenced))

	for _, host := range unfenced {
		if !strings.Contains(host.Why, "run_js") {
			t.Errorf("%s is listed for %q, and only run_js is unfenced here", host.Where, host.Why)
		}

		got = append(got, host.Where)
	}

	want := []string{`agent "scripter" in job "build" step 0 (line 30)`, `agent "lead" in job "build" step 1 (line 31)`, `mcp_exports "helpers" agent "scripter"`}
	if !slices.Equal(got, want) {
		t.Errorf("unfenced = %q, want %q", got, want)
	}
}

// An agent runs for a pipeline in more roles than a step, a sub-agent and an export, and each of them builds the agent's whole grant: a fix: agent, an ensemble's judge, an ask_user responder, the judge of a rule. A script reachable only that way runs in the same process.
func TestUnfencedNamesAScriptReachedThroughEveryAgentRole(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(`
rules:
- name: sane
  judged_by: scripter

agents:
- name: scripter
  source: {model: openai/gpt-4o-mini}
  tools: [run_js]
- name: asker
  source: {model: openai/gpt-4o-mini}
  image: alpine:3
  tools:
  - builtin: ask_user
    answered_by: scripter
    default: go
- name: ruled
  source: {model: openai/gpt-4o-mini}
  image: alpine:3
  tools:
  - name: deploy
    description: Deploy.
    rules: [sane]
    run: echo deployed
- name: voter
  source: {model: openai/gpt-4o-mini}
  image: alpine:3
  tools: [read_file]

mcp_exports:
- name: helpers
  access: "true"
  image: alpine:3
  rules: [sane]
  tools:
  - name: status
    description: Status.
    run: echo fine

jobs:
- name: build
  plan:
  - task: compile
    image: alpine:3
    run: make
    fix:
      agent: scripter
  - agent: asker
  - agent: ruled
  - ensemble:
      verdicts: [approve, reject]
      decide: scripter
      agents:
      - {agent: voter, messages: ["Vote."]}
      - {agent: voter, messages: ["Vote again."]}
`), "fence", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	unfenced := cfg.Unfenced(true)
	got := make([]string, 0, len(unfenced))

	for _, host := range unfenced {
		if !strings.Contains(host.Why, "run_js") {
			t.Errorf("%s is listed for %q, and only run_js is unfenced here", host.Where, host.Why)
		}

		got = append(got, host.Where)
	}

	want := []string{
		`task "compile" in job "build" step 0 (line 43)`,
		`agent "asker" in job "build" step 1 (line 48)`,
		`agent "ruled" in job "build" step 2 (line 49)`,
		`ensemble judge "scripter" in job "build" step 3 (line 50)`,
		`mcp_exports "helpers"`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("unfenced = %q, want %q", got, want)
	}
}

// A judge, an ask_user responder and an ensemble's judge are agents with runners of their own: one with host tools and no image: runs on this machine whatever fences the thing that named it.
func TestUnfencedFollowsEveryAgentRoleToTheHost(t *testing.T) {
	t.Parallel()

	const head = `
rules:
- name: sane
  judged_by: shell

agents:
- name: shell
  source: {model: openai/gpt-4o-mini}
  tools: [run_shell]
SANDBOX
- name: voter
  source: {model: openai/gpt-4o-mini}
  image: alpine:3
  tools: [read_file]
`

	const judged = `
  tools:
  - {name: deploy, description: Deploy., rules: [sane], run: echo deployed}
`

	const asks = `
  tools:
  - {builtin: ask_user, answered_by: shell, default: go}
`

	lead := func(fence, tools string) string {
		return "- name: lead\n  source: {model: openai/gpt-4o-mini}\n  " + fence + tools
	}

	const leadStep = "\njobs:\n- name: build\n  plan: [{agent: lead}]\n"

	const fixStep = "\njobs:\n- name: build\n  plan:\n  - {task: compile, image: alpine:3, run: make, fix: {agent: lead}}\n"

	export := func(exportRules, toolRules string) string {
		return "\nmcp_exports:\n- name: helpers\n  access: \"true\"\n  image: alpine:3\n" + exportRules +
			"  tools:\n  - {name: status, description: Status., " + toolRules + "run: echo fine}\n" +
			"\njobs:\n- name: build\n  plan: [{task: compile, image: alpine:3, run: make}]\n"
	}

	for _, tc := range []struct{ name, body, where string }{
		{"a rule's judge under a container agent", lead("image: alpine:3", judged) + leadStep, `agent "lead" in job "build" step 0`},
		{"a rule's judge under a sandboxed agent", lead("sandbox: true", judged) + leadStep, `agent "lead" in job "build" step 0`},
		{"an ask_user responder under a container agent", lead("image: alpine:3", asks) + leadStep, `agent "lead" in job "build" step 0`},
		{"an ask_user responder under a sandboxed agent", lead("sandbox: true", asks) + leadStep, `agent "lead" in job "build" step 0`},
		{"a fix agent's judge", lead("", judged) + fixStep, `task "compile" in job "build" step 0`},
		{"a fix agent's responder", lead("", asks) + fixStep, `task "compile" in job "build" step 0`},
		{"an export's judge", export("  rules: [sane]\n", ""), `mcp_exports "helpers"`},
		{"an exported tool's judge", export("", "rules: [sane], "), `mcp_exports "helpers"`},
		{"an ensemble's judge", `
jobs:
- name: build
  plan:
  - ensemble:
      verdicts: [approve, reject]
      decide: shell
      agents:
      - {agent: voter, messages: ["Vote."]}
      - {agent: voter, messages: ["Vote again."]}
`, `ensemble judge "shell" in job "build" step 0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			parse := func(sandbox string) []HostCommand {
				cfg, err := Parse([]byte(strings.Replace(head, "SANDBOX\n", sandbox, 1)+tc.body), "fence", nil)
				if err != nil {
					t.Fatalf("parse: %v", err)
				}

				return cfg.Unfenced(true)
			}

			unfenced := parse("")
			if len(unfenced) != 1 || !strings.HasPrefix(unfenced[0].Where, tc.where) || !strings.Contains(unfenced[0].Why, "shell") {
				t.Fatalf("unfenced = %+v, want one entry at %s naming shell", unfenced, tc.where)
			}

			if fenced := parse("  sandbox: true\n"); len(fenced) != 0 {
				t.Errorf("shell asks for sandbox: true, which fences it, yet %+v is listed", fenced)
			}
		})
	}
}

// An ensemble's judge is a step of its own, so a privileged container it asks for is the host's privileges like any agent step's.
func TestUnfencedNamesAnEnsembleJudgeInAPrivilegedContainer(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(`
agents:
- name: judge
  source: {model: openai/gpt-4o-mini}
  image: alpine:3
  privileged: true
  tools: [run_shell]
- name: voter
  source: {model: openai/gpt-4o-mini}
  image: alpine:3
  tools: [read_file]

jobs:
- name: build
  plan:
  - ensemble:
      verdicts: [approve, reject]
      decide: judge
      agents:
      - {agent: voter, messages: ["Vote."]}
      - {agent: voter, messages: ["Vote again."]}
`), "fence", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	unfenced := cfg.Unfenced(true)
	if len(unfenced) != 1 || !strings.HasPrefix(unfenced[0].Where, `ensemble judge "judge"`) || unfenced[0].Why != privilegedWhy {
		t.Errorf("unfenced = %+v, want the privileged judge", unfenced)
	}
}

// The default guard fence: on for a guard with nowhere of its own (a put of a type with no image:, a block, load_var:, a try: around a put), off for a task's (which shares the task's fence), a placed step's, and anything under a block's sandbox: false, which lists them again.
func TestFenceGuardsDefault(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(`
resource_types:
- name: sink
  config: {check: "true", out: "true"}

resources:
- name: drop
  type: sink
  source: {}

jobs:
- name: build
  plan:
  - put: drop
    inputs: []
    when: "true"
  - try:
      put: drop
      inputs: []
      when: "true"
  - do:
    - task: make
      run: "true"
    when: "true"
  - task: guarded
    run: "true"
    when: "true"
  - try:
      put: drop
      inputs: []
      when: "true"
      tags: [gpu]
    when: "true"
  - do:
    - put: drop
      inputs: []
      when: "true"
    when: "true"
    sandbox: false
`), "fence", nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	plan := cfg.Jobs[0].Plan

	for _, tc := range []struct {
		name string
		step Step
		want bool
	}{
		{"put of a type with no image", plan[0], true},
		{"put inside try", *plan[1].Try, true},
		{"block", plan[2], true},
		{"task", plan[3], false},
		{"try around a placed put", plan[4], false},
		{"placed put", *plan[4].Try, false},
		{"block with sandbox: false", plan[5], false},
		{"put inside a block with sandbox: false", plan[5].Do[0], false},
	} {
		if tc.step.GuardSandbox != tc.want {
			t.Errorf("%s: GuardSandbox = %v, want %v", tc.name, tc.step.GuardSandbox, tc.want)
		}
	}

	var listed []string

	for _, host := range cfg.Unfenced(true) {
		if strings.HasPrefix(host.Where, "when: guard") {
			listed = append(listed, host.Where)
		}
	}

	// The defaulted guards are gone from the list; the opted-out block's are back. (The placed put's guard runs on its worker and is listed as it was before the default.)
	for _, step := range []string{"0", "1", "2", "3"} {
		prefix := `when: guard of job "build" step ` + step + " "
		if slices.ContainsFunc(listed, func(w string) bool { return strings.HasPrefix(w, prefix) }) {
			t.Errorf("step %s's guard is under the default fence and still listed: %q", step, listed)
		}
	}

	if n := len(slices.DeleteFunc(slices.Clone(listed), func(w string) bool { return !strings.HasPrefix(w, `when: guard of job "build" step 5`) })); n != 2 {
		t.Errorf("want the sandbox: false block's two guards listed, got %q", listed)
	}
}

// sandbox: false is a block's opt-out from the default guard fence, and nothing else's.
func TestSandboxFalseOnlyOnABlock(t *testing.T) {
	t.Parallel()

	_, err := Parse([]byte(`
jobs:
- name: build
  plan:
  - task: make
    run: "true"
    sandbox: false
`), "fence", nil)
	if err == nil || !strings.Contains(err.Error(), "false belongs on a block") {
		t.Errorf("sandbox: false on a task: err = %v, want the block-only refusal", err)
	}
}

// The two built-in builders sit on either side of the fence: oci-build's BuildKit needs privileged: true, kaniko-build builds without it, which is what lets a daemon under fence: enforce build an image at all.
func TestBuiltinBuildersAgainstTheFence(t *testing.T) {
	t.Parallel()

	for builder, fenced := range map[string]bool{"@builtin/oci-build": false, "@builtin/kaniko-build": true} {
		cfg, err := Parse([]byte("jobs:\n- name: j\n  plan:\n  - task: \""+builder+"\"\n    params: {CONTEXT: src}\n"), "fence", nil)
		if err != nil {
			t.Fatalf("%s: %v", builder, err)
		}

		if unfenced := cfg.Unfenced(false); (len(unfenced) == 0) != fenced {
			t.Errorf("%s: unfenced = %+v, want fenced %t", builder, unfenced, fenced)
		}
	}
}
