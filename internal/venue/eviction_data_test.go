package venue

// Under ExitAsData a signalled exit is data, so it reaches no error to classify: the reclaim has to be asked about the result.

import (
	"context"
	"errors"
	"testing"

	"github.com/jtarchie/steps/internal/shell"
)

func reclaimedSession() *plusSession {
	reason := "spot interruption"
	s := &plusSession{}
	s.drain.Store(&reason)

	return s
}

// An assert:ed or fix:ed task, a guard and an agent's run_shell all run under ExitAsData; reading their reclaimed command as the step's 137 fired on_failure and spent attempts on a machine the cloud took.
func TestASignalledExitAsDataOnAReclaimedWorkerIsAnEviction(t *testing.T) {
	t.Parallel()

	for _, code := range []int{shell.SignalledExitCode, 137, 143} {
		err := reclaimedSession().evictionOfData(context.Background(), shell.Command{Script: "make", ExitAsData: true}, shell.Result{Code: code})
		if !errors.Is(err, ErrEvicted) {
			t.Errorf("exit %d as data on a reclaimed worker = %v, want ErrEvicted", code, err)
		}
	}
}

// The other side of the line: data stays data unless the machine both ended the command and said it was going.
func TestExitAsDataStandsUnlessTheMachineEndedIt(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		s    *plusSession
		cmd  shell.Command
		code int
	}{
		"the command's own verdict on a reclaimed worker": {reclaimedSession(), shell.Command{Script: "make", ExitAsData: true}, 1},
		"a signalled exit on a healthy worker":            {&plusSession{}, shell.Command{Script: "make", ExitAsData: true}, 137},
		"a success on a reclaimed worker":                 {reclaimedSession(), shell.Command{Script: "make", ExitAsData: true}, 0},
		"not as data: the error path classifies it":       {reclaimedSession(), shell.Command{Script: "make"}, 137},
	}

	for name, c := range cases {
		err := c.s.evictionOfData(context.Background(), c.cmd, shell.Result{Code: c.code})
		if err != nil {
			t.Errorf("%s: err = %v, want the exit left as data", name, err)
		}
	}
}

// The seam: a container killed under ExitAsData on a worker that heard its reclaim comes out of the runner as an eviction, not a 137 the pipeline would judge.
func TestAContainerKilledUnderExitAsDataOnAReclaimedWorkerIsEvicted(t *testing.T) {
	t.Parallel()

	runner := newLocalRunner(t, localWorker(t, t.TempDir()))

	plus, ok := runner.(plusRunner)
	if !ok {
		t.Fatalf("runner is %T, want a docker+ runner", runner)
	}

	reason := "spot interruption"
	plus.s.drain.Store(&reason)

	_, _, code, err := shell.RunCaptureFull(t.Context(), runner, "kill -KILL $$")
	if !errors.Is(err, ErrEvicted) {
		t.Fatalf("RunCaptureFull = exit %d, %v; want ErrEvicted", code, err)
	}
}
