package venue

// The acquisition ladder, against a fake EC2.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/jtarchie/steps/internal/events"
)

// fakeEC2 records what was asked of it and answers with the states a test set
// up. Deliberately not a simulator: what these tests pin is which calls the
// ladder makes, in what order, and what it does with the answers.
type fakeEC2 struct {
	mu sync.Mutex

	// notFoundBefore is how many describes answer InvalidInstanceID.NotFound
	// before the instance becomes visible — a fleet's instance is not in
	// DescribeInstances the moment CreateFleet returns its id.
	notFoundBefore int
	// stoppingBefore is how many describes report "stopping" before anything
	// else, standing in for a previous job's park still settling: the release
	// returns once StopInstances is ACCEPTED.
	stoppingBefore int
	// stoppedBefore is how many describes still report "stopped" after a
	// start, standing in for EC2's read-after-write lag: DescribeInstances
	// answers from a replica that has not seen the StartInstances yet.
	stoppedBefore int
	// pendingBefore is how many describes report "pending" before the
	// instance is reported running, standing in for a boot.
	pendingBefore int
	// endState, when set, is what the instance goes to instead of running —
	// an eviction or a hard-TTL shutdown mid-acquisition.
	endState ec2types.InstanceStateName
	// fleetEmpty is the shape of an exhausted spot pool: CreateFleet returns no instance.
	fleetEmpty bool
	// spotEmpty empties only a request whose target is spot: the pool has none, on-demand does.
	spotEmpty bool
	// missing is an id EC2 has never heard of: every describe answers InvalidInstanceID.NotFound.
	missing bool
	// alreadyRunning is a parked instance somebody else started before steps asked for it.
	alreadyRunning bool
	// stopDelay is a slow StopInstances, set before the fake is shared.
	stopDelay time.Duration
	// onFleet runs as CreateFleet is answered; an error it returns is what
	// the SDK would have returned instead of the fleet.
	onFleet func(ctx context.Context) error
	// fleetLostAnswer is CreateFleet failing AFTER AWS launched the machine:
	// the instance exists, tagged as asked, and the caller gets this error
	// and no id. hiddenFor is how many tag-filtered describes miss it first.
	fleetLostAnswer error
	hiddenFor       int

	started    []string
	stopped    []string
	terminated []string
	// describes counts from the acquisition action, so a post-action script
	// says what the START looks like; probes counts every describe ever,
	// which is what an unsettled stop is scripted against.
	describes int
	probes    int
	fleets    []*ec2.CreateFleetInput
	// launched is every instance a lost answer left behind, by its tags.
	launched map[string]map[string]string
	searches int

	// tags are the parked instance's own, written by CreateTags and read back by every describe; launchTime is its last start, which StartInstances resets as EC2 does.
	tags       map[string]string
	launchTime time.Time
	// tagErr is what CreateTags and DeleteTags answer, standing in for a missing permission.
	tagErr error
	// startErr is what StartInstances answers, standing in for a start EC2 refused.
	startErr error
	// calls is every mutating call in order, as "verb instance", which is what the tag-before-start and untag-before-stop orders are asserted on.
	calls []string
}

func (f *fakeEC2) CreateTags(_ context.Context, in *ec2.CreateTagsInput, _ ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, "tag "+strings.Join(in.Resources, ","))

	if f.tagErr != nil {
		return nil, f.tagErr
	}

	if f.tags == nil {
		f.tags = map[string]string{}
	}

	for _, tag := range in.Tags {
		f.tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}

	return &ec2.CreateTagsOutput{}, nil
}

func (f *fakeEC2) DeleteTags(_ context.Context, in *ec2.DeleteTagsInput, _ ...func(*ec2.Options)) (*ec2.DeleteTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, "untag "+strings.Join(in.Resources, ","))

	if f.tagErr != nil {
		return nil, f.tagErr
	}

	for _, tag := range in.Tags {
		delete(f.tags, aws.ToString(tag.Key))
	}

	return &ec2.DeleteTagsOutput{}, nil
}

// withOwnTags dresses a describe answer in the instance's tags and last start.
func (f *fakeEC2) withOwnTags(out *ec2.DescribeInstancesOutput) *ec2.DescribeInstancesOutput {
	for i := range out.Reservations {
		for j := range out.Reservations[i].Instances {
			instance := &out.Reservations[i].Instances[j]

			for _, key := range slices.Sorted(maps.Keys(f.tags)) {
				instance.Tags = append(instance.Tags, ec2types.Tag{Key: aws.String(key), Value: aws.String(f.tags[key])})
			}

			if !f.launchTime.IsZero() {
				instance.LaunchTime = aws.Time(f.launchTime)
			}
		}
	}

	return out
}

func (f *fakeEC2) StartInstances(_ context.Context, in *ec2.StartInstancesInput, _ ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.probes <= f.stoppingBefore {
		return nil, &smithy.GenericAPIError{Code: "IncorrectInstanceState", Message: "The instance is not in a state from which it can be started"}
	}

	if f.startErr != nil {
		f.calls = append(f.calls, "start "+strings.Join(in.InstanceIds, ","))

		return nil, f.startErr
	}

	f.started = append(f.started, in.InstanceIds...)
	f.calls = append(f.calls, "start "+strings.Join(in.InstanceIds, ","))
	f.launchTime = time.Now()
	f.describes = 0

	return &ec2.StartInstancesOutput{}, nil
}

func (f *fakeEC2) StopInstances(_ context.Context, in *ec2.StopInstancesInput, _ ...func(*ec2.Options)) (*ec2.StopInstancesOutput, error) {
	time.Sleep(f.stopDelay)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.stopped = append(f.stopped, in.InstanceIds...)
	f.calls = append(f.calls, "stop "+strings.Join(in.InstanceIds, ","))

	return &ec2.StopInstancesOutput{}, nil
}

func (f *fakeEC2) TerminateInstances(_ context.Context, in *ec2.TerminateInstancesInput, _ ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.terminated = append(f.terminated, in.InstanceIds...)
	f.calls = append(f.calls, "terminate "+strings.Join(in.InstanceIds, ","))

	return &ec2.TerminateInstancesOutput{}, nil
}

func (f *fakeEC2) DescribeInstances(_ context.Context, in *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if len(in.Filters) > 0 {
		return f.search(in.Filters), nil
	}

	f.probes++
	f.describes++

	if f.missing {
		return nil, &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound", Message: "The instance ID does not exist"}
	}

	// A machine still on its way down answers "stopping" however it is asked,
	// and a start does not change that — which is the whole reason the parked
	// rung has to wait the stop out before starting. Counted from the very
	// first describe, so skipping the wait is VISIBLE rather than merely
	// unscripted.
	if f.probes <= f.stoppingBefore {
		return describeOne(ec2types.InstanceStateNameStopping), nil
	}

	// Before any acquisition action, this is a machine at rest with its park
	// settled. Not counted against the scripts below — those say what happens
	// after the start, and a probe that precedes it must not consume a step.
	// Per instance, so one test's three parked workers are three machines at rest rather than one that a single start woke.
	if out := f.atRest(in.InstanceIds); out != nil {
		return out, nil
	}

	if f.describes <= f.notFoundBefore {
		return nil, &smithy.GenericAPIError{
			Code:    "InvalidInstanceID.NotFound",
			Message: "The instance ID 'i-0faced0123456789' does not exist",
		}
	}

	state := ec2types.InstanceStateNameRunning

	// The scripted prefix runs before endState, so a test can say "pending,
	// then it went away" — the shape endState alone cannot express.
	switch {
	case f.describes <= f.stoppedBefore:
		state = ec2types.InstanceStateNameStopped
	case f.describes <= f.stoppedBefore+f.pendingBefore:
		state = ec2types.InstanceStateNamePending
	case f.endState != "":
		state = f.endState
	}

	return f.withOwnTags(describeOne(state)), nil
}

// atRest is the describe of a parked machine nothing has acted on yet, nil once something has; the caller holds f.mu.
func (f *fakeEC2) atRest(ids []string) *ec2.DescribeInstancesOutput {
	if len(f.fleets) > 0 || slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(f.started, id) }) {
		return nil
	}

	if f.alreadyRunning {
		return f.withOwnTags(describeOne(ec2types.InstanceStateNameRunning))
	}

	return describeOne(ec2types.InstanceStateNameStopped)
}

// search answers a tag-filtered describe from what lost answers launched.
func (f *fakeEC2) search(filters []ec2types.Filter) *ec2.DescribeInstancesOutput {
	f.searches++

	out := &ec2.DescribeInstancesOutput{}
	if f.searches <= f.hiddenFor {
		return out
	}

	for _, id := range slices.Sorted(maps.Keys(f.launched)) {
		matches := !slices.Contains(f.terminated, id)

		for _, filter := range filters {
			key, ok := strings.CutPrefix(aws.ToString(filter.Name), "tag:")
			if ok && !slices.Contains(filter.Values, f.launched[id][key]) {
				matches = false
			}
		}

		if matches {
			out.Reservations = append(out.Reservations, ec2types.Reservation{
				Instances: []ec2types.Instance{{InstanceId: aws.String(id)}},
			})
		}
	}

	return out
}

// describeOne is a describe response naming one instance in one state.
func describeOne(state ec2types.InstanceStateName) *ec2.DescribeInstancesOutput {
	return &ec2.DescribeInstancesOutput{
		Reservations: []ec2types.Reservation{{
			Instances: []ec2types.Instance{{State: &ec2types.InstanceState{Name: state}}},
		}},
	}
}

func (f *fakeEC2) CreateFleet(ctx context.Context, in *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.fleets = append(f.fleets, in)

	if f.onFleet != nil {
		err := f.onFleet(ctx)
		if err != nil {
			return nil, err
		}
	}

	if f.fleetLostAnswer != nil {
		tags := map[string]string{}
		for _, spec := range in.TagSpecifications {
			for _, tag := range spec.Tags {
				tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
			}
		}

		if f.launched == nil {
			f.launched = map[string]map[string]string{}
		}

		f.launched["i-0lost0123456789"] = tags

		return nil, f.fleetLostAnswer
	}

	spotAsked := in.TargetCapacitySpecification.DefaultTargetCapacityType == ec2types.DefaultTargetCapacityTypeSpot

	if f.fleetEmpty || (f.spotEmpty && spotAsked) {
		return &ec2.CreateFleetOutput{
			Errors: []ec2types.CreateFleetError{{ErrorMessage: aws.String("InsufficientInstanceCapacity")}},
		}, nil
	}

	return &ec2.CreateFleetOutput{
		Instances: []ec2types.CreateFleetInstance{{InstanceIds: []string{"i-0faced0123456789"}}},
	}, nil
}

// seamEC2 points acquisition at the fake.
func seamEC2(t *testing.T, fake *fakeEC2) {
	t.Helper()

	shrinkAcquireWaits(t)

	previous := ec2For
	ec2For = func(context.Context, Worker) (ec2API, error) { return fake, nil }

	t.Cleanup(func() { ec2For = previous })
}

// shrinkAcquireWaits makes the acquisition polls testable, for the reason
// shrinkGCPWaits and shrinkRegisterWait give: the branch worth proving is
// that the loop polls AGAIN rather than reading a lagging state as terminal,
// and every fixture that proves it answers the second poll instantly. At the
// production interval each such test slept a real five seconds to observe a
// fake change its mind.
//
// Wired into the seams rather than called per test so a new fake-backed test
// cannot silently reintroduce the sleep; the timeout stays generous, since no
// test here means to exercise giving up.
func shrinkAcquireWaits(t *testing.T) {
	t.Helper()

	previousTimeout, previousPoll := acquireTimeout, acquirePoll
	acquireTimeout, acquirePoll = 30*time.Second, 20*time.Millisecond

	t.Cleanup(func() { acquireTimeout, acquirePoll = previousTimeout, previousPoll })
}

// TestLeaseStartsAndParksAWorker is the stopped rung: the first step starts
// the machine, and the job's end parks it again.
// refusingEC2 refuses to give anything back.
type refusingEC2 struct{ *fakeEC2 }

func (refusingEC2) StopInstances(context.Context, *ec2.StopInstancesInput, ...func(*ec2.Options)) (*ec2.StopInstancesOutput, error) {
	return nil, errors.New("stop refused")
}

func (refusingEC2) TerminateInstances(context.Context, *ec2.TerminateInstancesInput, ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
	return nil, errors.New("terminate refused")
}

// A failed acquisition's give-back has no caller left to report to, and a machine it failed to stop bills until somebody finds it: the log line is how.
func TestEC2CleanupThatFailsIsLogged(t *testing.T) {
	var logged bytes.Buffer

	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))

	t.Cleanup(func() { slog.SetDefault(previous) })

	api := refusingEC2{&fakeEC2{}}
	worker := Worker{URL: "aws://launch/lt-0def4567890abcde"}

	cleanupAfterFailure(worker, "i-0stop", "venue.stop_failed", stopEC2(api, "i-0stop"))
	terminateInstance(api, worker, "i-0term")

	for _, want := range []string{"venue.stop_failed instance=i-0stop", "venue.terminate_failed instance=i-0term"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("log = %q, want %q", logged.String(), want)
		}
	}
}

func TestLeaseStartsAndParksAWorker(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://stopped/i-0abc123def456789?idle=0")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"gpu": worker})

	resolved, err := leases.Resolve(context.Background(), "gpu")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	// What comes back is a plain running instance: everything downstream
	// dials it without knowing how it got there.
	if resolved.Rung != RungStatic || resolved.Instance != "i-0abc123def456789" {
		t.Errorf("resolved = %+v, want the static instance it became", resolved)
	}

	err = leases.ReleaseAll(context.Background())
	if err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.started) != 1 || fake.started[0] != "i-0abc123def456789" {
		t.Errorf("started = %v, want the parked instance", fake.started)
	}

	if len(fake.stopped) != 1 {
		t.Errorf("stopped = %v, want the instance parked again", fake.stopped)
	}

	if len(fake.terminated) != 0 {
		t.Errorf("terminated = %v, want a parked instance never destroyed", fake.terminated)
	}
}

// TestLeaseAcquiresOncePerJob is the reason the lease exists: acquisition
// costs 20-90 seconds and real money, so every step of a job that shares a
// tag shares one machine — including steps running in parallel.
func TestLeaseAcquiresOncePerJob(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://stopped/i-0abc123def456789?idle=0")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"gpu": worker})

	var wg sync.WaitGroup

	for range 8 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			_, resolveErr := leases.Resolve(context.Background(), "gpu")
			if resolveErr != nil {
				t.Errorf("Resolve: %v", resolveErr)
			}
		}()
	}

	wg.Wait()

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.started) != 1 {
		t.Errorf("the instance was started %d times, want once for the whole job", len(fake.started))
	}
}

// TestLeaseLaunchesAndTerminates is the launch rung: a machine born for the
// job and destroyed with it.
func TestLeaseLaunchesAndTerminates(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde?capacity=spot-then-od")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"burst": worker})

	resolved, err := leases.Resolve(context.Background(), "burst")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if resolved.Instance != "i-0faced0123456789" {
		t.Errorf("resolved instance = %q, want the launched one", resolved.Instance)
	}

	err = leases.ReleaseAll(context.Background())
	if err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.terminated) != 1 || fake.terminated[0] != "i-0faced0123456789" {
		t.Errorf("terminated = %v, want the launched instance destroyed", fake.terminated)
	}

	if len(fake.stopped) != 0 {
		t.Errorf("stopped = %v, want a launched instance terminated rather than parked", fake.stopped)
	}

	assertOneSpotRequest(t, fake.fleets)
}

// assertOneSpotRequest pins what spot-then-od sends while spot answers: one request, for spot.
func assertOneSpotRequest(t *testing.T, fleets []*ec2.CreateFleetInput) {
	t.Helper()

	if len(fleets) != 1 {
		t.Fatalf("CreateFleet was asked %d times, want once when spot answers", len(fleets))
	}

	request := fleets[0]

	if request.TargetCapacitySpecification.DefaultTargetCapacityType != ec2types.DefaultTargetCapacityTypeSpot {
		t.Errorf("capacity type = %v, want spot first", request.TargetCapacitySpecification.DefaultTargetCapacityType)
	}

	if request.SpotOptions.AllocationStrategy != ec2types.SpotAllocationStrategyPriceCapacityOptimized {
		t.Errorf("allocation strategy = %v, want price-capacity-optimized", request.SpotOptions.AllocationStrategy)
	}
}

// fleetTag reads one tag off a fleet request.
func fleetTag(request *ec2.CreateFleetInput, key string) string {
	for _, spec := range request.TagSpecifications {
		for _, tag := range spec.Tags {
			if aws.ToString(tag.Key) == key {
				return aws.ToString(tag.Value)
			}
		}
	}

	return ""
}

// TestSpotThenODFallsBackToOnDemand is the fallback itself: an instant fleet
// never substitutes on-demand for a spot target, so an empty spot answer has
// to be followed by a second, on-demand request. Measured against real EC2,
// where the one-request shape failed exactly as capacity=spot does.
func TestSpotThenODFallsBackToOnDemand(t *testing.T) {
	fake := &fakeEC2{spotEmpty: true}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde?capacity=spot-then-od")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	var notes bytes.Buffer

	ctx := events.WithOutput(context.Background(), events.Output{Stdout: &notes})

	leases := NewLeases(map[string]Worker{"burst": worker})

	resolved, err := leases.Resolve(ctx, "burst")
	if err != nil {
		t.Fatalf("Resolve: %v, want the on-demand machine", err)
	}

	if resolved.Instance != "i-0faced0123456789" {
		t.Errorf("resolved instance = %q, want the launched one", resolved.Instance)
	}

	_ = leases.ReleaseAll(context.Background())

	fake.mu.Lock()
	defer fake.mu.Unlock()

	assertOnDemandAfterSpot(t, fake.fleets)

	if want := "spot had none (InsufficientInstanceCapacity), launching on-demand"; !strings.Contains(notes.String(), want) {
		t.Errorf("notes = %q, want %q: why the run pays on-demand", notes.String(), want)
	}
}

// assertOnDemandAfterSpot pins the fallback's two requests: spot, then one on-demand instance under a token of its own.
func assertOnDemandAfterSpot(t *testing.T, fleets []*ec2.CreateFleetInput) {
	t.Helper()

	if len(fleets) != 2 {
		t.Fatalf("CreateFleet was asked %d times, want spot and then on-demand", len(fleets))
	}

	second := fleets[1].TargetCapacitySpecification

	if second.DefaultTargetCapacityType != ec2types.DefaultTargetCapacityTypeOnDemand || aws.ToInt32(second.OnDemandTargetCapacity) != 1 {
		t.Errorf("second request = %+v, want one on-demand instance", second)
	}

	first, again := aws.ToString(fleets[0].ClientToken), aws.ToString(fleets[1].ClientToken)

	// A reused token with different parameters is IdempotentParameterMismatch.
	if again == "" || again == first {
		t.Errorf("tokens = %q then %q, want a fresh one for the on-demand request", first, again)
	}

	if tag := fleetTag(fleets[1], labelLaunch); tag != again {
		t.Errorf("%s tag = %q, want the on-demand request's own token %q", labelLaunch, tag, again)
	}
}

// TestSpotThenODReportsBothRefusals pins that on-demand refusing too is still no capacity, with each pool's reason.
func TestSpotThenODReportsBothRefusals(t *testing.T) {
	fake := &fakeEC2{fleetEmpty: true}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde?capacity=spot-then-od")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	_, err = NewLeases(map[string]Worker{"burst": worker}).Resolve(context.Background(), "burst")
	if !errors.Is(err, errNoCapacity) {
		t.Fatalf("Resolve = %v, want errNoCapacity", err)
	}

	if !strings.Contains(err.Error(), "spot: InsufficientInstanceCapacity") || !strings.Contains(err.Error(), "on-demand: InsufficientInstanceCapacity") {
		t.Errorf("error = %v, want both pools' accounts", err)
	}
}

// TestSpotThenODDoesNotFallBackOnALostAnswer pins that an answer that never came is not an empty pool: a machine may exist, and a second request could make two.
func TestSpotThenODDoesNotFallBackOnALostAnswer(t *testing.T) {
	fake := &fakeEC2{fleetLostAnswer: errors.New("connection reset")}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde?capacity=spot-then-od")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	_, err = NewLeases(map[string]Worker{"burst": worker}).Resolve(context.Background(), "burst")
	if err == nil {
		t.Fatal("a lost answer was accepted")
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.fleets) != 1 {
		t.Errorf("CreateFleet was asked %d times, want no second request after a lost answer", len(fake.fleets))
	}
}

// TestLeaseReportsAnExhaustedPool pins the error a spot worker actually hits:
// EC2's own account of why there was no capacity.
func TestLeaseReportsAnExhaustedPool(t *testing.T) {
	fake := &fakeEC2{fleetEmpty: true}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde?capacity=spot")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"burst": worker})

	_, err = leases.Resolve(context.Background(), "burst")
	if !errors.Is(err, errNoCapacity) {
		t.Fatalf("Resolve = %v, want errNoCapacity", err)
	}

	if !strings.Contains(err.Error(), "InsufficientInstanceCapacity") {
		t.Errorf("error = %v, want EC2's own account of the refusal", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.fleets) != 1 {
		t.Errorf("CreateFleet was asked %d times, want capacity=spot to stay spot only", len(fake.fleets))
	}
}

// TestLeaseTerminatesAMachineItCannotUse pins that a launched instance which
// never reaches running is destroyed rather than left billing.
func TestLeaseTerminatesAMachineItCannotUse(t *testing.T) {
	fake := &fakeEC2{endState: ec2types.InstanceStateNameTerminated}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"burst": worker})

	_, err = leases.Resolve(context.Background(), "burst")
	if err == nil {
		t.Fatal("an instance that went to terminated was accepted")
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.terminated) != 1 {
		t.Errorf("terminated = %v, want the unusable instance destroyed", fake.terminated)
	}
}

// TestLeaseIsInertForAMachineThatExists pins that the ladder costs nothing
// for the schemes that name a running machine — which is every other worker
// this repo supports.
func TestLeaseIsInertForAMachineThatExists(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	static, err := ParseWorker("aws://i-0abc123def456789")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"gpu": static, "here": {URL: "local:", Scheme: SchemeLocal}})

	for _, tag := range []string{"gpu", "here"} {
		resolved, resolveErr := leases.Resolve(context.Background(), tag)
		if resolveErr != nil {
			t.Fatalf("Resolve(%q): %v", tag, resolveErr)
		}

		if resolved.URL == "" {
			t.Errorf("Resolve(%q) returned nothing", tag)
		}
	}

	err = leases.ReleaseAll(context.Background())
	if err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.started) != 0 || len(fake.terminated) != 0 || fake.describes != 0 {
		t.Errorf("a worker that already exists cost %d starts, %d terminates and %d describes",
			len(fake.started), len(fake.terminated), fake.describes)
	}
}

// TestParseAcquisitionRungs pins the three URL forms and what each names.
func TestParseAcquisitionRungs(t *testing.T) {
	t.Parallel()

	assertRungForms(t)

	for _, raw := range []string{
		"aws://launch/i-0abc123def456789",   // an instance where a template belongs
		"aws://stopped/lt-0def4567890abcde", // a template where an instance belongs
		"aws://stopped/",                    // nothing to acquire
		"aws://launch/lt-0def4567890abcde?capacity=cheap",
		"aws://i-0abc123def456789?capacity=spot", // capacity describes a launch
		"aws://stopped/i-0abc123def456789?idle=soon",
		"aws://launch/lt-0def4567890abcde?version=lastest", // the typo the whole check exists for
		"aws://launch/lt-0def4567890abcde?version=0",       // EC2 numbers versions from 1
		"aws://launch/lt-0def4567890abcde?version=-1",
		"aws://launch/lt-0def4567890abcde?version=2.1",
		"aws://launch/lt-0def4567890abcde?version=",
		"aws://i-0abc123def456789?version=2",         // no template to have versions
		"aws://stopped/i-0abc123def456789?version=2", // nor here
		"ssh://jt@gpu-box?version=2",                 // nor off aws:// entirely
	} {
		_, err := ParseWorker(raw)
		if !errors.Is(err, ErrWorker) {
			t.Errorf("ParseWorker(%q) = %v, want ErrWorker", raw, err)
		}
	}
}

// assertRungForms pins what each acquisition URL names.
func assertRungForms(t *testing.T) {
	t.Helper()

	parked, err := ParseWorker("aws://stopped/i-0abc123def456789?idle=90s")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	if parked.Rung != RungStopped || parked.Instance != "i-0abc123def456789" ||
		parked.Idle.String() != "1m30s" {
		t.Errorf("parsed = %+v, want the parked instance and its idle window", parked)
	}

	if got := parked.Address(); got != "aws://stopped/i-0abc123def456789" {
		t.Errorf("Address() = %q, want the rung to be part of where the step ran", got)
	}

	assertLaunchForm(t)
}

// assertLaunchForm pins what the launch rung names.
func assertLaunchForm(t *testing.T) {
	t.Helper()

	launched, err := ParseWorker("aws://launch/lt-0def4567890abcde?capacity=od")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	if launched.Rung != RungLaunch || launched.Template != "lt-0def4567890abcde" || launched.Capacity != CapacityOnDemand {
		t.Errorf("parsed = %+v, want the launch template and its capacity", launched)
	}
}

// TestLeaseResolvedWorkerDialsTheAcquiredInstance pins the rebuild asStatic does, against the break every reviewer missed: a worker is named by its URL wherever one is recorded and parsed back (the holder a step keeps its trees on) — so a launch worker whose URL still said aws://launch/lt-… re-parsed into a template with no instance, and a later step pulled from nothing, on a machine the job had just paid to start.
func TestLeaseResolvedWorkerDialsTheAcquiredInstance(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	// version= is here because it is the option that broke this seam: it was added to the grammar as launch-rung-only without being added to what the rebuild strips, so the URL a paid-for instance was named by no longer parsed. Every acquisition-only option belongs in this mapping.
	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde?capacity=spot&version=7&region=us-west-2")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"burst": worker})

	resolved, err := leases.Resolve(context.Background(), "burst")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	// The URL has to name the MACHINE, keep the connection options, and drop the acquisition ones a static parse refuses.
	reparsed, err := ParseWorker(resolved.URL)
	if err != nil {
		t.Fatalf("the resolved URL %q does not parse: %v", resolved.URL, err)
	}

	if reparsed.Instance != "i-0faced0123456789" || reparsed.Rung != RungStatic {
		t.Errorf("re-parsed = %+v, want the launched instance as a static worker", reparsed)
	}

	if reparsed.Region != "us-west-2" {
		t.Errorf("re-parsed = %+v, want the connection options carried over", reparsed)
	}

	if resolved.Instance != "i-0faced0123456789" || resolved.Region != "us-west-2" {
		t.Errorf("resolved = %+v, want the struct a runner is handed to name the launched instance with its connection options", resolved)
	}
}

// TestResolvedWorkerDropsEveryAcquisitionOption is the same seam by the SET rather than by name: an option added to the grammar and forgotten in the rebuild fails here rather than on a machine the job has already paid for. version= was exactly that: launch-rung-only, refused on a static parse, and left in the URL every holder carries.
func TestResolvedWorkerDropsEveryAcquisitionOption(t *testing.T) {
	seamEC2(t, &fakeEC2{})

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde?capacity=spot&version=7&region=us-west-2")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	resolved := worker.asStatic("i-0faced0123456789")

	for _, key := range acquisitionKeys {
		if strings.Contains(resolved.URL, key+"=") {
			t.Errorf("resolved URL %q still carries the acquisition-only option %s=", resolved.URL, key)
		}
	}

	_, err = ParseWorker(resolved.URL)
	if err != nil {
		t.Fatalf("the resolved URL %q does not parse: %v", resolved.URL, err)
	}
}

// TestResolvedWorkerDropsEveryAcquisitionOptionAsAStruct is the same set held against the struct a runner is handed: an option from acquisitionKeys that asStatic forgot to clear would make a mapping with it dial differently from one without, on a machine the job has already paid for. version= was exactly that.
func TestResolvedWorkerDropsEveryAcquisitionOptionAsAStruct(t *testing.T) {
	seamEC2(t, &fakeEC2{})

	for key, mapping := range map[string][2]string{
		"capacity":  {poolTemplate, poolTemplate + "?capacity=spot"},
		"idle":      {poolTemplate, poolTemplate + "?idle=7m"},
		"version":   {poolTemplate, poolTemplate + "?version=7"},
		"exclusive": {poolTemplate, poolTemplate + "?exclusive"},
		"max":       {poolTemplate + "?exclusive", poolTemplate + "?exclusive&max=3"},
		"min":       {poolTemplate + "?exclusive", poolTemplate + "?exclusive&min=2"},
		"size":      {"do://launch/", "do://launch/?size=s-2vcpu-4gb"},
		"org":       {"fly://launch/", "fly://launch/?org=acme"},
		"disk":      {"fly://launch/", "fly://launch/?disk=20"},
		"app":       {"fly://launch/", "fly://launch/?app=workers"},
	} {
		if !slices.Contains(acquisitionKeys, key) {
			t.Errorf("%s is not in acquisitionKeys, so this case guards nothing", key)
		}

		without, with := mustParse(t, mapping[0]).asStatic("i-0faced0123456789"), mustParse(t, mapping[1]).asStatic("i-0faced0123456789")
		without.URL, with.URL, without.Query, with.Query = "", "", "", ""

		if with != without {
			t.Errorf("%s= still shapes the resolved worker:\n%+v\nversus\n%+v", key, with, without)
		}
	}

	if len(acquisitionKeys) != 10 {
		t.Errorf("acquisitionKeys = %v: a new acquisition option needs a case above", acquisitionKeys)
	}
}

// TestLeaseAbandonForgetsWithoutDestroying is the reclamation contract: AWS
// owns a reclaimed machine's end, and a sibling step may still be spending
// the two-minute grace on it — so an abandon must not Stop or Terminate
// anything, only make the next Resolve acquire fresh.
func TestLeaseAbandonForgetsWithoutDestroying(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"burst": worker})

	first, err := leases.Resolve(context.Background(), "burst")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	leases.Abandon("burst", first)

	fake.mu.Lock()
	terminated := len(fake.terminated)
	fake.mu.Unlock()

	if terminated != 0 {
		t.Fatalf("Abandon destroyed the machine (%d terminates) — a sibling's grace was cut to zero", terminated)
	}

	// The next resolve acquires a fresh machine rather than the corpse.
	_, err = leases.Resolve(context.Background(), "burst")
	if err != nil {
		t.Fatalf("Resolve after abandon: %v", err)
	}

	fake.mu.Lock()
	fleets := len(fake.fleets)
	fake.mu.Unlock()

	if fleets != 2 {
		t.Errorf("fleets = %d, want a second acquisition after the abandon", fleets)
	}
}

// TestLeaseAbandonIsIdentityChecked pins the fix for the tag-keyed footgun: a
// stale abandon naming the machine that died must not touch the FRESH lease a
// parallel sibling has since acquired under the same tag.
func TestLeaseAbandonIsIdentityChecked(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://stopped/i-0abc123def456789?idle=0")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"gpu": worker})

	resolved, err := leases.Resolve(context.Background(), "gpu")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	// A stale notice about some other machine: identity mismatch, no-op.
	leases.Abandon("gpu", Worker{Scheme: SchemeAWS, Instance: "i-0someoneelse1234"})

	again, err := leases.Resolve(context.Background(), "gpu")
	if err != nil {
		t.Fatalf("Resolve after a mismatched abandon: %v", err)
	}

	if again.URL != resolved.URL {
		t.Errorf("a mismatched abandon evicted the lease: %q became %q", resolved.URL, again.URL)
	}

	fake.mu.Lock()
	started := len(fake.started)
	fake.mu.Unlock()

	if started != 1 {
		t.Errorf("the machine was acquired %d times, want once — the mismatched abandon must not have touched it", started)
	}

	// After the abandon that DOES match, the machine is no longer bound to
	// the tag — but the job's end still gives it back. This assertion used to
	// read the other way, on the theory that a reclaimed machine's fate
	// belongs to AWS; that is true only of a spot TERMINATE, and a stop or a
	// hibernate leaves a live instance nothing would ever have released.
	leases.Abandon("gpu", again)

	err = leases.ReleaseAll(context.Background())
	if err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.stopped) != 1 {
		t.Errorf("stopped = %v, want the abandoned machine still given back at the job's end", fake.stopped)
	}
}

// One slow release must not spend the budget the others needed: three slow Stops finish in one window, not three.
func TestLeaseReleaseAllRunsConcurrently(t *testing.T) {
	fake := &fakeEC2{stopDelay: 300 * time.Millisecond}
	seamEC2(t, fake)

	workers := map[string]Worker{}

	for _, tag := range []string{"a", "b", "c"} {
		worker, err := ParseWorker("aws://stopped/i-0abc123def45678" + tag)
		if err != nil {
			t.Fatalf("ParseWorker: %v", err)
		}

		workers[tag] = worker
	}

	leases := NewLeases(workers)

	for tag := range workers {
		_, err := leases.Resolve(context.Background(), tag)
		if err != nil {
			t.Fatalf("Resolve(%q): %v", tag, err)
		}
	}

	started := time.Now()

	err := leases.ReleaseAll(context.Background())
	if err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}

	if elapsed := time.Since(started); elapsed > 900*time.Millisecond {
		t.Errorf("ReleaseAll took %s for three 300ms Stops — releases are serialized", elapsed)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.stopped) != 3 {
		t.Errorf("stopped = %v, want all three parked", fake.stopped)
	}
}

// TestLeaseWaitsOutTheStoppedStateAfterStarting is the parked rung against
// EC2's own consistency model, which the fixture caught and no fake had:
// DescribeInstances keeps answering "stopped" for a second or two after
// StartInstances succeeded. Read as terminal, that fails the acquisition on
// its first poll AND runs the failed-acquire cleanup, stopping the machine it
// just started — so the assertion below is as much about what was NOT called.
func TestLeaseWaitsOutTheStoppedStateAfterStarting(t *testing.T) {
	fake := &fakeEC2{stoppedBefore: 1}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://stopped/i-0abc123def456789?idle=0")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"parked": worker})

	resolved, err := leases.Resolve(context.Background(), "parked")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if resolved.Instance != "i-0abc123def456789" {
		t.Errorf("resolved instance = %q, want the parked one", resolved.Instance)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.stopped) != 0 {
		t.Errorf("stopped = %v, want the machine it just started left running", fake.stopped)
	}

	if fake.describes <= fake.stoppedBefore {
		t.Errorf("%d describes after the start — the acquisition returned a machine never seen running", fake.describes)
	}
}

// TestParkedRungWaitsOutAnUnfinishedStop is the window BEFORE the start.
// The release returns once StopInstances is accepted, so back-to-back serial
// jobs on one parked worker find the instance still "stopping" — a state EC2
// refuses to start from, and one arrivedOrDead reads as terminal, so the
// acquisition would fail and then stop the machine the next job wanted.
func TestParkedRungWaitsOutAnUnfinishedStop(t *testing.T) {
	fake := &fakeEC2{stoppingBefore: 1}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://stopped/i-0abc123def456789?idle=0")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	resolved, release, err := acquire(context.Background(), worker)
	if err != nil {
		t.Fatalf("acquire through an unfinished stop: %v", err)
	}

	_ = release(context.Background())

	if resolved.Instance != "i-0abc123def456789" {
		t.Errorf("resolved instance = %q, want the parked one", resolved.Instance)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.started) != 1 {
		t.Errorf("started = %v, want exactly one, after the stop settled", fake.started)
	}
}

// TestLeaseFailsAMachineThatGoesBackToStopped is the other half: tolerating
// "stopped" is about the state the instance is LEAVING, so once it has been
// seen to leave, going back is terminal exactly as it was before.
func TestLeaseFailsAMachineThatGoesBackToStopped(t *testing.T) {
	fake := &fakeEC2{pendingBefore: 1, endState: ec2types.InstanceStateNameStopped}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://stopped/i-0abc123def456789?idle=0")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"parked": worker})

	_, err = leases.Resolve(context.Background(), "parked")
	if err == nil {
		t.Fatal("an instance that went back to stopped was accepted")
	}

	if !strings.Contains(err.Error(), "went to stopped") {
		t.Errorf("error = %v, want it to name the state the machine went to", err)
	}
}

// TestParseWorkerReadsLaunchTemplateVersion pins the spellings EC2 accepts,
// plus the two bare ones this repo adds.
//
// $Default and $Latest are EC2's own, and a shell eats them: unquoted,
// ?version=$Latest arrives as ?version= and would otherwise mean "default"
// silently. Accepting the bare words gives an operator a spelling that
// survives the command line, normalized here so everything downstream sees
// only what EC2 understands.
func TestParseWorkerReadsLaunchTemplateVersion(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"":         "$Default", // unstated: the version the template itself blesses
		"$Default": "$Default",
		"$Latest":  "$Latest",
		"default":  "$Default",
		"latest":   "$Latest",
		"1":        "1",
		"27":       "27",
	} {
		url := "aws://launch/lt-0def4567890abcde"
		if raw != "" {
			url += "?version=" + raw
		}

		worker, err := ParseWorker(url)
		if err != nil {
			t.Fatalf("ParseWorker(%q): %v", url, err)
		}

		if worker.Version != want {
			t.Errorf("ParseWorker(%q).Version = %q, want %q", url, worker.Version, want)
		}
	}
}

// TestLaunchAsksForTheRequestedTemplateVersion is the seam: a version parsed
// off the URL and never handed to CreateFleet is a knob that reads as
// configured and launches the default machine anyway — the exact failure the
// capacity= default was written to avoid.
func TestLaunchAsksForTheRequestedTemplateVersion(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde?version=7")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"burst": worker})

	_, err = leases.Resolve(context.Background(), "burst")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.fleets) != 1 {
		t.Fatalf("fleets = %d, want one", len(fake.fleets))
	}

	spec := fake.fleets[0].LaunchTemplateConfigs[0].LaunchTemplateSpecification
	if aws.ToString(spec.Version) != "7" {
		t.Errorf("fleet version = %q, want the version the mapping named", aws.ToString(spec.Version))
	}
}

// TestLaunchDefaultsToTheBlessedTemplateVersion pins the unstated case:
// $Default, never $Latest, because $Latest means someone editing a template
// changes what every job runs on without touching a pipeline.
func TestLaunchDefaultsToTheBlessedTemplateVersion(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"burst": worker})

	_, err = leases.Resolve(context.Background(), "burst")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	spec := fake.fleets[0].LaunchTemplateConfigs[0].LaunchTemplateSpecification
	if aws.ToString(spec.Version) != "$Default" {
		t.Errorf("fleet version = %q, want $Default", aws.ToString(spec.Version))
	}
}

// TestLaunchWaitsForAnInstanceEC2CannotSeeYet is the launch rung against EC2's
// consistency model, which a real fleet caught and no fake had.
//
// CreateFleet returns an instance id, and DescribeInstances then answers
// InvalidInstanceID.NotFound for a few seconds — the id is real, the replica
// has not caught up. Read as a hard error, the launch rung fails every time
// before it ever dials, which is exactly what it did: the rung had never once
// worked against real AWS.
//
// Sibling of the parked rung's stopped-state lag; same cause, different API.
func TestLaunchWaitsForAnInstanceEC2CannotSeeYet(t *testing.T) {
	fake := &fakeEC2{notFoundBefore: 1}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"burst": worker})

	resolved, err := leases.Resolve(context.Background(), "burst")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if resolved.Instance != "i-0faced0123456789" {
		t.Errorf("resolved instance = %q, want the launched one", resolved.Instance)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.describes < 2 {
		t.Errorf("describes = %d, want the not-found answer to have been retried", fake.describes)
	}

	// It must NOT have thrown the machine away: terminating an instance EC2
	// merely had not indexed yet is how a launch rung leaks money.
	if len(fake.terminated) != 0 {
		t.Errorf("terminated = %v, want the instance kept", fake.terminated)
	}
}

// TestAbandonedMachineIsStillReleasedAtJobEnd is the spot stop/hibernate
// leak.
//
// A spot instance-action is one of terminate, stop or hibernate, and steps
// treats all three as terminal — correctly, since all three mean stop using
// this machine. But only terminate destroys it. Under
// InstanceInterruptionBehavior=stop the instance is STOPPED and stays alive,
// so dropping the release closure meant nothing ever called
// TerminateInstances and the instance plus its EBS root volume billed
// indefinitely, with nothing left that would look for them.
//
// The release stays, but stays DEFERRED to the job's end — which is the other
// half of why it was dropped: a sibling step may still be finishing inside
// the two-minute grace, and releasing on the spot would cut that to zero.
// Job end is after the sibling, by construction.
func TestAbandonedMachineIsStillReleasedAtJobEnd(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewLeases(map[string]Worker{"burst": worker})

	resolved, err := leases.Resolve(context.Background(), "burst")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	// AWS said it is taking the machine; the step is re-placed elsewhere.
	leases.Abandon("burst", resolved)

	// The next step on the tag must get a FRESH machine, not the doomed one.
	again, err := leases.Resolve(context.Background(), "burst")
	if err != nil {
		t.Fatalf("Resolve after abandon: %v", err)
	}

	fake.mu.Lock()
	fleets := len(fake.fleets)
	fake.mu.Unlock()

	if fleets != 2 {
		t.Errorf("fleets = %d, want a fresh machine acquired after the abandon", fleets)
	}

	err = leases.ReleaseAll(context.Background())
	if err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	// Both: the abandoned one AND the replacement. Terminating an instance
	// AWS already terminated is a no-op, so the redundant call on a genuine
	// terminate costs nothing — while omitting it on a stop bills forever.
	if len(fake.terminated) != 2 {
		t.Errorf("terminated = %v, want both the abandoned machine and its replacement", fake.terminated)
	}

	_ = again
}

// A machine is retired only because AWS said it is taking it, so keeping it warm for ?idle= would bill for a machine being destroyed — on a SHARED registry, where the window is otherwise honoured.
func TestRetiredMachineIsReleasedWithoutWaitingOutItsIdleWindow(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://stopped/i-0abc123def456789?idle=1h")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewRegistry("").Leases(map[string]Worker{"box": worker})

	resolved, err := leases.Resolve(context.Background(), "box")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	// AWS said it is taking the machine.
	leases.Abandon("box", resolved)

	started := time.Now()

	err = leases.ReleaseAll(context.Background())
	if err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}

	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("ReleaseAll took %s — it waited out ?idle= on a machine being reclaimed", elapsed)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.stopped) != 1 {
		t.Errorf("stopped = %v, want the retired machine given back", fake.stopped)
	}
}

// TestLaunchTagsTheInstanceItCreates pins that the labels ride in the fleet
// request itself — a CreateTags afterwards leaves a crash window with an
// untagged machine billing — and that the transcript names the hash before
// the launch, the only trace a crash mid-CreateFleet leaves.
func TestLaunchTagsTheInstanceItCreates(t *testing.T) {
	fake := &fakeEC2{}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde?capacity=spot")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	var notes bytes.Buffer

	ctx := events.WithOutput(context.Background(), events.Output{Stdout: &notes})

	_, err = NewLeases(map[string]Worker{"burst": worker}).Resolve(ctx, "burst")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	specs := fake.fleets[0].TagSpecifications
	if len(specs) != 1 || specs[0].ResourceType != ec2types.ResourceTypeInstance {
		t.Fatalf("tag specifications = %+v, want exactly one for the instance", specs)
	}

	tags := map[string]string{}
	for _, tag := range specs[0].Tags {
		tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}

	want := worker.launchLabels()
	want[labelLaunch] = aws.ToString(fake.fleets[0].ClientToken)

	if !maps.Equal(tags, want) || tags[labelPid] != strconv.Itoa(os.Getpid()) {
		t.Errorf("tags = %v, want %v", tags, want)
	}

	pre := "worker " + worker.URL + ": launching from template lt-0def4567890abcde (steps-worker=" + want[labelWorker] + ")"
	if !strings.Contains(notes.String(), pre) {
		t.Errorf("notes = %q, want %q before the launch", notes.String(), pre)
	}
}

// TestLaunchCancelledMidFleetTerminatesTheInstance is the caller leaving
// while AWS is creating the machine. The SDK would abort the call and hand
// back an error with no instance id, so nothing could ever terminate what AWS
// had already accepted: the fleet must outlive the caller, and the machine it
// made must then be given back rather than handed to a caller that is gone.
func TestLaunchCancelledMidFleetTerminatesTheInstance(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fake := &fakeEC2{onFleet: func(fleetCtx context.Context) error {
		cancel()

		if _, ok := fleetCtx.Deadline(); !ok {
			t.Error("CreateFleet ran with no deadline; want it bounded by acquireTimeout")
		}

		return fleetCtx.Err()
	}}

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	var logs bytes.Buffer

	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	_, release, err := launchInstance(ctx, fake, worker)
	if err == nil {
		t.Fatal("a launch whose caller left was handed back as usable")
	}

	if release != nil {
		t.Error("a launch whose caller left returned a release; the machine is already given back")
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.terminated) != 1 || fake.terminated[0] != "i-0faced0123456789" {
		t.Errorf("terminated = %v, want the instance the abandoned fleet made", fake.terminated)
	}

	if !strings.Contains(logs.String(), "i-0faced0123456789") {
		t.Errorf("logs = %q, want the acquired instance named", logs.String())
	}
}

// TestLaunchWhoseAnswerWasLostTerminatesTheInstance is CreateFleet failing
// after AWS launched the machine — the bound expiring, the connection dropping
// on the way back. No id comes back, so the launch's own tag is the only way
// to the machine, and it must be found and terminated rather than left
// billing. Hidden from the first search, as a tag search reads a replica that
// may not have seen the launch yet.
func TestLaunchWhoseAnswerWasLostTerminatesTheInstance(t *testing.T) {
	lost := &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
	fake := &fakeEC2{fleetLostAnswer: lost, hiddenFor: 1}
	shrinkAcquireWaits(t)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	var logs bytes.Buffer

	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, release, err := launchInstance(ctx, fake, worker)
	if !errors.Is(err, lost) {
		t.Fatalf("err = %v, want CreateFleet's own error surfaced", err)
	}

	if release != nil {
		t.Error("a launch with no answer returned a release")
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.terminated) != 1 || fake.terminated[0] != "i-0lost0123456789" {
		t.Errorf("terminated = %v, want the instance the lost answer launched", fake.terminated)
	}

	token := aws.ToString(fake.fleets[0].ClientToken)
	if fake.launched["i-0lost0123456789"][labelLaunch] != token {
		t.Errorf("launch tag = %q, want the request's ClientToken %q", fake.launched["i-0lost0123456789"][labelLaunch], token)
	}

	if !strings.Contains(logs.String(), "i-0lost0123456789") {
		t.Errorf("logs = %q, want the recovered instance named", logs.String())
	}
}

// TestLaunchRefusedTerminatesNothing is AWS saying no: a client fault means
// the request was refused, so nothing launched and there is nothing to look
// for — a search would only hold the refusal back from the caller.
func TestLaunchRefusedTerminatesNothing(t *testing.T) {
	refused := &smithy.GenericAPIError{Code: "InvalidLaunchTemplateId.NotFound", Message: "no such template", Fault: smithy.FaultClient}
	fake := &fakeEC2{onFleet: func(context.Context) error { return refused }}
	shrinkAcquireWaits(t)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	_, release, err := launchInstance(context.Background(), fake, worker)
	if !errors.Is(err, refused) || release != nil {
		t.Fatalf("err = %v, release = %v; want the refusal surfaced and no release", err, release != nil)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.terminated) != 0 || fake.searches != 0 {
		t.Errorf("terminated = %v after %d searches, want a refusal left alone", fake.terminated, fake.searches)
	}
}

// TestLaunchLostWithNothingLaunchedTerminatesNothing is the same lost answer
// for a request AWS never acted on: the search comes back empty however long
// it looks, nothing is terminated, and the tag it searched for is logged so a
// launch that lands after the search gave up is still findable.
func TestLaunchLostWithNothingLaunchedTerminatesNothing(t *testing.T) {
	lost := context.DeadlineExceeded
	fake := &fakeEC2{onFleet: func(context.Context) error { return lost }}
	shrinkAcquireWaits(t)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	var logs bytes.Buffer

	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	_, _, err = launchInstance(context.Background(), fake, worker)
	if !errors.Is(err, lost) {
		t.Fatalf("err = %v, want CreateFleet's own error surfaced", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.terminated) != 0 {
		t.Errorf("terminated = %v, want nothing", fake.terminated)
	}

	if fake.searches < 2 {
		t.Errorf("searched %d times, want the search to outlast one lagging replica", fake.searches)
	}

	token := aws.ToString(fake.fleets[0].ClientToken)
	if !strings.Contains(logs.String(), token) {
		t.Errorf("logs = %q, want the launch tag %q named", logs.String(), token)
	}
}

// flakyFleetClient is the real SDK client, retrying without backoff, against
// an EC2 query API that answers every other CreateFleet with a 500 — plus the
// ClientToken each CreateFleet carried, read once the server is closed, which
// waits out its handlers.
func flakyFleetClient(t *testing.T) (ec2API, func() []string) {
	t.Helper()

	var tokens []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := r.ParseForm()
		if err != nil {
			t.Errorf("ParseForm: %v", err)
		}

		switch r.Form.Get("Action") {
		case "CreateFleet":
			tokens = append(tokens, r.Form.Get("ClientToken"))

			if len(tokens)%2 == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `<Response><Errors><Error><Code>InternalError</Code><Message>lost</Message></Error></Errors><RequestID>r</RequestID></Response>`)

				return
			}

			_, _ = io.WriteString(w, `<CreateFleetResponse><requestId>r</requestId><fleetId>fleet-1</fleetId>`+
				`<fleetInstanceSet><item><instanceIds><item>i-0faced0123456789</item></instanceIds></item></fleetInstanceSet></CreateFleetResponse>`)
		case "DescribeInstances":
			_, _ = io.WriteString(w, `<DescribeInstancesResponse><requestId>r</requestId><reservationSet><item><instancesSet><item>`+
				`<instanceId>i-0faced0123456789</instanceId><instanceState><code>16</code><name>running</name></instanceState>`+
				`</item></instancesSet></item></reservationSet></DescribeInstancesResponse>`)
		default:
			t.Errorf("unexpected action %q", r.Form.Get("Action"))
		}
	}))
	t.Cleanup(server.Close)

	client := ec2.New(ec2.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(server.URL),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "fake"}, nil
		}),
		Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
			o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
		}),
	})

	return newEC2Funcs(client), func() []string {
		server.Close()

		return tokens
	}
}

// TestLaunchSendsOneClientTokenPerAttempt drives the real SDK client against
// a CreateFleet that fails its first answer. The token is what makes AWS treat
// the SDK's retry as the same request rather than a second machine, so it has
// to survive the retry unchanged — and it must differ between two launches,
// or AWS would hand the second launch the first one's machine.
func TestLaunchSendsOneClientTokenPerAttempt(t *testing.T) {
	api, tokensSeen := flakyFleetClient(t)

	worker, err := ParseWorker("aws://launch/lt-0def4567890abcde")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	for range 2 {
		_, _, err = launchInstance(context.Background(), api, worker)
		if err != nil {
			t.Fatalf("launchInstance: %v", err)
		}
	}

	tokens := tokensSeen()

	if len(tokens) != 4 {
		t.Fatalf("CreateFleet was asked %d times, want a failure and a retry per launch", len(tokens))
	}

	// The SDK fills in a random token of its own when none is given, which
	// would satisfy every check below; the worker's label is how this test
	// knows the token is the one launchInstance chose.
	prefix := worker.launchLabels()[labelWorker] + "-"

	malformed := slices.IndexFunc(tokens, func(token string) bool {
		return !strings.HasPrefix(token, prefix) || len(token) > 64
	})
	if malformed >= 0 {
		t.Fatalf("ClientToken = %q, want at most 64 characters starting %q", tokens[malformed], prefix)
	}

	if tokens[0] != tokens[1] || tokens[2] != tokens[3] {
		t.Errorf("tokens = %v, want a retry to repeat its attempt's token", tokens)
	}

	if tokens[0] == tokens[2] {
		t.Errorf("tokens = %v, want two launches to send different tokens", tokens)
	}
}

// An operator's mistyped aws://stopped/ id fails on the first describe, naming the id, rather than polling the whole acquireTimeout as if it were EC2 lag.
func TestParkedRungRefusesAnInstanceEC2DoesNotKnow(t *testing.T) {
	fake := &fakeEC2{missing: true}
	seamEC2(t, fake)

	worker, err := ParseWorker("aws://stopped/i-0deadbeef0000000?idle=0")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	_, _, err = acquire(context.Background(), worker)
	if err == nil {
		t.Fatal("an instance EC2 does not know was acquired")
	}

	if !errors.Is(err, ErrWorker) || !strings.Contains(err.Error(), "i-0deadbeef0000000") {
		t.Errorf("error = %v, want a worker error naming the instance", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if fake.probes != 1 || len(fake.started) != 0 || len(fake.calls) != 0 {
		t.Errorf("probes = %d, started = %v, calls = %v; want one describe and nothing else", fake.probes, fake.started, fake.calls)
	}
}

// The daemon terminal is slog only, so a machine EC2 bills for has to be named there and not only in the run transcript: the launch token before CreateFleet, the instance id once known, and the instance a parked start is about to start. Under the step's context, so the run's own attrs ride along.
func TestEC2AcquisitionsAreLogged(t *testing.T) {
	var logged bytes.Buffer

	previous := slog.Default()
	slog.SetDefault(slog.New(events.LogHandler(slog.NewTextHandler(&logged, nil))))

	t.Cleanup(func() { slog.SetDefault(previous) })

	fake := &fakeEC2{}
	seamEC2(t, fake)

	ctx := events.WithLogAttrs(context.Background(), "run", "run-42")

	for _, raw := range []string{"aws://stopped/i-0abc123def456789?idle=0", "aws://launch/lt-0def4567890abcde"} {
		worker, err := ParseWorker(raw)
		if err != nil {
			t.Fatalf("ParseWorker(%q): %v", raw, err)
		}

		_, release, err := acquire(ctx, worker)
		if err != nil {
			t.Fatalf("acquire(%q): %v", raw, err)
		}

		if release != nil {
			_ = release(context.Background())
		}
	}

	fake.mu.Lock()
	token := aws.ToString(fake.fleets[0].ClientToken)
	fake.mu.Unlock()

	lines := strings.Split(logged.String(), "\n")

	for _, want := range [][]string{
		{"msg=worker.launching", "launch_token=" + token, "run=run-42"},
		{"msg=worker.launched", "instance=i-0faced0123456789", "launch_token=" + token, "run=run-42"},
		{"msg=worker.starting", "instance=i-0abc123def456789", "run=run-42"},
	} {
		found := slices.ContainsFunc(lines, func(line string) bool {
			return !slices.ContainsFunc(want, func(part string) bool { return !strings.Contains(line, part) })
		})
		if !found {
			t.Errorf("no log line with %v in:\n%s", want, logged.String())
		}
	}
}
