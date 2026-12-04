package e2e

import (
	"path/filepath"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
)

// The pipeline's own page says who set it and who renamed it, as `steps pipeline list` does.
func TestThePipelinePageSaysWhoSetIt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	writePipelineFile(t, path, setterPipeline)

	served := startWeb(t, "--db", filepath.Join(dir, "daemon.db"), "--interval", "1h", "--local-user", "alex:"+hashed(t, "a"), "--local-user", "sam:"+hashed(t, "s"))
	defer served.stopIfRunning(t)

	err := stepsRun(t, []string{"pipeline", "set", "-p", cli.PipelineName(path), "-c", path, "-n", "--target", authTarget(served.addr, "alex", "a")})
	if err != nil {
		t.Fatalf("steps pipeline set as alex: %v", err)
	}

	err = stepsRun(t, []string{"pipeline", "rename", "-p", cli.PipelineName(path), "--to", "renamed", "--target", authTarget(served.addr, "sam", "s")})
	if err != nil {
		t.Fatalf("steps pipeline rename as sam: %v", err)
	}

	waitForAuthedPage(t, served.addr, "alex", "a", "/p/renamed", "set by alex (local), ")
	waitForAuthedPage(t, served.addr, "alex", "a", "/p/renamed", "renamed by sam (local), ")
}

func TestThePipelinePageSaysAnOpenAccessSetterIsOne(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	writePipelineFile(t, path, setterPipeline)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	waitForAuthedPage(t, served.addr, "", "", "/p/"+cli.PipelineName(path), "set by open access (nobody signed in), ")
}
