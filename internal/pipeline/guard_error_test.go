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

type guardSpaceFails struct{ workspace.Provider }

func (p guardSpaceFails) NewBuild(ctx context.Context, label string) (workspace.BuildWorkspace, error) {
	bw, err := p.Provider.NewBuild(ctx, label)
	if err != nil {
		return nil, err //nolint:wrapcheck // test double
	}

	return guardSpaceFailsBuild{bw}, nil
}

type guardSpaceFailsBuild struct{ workspace.BuildWorkspace }

func (guardSpaceFailsBuild) GuardSpace(context.Context, string, []string, map[string]string, bool) (workspace.StepSpace, error) {
	return nil, errGuardSpace
}

// TestAGuardThatCouldNotRunSaysWhyInTheLog: a when: that errors fails its step, and `steps test` passing an outcome: failed assertion printed only status=errored — the release gate lost a flake's cause that way (#371). Both a plan step's guard and a hook's must name it.
func TestAGuardThatCouldNotRunSaysWhyInTheLog(t *testing.T) {
	// Not t.Parallel(): mutates slog's default logger.
	var logged bytes.Buffer

	prev := slog.Default()
	slog.SetDefault(slog.New(events.LogHandler(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo}))))
	t.Cleanup(func() { slog.SetDefault(prev) })

	runErr := runWithGuardSpaceFailing(t, `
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

// runWithGuardSpaceFailing runs the build job of source with every guard's space refused.
func runWithGuardSpaceFailing(t *testing.T, source string) error {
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

	provider, err := workspace.NewProvider(nil, false)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	defer func() { _ = provider.Close() }()

	job, err := cfg.FindJob("build")
	if err != nil {
		t.Fatal(err)
	}

	return RunJob(context.Background(), cfg, job, st, Run{Provider: guardSpaceFails{provider}})
}
