package agent

// Which of an agent's commands may wait for an unreachable worker (steps#369).

import (
	"context"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/jtarchie/steps/internal/agent/llmclient"
	"github.com/jtarchie/steps/internal/agent/tree"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
)

// waitRecorder records, per command and per Sync, whether the venue was told it may wait for the worker.
type waitRecorder struct {
	countingRunner

	mu    sync.Mutex
	execs []bool
	syncs []bool
}

func (w *waitRecorder) Exec(ctx context.Context, cmd shell.Command) (shell.Result, error) {
	_, marked := shell.WorkerWait(ctx)

	w.mu.Lock()
	w.execs = append(w.execs, marked)
	w.mu.Unlock()

	return w.countingRunner.Exec(ctx, cmd)
}

func (w *waitRecorder) Sync(ctx context.Context) error {
	_, marked := shell.WorkerWait(ctx)

	w.mu.Lock()
	w.syncs = append(w.syncs, marked)
	w.mu.Unlock()

	return nil
}

// The probe before the conversation, and the fetch after an answer, wait; the fetch after a failure does not, since the worker's loss may be why it failed.
func TestAnAgentWaitsForItsWorkerOnlyBeforeAndAfterItsConversation(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "test-key")

	for name, up := range map[string]bool{"answered": true, "failed": false} {
		endpoint, live := togglableProbeEndpoint(t)
		live.Store(up)

		cfg := pinConfigWithFallbacks(t, "placed", endpoint)

		ri, err := cfg.ResolveAgentInvocation(config.Step{Agent: "placed"})
		if err != nil {
			t.Fatalf("ResolveAgentInvocation: %v", err)
		}

		ri.Image = "alpine:3"
		runner := &waitRecorder{}

		_, _, err = runPreparedWithFailover(t.Context(), preparedAgentStep{
			resolvedAgent: resolvedAgent{ri: ri, agent: &cfg.Agents[0], fallbackIndex: -1},
			llm:           llmclient.New(ri, "test-key"),
			runner:        runner,
			lost:          &tree.Lost{},
			dir:           t.TempDir(),
			space:         testStepSpace(t),
			conv:          agentConversation{system: "system", messages: []string{"prompt"}, maxTurns: testMaxTurns, env: toolEnv{runner: runner}},
		})
		if (err == nil) != up {
			t.Fatalf("%s: err = %v", name, err)
		}

		if len(runner.execs) == 0 || !runner.execs[0] {
			t.Errorf("%s: the probe ran with marks %v, want the first command allowed to wait for the worker", name, runner.execs)
		}

		if len(runner.syncs) == 0 || runner.syncs[len(runner.syncs)-1] != up {
			t.Errorf("%s: the closing fetch was marked %v, want %v", name, runner.syncs, up)
		}
	}
}

// Every tool call, hosted or bridged, goes through executeAgentTool, so marking there is what lets a call between turns wait for a dropped worker, and only briefly.
func TestAToolCallMayWaitBrieflyForItsWorker(t *testing.T) {
	t.Parallel()

	var (
		budget time.Duration
		marked bool
	)

	registry := map[string]toolImpl{"probe": func(ctx context.Context, _ map[string]any, _ toolEnv) map[string]any {
		budget, marked = shell.WorkerWait(ctx)

		return map[string]any{}
	}}

	executeAgentTool(t.Context(), &genai.FunctionCall{Name: "probe"}, toolEnv{}, registry)

	if !marked || budget != toolCallWorkerWait || budget > 5*time.Minute {
		t.Errorf("tool call ctx marked %v with %s, want a wait of %s", marked, budget, toolCallWorkerWait)
	}
}
