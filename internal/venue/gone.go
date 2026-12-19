package venue

// The cloud's own word on a machine whose connection dropped with no reclaim notice heard: GCE can close the IAP relay before its metadata says anything (measured on the steps#225 bench), so the notice cannot be the only evidence a machine was taken.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/jtarchie/steps/internal/shell"
)

//nolint:gochecknoglobals // test seams: how long a status that lags the drop is waited for, and how often it is asked
var (
	goneWindow = 20 * time.Second
	goneEvery  = 4 * time.Second
	// gceReclaimLookback is how far back a reclaim operation still speaks for this drop: a simulated event was logged 30 seconds before the connection it ended dropped, and a real preemption's notice is about as long.
	gceReclaimLookback = 10 * time.Minute
)

// evictionOf classifies a command's error: an eviction when the worker heard its own reclaim notice or, for a session that was up, its cloud says the machine is going away. Either is remembered as the session's reclaim, so the lease lets the machine go.
func (s *plusSession) evictionOf(ctx context.Context, err error, up bool) error {
	reason, reclaimed := "", false
	if heard := s.drain.Load(); heard != nil {
		reason, reclaimed = *heard, true
	}

	// Not on a command that answered for itself, nor on a step being stopped: neither is the machine's doing.
	if up && !reclaimed && err != nil && !shell.IsExitError(err) && ctx.Err() == nil {
		reason, reclaimed = goneAway(ctx, s.worker)
		if reclaimed {
			s.drain.Store(&reason)
		}
	}

	return asEvictionOf(err, reason, reclaimed)
}

// evictionOfData is evictionOf for a command run under ExitAsData, whose signalled exit comes back as data with no error to classify. Nil leaves the data standing; like the error path, only the machine's own reclaim notice speaks for a command that exited.
func (s *plusSession) evictionOfData(ctx context.Context, cmd shell.Command, res shell.Result) error {
	if !cmd.ExitAsData || res.Code == 0 {
		return nil
	}

	err := s.evictionOf(ctx, &shell.ExitError{Command: cmd.Script, Venue: s.worker.String(), Code: res.Code}, true)
	if !errors.Is(err, ErrEvicted) {
		return nil
	}

	return err
}

// goneAway asks the worker's cloud whether its instance is being taken away, waiting out a status that has not caught up with the drop yet. Anything but the cloud's clear word is no, so a blip on a healthy machine stays the error it was.
func goneAway(ctx context.Context, worker Worker) (string, bool) {
	ask := goneAsk(worker)
	if ask == nil {
		return "", false
	}

	ctx, cancel := context.WithTimeout(ctx, goneWindow)
	defer cancel()

	for {
		reason, gone, _ := ask(ctx, worker)
		if gone {
			return reason, true
		}

		select {
		case <-ctx.Done():
			return "", false
		case <-time.After(goneEvery):
		}
	}
}

// cloudGone is the cloud's word, heard while reaching a machine, that it is gone. Not ErrEvicted itself: only a step's own first connection may be re-placed over it, never a pull from a holder or a redial.
type cloudGone struct{ reason string }

func (g cloudGone) Error() string { return g.reason }

// cloudAsked is a failure whose cloud was already asked about the machine and did not say gone, so asking again after it is one more call for the same answer.
type cloudAsked struct{ error }

func (a cloudAsked) Unwrap() error { return a.error }

// reclaimedNow asks once, for a machine kept warm with no connection to have dropped: nothing lags behind a drop, so there is nothing to wait out. err is no answer (a throttle, a refusal, the bound running out), which nothing may remember as "still running". DigitalOcean is asked here and not in goneAway: with no spot capacity, a drop mid-command on a droplet is almost never a deletion, and not worth goneWindow's wait.
func reclaimedNow(ctx context.Context, worker Worker) (string, bool, error) {
	ask := goneAsk(worker)
	if worker.Scheme == SchemeDO && worker.Instance != "" {
		ask = doGone
	}

	if ask == nil {
		return "", false, nil
	}

	ctx, cancel := context.WithTimeout(ctx, goneWindow)
	defer cancel()

	return ask(ctx, worker)
}

// goneAsk is how to ask a worker's cloud about its instance, nil when there is no control plane to ask: DO has no spot capacity, and the rest are machines steps never acquired.
func goneAsk(worker Worker) func(context.Context, Worker) (string, bool, error) {
	if worker.Instance == "" {
		return nil
	}

	switch worker.Scheme {
	case SchemeGCP:
		return gceGoneAway
	case SchemeAWS:
		return ec2GoneAway
	case SchemeLocal, SchemeSSH, SchemeDockerSSH, SchemeDO, SchemeFly:
		return nil
	}

	return nil
}

func gceGoneAway(ctx context.Context, worker Worker) (string, bool, error) {
	api, err := gceFor(ctx, worker)
	if err != nil {
		return "", false, err
	}

	project, zone, err := gcpLocation(ctx, worker)
	if err != nil {
		return "", false, err
	}

	// The operations log first: it names a reclaim at once, while the instance can read RUNNING for minutes after its guest went quiet.
	// Never before the instance's last start: a parked machine steps restarted after a preemption still has that preemption in the log, and it is the previous life's.
	since := time.Now().Add(-gceReclaimLookback)
	owned, ownerErr := api.Owner(ctx, project, zone, worker.Instance)
	if ownerErr == nil && owned.started.After(since) {
		since = owned.started
	}

	operation, err := api.Reclaimed(ctx, project, zone, worker.Instance, since)
	if err == nil && operation != "" {
		return "GCE recorded " + operation + " on the instance", true, nil
	}

	status, err := api.Status(ctx, project, zone, worker.Instance)
	if errors.Is(err, errGCENotFound) {
		return "GCE no longer has the instance", true, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("asking GCE about %s: %w", worker.Instance, err)
	}

	switch status {
	case "STOPPING", "TERMINATED", "SUSPENDING", "SUSPENDED":
		return "GCE reports the instance " + status, true, nil
	}

	return "", false, nil
}

func ec2GoneAway(ctx context.Context, worker Worker) (string, bool, error) {
	api, err := ec2For(ctx, worker)
	if err != nil {
		return "", false, err
	}

	out, err := api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{worker.Instance}})

	if notYetVisible(err) {
		return "EC2 no longer has the instance", true, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("asking EC2 about %s: %w", worker.Instance, err)
	}

	state, ok := instanceState(out)
	if !ok {
		return "", false, fmt.Errorf("asking EC2 about %s: %w", worker.Instance, errNoState)
	}

	switch state {
	case ec2types.InstanceStateNameShuttingDown, ec2types.InstanceStateNameTerminated,
		ec2types.InstanceStateNameStopping, ec2types.InstanceStateNameStopped:
		return "EC2 reports the instance " + string(state) + spotReason(out), true, nil
	case ec2types.InstanceStateNamePending, ec2types.InstanceStateNameRunning:
	}

	return "", false, nil
}

var errNoState = errors.New("the answer named no instance state")

// spotReason names spot when EC2's reason for the last state change does (Server.SpotInstanceTermination, Server.SpotInstanceShutdown). Wording only, never the verdict: a parked spot instance steps started again may still carry the reason it was stopped for.
func spotReason(out *ec2.DescribeInstancesOutput) string {
	for _, reservation := range out.Reservations {
		for _, instance := range reservation.Instances {
			if instance.StateReason != nil && instance.StateReason.Code != nil && strings.HasPrefix(*instance.StateReason.Code, "Server.Spot") {
				return " (" + *instance.StateReason.Code + ")"
			}
		}
	}

	return ""
}

func doGone(ctx context.Context, worker Worker) (string, bool, error) {
	id, err := strconv.Atoi(worker.Instance)
	if err != nil {
		return "", false, fmt.Errorf("droplet id %q: %w", worker.Instance, err)
	}

	api, err := doFor(worker)
	if err != nil {
		return "", false, err
	}

	_, err = api.get(ctx, id)
	if errors.Is(err, errDONotFound) {
		return "DigitalOcean no longer has droplet " + worker.Instance, true, nil
	}

	return "", false, err
}
