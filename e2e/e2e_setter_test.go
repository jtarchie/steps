package e2e

// Who set a pipeline is learned at the request and read back by `steps pipeline`, with the daemon's set path, the store and a restart between them — so this starts at cli.Run.

import (
	"database/sql"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
)

func TestAPipelineSaysWhoSetItAndWhoRenamedIt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	state := filepath.Join(dir, "daemon.db")
	path := pipelinePath(t, dir)
	writePipelineFile(t, path, setterPipeline)

	users := []string{"--db", state, "--interval", "1h", "--local-user", "alex:" + hashed(t, "a"), "--local-user", "sam:" + hashed(t, "s")}
	served := startWeb(t, users...)
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)

	err := stepsRun(t, []string{"pipeline", "set", "-p", name, "-c", path, "-n", "--target", authTarget(served.addr, "alex", "a")})
	if err != nil {
		t.Fatalf("steps pipeline set as alex: %v", err)
	}

	listed := pipelineList(t, authTarget(served.addr, "sam", "s"))
	assertListed(t, listed, name, `local:alex, (just now|\d+ seconds? ago)`)

	err = stepsRun(t, []string{"pipeline", "rename", "-p", name, "--to", "renamed", "--target", authTarget(served.addr, "sam", "s")})
	if err != nil {
		t.Fatalf("steps pipeline rename as sam: %v", err)
	}

	served.stop(t)

	restarted := startWeb(t, users...)
	defer restarted.stopIfRunning(t)

	listed = pipelineList(t, authTarget(restarted.addr, "alex", "a"))
	assertListed(t, listed, "renamed", `local:alex, (just now|\d+ seconds? ago) \(renamed by local:sam, (just now|\d+ seconds? ago)\)`)
}

func TestAnOpenAccessSetterIsSaidToBeOpenAccess(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	writePipelineFile(t, path, setterPipeline)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	assertListed(t, pipelineList(t, served.target()), cli.PipelineName(path), `open access \(nobody signed in\), (just now|\d+ seconds? ago)`)
}

// A pipeline set before setters were recorded has a set time and no setter: that is unknown, never the empty actor.
func TestASetterNobodyRecordedIsUnknown(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	writePipelineFile(t, path, setterPipeline)

	served := startWebFor(t, path, "--interval", "1h")
	served.stop(t)

	conn, err := sql.Open("sqlite", served.state)
	if err != nil {
		t.Fatal(err)
	}

	_, err = conn.ExecContext(t.Context(), `UPDATE pipelines SET set_by = NULL`)
	_ = conn.Close()

	if err != nil {
		t.Fatalf("could not forget the setter: %v", err)
	}

	restarted := startWeb(t, "--db", served.state, "--interval", "1h")
	defer restarted.stopIfRunning(t)

	assertListed(t, pipelineList(t, restarted.target()), cli.PipelineName(path), `\sunknown, (just now|\d+ seconds? ago)`)
}

const setterPipeline = `
jobs:
- name: build
  plan:
  - task: say
    run: echo hi
`

func pipelineList(t *testing.T, target string) string {
	t.Helper()

	var err error

	out := captureStdout(t, func() { err = stepsRun(t, []string{"pipeline", "list", "--target", target}) })
	if err != nil {
		t.Fatalf("steps pipeline list: %v", err)
	}

	return out
}

func assertListed(t *testing.T, listed, name, setBy string) {
	t.Helper()

	for line := range strings.Lines(listed) {
		if strings.HasPrefix(line, name+" ") {
			if !regexp.MustCompile(setBy + `\s*$`).MatchString(line) {
				t.Errorf("%s is listed as\n%s\nwant it to end in %q", name, line, setBy)
			}

			return
		}
	}

	t.Errorf("steps pipeline list does not list %s:\n%s", name, listed)
}
