package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/workspace"
)

// guardTestBuild returns a real build workspace plus the artifact-store
// directory of a "facts" artifact, so a guard command exercised against a
// step declaring `inputs: [facts]` sees actual files.
func guardTestBuild(t *testing.T) (workspace.BuildWorkspace, string) {
	t.Helper()

	provider, err := workspace.NewProvider(t.Context(), nil, false)
	if err != nil {
		t.Fatal(err)
	}

	bw, err := provider.NewBuild(context.Background(), "guard-test")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { workspace.CloseBuild(bw, "guard-test") })

	dir, err := bw.ResourceDir(context.Background(), "facts")
	if err != nil {
		t.Fatal(err)
	}

	return bw, dir
}

func TestEvaluateStepGuard(t *testing.T) {
	t.Parallel()

	bw, dir := guardTestBuild(t)

	err := os.WriteFile(filepath.Join(dir, "risk.txt"), []byte("high\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{}

	cases := []struct {
		name string
		when *config.WhenSpec
		want bool
	}{
		{name: "no guard always runs", when: nil, want: true},
		{name: "exit 0 runs the step", when: &config.WhenSpec{Run: "true"}, want: true},
		{name: "exit 1 skips the step", when: &config.WhenSpec{Run: "false"}, want: false},
		{name: "arbitrary nonzero exit skips", when: &config.WhenSpec{Run: "exit 7"}, want: false},
		{name: "grep match runs", when: &config.WhenSpec{Run: "grep -q high facts/risk.txt"}, want: true},
		{name: "grep no-match skips (a legitimate false, not an error)", when: &config.WhenSpec{Run: "grep -q nope facts/risk.txt"}, want: false},
		{name: "missing file skips rather than erroring", when: &config.WhenSpec{Run: "test -f absent.txt"}, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// The guard's view is materialized from the step's declared
			// inputs — isolation is always on, so an undeclared artifact is
			// simply absent.
			step := config.Step{Task: "t", Run: "true", Inputs: config.Inputs("facts"), When: tc.when}

			got, _, err := evaluateStepGuard(context.Background(), cfg, step, bw)
			if err != nil {
				t.Fatalf("evaluateStepGuard: unexpected error %v", err)
			}

			if got != tc.want {
				t.Errorf("guard %q = %v, want %v", tc.when, got, tc.want)
			}
		})
	}
}

// TestEvaluateStepGuardReadsAnUnproducedInputAsAbsent covers the input an
// earlier guarded step never wrote: the guard must get to run and answer
// false, rather than failing on the missing directory before it runs. The
// step's own staging is unchanged — only the guard's view tolerates this.
func TestEvaluateStepGuardReadsAnUnproducedInputAsAbsent(t *testing.T) {
	t.Parallel()

	bw, _ := guardTestBuild(t)

	// "answer" is never produced in this build; "facts" is.
	step := config.Step{
		Task: "t", Run: "true",
		Inputs: config.Inputs("facts", "answer"),
		When:   &config.WhenSpec{Run: "test -s answer/reply.md"},
	}

	got, _, err := evaluateStepGuard(context.Background(), &config.Config{}, step, bw)
	if err != nil {
		t.Fatalf("an input the build never produced is a false guard, not an error: %v", err)
	}

	if got {
		t.Error("guard should be false when the input it tests was never produced")
	}
}

// TestEvaluateStepGuardSeesTheViewTheStepGets covers the other half of the
// leniency: an input that IS produced must reach the guard, whatever spelling
// the step used to declare it. Reading the step's own inputs: list is not that
// view — a task can inherit its inputs from the tasks: entry it references,
// and input_mapping renames a declared input onto the plan artifact it draws
// from. Both used to leave the guard staring at an empty directory and
// answering a permanent, silent false.
func TestEvaluateStepGuardSeesTheViewTheStepGets(t *testing.T) {
	t.Parallel()

	bw, dir := guardTestBuild(t)

	err := os.WriteFile(filepath.Join(dir, "risk.txt"), []byte("high\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Tasks: []config.Task{
		{Name: "audit", Run: "true", Inputs: config.Inputs("facts")},
	}}

	cases := []struct {
		name string
		step config.Step
	}{
		{
			name: "inputs inherited from the tasks: entry",
			step: config.Step{Task: "audit", When: &config.WhenSpec{Run: "grep -q high facts/risk.txt"}},
		},
		{
			name: "input_mapping names the artifact the store holds",
			step: config.Step{
				Task: "t", Run: "true",
				Inputs:       config.Inputs("evidence"),
				InputMapping: map[string]string{"evidence": "facts"},
				When:         &config.WhenSpec{Run: "grep -q high evidence/risk.txt"},
			},
		},
		{
			name: "a load_var: reads its declared inputs",
			step: config.Step{
				LoadVar: "risk", VarFile: "facts/risk.txt",
				Inputs: config.Inputs("facts"),
				When:   &config.WhenSpec{Run: "test -s facts/risk.txt"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, _, err := evaluateStepGuard(context.Background(), cfg, tc.step, bw)
			if err != nil {
				t.Fatalf("evaluateStepGuard: %v", err)
			}

			if !got {
				t.Error("guard read its input as absent, but the step's own space would have materialized it")
			}
		})
	}
}

// TestEvaluateStepGuardCommandNotFound proves the exit-code contract holds
// even for a command the shell cannot find: `sh -c` reports 127, which is a
// nonzero exit (a false guard), NOT a runner-level failure. Only the runner
// itself failing to start the command at all is an error — see
// TestResolveStepImage for the paths that can produce one.
func TestEvaluateStepGuardCommandNotFound(t *testing.T) {
	t.Parallel()

	bw, _ := guardTestBuild(t)

	step := config.Step{Task: "t", Run: "true", When: &config.WhenSpec{Run: "definitely-not-a-real-command-xyz"}}

	got, _, err := evaluateStepGuard(context.Background(), &config.Config{}, step, bw)
	if err != nil {
		t.Fatalf("a 127 exit is a false guard, not an error: %v", err)
	}

	if got {
		t.Error("guard should be false when the command exits nonzero")
	}
}

// TestEvaluateStepGuardUnresolvableStep proves a guard on a step whose own
// config cannot be resolved (an unknown tasks: reference) errors rather than
// silently skipping — an unresolvable step is a pipeline bug, not a "false".
func TestEvaluateStepGuardUnresolvableStep(t *testing.T) {
	t.Parallel()

	bw, _ := guardTestBuild(t)

	// task: with no run: resolves against cfg.Tasks, which is empty here.
	step := config.Step{Task: "missing", When: &config.WhenSpec{Run: "true"}}

	_, _, err := evaluateStepGuard(context.Background(), &config.Config{}, step, bw)
	if err == nil {
		t.Error("expected an error for an unresolvable task reference")
	}
}

func TestResolveStepImage(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Tasks: []config.Task{{Name: "built", Run: "true", Image: "golang:1.26"}},
		Agents: []config.Agent{
			{Name: "a", Source: config.AgentSource{Model: "lmstudio/qwen"}, Image: "python:3.12"},
		},
		ResourceTypes: []config.ResourceType{{Name: "rt", Image: "alpine/git"}},
		Resources:     []config.Resource{{Name: "r", Type: "rt"}},
	}

	cases := []struct {
		name string
		step config.Step
		want string
	}{
		{name: "inline task, no image", step: config.Step{Task: "t", Run: "true"}, want: ""},
		{name: "task inherits the tasks: entry image", step: config.Step{Task: "built"}, want: "golang:1.26"},
		{name: "step image overrides the task's", step: config.Step{Task: "built", Image: "alpine"}, want: "alpine"},
		{name: "agent image", step: config.Step{Agent: "a", Messages: []string{"x"}}, want: "python:3.12"},
		{name: "put takes its resource type's image", step: config.Step{Put: "r"}, want: "alpine/git"},
		{name: "renamed put takes its target's image", step: config.Step{Put: "publish", Resource: "r"}, want: "alpine/git"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spec, _, err := resolveStepRuntime(cfg, tc.step)
			if err != nil {
				t.Fatalf("resolveStepRuntime: %v", err)
			}

			if spec.Image != tc.want {
				t.Errorf("image = %q, want %q", spec.Image, tc.want)
			}
		})
	}
}

// The guard's spec carries every container setting of the step it guards (a put's from its resource type, like the put runner itself), and carries each in its own field (user and network are both strings).
func TestResolveStepRuntimeCarriesEveryIsolationField(t *testing.T) {
	t.Parallel()

	limits := &config.ContainerLimits{CPU: 512, Memory: 1 << 20, Pids: 300}
	cfg := &config.Config{
		Tasks: []config.Task{{Name: "built", Run: "true", Image: "img", User: "uid", Network: "net", ExtraHosts: config.ExtraHosts{"h.test:10.0.0.1"}, Privileged: true, Limits: limits, Sandbox: true}},
		Agents: []config.Agent{
			{Name: "a", Source: config.AgentSource{Model: "lmstudio/qwen"}, Image: "img", User: "uid", Network: "net", ExtraHosts: config.ExtraHosts{"h.test:10.0.0.1"}, Privileged: true, Limits: limits, Sandbox: true},
		},
		ResourceTypes: []config.ResourceType{{Name: "rt", Image: "img", User: "uid", Network: "net", ExtraHosts: config.ExtraHosts{"h.test:10.0.0.1"}, Privileged: true, Limits: limits, Sandbox: true}},
		Resources:     []config.Resource{{Name: "r", Type: "rt"}},
	}

	for name, step := range map[string]config.Step{
		"task":  {Task: "built"},
		"agent": {Agent: "a", Messages: []string{"x"}},
		"put":   {Put: "r"},
	} {
		spec, _, err := resolveStepRuntime(cfg, step)
		if err != nil {
			t.Fatalf("%s: resolveStepRuntime: %v", name, err)
		}

		// The step's own working directory (#247), not a step-less one.
		if want := map[string]string{"task": shell.BuildDir("built"), "agent": shell.BuildDir("a"), "put": shell.PutDir}[name]; spec.Workdir != want {
			t.Errorf("%s: Workdir = %q, want %q", name, spec.Workdir, want)
		}

		assertCarriesIsolation(t, name, spec, limits)
	}
}

func assertCarriesIsolation(t *testing.T, name string, spec shell.RunnerSpec, limits *config.ContainerLimits) {
	t.Helper()

	if spec.User != "uid" || spec.Network != "net" || !spec.Privileged || !spec.Sandbox || spec.CPUShares != limits.CPUShares() || spec.MemoryBytes != limits.MemoryBytes() || spec.PidsLimit != limits.PidsLimit() {
		t.Errorf("%s: spec = User %q Network %q Privileged %v Sandbox %v CPUShares %d MemoryBytes %d PidsLimit %d, want uid net true true %d %d %d",
			name, spec.User, spec.Network, spec.Privileged, spec.Sandbox, spec.CPUShares, spec.MemoryBytes, spec.PidsLimit, limits.CPUShares(), limits.MemoryBytes(), limits.PidsLimit())
	}

	if !slices.Equal(spec.ExtraHosts, []string{"h.test:10.0.0.1"}) {
		t.Errorf("%s: ExtraHosts = %q, want the entry's h.test:10.0.0.1", name, spec.ExtraHosts)
	}
}

// A guard under the default fence (config.fenceGuards) runs in the host sandbox: the same write a bare guard makes outside its directory is refused, and the refusal is what the skipped row quotes.
func TestEvaluateStepGuardDefaultFence(t *testing.T) {
	t.Parallel()

	err := shell.SandboxAvailable()
	if err != nil {
		t.Skipf("no OS sandbox here: %v", err)
	}

	bw, _ := guardTestBuild(t)
	outside := filepath.Join(t.TempDir(), "escaped")

	guard := func(fenced bool) (bool, string) {
		t.Helper()

		step := config.Step{
			Do:           []config.Step{{Task: "t", Run: "true"}},
			When:         &config.WhenSpec{Run: "touch " + outside},
			GuardSandbox: fenced,
		}

		got, said, err := evaluateStepGuard(context.Background(), &config.Config{}, step, bw)
		if err != nil {
			t.Fatalf("evaluateStepGuard: %v", err)
		}

		return got, said
	}

	if got, said := guard(true); got || !strings.Contains(said, "Operation not permitted") {
		t.Errorf("fenced guard wrote outside its directory: ran = %v, printed %q", got, said)
	}

	_, err = os.Stat(outside)
	if err == nil {
		t.Fatal("the fenced guard's write landed")
	}

	if got, _ := guard(false); !got {
		t.Error("the same guard unfenced could not write, so the fenced case proves nothing")
	}
}

func TestGuardSaid(t *testing.T) {
	t.Parallel()

	secrets := &redact.Secrets{}
	secrets.Add("hunter2-secret-value")

	long := strings.Repeat("x", guardPrintedMax+20)

	for _, tc := range []struct{ stderr, stdout, want string }{
		{"", "", ""},
		{"\n  \n", "out line\n", "out line"},
		{"touch: x: Operation not permitted\nmore\n", "ignored", "touch: x: Operation not permitted"},
		{"token hunter2-secret-value here", "", "token *** here"},
		{long, "", strings.Repeat("x", guardPrintedMax) + "…"},
	} {
		if got := guardSaid(secrets, tc.stderr, tc.stdout); got != tc.want {
			t.Errorf("guardSaid(%q, %q) = %q, want %q", tc.stderr, tc.stdout, got, tc.want)
		}
	}
}
