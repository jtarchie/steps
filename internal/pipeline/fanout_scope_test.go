package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/merkle"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/store"
)

// TestBranchGetsKeepTheirOwnNodeWhenAHookFailsTheBlock: gets fetched side by side in an in_parallel: each record their own node, and a hook that fails the block re-records the BLOCK's node, never a get's. Run under -race this is also the check that sibling gets do not share the block's own-node scope.
func TestBranchGetsKeepTheirOwnNodeWhenAHookFailsTheBlock(t *testing.T) {
	t.Parallel()

	cfg, job, st, provider := fixtureFrom(t, `
resource_types:
- name: listing
  config:
    check: printf '[{"n":"v1"}]'
    in: echo {{ .version.n | shellquote }} > n.txt
resources:
- {name: a, type: listing, source: {id: a}}
- {name: b, type: listing, source: {id: b}}
- {name: c, type: listing, source: {id: c}}
- {name: d, type: listing, source: {id: d}}
jobs:
- name: build
  plan:
  - task: first
    inputs: []
    run: "true"
  - in_parallel:
    - get: a
    - get: b
    - get: c
    - get: d
    on_success:
      task: refuse
      inputs: []
      run: exit 1
`)

	defer func() { _ = st.Close() }()
	defer func() { _ = provider.Close() }()

	runID := NewRunID()

	err := RunJob(context.Background(), cfg, job, st, Run{ID: runID, Provider: provider})
	if err == nil {
		t.Fatal("RunJob succeeded; the block's on_success hook failed it")
	}

	nodes, err := st.ListNodes(context.Background(), "build", 100)
	if err != nil {
		t.Fatal(err)
	}

	gets, blocks := 0, 0

	for _, node := range nodes {
		switch node.Kind {
		case "get":
			gets++

			if node.Status != store.NodeSucceeded {
				t.Errorf("get %s recorded %s, want succeeded: the hook failed the block, not the get", node.Resource, node.Status)
			}
		case "in_parallel":
			blocks++

			if node.Status != store.NodeFailed {
				t.Errorf("block recorded %s, want failed by its hook", node.Status)
			}
		}
	}

	if gets != 4 || blocks != 1 {
		t.Errorf("recorded %d get node(s) and %d block node(s), want 4 and 1", gets, blocks)
	}
}

// nodeSink is a store that keeps nothing and takes no lock, so two goroutines writing a shared own-node scope race visibly under -race.
type nodeSink struct{ store.Store }

func (nodeSink) RecordNode(context.Context, store.NodeRecord, string, store.NodeStatus, map[string]any, error) error {
	return nil
}

// TestFanOutItemsDoNotWriteTheBlocksOwnNode: an item recording a success (a get branch does, from inside the block's scope) keeps it as its own, never as the block's — sibling items writing one shared scope race, and the block's hook would re-record whichever finished last.
func TestFanOutItemsDoNotWriteTheBlocksOwnNode(t *testing.T) {
	t.Parallel()

	ctx, block := withOwnNode(t.Context())
	r := stepRunner{st: nodeSink{}, jobName: "build"}

	fanOut(ctx, 4, 0,
		func(int) bool { return true },
		func(ctx context.Context, index int) {
			err := recordSucceeded(ctx, r, merkle.Node{Hash: "item" + strconv.Itoa(index)}, nil)
			if err != nil {
				t.Error(err)
			}
		},
		func(_ int, err error) { t.Error(err) },
	)

	if block.record.Hash != "" {
		t.Errorf("the block's own node is %q, an item's: an item must record into a scope of its own", block.record.Hash)
	}
}

// resultSink keeps the last result a node was recorded with.
type resultSink struct {
	store.Store

	result map[string]any
}

func (s *resultSink) RecordNode(_ context.Context, _ store.NodeRecord, _ string, _ store.NodeStatus, result map[string]any, _ error) error {
	s.result = result

	return nil
}

func (*resultSink) ForgetChain(context.Context, string, string) error { return nil }

// An agent step's result carries its response verbatim, and a model can echo a secret its prompt was rendered with: every node write masks the result as it masks the content.
func TestANodesResultIsMasked(t *testing.T) {
	t.Parallel()

	secrets := &redact.Secrets{}
	secrets.Add("hunter2")
	ctx := redact.WithSecrets(t.Context(), secrets)

	result := map[string]any{"response": "the token is hunter2", "turns": 1}

	for name, record := range map[string]func(stepRunner) error{
		"failed": func(r stepRunner) error {
			recordStepFailureWith(ctx, r, merkle.Node{Hash: "h"}, result, outcome.Fail(errors.New("red")))

			return nil
		},
		"succeeded": func(r stepRunner) error { return recordSucceeded(ctx, r, merkle.Node{Hash: "h"}, result) },
	} {
		sink := &resultSink{}

		err := record(stepRunner{st: sink, jobName: "build"})
		if err != nil {
			t.Fatal(err)
		}

		if got := fmt.Sprint(sink.result); strings.Contains(got, "hunter2") || !strings.Contains(got, "the token is") {
			t.Errorf("%s: recorded result %s, want the secret masked and the rest kept", name, got)
		}
	}

	if result["response"] != "the token is hunter2" {
		t.Error("masking changed the caller's map")
	}
}

// Only the block's own fail_fast cancellation is the block's doing: a job abort stays an abort, and a branch failing on its own keeps its error.
func TestCancelledByFailFastMarksOnlyTheBlocksOwnCancellation(t *testing.T) {
	t.Parallel()

	cancelled := fmt.Errorf("task: %w", context.Canceled)

	live := t.Context()
	failedFast, cancelFast := context.WithCancelCause(live)
	cancelFast(errFailFast)

	// The branch was cancelled by fail_fast first, and the job aborted afterwards.
	aborted, abort := context.WithCancel(t.Context())
	abortedBranch, cancelAborted := context.WithCancelCause(aborted)
	cancelAborted(errFailFast)
	abort()

	red := outcome.Fail(errors.New("exit 1"))

	for name, c := range map[string]struct {
		ctx, branchCtx context.Context //nolint:containedctx // a table of the contexts under test
		err            error
		marked         bool
	}{
		"cancelled by fail_fast":       {live, failedFast, cancelled, true},
		"failed on its own":            {live, failedFast, red, false},
		"the job was aborted":          {aborted, abortedBranch, cancelled, false},
		"cancelled for another reason": {live, aborted, cancelled, false},
	} {
		got := cancelledByFailFast(c.ctx, c.branchCtx, c.err)
		if errors.As(got, new(siblingCancelled)) != c.marked {
			t.Errorf("%s: cancelledByFailFast = %v, want marked %v", name, got, c.marked)
		}

		if c.marked && errors.Is(got, context.Canceled) {
			t.Errorf("%s: the mark unwraps to context.Canceled, which reads as an aborted run", name)
		}
	}
}
