package venue

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go"
	"github.com/digitalocean/godo"

	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/venue/ssmdial"
)

const warmInstance = "i-0abc123def456789"

// keptWarmRegistry is a registry whose launch rung hands out warmInstance, and whose cloud answers every ask with gone after a pause, counting the asks; its box mapping is returned already in its idle window, as a job before this one would leave it.
func keptWarmRegistry(t *testing.T, gone bool, asks *atomic.Int32) (*Registry, map[string]Worker) {
	t.Helper()

	var launched atomic.Int32

	registry := NewRegistryWith(func(_ context.Context, worker Worker) (Worker, func(context.Context) error, error) {
		instance := warmInstance
		if launched.Add(1) > 1 {
			instance = fmt.Sprintf("i-0fresh%010d", launched.Load())
		}

		return worker.asStatic(instance), func(context.Context) error { return nil }, nil
	}).AskingCloud(func(context.Context, Worker) (string, bool) {
		asks.Add(1)
		time.Sleep(20 * time.Millisecond)

		return "EC2 reports the instance terminated (Server.SpotInstanceTermination)", gone
	})

	t.Cleanup(func() { _ = registry.Close(context.Background()) })

	workers := boxWorker(t, "aws://launch/lt-0def4567890abcde?idle=1h")

	earlier := registry.Leases(workers)
	mustResolve(t, earlier)
	mustRelease(t, earlier)

	return registry, workers
}

// The seam #351 lives on: a machine taken from its idle window, resolved by the lease, carried into the session that would dial it. When its cloud says it was reclaimed while kept, the session never dials (here SSM would make it wait out the whole registration bound) and the step is evicted, with the cloud's reason and not SSM's IAM hint.
func TestADeadWarmMachineIsNeverDialled(t *testing.T) {
	shrinkRegisterWait(t)

	fake := &fakeSSM{unmanaged: true}
	spec := localSSMWorker(t, fake, t.TempDir())

	var asks atomic.Int32

	registry, workers := keptWarmRegistry(t, true, &asks)
	job := registry.Leases(workers)
	t.Cleanup(func() { mustRelease(t, job) })

	worker := mustResolve(t, job)

	spec.ReusedWarm = job.KeptWarm("box", worker)
	if spec.ReusedWarm == nil {
		t.Fatal("the job's machine is not a warm reuse, so this proves nothing")
	}

	runner, err := NewRunner(worker, spec.RunnerSpec)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	t.Cleanup(func() { _ = runner.Close() })

	err = shell.Run(context.Background(), runner, "true")
	if !errors.Is(err, ErrEvicted) {
		t.Fatalf("err = %v, want ErrEvicted so the step is re-placed", err)
	}

	fake.mu.Lock()
	described := fake.described
	fake.mu.Unlock()

	if described != 0 {
		t.Errorf("SSM was asked %d times about a machine EC2 already said was gone", described)
	}

	if strings.Contains(err.Error(), "AmazonSSMManagedInstanceCore") || !strings.Contains(err.Error(), "SpotInstanceTermination") {
		t.Errorf("err = %v, want the cloud's reason and no IAM hint", err)
	}

	// Cloud workers never stall (#358), and the cloud's answer is no failure to reach the machine anyway.
	if Unanswered(err) {
		t.Error("the cloud's word on a machine counts toward stalling its worker")
	}
}

// Every step of a job that dials the machine shares one ask, a sibling that resolved it before another's eviction abandoned it still gets that answer rather than a 4-minute dial, and an ask that says alive lets the dial go ahead.
func TestAWarmMachineIsAskedAfterOncePerReuse(t *testing.T) {
	t.Parallel()

	for name, gone := range map[string]bool{"reclaimed": true, "still there": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var asks atomic.Int32

			registry, workers := keptWarmRegistry(t, gone, &asks)
			job := registry.Leases(workers)
			t.Cleanup(func() { mustRelease(t, job) })

			worker := mustResolve(t, job)

			var wg sync.WaitGroup

			answers := make([]bool, 4)

			for i := range answers {
				check := job.KeptWarm("box", worker)
				if check == nil {
					t.Fatal("a sibling on the warm machine is not asked after it")
				}

				wg.Go(func() { _, answers[i] = check(context.Background()) })
			}

			wg.Wait()

			if got := asks.Load(); got != 1 {
				t.Errorf("the cloud was asked %d times for one reuse, want once", got)
			}

			for i, answer := range answers {
				if answer != gone {
					t.Errorf("sibling %d read gone = %v, want %v", i, answer, gone)
				}
			}

			assertLateSiblingShares(t, job, worker, gone, &asks)
		})
	}
}

// assertLateSiblingShares abandons worker and re-places the tag, as one sibling's eviction does, then reads what a sibling that resolved worker before all that is told.
func assertLateSiblingShares(t *testing.T, job *Leases, worker Worker, gone bool, asks *atomic.Int32) {
	t.Helper()

	job.Abandon("box", worker)

	if fresh := mustResolve(t, job); job.KeptWarm("box", fresh) != nil {
		t.Error("the machine that replaced the abandoned one is presumed dead too")
	}

	late := job.KeptWarm("box", worker)
	if late == nil {
		t.Fatal("a sibling that resolved the machine before it was abandoned is not asked after it, so it would dial it")
	}

	if _, answer := late(context.Background()); answer != gone || asks.Load() != 1 {
		t.Errorf("the late sibling read gone = %v after %d asks, want the shared answer", answer, asks.Load())
	}
}

// Asked after only until proven: a machine one step reached, an acquisition of the job's own, or a parked machine started again after its eviction is never presumed dead, or a parked one would be re-placed over and over as the same instance.
func TestOnlyAnUnprovenWarmReuseIsAskedAfter(t *testing.T) {
	t.Parallel()

	var asks atomic.Int32

	registry, workers := keptWarmRegistry(t, true, &asks)

	answered := registry.Leases(workers)
	t.Cleanup(func() { mustRelease(t, answered) })

	machine := mustResolve(t, answered)
	answered.Answered("box")

	if answered.KeptWarm("box", machine) != nil {
		t.Error("a warm machine a step reached is still asked after")
	}

	joiner := registry.Leases(workers)
	t.Cleanup(func() { mustRelease(t, joiner) })

	if joiner.KeptWarm("box", mustResolve(t, joiner)) != nil {
		t.Error("a machine joined while in use is asked after")
	}

	fake := &parkedFake{}
	parked := NewRegistryWith(fake.acquire).AskingCloud(func(context.Context, Worker) (string, bool) { return "EC2 reports the instance stopped", true })
	t.Cleanup(func() { _ = parked.Close(context.Background()) })

	stopped := boxWorker(t, "aws://stopped/i-0abc123def456789?idle=1h")

	earlier := parked.Leases(stopped)
	mustResolve(t, earlier)
	mustRelease(t, earlier)

	job := parked.Leases(stopped)
	t.Cleanup(func() { mustRelease(t, job) })

	dead := mustResolve(t, job)
	job.Abandon("box", dead)

	if again := mustResolve(t, job); job.KeptWarm("box", again) != nil {
		t.Error("a parked machine started again after its eviction is still presumed dead")
	}
}

// What a machine kept warm is asked: the floor's own question (#317), which names spot when EC2 does, and for DigitalOcean, which has no spot, whether the droplet still exists. Anything short of a clear answer is no, so the dial goes ahead.
func TestReclaimedNowReadsEachCloud(t *testing.T) {
	for name, c := range map[string]struct {
		worker func(*testing.T) Worker
		gone   bool
		reason string
	}{
		"ec2 reclaimed by spot": {func(t *testing.T) Worker {
			return describedAWSWorker(t, describedEC2{state: ec2types.InstanceStateNameTerminated, reason: "Server.SpotInstanceTermination"})
		}, true, "Server.SpotInstanceTermination"},
		"ec2 stopped": {func(t *testing.T) Worker { return goneAWSWorker(t, ec2types.InstanceStateNameStopped) }, true, "stopped"},
		"ec2 running": {func(t *testing.T) Worker { return goneAWSWorker(t, ec2types.InstanceStateNameRunning) }, false, ""},
		"ec2 throttled": {func(t *testing.T) Worker {
			return describedAWSWorker(t, describedEC2{err: errors.New("RequestLimitExceeded")})
		}, false, ""},
		"gce preempted":   {func(t *testing.T) Worker { return goneGCPWorker(t, "TERMINATED") }, true, "TERMINATED"},
		"do deleted":      {func(t *testing.T) Worker { return doWorkerAt(t, "") }, true, "no longer has"},
		"do active":       {func(t *testing.T) Worker { return doWorkerAt(t, "active") }, false, ""},
		"do unauthorised": {func(t *testing.T) Worker { return doWorkerAt(t, "unauthorised") }, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			reason, gone := reclaimedNow(context.Background(), c.worker(t))
			if gone != c.gone || !strings.Contains(reason, c.reason) {
				t.Errorf("reclaimedNow = %q, %v; want gone %v naming %q", reason, gone, c.gone, c.reason)
			}
		})
	}
}

func describedAWSWorker(t *testing.T, api describedEC2) Worker {
	t.Helper()

	previous := ec2For
	ec2For = func(context.Context, Worker) (ec2API, error) { return api, nil }

	t.Cleanup(func() { ec2For = previous })

	return Worker{URL: "aws://" + warmInstance, Scheme: SchemeAWS, Instance: warmInstance, Region: "us-east-2"}
}

// doWorkerAt is a droplet steps launched whose GET answers status, or 404 for "".
func doWorkerAt(t *testing.T, status string) Worker {
	t.Helper()

	fake := newFakeDO(t)
	fake.noBoot = true

	switch status {
	case "":
	case "unauthorised":
		t.Setenv("DIGITALOCEAN_ACCESS_TOKEN", "revoked")
	default:
		fake.status = status
		fake.droplets[1000] = &fakeDroplet{Droplet: godo.Droplet{ID: 1000}}
	}

	return Worker{URL: "do://1000", Scheme: SchemeDO, Instance: "1000"}
}

// SSM's own words for an instance it never heard from point at IAM, which is right for a launched machine with no profile and wrong for one EC2 has already taken back. Both ways the wait ends: the registration bound running out between asks, and inside one.
func TestTheSSMWaitNamesAnInstanceThatIsGone(t *testing.T) {
	shrinkRegisterWait(t)

	for name, c := range map[string]struct {
		api   ssmdial.API
		state ec2types.InstanceStateName
		want  string
		not   string
	}{
		"never registered, terminated": {api: &fakeSSM{unmanaged: true}, state: ec2types.InstanceStateNameTerminated, want: "EC2 reports the instance terminated", not: "AmazonSSMManagedInstanceCore"},
		"never registered, running":    {api: &fakeSSM{unmanaged: true}, state: ec2types.InstanceStateNameRunning, want: "AmazonSSMManagedInstanceCore"},
		"asked past the bound, gone":   {api: hangingSSM{&fakeSSM{}}, state: "", want: "EC2 no longer has the instance"},
	} {
		t.Run(name, func(t *testing.T) {
			worker := describedAWSWorker(t, describedEC2{state: c.state})

			_, err := waitForManagedNode(context.Background(), c.api, worker)
			if err == nil || !strings.Contains(err.Error(), c.want) || (c.not != "" && strings.Contains(err.Error(), c.not)) {
				t.Errorf("err = %v, want it to say %q", err, c.want)
			}
		})
	}
}

// hangingSSM never answers DescribeInstanceInformation, the shape of the issue's two siblings that ended on "context deadline exceeded".
type hangingSSM struct{ *fakeSSM }

func (hangingSSM) DescribeInstanceInformation(ctx context.Context, _ *ssm.DescribeInstanceInformationInput, _ ...func(*ssm.Options)) (*ssm.DescribeInstanceInformationOutput, error) {
	<-ctx.Done()

	// What the SDK returns for a call its context ended, which its retryer refuses to retry.
	return nil, fmt.Errorf("operation error SSM: DescribeInstanceInformation: %w", &smithy.CanceledError{Err: ctx.Err()})
}
