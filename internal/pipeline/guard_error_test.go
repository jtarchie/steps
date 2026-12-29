package pipeline

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store/sqlite"
	"github.com/jtarchie/steps/internal/workspace"
)

var errGuardSpace = errors.New("guard space on fire")

type guardSpaceFails struct {
	workspace.Provider

	err error
}

func (p guardSpaceFails) NewBuild(ctx context.Context, label string) (workspace.BuildWorkspace, error) {
	bw, err := p.Provider.NewBuild(ctx, label)
	if err != nil {
		return nil, err //nolint:wrapcheck // test double
	}

	return guardSpaceFailsBuild{bw, p.err}, nil
}

type guardSpaceFailsBuild struct {
	workspace.BuildWorkspace

	err error
}

func (b guardSpaceFailsBuild) GuardSpace(context.Context, string, []string, map[string]string, bool, bool) (workspace.StepSpace, map[string]workspace.RemoteArtifact, error) {
	return nil, nil, b.err
}

// TestAGuardThatCouldNotRunSaysWhyInTheLog: a when: that errors fails its step, and `steps test` passing an outcome: failed assertion printed only status=errored — the release gate lost a flake's cause that way (#371). Both a plan step's guard and a hook's must name it.
func TestAGuardThatCouldNotRunSaysWhyInTheLog(t *testing.T) {
	// Not t.Parallel(): mutates slog's default logger.
	var logged bytes.Buffer

	prev := slog.Default()
	slog.SetDefault(slog.New(events.LogHandler(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo}))))
	t.Cleanup(func() { slog.SetDefault(prev) })

	runErr := runWithGuardSpaceFailing(t, errGuardSpace, `
jobs:
  - name: build
    plan:
      - task: guarded
        when: "true"
        run: "true"
    on_error:
      task: alert
      when: "true"
      run: "true"
`)
	if !errors.Is(runErr, errGuardSpace) {
		t.Fatalf("RunJob = %v, want the guard's own error", runErr)
	}

	var plan, hook bool

	for line := range strings.Lines(logged.String()) {
		if !strings.Contains(line, "job.step.finished") || !strings.Contains(line, errGuardSpace.Error()) {
			continue
		}

		hook = hook || strings.Contains(line, "hook=on_error")
		plan = plan || (strings.Contains(line, "step=guarded") && !strings.Contains(line, "hook="))
	}

	if !plan || !hook {
		t.Errorf("the finished line named the guard's error for the plan step=%v, the hook=%v, want both; logged:\n%s", plan, hook, logged.String())
	}
}

// runWithGuardSpaceFailing runs the build job of source with every guard's space refused with guardErr.
func runWithGuardSpaceFailing(t *testing.T, guardErr error, source string) error {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.yml")

	err := os.WriteFile(path, []byte(source), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	st, err := sqlite.OpenStore(filepath.Join(dir, ".steps", "state.db"), "test")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	t.Cleanup(func() { _ = st.Close() })

	provider, err := workspace.NewProvider(t.Context(), &workspace.Settings{Root: t.TempDir()}, false)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	defer func() { _ = provider.Close() }()

	job, err := cfg.FindJob("build")
	if err != nil {
		t.Fatal(err)
	}

	return RunJob(context.Background(), cfg, job, st, Run{Provider: guardSpaceFails{provider, guardErr}})
}

// TestAFinishedLineMasksWhatItsErrorCarries: the error a finished line names is masked where it is made, not left to whichever handler prints it, since one that exports before the scrub would ship it raw — a captured value as the run masks it everywhere, and a URL's credentials as redact.Command masks them.
func TestAFinishedLineMasksWhatItsErrorCarries(t *testing.T) {
	// Not t.Parallel(): mutates slog's default logger. A plain handler, on purpose: events.LogHandler would scrub the captured value on its own.
	logged := captureSlog(t)

	runErr := runWithGuardSpaceFailing(t, errors.New("guard space on fire with hunter2tok via https://bot:pw0rd@example.com/repo"), `
jobs:
  - name: build
    plan:
      - task: mint
        outputs: [meta]
        run: printf hunter2tok > meta/token.txt
      - load_var: token
        inputs: [meta]
        file: meta/token.txt
      - task: guarded
        when: "true"
        run: "true"
`)
	if runErr == nil {
		t.Fatal("RunJob succeeded, want the guard's error")
	}

	var finished string

	for line := range strings.Lines(logged.String()) {
		if strings.Contains(line, "job.step.finished") && strings.Contains(line, "guard space on fire") {
			finished = line
		}
	}

	if finished == "" {
		t.Fatalf("no finished line named the guard's error; logged:\n%s", logged.String())
	}

	for _, secret := range []string{"hunter2tok", "pw0rd"} {
		if strings.Contains(finished, secret) {
			t.Errorf("the finished line carries %q unmasked: %s", secret, finished)
		}
	}
}

// TestAGuardSkipSaysWhatItPrinted: a skipped row already quotes the guard's first line, and the log has to as well, or a guard that said no by failing reads the same as one that answered false.
func TestAGuardSkipSaysWhatItPrinted(t *testing.T) {
	// Not t.Parallel(): mutates slog's default logger.
	logged := captureSlog(t)

	runFixturePipeline(t, `
jobs:
  - name: build
    plan:
      - task: guarded
        when: echo no release tag >&2; exit 1
        run: "true"
`, false)

	for line := range strings.Lines(logged.String()) {
		if strings.Contains(line, "job.skip") && strings.Contains(line, "reason=when") {
			if !strings.Contains(line, `said="no release tag"`) {
				t.Errorf("the guard's skip line does not quote what it printed: %s", line)
			}

			return
		}
	}

	t.Fatalf("no guard skip was logged:\n%s", logged.String())
}
