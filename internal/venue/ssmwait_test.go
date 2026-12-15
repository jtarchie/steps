package venue

// A machine its cloud took back while a step was first reaching it (#381): a fresh launch reclaimed before its SSM agent registers, and a joiner dialing a machine another scope holds.

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/venue/ssmdial"
)

// countedEC2 is describedEC2 counting its asks.
type countedEC2 struct {
	describedEC2

	asks *atomic.Int32
}

func (c countedEC2) DescribeInstances(ctx context.Context, in *ec2.DescribeInstancesInput, opts ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	c.asks.Add(1)

	return c.describedEC2.DescribeInstances(ctx, in, opts...)
}

// shrinkRegisterAsk polls SSM every 5ms and asks EC2 every fourth poll, leaving the register bound at its four minutes, so only a wait the ask ended can finish inside a test's time.
func shrinkRegisterAsk(t *testing.T) {
	t.Helper()

	previousPoll, previousAsk := registerPoll, registerAsk
	registerPoll, registerAsk = 5*time.Millisecond, 20*time.Millisecond

	t.Cleanup(func() { registerPoll, registerAsk = previousPoll, previousAsk })
}

// ssmRunner is a step's runner on warmInstance, its SSM answered by api and its EC2 by ec2, never a real one.
func ssmRunner(t *testing.T, api ssmdial.API, ec2 ec2API) shell.Runner {
	t.Helper()

	previous, previousEC2 := ssmAPIFor, ec2For
	ssmAPIFor = func(context.Context, Worker) (ssmdial.API, error) { return api, nil }
	ec2For = func(context.Context, Worker) (ec2API, error) { return ec2, nil }

	t.Cleanup(func() { ssmAPIFor, ec2For = previous, previousEC2 })

	return newLocalRunner(t, placedSpec{RunnerSpec: shell.RunnerSpec{Cwd: t.TempDir(), Image: "alpine:3", WorkerTag: "box"}, Worker: "aws://" + warmInstance + "?region=us-east-2"})
}

func TestAFreshLaunchReclaimedBeforeSSMRegistersIsEvicted(t *testing.T) {
	shrinkRegisterAsk(t)

	var asks atomic.Int32

	runner := ssmRunner(t, &fakeSSM{unmanaged: true}, countedEC2{describedEC2{state: ec2types.InstanceStateNameTerminated, reason: "Server.SpotInstanceTermination"}, &asks})

	// Well short of the four-minute bound: a wait that only ends there fails this as "the step ended".
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	err := shell.Run(ctx, runner, "true")
	if !errors.Is(err, ErrEvicted) || !strings.Contains(err.Error(), "Server.SpotInstanceTermination") || strings.Contains(err.Error(), "AmazonSSMManagedInstanceCore") {
		t.Errorf("err = %v, want an eviction naming EC2's reason", err)
	}

	// The wait's answer carries through, rather than the session asking again for what it was just told.
	if got := asks.Load(); got != 1 {
		t.Errorf("EC2 was asked %d times, want once", got)
	}
}

// The ask's cadence is its cost: one DescribeInstances per registerAsk of polling, and an ask that fails or says running keeps waiting.
func TestTheSSMWaitAsksEC2EveryFewPolls(t *testing.T) {
	for name, answer := range map[string]describedEC2{
		"running":   {state: ec2types.InstanceStateNameRunning},
		"throttled": {err: errors.New("RequestLimitExceeded")},
	} {
		t.Run(name, func(t *testing.T) {
			shrinkRegisterAsk(t)

			var asks atomic.Int32

			api := &fakeSSM{unmanagedBefore: 12}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			worker := describedAWSWorker(t, answer)
			ec2For = func(context.Context, Worker) (ec2API, error) { return countedEC2{answer, &asks}, nil }

			_, err := waitForManagedNode(ctx, api, worker)
			if err != nil {
				t.Fatalf("waitForManagedNode: %v", err)
			}

			// Twelve polls unanswered, an ask every fourth.
			if got := asks.Load(); got != 3 {
				t.Errorf("EC2 was asked %d times over 12 polls, want 3", got)
			}
		})
	}
}

// The bound running out between asks still reads EC2's word, and only its clear "gone" moves the step: SSM's own words otherwise.
func TestTheSSMWaitGivingUpOnAGoneInstanceIsEvicted(t *testing.T) {
	for name, c := range map[string]struct {
		ec2     describedEC2
		evicted bool
	}{
		"terminated": {describedEC2{state: ec2types.InstanceStateNameTerminated}, true},
		"running":    {describedEC2{state: ec2types.InstanceStateNameRunning}, false},
		"throttled":  {describedEC2{err: errors.New("RequestLimitExceeded")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			shrinkRegisterWait(t)

			previous := registerAsk
			registerAsk = time.Hour

			t.Cleanup(func() { registerAsk = previous })

			var asks atomic.Int32

			err := shell.Run(t.Context(), ssmRunner(t, &fakeSSM{unmanaged: true}, countedEC2{c.ec2, &asks}), "true")
			if err == nil || errors.Is(err, ErrEvicted) != c.evicted {
				t.Errorf("err = %v, want evicted %v", err, c.evicted)
			}

			if asks.Load() != 1 {
				t.Errorf("EC2 was asked %d times, want once: the wait's answer carries through", asks.Load())
			}
		})
	}
}

// A step its caller stopped is the job ending, never the machine: re-placing it would launch a machine for a job nobody wants.
func TestAStepThatEndedIsNeverEvicted(t *testing.T) {
	shrinkRegisterAsk(t)

	runner := ssmRunner(t, &fakeSSM{unmanaged: true}, describedEC2{state: ec2types.InstanceStateNameTerminated})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := shell.Run(ctx, runner, "true")
	if err == nil || errors.Is(err, ErrEvicted) {
		t.Errorf("err = %v, want the stopped step's own error", err)
	}
}

// A joiner: SSM still reads the machine Online (its agent's heartbeat lags a termination by minutes) and the holder's install is cached, so the forward is the first thing to fail, and only EC2's clear word makes that an eviction.
func TestAJoinerWhoseMachineIsGoneIsEvicted(t *testing.T) {
	for name, c := range map[string]struct {
		ec2     describedEC2
		evicted bool
	}{
		"terminated": {describedEC2{state: ec2types.InstanceStateNameTerminated}, true},
		"running":    {describedEC2{state: ec2types.InstanceStateNameRunning}, false},
		"throttled":  {describedEC2{err: errors.New("RequestLimitExceeded")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, hostKey, _ := generateKey(t)

			awsInstalled.Store(warmInstance, hostKey)
			t.Cleanup(func() { awsInstalled.Delete(warmInstance) })

			err := shell.Run(t.Context(), ssmRunner(t, &fakeSSM{}, c.ec2), "true")
			if err == nil || errors.Is(err, ErrEvicted) != c.evicted {
				t.Errorf("err = %v, want evicted %v", err, c.evicted)
			}
		})
	}
}

// A mapping at fault is the operator's to fix wherever the machine is, so it is never re-placed: a fresh machine from the same mapping would be refused the same way.
func TestAMappingAtFaultIsNeverEvicted(t *testing.T) {
	runner := ssmRunner(t, &fakeSSM{platform: ssmtypes.PlatformTypeWindows}, describedEC2{state: ec2types.InstanceStateNameTerminated})

	err := shell.Run(t.Context(), runner, "true")
	if !errors.Is(err, ErrWorker) || errors.Is(err, ErrEvicted) {
		t.Errorf("err = %v, want the mapping's refusal and no eviction", err)
	}
}

// A parked GCE machine preempted and then started again by steps is a new life: the preemption still in the operations log is the old one's, and reading it as gone re-placed the step onto the same instance until venueRetries ran out.
func TestAReclaimBeforeTheLastStartIsNotGone(t *testing.T) {
	now := time.Now()

	for name, c := range map[string]struct {
		lastStart time.Time
		gone      bool
	}{
		"restarted since":   {now.Add(-time.Minute), false},
		"not started since": {now.Add(-time.Hour), true},
		"start unknown":     {time.Time{}, true},
	} {
		t.Run(name, func(t *testing.T) {
			worker := goneGCPWorkerWith(t, &fakeGCE{statuses: []string{"RUNNING"}, reclaimOp: "compute.instances.preempted", reclaimAt: now.Add(-5 * time.Minute), lastStart: c.lastStart})

			_, gone, err := reclaimedNow(t.Context(), worker)
			if err != nil || gone != c.gone {
				t.Errorf("reclaimedNow = %v, %v; want gone %v", gone, err, c.gone)
			}
		})
	}
}
