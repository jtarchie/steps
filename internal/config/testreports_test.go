package config

import (
	"testing"
)

func TestTestReportsLoadErrors(t *testing.T) {
	t.Parallel()

	refused := `must name files inside the working directory, with * and ? matching within one directory`

	for _, tc := range []struct{ name, step, want string }{
		{"absolute", `test_reports: [/tmp/*.xml]`, refused},
		{"climbs out", `test_reports: [reports/../../*.xml]`, refused},
		{"the directory itself", `test_reports: [./]`, refused},
		{"empty", `test_reports: [""]`, refused},
		{"a bracket class the shell would read differently", `test_reports: ["reports/[ab].xml"]`, refused},
		{"a backslash", `test_reports: ['reports\*.xml']`, refused},
		{"a control character", `test_reports: ["reports/\ta.xml"]`, refused},
		{"on a get", "get: repo\n    test_reports: [r.xml]", "test_reports is only valid on task steps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			step := "task: unit\n    run: \"true\"\n    " + tc.step
			if tc.name == "on a get" {
				step = tc.step
			}

			path := writeConfig(t, `
resources:
- name: repo
  type: git
  source: {uri: https://example.com/repo.git}
jobs:
- name: build
  plan:
  - `+step+`
`)

			wantLoadError(t, path, tc.want)
		})
	}
}

func TestTestReportsLoadOnATaskStep(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, `
jobs:
- name: build
  plan:
  - task: unit
    run: "true"
    test_reports: [reports/*.xml, "it's ?/junit.xml", ./a/../b.xml]
`)

	_, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
}
