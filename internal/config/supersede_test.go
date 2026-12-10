package config

import "testing"

func TestSupersedeOnlyWhereVersionEveryIs(t *testing.T) {
	t.Parallel()

	const resources = `
resource_types:
- name: dummy
  config:
    check: printf '[{"ref":"v1"}]'
    in: echo v1 > ./ref
resources:
- name: a
  type: dummy
  source: {}
- name: b
  type: dummy
  source: {}
`

	for _, tc := range []struct {
		name, plan, want string
	}{
		{"on a version every get", `
  - get: a
    version: every
    supersede: number
`, ""},
		{"in an in_parallel branch", `
  - in_parallel:
    - get: b
    - get: a
      version: every
      supersede: number
`, ""},
		{"without version every", `
  - get: a
    supersede: number
`, "supersede: is only valid on a get with version: every"},
		{"on a task", `
  - task: t
    run: echo
    supersede: number
`, "supersede: is only valid on a get with version: every"},
		{"inside a hook", `
  - get: a
    on_success:
      get: b
      supersede: number
`, "supersede: is only valid on a get with version: every"},
		{"on two gets", `
  - get: a
    version: every
    supersede: number
  - get: b
    version: every
    supersede: branch
`, "both declare supersede:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := writeConfig(t, resources+"jobs:\n- name: j\n  plan:"+tc.plan)

			if tc.want != "" {
				wantLoadError(t, path, tc.want)

				return
			}

			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}

			step, ok := cfg.Jobs[0].SupersedeGet()
			if !ok || step.Get != "a" || step.Supersede != "number" {
				t.Errorf("SupersedeGet = %+v, %v; want get a grouped by number", step, ok)
			}
		})
	}
}
