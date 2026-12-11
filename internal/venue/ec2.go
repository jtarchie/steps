package venue

// The acquisition ladder: workers that do not exist when a step asks for one.
//
// Three rungs share the aws:// scheme, in ascending order of how much steps
// has to do before there is a machine to dial:
//
//	aws://i-0abc123          a running instance — dial it
//	aws://stopped/i-0abc123  a parked instance — start it, dial it, stop it
//	aws://launch/lt-0def456  no instance — launch one, dial it, terminate it
//
// The launch template owns the ENTIRE EC2 vocabulary: AMI, instance type and
// its overrides, subnet, security groups, instance profile, spot options,
// user data. steps grows no EC2 configuration surface at all, which is why
// the only knobs here are the two that describe how steps itself behaves —
// which capacity to ask for, and how long to hold a parked machine.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/jtarchie/steps/internal/events"
)

// ec2API is the slice of EC2 this package uses, declared so a test can stand
// in for it without an account.
type ec2API interface {
	StartInstances(ctx context.Context, in *ec2.StartInstancesInput, opts ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error)
	StopInstances(ctx context.Context, in *ec2.StopInstancesInput, opts ...func(*ec2.Options)) (*ec2.StopInstancesOutput, error)
	TerminateInstances(ctx context.Context, in *ec2.TerminateInstancesInput, opts ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error)
	DescribeInstances(ctx context.Context, in *ec2.DescribeInstancesInput, opts ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
	CreateFleet(ctx context.Context, in *ec2.CreateFleetInput, opts ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error)
	CreateTags(ctx context.Context, in *ec2.CreateTagsInput, opts ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
	DeleteTags(ctx context.Context, in *ec2.DeleteTagsInput, opts ...func(*ec2.Options)) (*ec2.DeleteTagsOutput, error)
}

// ec2For builds the EC2 client for a worker.
//
// A package variable for the same reason ssmAPIFor is one: acquiring a
// machine is the part of this feature that cannot be exercised without an AWS
// account, so it is the part a test has to be able to stand in for.
//
//nolint:gochecknoglobals // a test seam for a control plane, documented above
var ec2For = func(ctx context.Context, worker Worker) (ec2API, error) {
	cfg, err := awsConfigFor(ctx, worker)
	if err != nil {
		return nil, err
	}

	return newEC2Funcs(ec2.NewFromConfig(cfg)), nil
}

// errNoCapacity is a launch that produced no instance.
var errNoCapacity = errors.New("no capacity for the requested worker")

// acquireEC2 is acquire for the aws:// rungs.
func acquireEC2(ctx context.Context, worker Worker) (Worker, func(context.Context) error, error) {
	api, err := ec2For(ctx, worker)
	if err != nil {
		return Worker{}, nil, err
	}

	switch worker.Rung {
	case RungStopped:
		return startParked(ctx, api, worker)
	case RungLaunch:
		return launchInstance(ctx, api, worker)
	case RungStatic:
		return worker, nil, nil
	default:
		return Worker{}, nil, fmt.Errorf("%w %q: unknown acquisition rung %q", ErrWorker, worker.URL, worker.Rung)
	}
}

// startParked starts a stopped instance and parks it again when the job is
// done with it.
func startParked(ctx context.Context, api ec2API, worker Worker) (Worker, func(context.Context) error, error) {
	// A previous park may still be settling — release returns once StopInstances is ACCEPTED, and EC2 refuses to start a `stopping` instance.
	state, err := awaitParkComplete(ctx, api, worker)
	if err != nil {
		return Worker{}, nil, err
	}

	if state == ec2types.InstanceStateNameRunning || state == ec2types.InstanceStateNamePending {
		return adoptRunning(ctx, api, worker)
	}

	// Tagged BEFORE the start, so a crash between the two leaves a stopped machine whose stamp no later start time will match.
	tagged := tagEC2(ctx, api, worker, worker.Instance)
	park := parkEC2(api, worker, worker.Instance, tagged)

	slog.InfoContext(ctx, "worker.starting", "worker", worker.URL, "instance", worker.Instance)

	_, err = api.StartInstances(ctx, &ec2.StartInstancesInput{InstanceIds: []string{worker.Instance}})
	if err != nil {
		if refused(err) {
			// Untagged but not stopped: a refused start may be somebody else's start racing this one.
			if tagged {
				untagCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
				untagEC2(api, worker, worker.Instance)(untagCtx)
				cancel()
			}
		} else {
			// AWS may have ACCEPTED a start whose answer was lost, cancelled or timed out: parked again under its own context, as GCE does.
			//nolint:contextcheck // deliberately not the caller's context: its being cancelled is the likeliest reason to be here
			cleanupAfterFailure(worker, worker.Instance, "venue.stop_failed", park)
		}

		return Worker{}, nil, fmt.Errorf("starting %s for %q: %w", worker.Instance, worker.URL, err)
	}

	err = waitForRunning(ctx, api, worker, worker.Instance, ec2types.InstanceStateNameStopped)
	if err != nil {
		// A machine this end started and cannot use is still a machine somebody is paying for, and nothing later will stop it: the lease records no release on a failed acquire.
		//nolint:contextcheck // deliberately not the caller's context: its being cancelled is the likeliest reason to be here
		cleanupAfterFailure(worker, worker.Instance, "venue.stop_failed", park)

		return Worker{}, nil, err
	}

	release := cleanupRelease(worker, worker.Instance, "stopping", "parked", park)

	events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: started %s", worker.URL, worker.Instance))

	return worker.asStatic(worker.Instance), release, nil
}

// adoptRunning gives no release unless this daemon's stamp says it started the machine, because one steps did not start may be anybody's work in progress — and says so aloud, because an instance nobody stops is one somebody has to find.
func adoptRunning(ctx context.Context, api ec2API, worker Worker) (Worker, func(context.Context) error, error) {
	err := waitForRunning(ctx, api, worker, worker.Instance, "")
	if err != nil {
		return Worker{}, nil, err
	}

	if ec2Owns(ctx, api, worker) {
		noteReclaimed(ctx, worker)

		return worker.asStatic(worker.Instance), cleanupRelease(worker, worker.Instance, "stopping", "parked", parkEC2(api, worker, worker.Instance, true)), nil
	}

	noteAdopted(ctx, worker)

	return worker.asStatic(worker.Instance), nil, nil
}

// ec2Owns reads a describe failure as "not ours", the side that leaves a machine running rather than stopping somebody's.
func ec2Owns(ctx context.Context, api ec2API, worker Worker) bool {
	if ownerOf(ctx) == "" {
		return false
	}

	out, err := api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{worker.Instance}})
	if err != nil {
		return false
	}

	for _, instance := range ec2Owned(out) {
		if _, ours := ownedBy(ownerOf(ctx), instance.stamp, instance.started); ours {
			return true
		}
	}

	return false
}

// ec2Owned reads every described instance's stamp and last start; LaunchTime is EC2's LAST start, reset by each StartInstances.
func ec2Owned(out *ec2.DescribeInstancesOutput) []ownedInstance {
	var owned []ownedInstance

	for _, reservation := range out.Reservations {
		for _, instance := range reservation.Instances {
			tags := map[string]string{}
			for _, tag := range instance.Tags {
				tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
			}

			if stamped, ok := tags[labelOwner]; ok {
				// aws: tags are EC2's own, written at launch from a template; no principal can set one.
				owned = append(owned, ownedInstance{name: aws.ToString(instance.InstanceId), stamp: stamped, started: aws.ToTime(instance.LaunchTime), template: tags["aws:ec2launchtemplate:id"]})
			}
		}
	}

	return owned
}

// tagEC2 stamps a parked instance as this daemon's, reporting whether it did.
func tagEC2(ctx context.Context, api ec2API, worker Worker, instance string) bool {
	owner := ownerOf(ctx)
	if owner == "" {
		return false
	}

	_, err := api.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{instance},
		Tags:      []ec2types.Tag{{Key: aws.String(labelOwner), Value: aws.String(stamp(owner, RungStopped, time.Now()))}},
	})
	if err != nil {
		ownerTagFailed(ctx, worker, instance, "tagging", err, ec2Denied(err))

		return false
	}

	return true
}

// parkEC2 is the give-back for a parked instance, untagging first when it was tagged.
func parkEC2(api ec2API, worker Worker, instance string, tagged bool) func(context.Context) error {
	stop := stopEC2(api, instance)
	if !tagged {
		return stop
	}

	return untagThen(untagEC2(api, worker, instance), stop)
}

func untagEC2(api ec2API, worker Worker, instance string) func(context.Context) {
	return func(ctx context.Context) {
		_, err := api.DeleteTags(ctx, &ec2.DeleteTagsInput{Resources: []string{instance}, Tags: []ec2types.Tag{{Key: aws.String(labelOwner)}}})
		if err != nil {
			ownerTagFailed(ctx, worker, instance, "untagging", err, ec2Denied(err))
		}
	}
}

// ec2Denied is IAM refusing the call, by code rather than message.
func ec2Denied(err error) bool {
	var apiErr smithy.APIError

	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "UnauthorizedOperation"
}

// sweepEC2 is the startup sweep at one worker's region.
func sweepEC2(ctx context.Context, owner string, worker Worker, workers []Worker) error {
	parked, templates := sweepScope(workers)

	api, err := ec2For(ctx, worker)
	if err != nil {
		return err
	}

	return sweep(ctx, owner, sweepTarget{
		worker:   worker,
		parked:   parked,
		launched: func(one ownedInstance) bool { return templates[one.template] },
		list: func(ctx context.Context) ([]ownedInstance, error) {
			input := &ec2.DescribeInstancesInput{Filters: []ec2types.Filter{
				{Name: aws.String("tag-key"), Values: []string{labelOwner}},
				{Name: aws.String("instance-state-name"), Values: []string{"pending", "running"}},
			}}

			var owned []ownedInstance

			for {
				out, err := api.DescribeInstances(ctx, input)
				if err != nil {
					return nil, err //nolint:wrapcheck // sweep names the worker
				}

				owned = append(owned, ec2Owned(out)...)

				if aws.ToString(out.NextToken) == "" {
					return owned, nil
				}

				input.NextToken = out.NextToken
			}
		},
		park:   func(name string) func(context.Context) error { return parkEC2(api, worker, name, true) },
		remove: func(name string) func(context.Context) error { return terminateEC2(api, name) },
	})
}

func stopEC2(api ec2API, instance string) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := api.StopInstances(ctx, &ec2.StopInstancesInput{InstanceIds: []string{instance}})

		return err //nolint:wrapcheck // the caller names the instance and the worker
	}
}

// launchInstance creates one instance from a launch template and terminates
// it when the job ends.
func launchInstance(ctx context.Context, api ec2API, worker Worker) (Worker, func(context.Context) error, error) {
	labels := worker.launchLabels()

	// Said BEFORE the money is spent, as gceLaunch does: EC2 chooses the id, so a crash past CreateFleet leaves this label as the transcript's only way to the machine.
	events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: launching from template %s (%s=%s)",
		worker.URL, worker.Template, labelWorker, labels[labelWorker]))

	if owner := ownerOf(ctx); owner != "" {
		labels[labelOwner] = stamp(owner, RungLaunch, time.Now())
	}

	instance, token, reason, err := requestFleet(ctx, api, worker, labels)
	if err != nil {
		return Worker{}, nil, err
	}

	// A second request, because an instant fleet never substitutes on-demand for a spot target: measured, the one-request shape failed as capacity=spot does. Only after an ANSWER with no instance: a lost answer may have launched one.
	if instance == "" && worker.Capacity == CapacitySpotThenOD && ctx.Err() == nil {
		events.Note(ctx, events.NoteWarn, fmt.Sprintf("worker %s: spot had none (%s), launching on-demand", worker.URL, reason))

		onDemand := worker
		onDemand.Capacity = CapacityOnDemand

		var odReason string

		instance, token, odReason, err = requestFleet(ctx, api, onDemand, labels)
		if err != nil {
			return Worker{}, nil, err
		}

		reason = "spot: " + reason + "; on-demand: " + odReason
	}

	if instance == "" {
		return Worker{}, nil, fmt.Errorf("%w %q: %s", errNoCapacity, worker.URL, reason)
	}

	slog.InfoContext(ctx, "worker.launched", "worker", worker.URL, "instance", instance, "launch_token", token)

	if ctx.Err() != nil {
		slog.WarnContext(ctx, "venue.launch_abandoned", "instance", instance, "worker", worker.URL, "error", ctx.Err())
		//nolint:contextcheck // as cleanupAfterFailure: the caller's context is the problem
		terminateInstance(api, worker, instance)

		return Worker{}, nil, fmt.Errorf("launching a worker for %q: %w", worker.URL, ctx.Err())
	}

	// No state to leave: a fleet's instance did not exist a moment ago.
	err = waitForRunning(ctx, api, worker, instance, "")
	if err != nil {
		// Terminated rather than left behind: a machine this end cannot use
		// is still a machine somebody is paying for. Its own context, because
		// the likeliest reason to be here is the caller's being cancelled —
		// and a terminate the SDK aborts before it reaches AWS leaves a
		// billing instance nothing will ever look for.
		//nolint:contextcheck // as cleanupAfterFailure: the caller's context may be the problem
		terminateInstance(api, worker, instance)

		return Worker{}, nil, err
	}

	release := cleanupRelease(worker, instance, "terminating", "terminated", terminateEC2(api, instance))

	events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: launched %s", worker.URL, instance))

	return worker.asStatic(instance), release, nil
}

// requestFleet sends one fleet request under its own token, and answers the
// instance or EC2's reason there is none. An error is a request AWS refused or
// one whose answer was lost, the second already searched for and terminated.
func requestFleet(ctx context.Context, api ec2API, worker Worker, labels map[string]string) (string, string, string, error) {
	// A token per request: one reused with other parameters is IdempotentParameterMismatch.
	token := launchToken(labels)
	labels[labelLaunch] = token

	// The token is the steps-launch tag a lost answer's machine carries, so this line is how an operator finds one.
	slog.InfoContext(ctx, "worker.launching", "worker", worker.URL, "template", worker.Template, "capacity", worker.Capacity, "launch_token", token)

	request := fleetRequest(worker, labels)
	request.ClientToken = aws.String(token)

	// Not the caller's context: cancelled once AWS has accepted, the SDK
	// returns an error and no instance id, leaving a billing machine nothing
	// can name. Bounded instead, and the caller checked once the id is known.
	fleetCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acquireTimeout)
	defer cancel()

	out, err := api.CreateFleet(fleetCtx, request)
	if err != nil {
		if !refused(err) {
			//nolint:contextcheck // as cleanupAfterFailure: the caller's context may be the problem
			terminateLostLaunch(api, worker, token)
		}

		return "", token, "", fmt.Errorf("launching a worker for %q: %w", worker.URL, err)
	}

	return firstFleetInstance(out), token, fleetErrors(out), nil
}

// launchToken is CreateFleet's idempotency key: one per launch, so the SDK's
// retry of a request whose answer was lost is the same launch rather than a
// second machine, while the next launch is never answered with this one's.
func launchToken(labels map[string]string) string {
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)

	return labels[labelWorker] + "-" + hex.EncodeToString(nonce)
}

// labelLaunch tags an instance with its launch's ClientToken, the one value
// unique to a launch: the other labels are shared by every launch of a worker
// from this process, so a search by them could terminate a sibling's machine.
const labelLaunch = "steps-launch"

// lostLaunchSearches is how many acquirePoll-spaced searches a lost launch
// gets, because a tag search reads a replica that lags a launch it has not
// yet seen.
const lostLaunchSearches = 12

// refused reports whether AWS answered CreateFleet with a client fault, which
// is a request it refused rather than one it may have acted on.
func refused(err error) bool {
	var apiErr smithy.APIError

	return errors.As(err, &apiErr) && apiErr.ErrorFault() == smithy.FaultClient
}

// terminateLostLaunch finds and terminates what a CreateFleet with no answer
// launched.
//
// Searched by tag rather than re-sent with the same ClientToken: AWS documents
// a retry of a request that COMPLETED, not what a re-send returns while the
// original is in flight or after it failed, nor how long a token is kept.
func terminateLostLaunch(api ec2API, worker Worker, token string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	ticker := time.NewTicker(acquirePoll)
	defer ticker.Stop()

	input := &ec2.DescribeInstancesInput{Filters: []ec2types.Filter{
		{Name: aws.String("tag:" + labelLaunch), Values: []string{token}},
		{Name: aws.String("instance-state-name"), Values: []string{"pending", "running", "stopping", "stopped"}},
	}}

search:
	for range lostLaunchSearches {
		out, err := api.DescribeInstances(ctx, input)
		if err != nil {
			slog.Warn("venue.lost_launch_search_failed", labelLaunch, token, "worker", worker.URL, "error", err)
		}

		if ids := describedIDs(out); len(ids) > 0 {
			slog.Warn("venue.lost_launch_terminated", labelLaunch, token, "worker", worker.URL, "instances", ids)

			for _, id := range ids {
				terminateInstance(api, worker, id)
			}

			return
		}

		select {
		case <-ctx.Done():
			break search
		case <-ticker.C:
		}
	}

	slog.Warn("venue.lost_launch_not_found", labelLaunch, token, "worker", worker.URL,
		"advice", "if an instance carries this tag, nothing will terminate it")
}

// describedIDs lists the instances a describe response names.
func describedIDs(out *ec2.DescribeInstancesOutput) []string {
	var ids []string

	if out == nil {
		return ids
	}

	for _, reservation := range out.Reservations {
		for _, instance := range reservation.Instances {
			ids = append(ids, aws.ToString(instance.InstanceId))
		}
	}

	return ids
}

// terminateInstance is the best-effort give-back for a machine that should not exist at
// all once this end cannot use it.
func terminateInstance(api ec2API, worker Worker, instance string) {
	cleanupAfterFailure(worker, instance, "venue.terminate_failed", terminateEC2(api, instance))
}

func terminateEC2(api ec2API, instance string) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := api.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: []string{instance}})
		if err != nil {
			return err //nolint:wrapcheck // the caller names the instance and the worker
		}

		// Only a terminate forgets: a stop or park reuses the same id, whose install memory still holds.
		awsInstalled.Delete(instance)
		awsInstalling.Delete(instance)

		return nil
	}
}

// fleetRequest asks for exactly one instance from the worker's template.
//
// CreateFleet in `instant` mode rather than RunInstances, because it answers
// in one call with an instance or EC2's reason there is none, and is the call
// that can diversify instance types. It does not fall back from spot to
// on-demand: that is launchInstance's second request.
//
// The labels ride IN the request, never a CreateTags after it: a separate call
// leaves a window where a crash strands an untagged, billing machine — the
// case the labels exist for — while a refused tag here refuses the launch.
func fleetRequest(worker Worker, labels map[string]string) *ec2.CreateFleetInput {
	tags := make([]ec2types.Tag, 0, len(labels))

	for _, key := range slices.Sorted(maps.Keys(labels)) {
		tags = append(tags, ec2types.Tag{Key: aws.String(key), Value: aws.String(labels[key])})
	}

	request := &ec2.CreateFleetInput{
		Type: ec2types.FleetTypeInstant,
		TagSpecifications: []ec2types.TagSpecification{{
			ResourceType: ec2types.ResourceTypeInstance,
			Tags:         tags,
		}},
		LaunchTemplateConfigs: []ec2types.FleetLaunchTemplateConfigRequest{{
			LaunchTemplateSpecification: &ec2types.FleetLaunchTemplateSpecificationRequest{
				LaunchTemplateId: aws.String(worker.Template),
				Version:          aws.String(worker.Version),
			},
		}},
		TargetCapacitySpecification: &ec2types.TargetCapacitySpecificationRequest{
			TotalTargetCapacity: aws.Int32(1),
		},
	}

	spot := &ec2types.SpotOptionsRequest{AllocationStrategy: ec2types.SpotAllocationStrategyPriceCapacityOptimized}

	switch worker.Capacity {
	case "":
		// Explicitly on-demand, not left to the service: AWS has no
		// "template decides" semantics for a fleet's capacity type, and an
		// omitted field silently defaulting somewhere is exactly the wrong
		// property for the knob that decides what a machine costs.
		request.TargetCapacitySpecification.DefaultTargetCapacityType = ec2types.DefaultTargetCapacityTypeOnDemand
		request.TargetCapacitySpecification.OnDemandTargetCapacity = aws.Int32(1)
	case CapacityOnDemand:
		request.TargetCapacitySpecification.DefaultTargetCapacityType = ec2types.DefaultTargetCapacityTypeOnDemand
		request.TargetCapacitySpecification.OnDemandTargetCapacity = aws.Int32(1)
	case CapacitySpot:
		request.TargetCapacitySpecification.DefaultTargetCapacityType = ec2types.DefaultTargetCapacityTypeSpot
		request.TargetCapacitySpecification.SpotTargetCapacity = aws.Int32(1)
		request.SpotOptions = spot
	case CapacitySpotThenOD:
		// The spot half only: launchInstance asks again as on-demand when this answers with nothing.
		request.TargetCapacitySpecification.DefaultTargetCapacityType = ec2types.DefaultTargetCapacityTypeSpot
		request.TargetCapacitySpecification.SpotTargetCapacity = aws.Int32(1)
		request.SpotOptions = spot
	}

	return request
}

// firstFleetInstance reads the one instance a fleet produced.
func firstFleetInstance(out *ec2.CreateFleetOutput) string {
	for _, instances := range out.Instances {
		for _, id := range instances.InstanceIds {
			return id
		}
	}

	return ""
}

// fleetErrors is what EC2 said about a fleet that produced nothing, which is
// the only account of an exhausted spot pool or a malformed template.
func fleetErrors(out *ec2.CreateFleetOutput) string {
	for _, failure := range out.Errors {
		if failure.ErrorMessage != nil {
			return aws.ToString(failure.ErrorMessage)
		}
	}

	return "EC2 returned no instance and no error"
}

// waitForRunning blocks until an instance is running, or says why it will not
// be.
//
// Running, not "passed its status checks": what has to be true is that the
// SSM agent can register, and asking EC2 to confirm reachability would add
// minutes to every acquisition. The dial that follows waits for the agent
// itself, in waitForManagedNode — a promise this comment made for a long time
// before anything kept it, which is why the launch rung never once worked
// against real AWS.
//
// leaving names the state the instance is departing, and is empty for a
// machine that did not exist a moment ago. It is what keeps the parked rung
// honest: DescribeInstances answers from a replica, so it reports "stopped"
// for a second or two AFTER StartInstances succeeded — read as terminal that
// fails the acquisition on its first poll and then stops the machine it just
// started. Tolerated only until the instance is seen to leave, so a start
// that silently did not take is still bounded by acquireTimeout, and a
// machine that goes back is terminal exactly as it was.
func waitForRunning(ctx context.Context, api ec2API, worker Worker, instance string, leaving ec2types.InstanceStateName) error {
	left := leaving == ""

	err := pollUntil(ctx, acquireTimeout, acquirePoll, func(ctx context.Context) (bool, error) {
		out, err := api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{instance}})
		if err != nil {
			return false, waitOutInvisible(worker, instance, err)
		}

		state := pollState(out)

		if !left {
			// Still reading the state it was asked to leave: a replica lagging
			// behind a StartInstances that already succeeded, not an answer.
			if state == leaving {
				return false, nil
			}

			left = true
		}

		return arrivedOrDead(state, worker, instance)
	})

	return waitingFor(err, worker, instance)
}

// awaitParkComplete reports the settled state because a running one is somebody else's machine, not one to start.
func awaitParkComplete(ctx context.Context, api ec2API, worker Worker) (ec2types.InstanceStateName, error) {
	var state ec2types.InstanceStateName

	err := pollUntil(ctx, acquireTimeout, acquirePoll, func(ctx context.Context) (bool, error) {
		out, err := api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{worker.Instance}})
		if notYetVisible(err) {
			// Final, not lag: the id is the operator's, of an instance that existed before this run, and EC2's not-yet-visible window follows only a create.
			return false, fmt.Errorf("%w %q: EC2 knows no instance %s — check the id, and that the credentials and region are the ones it lives in: %w", ErrWorker, worker.URL, worker.Instance, err)
		}

		if err != nil {
			return false, fmt.Errorf("waiting for %s for %q: %w", worker.Instance, worker.URL, err)
		}

		state = pollState(out)

		switch state {
		case ec2types.InstanceStateNameStopping, ec2types.InstanceStateNameShuttingDown:
		case ec2types.InstanceStateNamePending, ec2types.InstanceStateNameRunning,
			ec2types.InstanceStateNameStopped, ec2types.InstanceStateNameTerminated:
			// Settled either way: whether starting it can work is the next call's answer.
			return true, nil
		}

		return false, nil
	})
	if err != nil {
		return "", waitingFor(err, worker, worker.Instance)
	}

	return state, nil
}

// arrivedOrDead reads a polled state as one of the three answers this loop
// has: it is here, it is never coming, or keep waiting.
func arrivedOrDead(state ec2types.InstanceStateName, worker Worker, instance string) (bool, error) {
	switch state {
	case ec2types.InstanceStateNameRunning:
		return true, nil
	case ec2types.InstanceStateNameTerminated, ec2types.InstanceStateNameShuttingDown,
		ec2types.InstanceStateNameStopping, ec2types.InstanceStateNameStopped:
		// A machine going the other way is never going to arrive: an
		// eviction, or a hard-TTL shutdown that fired mid-acquisition.
		return false, fmt.Errorf("%w %q: %s went to %s while being acquired", ErrWorker, worker.URL, instance, state)
	case ec2types.InstanceStateNamePending:
	}

	return false, nil
}

// waitOutInvisible reads EC2's replica lag as "keep waiting", and gives back
// any error that was not lag.
//
// The same lag as the departing state waitForRunning tolerates, one step
// earlier: EC2 hands back an instance id from CreateFleet and then denies the
// instance exists for a few seconds. Tolerated for the whole acquireTimeout
// rather than only until the instance is first seen — every id that reaches
// here came from EC2 itself, CreateFleet's answer or one StartInstances
// already accepted, so lag is the only thing this can be. An operator's id
// never reaches here: awaitParkComplete describes it first and reads
// NotFound as final.
func waitOutInvisible(worker Worker, instance string, cause error) error {
	if !notYetVisible(cause) {
		return fmt.Errorf("waiting for %s for %q: %w", instance, worker.URL, cause)
	}

	return nil
}

// notYetVisible reports whether EC2 answered that an instance does not exist.
//
// By error CODE, never by message text: the message names the id and is
// phrased for a human, while the code is the contract. An instance that truly
// does not exist reports the same thing, which is why only an id EC2 itself
// just handed out is waited on.
func notYetVisible(err error) bool {
	var apiErr smithy.APIError

	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidInstanceID.NotFound"
}

// instanceState reads the one instance's state out of a describe response, ok false when it answered none: each caller decides what silence means.
func instanceState(out *ec2.DescribeInstancesOutput) (ec2types.InstanceStateName, bool) {
	if out == nil {
		return "", false
	}

	for _, reservation := range out.Reservations {
		for _, instance := range reservation.Instances {
			if instance.State != nil {
				return instance.State.Name, true
			}
		}
	}

	return "", false
}

// pollState is instanceState for a wait on an id EC2 handed out: silence is replica lag, so it reads as pending.
func pollState(out *ec2.DescribeInstancesOutput) ec2types.InstanceStateName {
	if state, ok := instanceState(out); ok {
		return state
	}

	return ec2types.InstanceStateNamePending
}
