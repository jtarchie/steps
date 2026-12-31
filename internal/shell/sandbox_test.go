package shell

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeSandbox struct {
	argv []string
	// wrap goes in front of the command, as a real sandbox's own argv does.
	wrap []string
	err  error
}

func (f fakeSandbox) command(_ sandboxPolicy, argv []string) ([]string, error) {
	if f.err != nil {
		return nil, f.err
	}

	if f.argv != nil {
		return f.argv, nil
	}

	return append(slices.Clone(f.wrap), argv...), nil
}

// A fence that will not apply exits nonzero on EVERY command, which the pipeline would read as the step saying no; the probe turns it into the infrastructure error it is, even for a caller that takes exits as data, and Close still removes the private TMPDIR.
func TestAFenceThatCannotApplyIsAnErrorNotAnExit(t *testing.T) {
	for _, tc := range []struct {
		name string
		box  fakeSandbox
		want string
	}{
		{"refused at apply", fakeSandbox{argv: []string{"sh", "-c", "echo sandbox_apply: Operation not permitted >&2; exit 71"}}, "sandbox_apply"},
		{"unsupported here", fakeSandbox{err: errors.New("not on this OS")}, "not on this OS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)

			fence, err := newHostFence(tc.box, "", true)
			if err != nil {
				t.Fatal(err)
			}

			runner := HostRunner{fence: fence}

			for range 2 {
				_, _, code, err := RunCaptureFull(context.Background(), runner, "true")
				if err == nil || IsExitError(err) || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("RunCaptureFull = exit %d, %v: want an infrastructure error carrying %q on every command", code, err, tc.want)
				}
			}

			err = runner.Close()
			if err != nil {
				t.Fatal(err)
			}

			left, _ := os.ReadDir(tmp)
			if len(left) != 0 {
				t.Errorf("an unusable fence left its private TMPDIR behind: %v", left)
			}
		})
	}
}

func TestDenyReadNamesASymlinkedCredentialDirByItsRealPathToo(t *testing.T) {
	home := t.TempDir()
	target := t.TempDir()

	err := os.Symlink(target, home+"/.ssh")
	if err != nil {
		t.Fatal(err)
	}

	paths := denyReadPaths(home)

	for _, want := range []string{home + "/.ssh", mustResolve(t, target)} {
		if !slices.Contains(paths, want) {
			t.Errorf("deny-read list %v is missing %s", paths, want)
		}
	}
}

// The private dir is made by the first agent step to need it, which can be after a fence was built: the rule has to name its real path while it is still missing.
func TestDenyReadNamesTheMissingPrivateDirByItsRealPath(t *testing.T) {
	target := mustResolve(t, t.TempDir())
	home := filepath.Join(t.TempDir(), "home")

	err := os.Symlink(target, home)
	if err != nil {
		t.Fatal(err)
	}

	paths := denyReadPaths(home)

	for _, want := range []string{filepath.Join(home, privateDir), filepath.Join(target, privateDir)} {
		if !slices.Contains(paths, want) {
			t.Errorf("deny-read list %v is missing %s", paths, want)
		}
	}
}

func mustResolve(t *testing.T, path string) string {
	t.Helper()

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}

	return resolved
}

// The agent CLIs keep a file login under HOME where there is no keychain, and steps hands them HOME to find it: a fenced run_shell must not read what the CLI beside it logs in with. Files, not the directories: ~/.claude also holds the settings and skills a fenced command may be there to read.
func TestDenyReadNamesTheAgentCLILoginFiles(t *testing.T) {
	t.Parallel()

	paths := denyReadPaths("/home/op")

	for _, want := range []string{"/home/op/.claude/.credentials.json", "/home/op/.claude.json", "/home/op/.codex/auth.json"} {
		if !slices.Contains(paths, want) {
			t.Errorf("denyReadPaths does not name %s", want)
		}
	}

	for _, want := range []string{"/home/op/.claude/projects", "/home/op/.pg_service.conf", "/home/op/.fly/config.yml", "/home/op/.config/doctl"} {
		if !slices.Contains(paths, want) {
			t.Errorf("denyReadPaths does not name %s", want)
		}
	}

	if slices.Contains(paths, "/home/op/.claude") {
		t.Error("denyReadPaths names all of ~/.claude: only its login file is a credential")
	}
}

// A credential moved by its tool's own variable is read from there, by the tool and by the daemon's clients.
func TestDenyReadFollowsACredentialItsVariableMoved(t *testing.T) {
	t.Setenv("KUBECONFIG", "/etc/k8s/one"+string(filepath.ListSeparator)+"/etc/k8s/two")
	t.Setenv("DOCKER_CONFIG", "/srv/docker")
	t.Setenv("CARGO_HOME", "/srv/cargo")
	t.Setenv("CLOUDSDK_CONFIG", "/home") // above home: denying it denies the machine
	t.Setenv("XDG_CONFIG_HOME", "/srv/xdg")

	paths := denyReadPaths("/home/op")

	for _, want := range []string{"/etc/k8s/one", "/etc/k8s/two", "/srv/docker", "/srv/cargo/credentials.toml", "/srv/xdg/gh"} {
		if !slices.Contains(paths, want) {
			t.Errorf("deny-read list is missing %s", want)
		}
	}

	for _, open := range []string{"/srv/cargo", "/home", "/srv/xdg"} {
		if slices.Contains(paths, open) {
			t.Errorf("deny-read list names %s, which holds more than credentials", open)
		}
	}
}

// Logins from before the database held them are cleartext files in the user's config directory.
func TestDenyReadNamesTheOldMCPLogins(t *testing.T) {
	t.Setenv("HOME", "/home/op")

	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}

	if want := filepath.Join(config, "steps", "mcp"); !slices.Contains(denyReadPaths("/home/op"), want) {
		t.Errorf("deny-read list is missing %s", want)
	}
}

func TestDenyReadNamesAFileTheProcessWasToldOf(t *testing.T) {
	t.Chdir(t.TempDir())

	abs, err := filepath.Abs("worker-key")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { hiddenFiles.Delete(abs) })

	err = HideFile("worker-key")
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(denyReadPaths("/home/op"), abs) {
		t.Errorf("deny-read list is missing %s", abs)
	}
}

// An upgrade leaves a whole copy of the database beside it.
func TestDenyReadNamesTheStateDatabasesBackups(t *testing.T) {
	root := mustResolve(t, t.TempDir())

	for _, name := range []string{"steps.db", "steps.db.v12.bak", "steps.db.v13.bak.tmp", "steps.db.bak", "other.db.v1.bak"} {
		err := os.WriteFile(filepath.Join(root, name), nil, 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	hideState(t, filepath.Join(root, "steps.db"))

	paths := denyReadPaths("/home/op")

	for name, denied := range map[string]bool{"steps.db.v12.bak": true, "steps.db.v13.bak.tmp": true, "steps.db.bak": false, "other.db.v1.bak": false} {
		if slices.Contains(paths, filepath.Join(root, name)) != denied {
			t.Errorf("%s denied = %v, want %v", name, !denied, denied)
		}
	}
}

func hideState(t *testing.T, path string) {
	t.Helper()

	err := HideState(path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { stateFile.Store(nil) })
}

// The database is an operator's --db: relative as often as not, and sometimes a link, where sqlite keeps the -wal and -shm beside the file the link points at.
func TestDenyReadNamesTheStateDatabaseAndItsSidecars(t *testing.T) {
	root := mustResolve(t, t.TempDir())
	target := filepath.Join(mustResolve(t, t.TempDir()), "real.db")

	err := os.WriteFile(target, nil, 0o600)
	if err == nil {
		err = os.Symlink(target, filepath.Join(root, "linked.db"))
	}

	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(root)

	for db, want := range map[string][]string{
		".steps/steps.db": {root + "/.steps/steps.db", root + "/.steps/steps.db-wal", root + "/.steps/steps.db-shm"},
		"linked.db":       {root + "/linked.db", target, target + "-wal", target + "-shm"},
	} {
		hideState(t, db)

		paths := denyReadPaths("/home/op")

		for _, path := range want {
			if !slices.Contains(paths, path) {
				t.Errorf("--db %s: deny-read list is missing %s", db, path)
			}
		}
	}

	stateFile.Store(nil)

	if paths := denyReadPaths("/home/op"); slices.ContainsFunc(paths, func(path string) bool { return strings.HasPrefix(path, root) }) {
		t.Errorf("a process holding no sqlite database denies %v", paths)
	}
}

// A linux fence re-executes os.Executable() as the helper; a binary that never said it handles SandboxHelper (a test binary) would rerun from the top and spawn more, so it is refused instead.
func TestTheFenceRefusesToReExecuteAnUnregisteredBinary(t *testing.T) {
	t.Parallel()

	_, err := helperArgv(false)
	if !errors.Is(err, errNoSandboxHelper) {
		t.Fatalf("helperArgv(unregistered) = %v; want errNoSandboxHelper, never a copy of this binary", err)
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	argv, err := helperArgv(true)
	if err != nil || !slices.Equal(argv, []string{self, SandboxHelper}) {
		t.Fatalf("helperArgv(registered) = %q, %v; want [%s %s]", argv, err, self, SandboxHelper)
	}
}

// breaksAfterProbe is a fence that applies once, for the probe, then exits 2 without starting anything, as the linux helper does when its grants or its exec fail on a later command (#376).
func breaksAfterProbe(t *testing.T) fakeSandbox {
	t.Helper()

	applied := filepath.Join(t.TempDir(), "applied")
	script := `if [ -e "$0" ]; then echo sandbox: apply Landlock: broke >&2; exit 2; fi; : > "$0"; exec "$@"`

	return fakeSandbox{wrap: []string{"sh", "-c", script, applied}}
}

// The fence failing after its probe exits with a code a command could choose, so the exit alone cannot say which: a guard read it as "no" and skipped green, a task as failed. Either way of asking, it is an infrastructure error.
func TestAFenceThatBreaksAfterItsProbeIsAnErrorNotAnExit(t *testing.T) {
	t.Parallel()

	for _, cmd := range []Command{
		{Script: "exit 0", Capture: true, ExitAsData: true},
		{Script: "exit 0", Capture: true},
		{Script: "exit 0"}, // a task's run:, streamed and never captured, still says why
	} {
		fence, err := newHostFence(breaksAfterProbe(t), "", true)
		if err != nil {
			t.Fatal(err)
		}

		runner := HostRunner{fence: fence}
		t.Cleanup(func() { _ = runner.Close() })

		err = fence.ready(context.Background())
		if err != nil {
			t.Fatalf("the probe should pass: %v", err)
		}

		res, err := runner.Exec(context.Background(), cmd)
		if err == nil || IsExitError(err) || res.Code != -1 || !strings.Contains(err.Error(), "apply Landlock: broke") {
			t.Errorf("Capture=%v ExitAsData=%v: Exec = exit %d, %v; want an infrastructure error carrying what the fence said", cmd.Capture, cmd.ExitAsData, res.Code, err)
		}
	}
}

// The command's own exit stays data, nonzero included, and the descriptor the fence reports on is closed before it runs: nothing it inherits is the parent's.
func TestAFencedCommandsExitIsDataAndItCannotReachTheStartSignal(t *testing.T) {
	t.Parallel()

	fence, err := newHostFence(fakeSandbox{}, "", true)
	if err != nil {
		t.Fatal(err)
	}

	runner := HostRunner{fence: fence}
	t.Cleanup(func() { _ = runner.Close() })

	res, err := runner.Exec(context.Background(), Command{Script: "if printf x >&3 2>/dev/null; then exit 9; fi; exit 3", ExitAsData: true})
	if err != nil || res.Code != 3 {
		t.Errorf("Exec = exit %d, %v; want the command's own exit 3 as data (9: it wrote to the start signal)", res.Code, err)
	}

	_, err = runner.Exec(context.Background(), Command{Script: "exit 3"})
	if !IsExitError(err) {
		t.Errorf("Exec = %v; want the command's exit, which IsExitError reads as the step saying no", err)
	}
}

// A fence killed before it started the command says it was killed, not that it "exited -1".
func TestAFenceKilledBeforeStartingTheCommandSaysSo(t *testing.T) {
	t.Parallel()

	fence, err := newHostFence(fakeSandbox{wrap: []string{"sh", "-c", "kill -9 $$"}}, "", true)
	if err != nil {
		t.Fatal(err)
	}

	runner := HostRunner{fence: fence}
	t.Cleanup(func() { _ = runner.Close() })

	fence.probed.Do(func() {}) // past the probe, which this fence would fail

	_, err = runner.Exec(context.Background(), Command{Script: "exit 0"})
	if err == nil || IsExitError(err) || !strings.Contains(err.Error(), "signal: killed") || strings.Contains(err.Error(), "-1") {
		t.Errorf("Exec = %v; want an infrastructure error naming the signal", err)
	}
}

// The byte is in the pipe once Wait returns, so the answer cannot depend on how long this goroutine took to ask: a deadline set before a stall on a loaded machine read a command that ran as a fence that never started it.
func TestTheStartSignalIsReadNoMatterHowLateItIsAsked(t *testing.T) {
	t.Parallel()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	_, err = w.WriteString(".")
	if err != nil {
		t.Fatal(err)
	}

	signal := &startSignal{r: r, w: w, beforeRead: func() { time.Sleep(1500 * time.Millisecond) }}
	if !signal.sent() {
		t.Error("a byte already in the pipe read as never sent after a stall")
	}
}

// No byte reads as not sent at once, even while something still holds the write end: the read never waits.
func TestNoStartSignalAnswersWithoutWaitingForTheWriter(t *testing.T) {
	t.Parallel()

	r, held, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = held.Close() })

	_, ours, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if (&startSignal{r: r, w: ours}).sent() {
		t.Error("an empty pipe read as sent")
	}

	if waited := time.Since(start); waited > 500*time.Millisecond {
		t.Errorf("an empty pipe took %v to answer; the read waited on a writer that never writes", waited)
	}
}
