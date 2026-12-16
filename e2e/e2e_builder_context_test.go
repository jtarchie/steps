package e2e

import (
	"regexp"
	"testing"
)

// A CONTEXT the load cannot see, filled in at run time or reached through a symlink, is refused by the builder's own script against the path it resolves to, before the builder runs: BuildKit's fsutil follows a symlinked context root.
func TestEndToEndBuiltinBuildersRefuseAContextResolvingToTheirOwnTrees(t *testing.T) {
	t.Parallel()
	requireDockerE2E(t)

	for _, builder := range []string{"@builtin/oci-build", "@builtin/kaniko-build"} {
		for name, tc := range map[string]struct{ source, params, want string }{
			"a load_var holding .": {
				source: "mkdir -p src meta && printf . > meta/ctx",
				params: "CONTEXT: ((.:ctx))",
				want:   `: CONTEXT \. is /\S+, which holds the step's build cache or its image/ output; point CONTEXT at the source directory`,
			},
			"a symlink to the root": {
				source: "mkdir -p src meta && echo unused > meta/ctx && ln -s .. src/app",
				params: "CONTEXT: src/app",
				// A daemon the input reaches through a volume refuses the escaping symlink at the copy, before any builder exists; a local one bind-mounts it and the builder's script refuses.
				want: `: CONTEXT src/app is /\S+, which holds the step's build cache or its image/ output; point CONTEXT at the source directory|invalid symlink \W*/d/app\W+-> \W*\.\.`,
			},
			"a symlink out of the step": {
				source: "mkdir -p src meta && echo unused > meta/ctx && ln -s / src/app",
				params: "CONTEXT: src/app",
				want:   `: CONTEXT src/app is /, outside the step; point CONTEXT at the source directory`,
			},
		} {
			t.Run(builder+"/"+name, func(t *testing.T) {
				t.Parallel()
				dockerSlot(t)

				path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - task: source
    outputs: [src, meta]
    run: |
      `+tc.source+`
  - load_var: ctx
    inputs: [meta]
    file: meta/ctx
    format: trim
    reveal: true
  - task: "`+builder+`"
    inputs: [src]
    params:
      `+tc.params+`
`)

				var runErr error

				logs := captureStderr(t)
				out := captureStdout(t, func() { runErr = stepsRun(t, []string{"run", path, "--job", "build"}) })
				all := out + logs()

				if runErr == nil {
					t.Fatalf("run succeeded, want the builder refused; output:\n%s", all)
				}

				// The rendered line, not the script's text, which a failed step's error quotes.
				if !regexp.MustCompile(tc.want).MatchString(all) {
					t.Errorf("output lacks the refusal %q:\n%s", tc.want, all)
				}
			})
		}
	}
}
