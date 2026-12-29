package testdocker

// What a test process leaves on the shared daemon (#330): every container and volume it labelled, taken at exit, and a failed run when one cannot be.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/jtarchie/steps/internal/dockerapi"
)

// The labels shell.OwnershipLabels stamps; spelled here because depguard keeps this package off shell.
const (
	ownerLabel = "steps.owner"
	pidLabel   = "steps.pid"
	hostLabel  = "steps.host"
)

const sweepBound = 5 * time.Minute

// ownScope selects what this process labelled. The host too: a pid names a process only on the machine that issued it, and a live `steps web` and other sessions' tests share the daemon.
func ownScope() map[string]string { return scopeOf(os.Getpid()) }

func scopeOf(pid int) map[string]string {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}

	return map[string]string{ownerLabel: "steps", pidLabel: strconv.Itoa(pid), hostLabel: host}
}

// TestingM is what goleak.VerifyTestMain runs.
type TestingM interface{ Run() int }

type sweeping struct {
	m      TestingM
	report io.Writer
}

// Sweeping first removes what killed test processes left (sweepDead), then runs m's tests and removes every container and volume this process labelled; one it could not remove fails the run, named on report. A process with no reachable daemon made nothing to take.
func Sweeping(m TestingM, report io.Writer) TestingM { return sweeping{m: m, report: report} }

func (s sweeping) Run() int {
	if unreachable() != "" {
		return s.m.Run()
	}

	forget := func() {}

	dir, err := ledger()
	if err == nil {
		err = withDaemon(func(ctx context.Context, client *dockerapi.Client) error { return sweepDead(ctx, client, dir) })
		forget = enter(dir)
	}

	// Said, not failed: it is another run's litter.
	if err != nil {
		_, _ = fmt.Fprintf(s.report, "testdocker: could not clear what killed test runs left: %v\n", err)
	}

	code := s.m.Run()

	err = withDaemon(func(ctx context.Context, client *dockerapi.Client) error {
		_, err := sweep(ctx, client, ownScope())

		return err
	})
	if err != nil {
		_, _ = fmt.Fprintf(s.report, "testdocker: this process left docker volumes behind (#330): %v\n", err)

		return max(code, 1)
	}

	forget()

	return code
}

func withDaemon(do func(context.Context, *dockerapi.Client) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), sweepBound)
	defer cancel()

	client, err := dockerapi.New("")
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	defer func() { _ = client.Close() }()

	return do(ctx, client)
}

// sweep removes the containers carrying every one of labels, then the volumes, containers first since a volume one mounts refuses removal. It returns the volumes it removed; one it could not is an error naming it.
func sweep(ctx context.Context, client *dockerapi.Client, labels map[string]string) ([]string, error) {
	containers, err := client.ListContainers(ctx, labels)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	var errs []error

	for _, container := range containers {
		errs = append(errs, client.RemoveContainer(ctx, container.ID))
	}

	volumes, err := client.ListVolumes(ctx, labels)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}

	removed := make([]string, 0, len(volumes))

	for _, volume := range volumes {
		err := client.RemoveVolume(ctx, volume.Name)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		removed = append(removed, volume.Name)
	}

	return removed, errors.Join(errs...)
}
