package e2e

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
)

// A viewer sees the daemon and cannot change it — not because a button is missing, but because the daemon refuses.
func TestAViewerCanReadButNotAct(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	writePipelineFile(t, path, "jobs:\n- name: manual\n  plan:\n  - task: say\n    run: echo hi\n")

	served := startWeb(t, "--db", filepath.Join(dir, "daemon.db"),
		"--local-user", "alex:"+hashed(t, "a"), "--local-user", "sam:"+hashed(t, "s"),
		"--role", `admin=UserID == "alex"`)
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)

	err := stepsRun(t, []string{"pipeline", "set", "-p", name, "-c", path, "-n", "--target", authTarget(served.addr, "sam", "s")})
	if err == nil {
		t.Fatal("a viewer set a pipeline")
	}

	err = stepsRun(t, []string{"pipeline", "set", "-p", name, "-c", path, "-n", "--target", authTarget(served.addr, "alex", "a")})
	if err != nil {
		t.Fatalf("the admin's set: %v", err)
	}

	code, page := authBody(t, served.addr, "sam", "s", "/p/"+name+"/jobs/manual")
	if code != http.StatusOK || strings.Contains(page, "Trigger") || !strings.Contains(page, "you can view·triggering, approving and aborting need the operator role") {
		t.Errorf("a viewer's job page = %d; want no Trigger and the reason why:\n%s", code, page)
	}

	if code := authPost(t, served.addr, "sam", "s", "/p/"+name+"/jobs/manual/trigger"); code != http.StatusForbidden {
		t.Errorf("a viewer's trigger = %d, want refused by the daemon", code)
	}

	if code, _ := authBody(t, served.addr, "sam", "s", "/activity"); code != http.StatusForbidden {
		t.Errorf("a viewer reading the activity log = %d, want refused", code)
	}

	if code := authPost(t, served.addr, "alex", "a", "/p/"+name+"/jobs/manual/trigger"); code != http.StatusSeeOther {
		t.Errorf("the admin's trigger = %d, want 303", code)
	}
}

// Rules are about who is allowed, so a set of them with no admin would leave a daemon nobody could change.
func TestRolesNeedAnAdmin(t *testing.T) {
	t.Parallel()

	err := stepsRun(t, []string{"web", "--listen", "127.0.0.1:1", "--local-user", "alex:" + hashed(t, "a"), "--role", "operator=true"})
	if err == nil || !strings.Contains(err.Error(), "admin rule") {
		t.Fatalf("steps web with no admin rule = %v, want refused", err)
	}
}

// A rule is an expression, and expressions hold commas (a list to test membership of, a call's arguments): the flag split on them, so the daemon refused `UserID in ["alex", "sam"]` as an unfinished list.
func TestARoleRuleMayHoldAComma(t *testing.T) {
	t.Parallel()

	served := startWeb(t, "--db", filepath.Join(t.TempDir(), "daemon.db"),
		"--local-user", "alex:"+hashed(t, "a"), "--local-user", "sam:"+hashed(t, "s"), "--local-user", "eve:"+hashed(t, "e"),
		"--role", `admin=UserID in ["alex", "sam"]`)
	defer served.stopIfRunning(t)

	if code, _ := authBody(t, served.addr, "sam", "s", "/activity"); code != http.StatusOK {
		t.Errorf("sam, the second name in the admin rule's list, reading the activity log = %d, want 200", code)
	}

	if code, _ := authBody(t, served.addr, "eve", "e", "/activity"); code != http.StatusForbidden {
		t.Errorf("eve, named by no rule, reading the activity log = %d, want refused", code)
	}
}
