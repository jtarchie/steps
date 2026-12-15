package config

import (
	"os/exec"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// Kaniko's platform args are Go's names for the machine's architecture, which uname does not print: each one kaniko ships an executor for maps, and any other fails the build naming it rather than passing a TARGETARCH no Dockerfile expects.
func TestBuiltinKanikoBuildNamesTheMachinesArchitecture(t *testing.T) {
	t.Parallel()

	mapping := kanikoArchMapping(t)

	for machine, want := range map[string]string{"x86_64": "amd64", "aarch64": "arm64", "ppc64le": "ppc64le", "s390x": "s390x", "riscv64": ""} {
		t.Run(machine, func(t *testing.T) {
			t.Parallel()

			script := "uname() { echo " + machine + "; }\nset -eu\n" + mapping + "\necho \"$arch\""
			out, err := exec.CommandContext(t.Context(), "sh", "-c", script).CombinedOutput() //nolint:gosec // the shipped task's own text

			switch {
			case want == "" && (err == nil || !strings.Contains(string(out), machine)):
				t.Errorf("%s: err %v, output %q; want a failure naming it", machine, err, out)
			case want != "" && (err != nil || strings.TrimSpace(string(out)) != want):
				t.Errorf("%s: err %v, output %q; want %s", machine, err, out, want)
			}
		})
	}
}

// kanikoArchMapping is the case over uname -m in the shipped task's run:.
func kanikoArchMapping(t *testing.T) string {
	t.Helper()

	data, err := builtinFS.ReadFile("tasks/kaniko-build.yml")
	if err != nil {
		t.Fatal(err)
	}

	var task struct {
		Run string `yaml:"run"`
	}

	err = yaml.Unmarshal(data, &task)
	if err != nil {
		t.Fatal(err)
	}

	start := strings.Index(task.Run, "case $(uname -m) in")
	end := strings.Index(task.Run[max(start, 0):], "esac") + max(start, 0)

	if start < 0 || end < start {
		t.Fatalf("no case over uname -m in the task's run:\n%s", task.Run)
	}

	return task.Run[start : end+len("esac")]
}
