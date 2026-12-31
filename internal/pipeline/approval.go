package pipeline

// The approval: step — pause the plan and wait for a person.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/agent"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/merkle"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/store"
)

const (
	// defaultApprovalTimeout bounds a wait nobody bounded. A day is long
	// enough to survive a weekend evening and short enough that a forgotten
	// approval does not hold a worker forever.
	defaultApprovalTimeout = 24 * time.Hour
	// approvalPollInterval is the ceiling on how often a waiting run re-reads
	// the decision. A person is answering, so seconds are free and a busier
	// loop would only spin the CPU.
	approvalPollInterval = 2 * time.Second
	// approvalFirstPoll is where the wait starts before doubling up to the ceiling: a decision scripted straight after the park is seen at once, and the handful of extra reads stop within two seconds.
	approvalFirstPoll = 50 * time.Millisecond
)

// runApprovalStep blocks until someone approves or rejects, or the wait
// expires.
//
// The three outcomes are deliberately different classes:
//
//	approved  the plan continues
//	rejected  a FAILURE — a person said no, which is a decision
//	expired   ABORTED — nobody answered, which is not the same thing
//
// Conflating the last two would make a silent expiry indistinguishable from a
// rejection, and "the deploy was rejected" is a very different thing to read
// in a log from "the deploy was never looked at".
func runApprovalStep(ctx context.Context, r stepRunner, i int, step config.Step, parentHash string) (stepResult, error) {
	content := map[string]any{"approval": step.Approval.Message}
	message := redact.SecretsFrom(ctx).String(step.Approval.Message)

	hash, hashErr := merkle.HashNode(merkle.NodeKindApproval, content, parentHash)
	if hashErr != nil {
		return stepResult{}, fmt.Errorf("step %d (approval): %w", i, hashErr)
	}

	// Keyed by the run and where in it this step sits, so a run a restart resumed while this step waited goes back to waiting on the approval it already made: a new one each time left the old ones pending forever, and a decision on them did nothing.
	id, err := r.st.RequestApprovalFor(ctx, events.RunID(ctx), hash, r.jobName, message)
	if err != nil {
		return stepResult{}, fmt.Errorf("step %d (approval): %w", i, err)
	}

	timeout := approvalTimeout(step.Approval.Timeout)

	// Loud, and with the exact command to answer it. A parked approval that
	// nobody is told about is useless in practice, and this is the last line
	// anyone sees before the run stops making progress.
	notef(ctx, "approval %d: %s", id, message)

	flags := agent.AnswerFlags(ctx, r.cfg.Name)
	notef(ctx, "approval %d: waiting up to %s — steps approvals approve %d %s  |  steps approvals reject %d %s",
		id, timeout, id, flags, id, flags)
	slog.WarnContext(ctx, "job.approval_pending",
		"job", r.jobName, "approval", id, "message", message, "timeout", timeout.String())

	announceApproval(ctx, r.st, id, message, timeout)

	decision, err := awaitApproval(ctx, r.st, id, timeout)

	node := merkle.Node{
		Hash: hash, ParentHash: parentHash, Kind: merkle.NodeKindApproval,
		StepIndex: i, Resource: fmt.Sprintf("approval-%d", id), Content: content,
	}

	recordBlock(ctx, r, node, approvalRecord(decision), err)

	if err != nil {
		return failedAt(hash), err
	}

	notef(ctx, "approval %d: approved by %s", id, actor.Parse(decision.DecidedBy).Label())

	return ran(hash), nil
}

// awaitApproval polls for the decision until one is made or the wait expires.
func awaitApproval(ctx context.Context, st store.Approvals, id int64, timeout time.Duration) (store.Approval, error) {
	var deadline time.Time

	wait := approvalFirstPoll

	for {
		approval, err := st.ApprovalStatus(ctx, id)
		if err != nil {
			return store.Approval{}, fmt.Errorf("approval %d: %w", id, err)
		}

		// From when it was asked, not from when this process started waiting: a resumed step is still the same wait, and a restart must not give a person a fresh day.
		if deadline.IsZero() {
			deadline = approval.RequestedAt.Add(timeout)
		}

		if decided, err := personDecided(approval); decided {
			return approval, err
		}

		if time.Now().After(deadline) {
			err = st.DecideApproval(context.WithoutCancel(ctx), id, store.ApprovalExpired, "", "nobody answered within "+timeout.String())
			if errors.Is(err, store.ErrApprovalNotPending) {
				// Somebody decided between the read and this write; theirs stands.
				continue
			}

			if err != nil {
				return approval, fmt.Errorf("approval %d expired unanswered after %s, but recording the expiry failed: %w", id, timeout, err)
			}

			// Errored, not failed: nobody decided anything.
			slog.WarnContext(ctx, "job.approval_expired", "approval", id, "timeout", timeout.String())

			return approval, fmt.Errorf("approval %d expired unanswered after %s", id, timeout)
		}

		select {
		case <-ctx.Done():
			return approval, ctx.Err() //nolint:wrapcheck // ctx.Err() is a well-known sentinel
		case <-time.After(wait):
		}

		wait = min(wait*2, approvalPollInterval)
	}
}

// personDecided reports an approval a person settled, and the error the step
// ends with: none for a yes.
func personDecided(approval store.Approval) (bool, error) {
	switch approval.Status {
	case store.ApprovalApproved:
		return true, nil
	case store.ApprovalRejected:
		// A person said no. That is a decision about the work, so it is a
		// FAILURE — on_failure fires, and a to: route can act on it.
		//nolint:wrapcheck // Fail only marks the classification; the error is this package's own
		return true, outcome.Fail(fmt.Errorf("approval %d rejected by %s: %s",
			approval.ID, actor.Parse(approval.DecidedBy).Label(), reasonOrNone(approval.Reason)))
	case store.ApprovalPending, store.ApprovalExpired:
	}

	return false, nil
}

func reasonOrNone(reason string) string {
	if reason == "" {
		return "no reason given"
	}

	return reason
}

// approvalRecord is what the store keeps about a decision.
func approvalRecord(approval store.Approval) map[string]any {
	if approval.ID == 0 {
		return nil
	}

	record := map[string]any{"approval": approval.ID, "status": string(approval.Status)}

	if approval.DecidedBy != "" {
		record["decided_by"] = approval.DecidedBy
	}

	if approval.Reason != "" {
		record["reason"] = approval.Reason
	}

	return record
}

// approvalTimeout resolves the wait, falling back to the default.
func approvalTimeout(raw string) time.Duration {
	if raw == "" {
		return defaultApprovalTimeout
	}

	parsed, err := config.ParseTimeout(raw)
	if err != nil || parsed <= 0 {
		return defaultApprovalTimeout
	}

	return parsed
}
