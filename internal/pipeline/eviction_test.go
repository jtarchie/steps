package pipeline

// What a spot eviction costs the author: nothing.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/venue"
)

// reclaimedRunner is a placed step's machine taken away on every command, as a drained worker's would be.
type reclaimedRunner struct{ commands *atomic.Int32 }

// evicted wraps the signalled exit the drain killed the command with, as venue does: one that read as the step's own exit would fire on_failure.
func (r reclaimedRunner) evicted() error {
	r.commands.Add(1)

	return fmt.Errorf("%w (EC2 spot terminate): %w", venue.ErrEvicted, &shell.ExitError{Command: "echo never-finishes", Venue: "gpu", Code: 137})
}

func (r reclaimedRunner) Exec(context.Context, shell.Command) (shell.Result, error) {
	return shell.Result{}, r.evicted()
}
func (r reclaimedRunner) WithLabel(string) shell.Runner { return r }
func (reclaimedRunner) Close() error                    { return nil }

// reclaimPlacedSteps makes every placed step's machine a reclaimed one, leaving local steps (hooks) on the host; it counts the commands the reclaimed machines were sent.
func reclaimPlacedSteps(t *testing.T) *atomic.Int32 {
	t.Helper()

	var commands atomic.Int32

	previous := newRunner
	newRunner = func(worker venue.Worker, spec shell.RunnerSpec) (shell.Runner, error) {
		if worker.Here() {
			return previous(worker, spec)
		}

		return reclaimedRunner{&commands}, nil
	}

	t.Cleanup(func() { newRunner = previous })

	return &commands
}

// gpuWorker is static, so an eviction has nowhere to be re-placed and reaches the step as it is.
var gpuWorker = map[string]string{"gpu": "ssh://box"} //nolint:gochecknoglobals // a test fixture

func TestAnEvictionSpendsNoAttempts(t *testing.T) {
	for kind, yaml := range map[string]string{
		"task": `
jobs:
- name: build
  plan:
  - task: doomed
    tags: [gpu]
    attempts: 5
    run: echo never-finishes
`,
		"put": `
resource_types:
- name: probe
  config:
    check: printf '[]'
    out: printf '{"ref":"pushed"}'

resources:
- name: repo
  type: probe
  tags: [gpu]
  source: {}

jobs:
- name: build
  plan:
  - put: repo
    attempts: 5
`,
	} {
		t.Run(kind, func(t *testing.T) {
			commands := reclaimPlacedSteps(t)
			ctx, cfg, provider, st, _ := borrowedRunWith(t, yaml, gpuWorker)

			var err error

			_ = captureStdout(t, func() { err = RunJob(ctx, cfg, &cfg.Jobs[0], st, Run{Provider: provider}) })
			if !errors.Is(err, venue.ErrEvicted) {
				t.Fatalf("RunJob = %v, want the eviction", err)
			}

			if got := commands.Load(); got != 1 {
				t.Errorf("the reclaimed machine was sent %d commands, want 1 — the eviction was billed to the author's attempts:", got)
			}
		})
	}
}

// A reclaimed machine is infrastructure: on_error fires and on_failure, which is for a step that said no, does not.
func TestAnEvictionIsNotAFailure(t *testing.T) {
	reclaimPlacedSteps(t)

	dir := t.TempDir()
	ctx, cfg, provider, st, _ := borrowedRunWith(t, `
jobs:
- name: build
  plan:
  - do:
    - task: doomed
      tags: [gpu]
      run: echo never-finishes
    on_failure:
      task: note
      run: echo failed > `+filepath.Join(dir, "on-failure.txt")+`
    on_error:
      task: note
      run: echo errored > `+filepath.Join(dir, "on-error.txt")+`
`, gpuWorker)

	var err error

	_ = captureStdout(t, func() { err = RunJob(ctx, cfg, &cfg.Jobs[0], st, Run{Provider: provider}) })
	if err == nil {
		t.Fatal("a step on a reclaimed worker reported success")
	}

	_, statErr := os.Stat(filepath.Join(dir, "on-error.txt"))
	if statErr != nil {
		t.Errorf("on_error did not fire: %v", statErr)
	}

	_, statErr = os.Stat(filepath.Join(dir, "on-failure.txt"))
	if statErr == nil {
		t.Error("on_failure fired for a machine the cloud took away")
	}
}

// A run that ends on an eviction it could not re-place is the worker's doing, so the daemon's breaker does not count it (#358), as Concourse errors a build whose worker vanished.
func TestAnExhaustedEvictionIsWorkerCaused(t *testing.T) {
	reclaimPlacedSteps(t)

	ctx, cfg, provider, st, _ := borrowedRunWith(t, `
jobs:
- name: build
  plan:
  - task: doomed
    tags: [gpu]
    run: echo never-finishes
`, gpuWorker)

	var err error

	_ = captureStdout(t, func() { err = RunJob(ctx, cfg, &cfg.Jobs[0], st, Run{Provider: provider}) })
	if !WorkerCaused(err) {
		t.Fatalf("WorkerCaused(%v) = false: the breaker would count a run its worker ended", err)
	}
}

// unreachedEviction is the shape venue gives a machine its cloud called gone before the step reached it (#381): a real failed dial, read as an eviction.
func unreachedEviction(t *testing.T) error {
	t.Helper()

	// A key, so the dial gets as far as the refused port rather than being refused as a mapping with no credentials.
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	identity := filepath.Join(t.TempDir(), "id_ed25519")

	err = os.WriteFile(identity, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// An empty known_hosts of its own: without it the dial reads ~/.ssh/known_hosts, which a clean machine (the linux release gate) lacks, and fails as a misnamed worker before it ever reaches port 1.
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")

	err = os.WriteFile(knownHosts, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	worker, err := venue.ParseWorker(deadWorker + "&identity=" + url.QueryEscape(identity) + "&known_hosts=" + url.QueryEscape(knownHosts))
	if err != nil {
		t.Fatal(err)
	}

	runner, err := venue.NewRunner(worker, shell.RunnerSpec{Cwd: t.TempDir(), Image: "alpine:3", WorkerTag: "gpu"})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = runner.Close() })

	err = shell.Run(t.Context(), runner, "true")
	if !venue.Unanswered(err) {
		t.Fatalf("the dead worker's dial = %v, want a failure to reach it", err)
	}

	return fmt.Errorf("%w (EC2 reports the instance stopped): %w", venue.ErrEvicted, err)
}

// A static machine the cloud called gone at the dial has nowhere else to go, so attempts: waits it out as it waited out an unreachable one before #381 asked; one steps acquires is re-placed instead, and a drain mid-command never spends attempts.
func TestOnlyAnEvictionSomethingCanReplaceOrADrainEndsTheAttempts(t *testing.T) {
	t.Parallel()

	unreached := unreachedEviction(t)

	acquired := map[string]string{"gpu": "aws://stopped/i-0abc123def456789?idle=0"}

	for name, c := range map[string]struct {
		workers map[string]string
		err     error
		ends    bool
	}{
		"static, gone at the dial":    {gpuWorker, unreached, false},
		"static, drained mid-command": {gpuWorker, reclaimedRunner{new(atomic.Int32)}.evicted(), true},
		"acquired, gone at the dial":  {acquired, unreached, true},
	} {
		ctx, err := WithWorkers(t.Context(), c.workers)
		if err != nil {
			t.Fatal(err)
		}

		if got := endsAttempts(ctx, taggedStep(), c.err); got != c.ends {
			t.Errorf("%s: endsAttempts = %v, want %v", name, got, c.ends)
		}
	}
}

func TestAStaticMachineGoneAtTheDialSpendsItsAttempts(t *testing.T) {
	unreached := unreachedEviction(t)

	resource := `
resource_types:
- name: probe
  config:
    check: printf '[{"ref":"1"}]'
    in: 'true'
    out: printf '{"ref":"pushed"}'

resources:
- name: repo
  type: probe
  tags: [gpu]
  source: {}
`

	for kind, yaml := range map[string]string{
		"task": `
jobs:
- name: build
  plan:
  - task: doomed
    tags: [gpu]
    attempts: 3
    run: echo never-finishes
`,
		"put": resource + `
jobs:
- name: build
  plan:
  - put: repo
    attempts: 3
`,
		"get": strings.Replace(resource, "  tags: [gpu]\n", "", 1) + `
jobs:
- name: build
  plan:
  - get: repo
    tags: [gpu]
    version: {ref: "1"}
    attempts: 3
`,
	} {
		t.Run(kind, func(t *testing.T) {
			var commands atomic.Int32

			previous := newRunner
			newRunner = func(worker venue.Worker, spec shell.RunnerSpec) (shell.Runner, error) {
				if worker.Here() {
					return previous(worker, spec)
				}

				return failingRunner{&commands, unreached}, nil
			}

			t.Cleanup(func() { newRunner = previous })

			ctx, cfg, provider, st, _ := borrowedRunWith(t, yaml, gpuWorker)

			var err error

			_ = captureStdout(t, func() { err = RunJob(ctx, cfg, &cfg.Jobs[0], st, Run{Provider: provider}) })
			if err == nil {
				t.Fatal("RunJob succeeded on a machine that is gone")
			}

			if got := commands.Load(); got != 3 {
				t.Errorf("the gone machine was dialled %d times, want all 3 attempts: %v", got, err)
			}
		})
	}
}

// failingRunner fails every command with err, counting them.
type failingRunner struct {
	commands *atomic.Int32
	err      error
}

func (r failingRunner) Exec(context.Context, shell.Command) (shell.Result, error) {
	r.commands.Add(1)

	return shell.Result{}, r.err
}
func (r failingRunner) WithLabel(string) shell.Runner { return r }
func (failingRunner) Close() error                    { return nil }
