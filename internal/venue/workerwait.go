package venue

// Waiting out a worker that does not answer, at the moments a step has nothing in flight to lose (steps#369).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/shell"
)

// workerWaitFirst is the first pause before dialling an unanswering worker again, matching a reattach's; it doubles to workerWaitCap.
const workerWaitFirst = time.Second

// workerWaitCap keeps a worker back from a sleep of hours found within seconds of its return.
const workerWaitCap = 15 * time.Second

// unreachable is a failure to reach the worker at all: refused, reset, timed out, or a connection closed mid-handshake. A refused key or host key is sshd answering, and a name no resolver knows is most likely mistyped, so neither is one.
func unreachable(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return false
	}

	var netErr net.Error

	return errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// reachWaiting is reach, dialled again with backoff while the worker is unreachable, for a ctx marked by shell.WaitForWorker; any other ctx, or a cloud machine whose loss the eviction path reads, gets the one dial it always got.
func (s *plusSession) reachWaiting(ctx context.Context) (*ssh.Client, error) {
	budget, wait := shell.WorkerWait(ctx)
	if !wait || s.worker.Scheme != SchemeDockerSSH {
		return s.reach(ctx, s.worker)
	}

	waitCtx, cancel := context.WithCancel(ctx)
	if budget > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, budget)
	}
	defer cancel()

	pause := s.workerWait

	for tries := 1; ; tries++ {
		client, err := s.reach(waitCtx, s.worker)
		if err == nil || !unreachable(err) {
			return client, err
		}

		if tries == 1 {
			events.Note(ctx, events.NoteWarn, fmt.Sprintf("worker %s did not answer, waiting for it: %v", s.worker.Address(), err))
		}

		slog.InfoContext(ctx, "venue.worker_wait", "worker", s.worker.Address(), "tries", tries, "error", err)

		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("still unreachable after %d tries, when the step's time to wait ran out: %w", tries, err)
		case <-time.After(pause):
		}

		pause = min(pause*2, workerWaitCap)
	}
}
