package agent

// Running an agent step by delegating to a coding-agent CLI.
//
// A `source.model` of `@claude/sonnet` means the conversation is not steps' to
// drive: the CLI owns the turn loop, the tool calls, and the context window.
// What steps keeps is everything around it — the workspace the process runs
// in, the merkle hash that decides whether it runs at all, the timeout, the
// recorded trajectory, and the verdict that routes the job. That division is
// the whole design; see docs/agents-internals.md.
//
// The two halves of making it work are here and in clibridge.go. This file
// decides what the subprocess is allowed to do — every granted tool, bridged,
// since `--tools ""` (cliexec.go) leaves the CLI no native surface of its
// own — and reads back what it did. The bridge is how the tools the pipeline
// actually granted reach a process that only speaks MCP.

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jtarchie/steps/internal/agent/tree"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/retry"
)

// cliWaitDelay bounds how long a CLI gets to exit after its context is
// canceled before it is killed outright — the same grace internal/mcp gives a
// stdio server.
const cliWaitDelay = 5 * time.Second

// runCLIConversation runs a prepared agent step as a CLI subprocess, once per
// attempt, and returns the same conversationResult an HTTP conversation would
// have produced — so everything downstream (asserts, routing, recording)
// is unaware which one ran.
//
// attempts: means something different here than it does on the HTTP path,
// where it retries an individual request beneath a conversation that survives
// (see llmclient/requests.go). A CLI's conversation lives in a subprocess, so the
// equivalent is to RESUME it: every attempt after the first reconnects to the
// same session rather than starting the task over.
//
// That distinction is the whole point, and it is not a cost optimization.
// A restart would keep the workspace but lose the memory, so a retried attempt
// would inherit its own half-finished edits with no recollection of making
// them; resuming the session avoids that.
//
// Only INFRASTRUCTURE failures are retried either way: a CLI that ran and
// decided the task failed gets its answer respected, not re-rolled —
// including an error the CLI reports but its model did not write (a usage
// limit), which retries the same as a crashed process rather than as a
// verdict.
func runCLIConversation(ctx context.Context, prepared preparedAgentStep, timeout time.Duration) (conversationResult, error) {
	if config.CLIBinary(prepared.ri.CLI) == "" {
		return conversationResult{}, fmt.Errorf("agent %q: no runtime for cli %q", prepared.ri.AgentName, prepared.ri.CLI)
	}

	// Bind this step's accounting to the job and report it however the step
	// ends — the hosted path gets both from its own owning caller
	// (runPreparedWithFailover, RunFix, or subagent.go), never from
	// runConversationLoop itself, and this path calls none of those, so
	// without them a CLI step's spend reached the step counters and stopped
	// there: invisible to a job budget: and missing from the run's usage
	// report.
	prepared.conv.usage = attachUsage(ctx, prepared.conv.usage)
	defer prepared.conv.usage.finish(ctx)

	// Publish it to the tools, the same as the hosted path does once
	// attachUsage has guaranteed a non-nil accumulator. The bridge copies
	// conv.env per attempt, so this must be set before any of them runs. A
	// sub-agent tool is the one tool that reads it, and without this a
	// delegating CLI step's child ran on its own declared budget with its
	// spend charged to nothing — neither the parent's allowance nor the
	// job's usage report, which is a delegation spending real money and
	// recording none of it.
	prepared.conv.env.usage = prepared.conv.usage

	// The same publish, for the recorder: a sub-agent nests its child's whole transcript into the PARENT's, and reads the run/job/step identity a delegation's log lines carry, off here. Without it a CLI parent's delegation recorded nothing at all — no subagent event, no child turns, live or persisted — while the hosted path publishes both.
	prepared.conv.env.transcript = prepared.conv.recorder

	// Minted here, not read from the CLI's own report: a session id we chose
	// is one we can resume without parsing for it, and one we can clean up
	// afterwards knowing no other run could own that name.
	session, err := newCLISessionID()
	if err != nil {
		return conversationResult{}, fmt.Errorf("agent %q: %w", prepared.ri.AgentName, err)
	}

	// The CLI is always a host subprocess (see cliexec.go), so its transcript lands under the host's ~/.claude.
	defer cleanupCLISession(ctx, session)

	// One state for the whole step, not one per attempt: the attempts share a
	// conversation now, so what an attempt observed stays true for the ones
	// after it. See cliStepState.
	state := newCLIStepState()

	// What the CLI reported about its own spend, folded in once the attempts
	// are done. Deferred rather than written per attempt because the figures
	// accumulate in state, and the last word on how a step finished belongs
	// to the step rather than to whichever attempt spoke last.
	defer func() { prepared.conv.usage.addCLIReport(state.cachedTokens, state.costUSD, state.finishReason) }()

	var (
		lastErr error
		// nudges counts the rounds spent telling the child what its step
		// still owes — see nudgeCLIForOwed.
		nudges int
		// spent counts CHILD INVOCATIONS across every round, which is what
		// the pooled budget is denominated in — see cliRoundAttempts.
		spent int
		// sent is the index of the message being asked. Every invocation
		// after the first rejoins the session, whatever the reason.
		sent int
	)

	attempts := func(attempt int) error {
		spent++

		attemptCtx, cancel := withAgentDeadline(ctx, timeout)
		defer cancel()

		plan := cliAttempt{
			session: session,
			// A nudge round rejoins the same conversation the same way a
			// retried attempt does. Nothing about the child's memory is
			// different; only the reason for speaking to it again is.
			resume: rejoiningCLISession(attempt, nudges, sent),
			// The turn budget is per STEP, not per attempt — the hosted path
			// counts turns in one conversation that request retries never
			// reset, and a resumed session is the same conversation. The CLI
			// counts turns per invocation, so the remainder is ours to track.
			// max_turns: 0 has no remainder to track: it passes the sentinel
			// through, and cliArgs omits the flag so the CLI applies its own
			// (absent) default.
			maxTurns: remainingTurns(prepared.ri.MaxTurns, state.turns),
			// The dollar budget is per STEP for the same reason the turn
			// budget is, and the remainder is ours to track for a sharper
			// one: the child enforces the ceiling it was handed and knows
			// nothing of the attempt before it.
			budgetUSD: remainingBudget(prepared.ri.BudgetUSD, state.costUSD),
		}

		plan.prompt = cliAttemptPrompt(plan.resume, attempt > 0, sent, state, prepared)
		_, pending := pendingCLIMessage(prepared, sent, state)

		recordCLIOpening(prepared, plan)

		// Reserved BEFORE the attempt runs: recordCLIMessageDelivery only
		// learns delivery succeeded after runCLIAttempt has already streamed
		// the child's whole reply into this same recorder, so without this
		// the prompt would land in the persisted transcript AFTER the answer
		// it prompted. See transcriptRecorder.insertUserAt.
		pendingAt := prepared.conv.recorder.pendingIndex()

		if plan.outOfTurns() {
			return retry.Stop(outcome.Fail(cliCeilingError(prepared.ri.AgentName,
				fmt.Sprintf("its %d-turn budget", prepared.ri.MaxTurns),
				sent, len(prepared.conv.messages), attempt, lastErr)))
		}

		// Same shape, same reason, for the other ceiling on this step: a
		// retry with nothing left to spend cannot do the work, and paying a
		// provider to discover that is the outcome budget: usd exists to
		// prevent.
		if plan.outOfBudget() {
			return retry.Stop(outcome.Fail(cliCeilingError(prepared.ri.AgentName,
				fmt.Sprintf("its $%v budget, spending $%.4f", prepared.ri.BudgetUSD, state.costUSD),
				sent, len(prepared.conv.messages), attempt, lastErr)))
		}

		attemptErr := runCLIAttempt(attemptCtx, prepared, plan, state)
		lastErr = attemptErr

		markDelivered(state, sent, pending, attemptErr)
		recordCLIMessageDelivery(prepared, plan, attemptErr, pendingAt)

		if attemptErr != nil {
			slog.WarnContext(ctx, "agent.cli.attempt_failed",
				"agent", prepared.ri.AgentName,
				"cli", prepared.ri.CLI,
				"attempt", attempt+1,
				"of", prepared.ri.Attempts,
				"turns_spent", state.turns,
				"error", attemptErr)
		}

		// A step-level failure (the CLI reported the task failed, or finished
		// without the verdict the step requires) is an answer, not an outage:
		// retrying it would just pay twice for the same conclusion.
		var failure *outcome.Failure
		if errors.As(attemptErr, &failure) {
			return retry.Stop(attemptErr)
		}

		// An attestation failure is steps refusing to trust the child, not the
		// child's own answer to its task — an infrastructure condition (fires
		// on_error) rather than outcome.Fail, and retrying is deterministic
		// waste: a second attempt just re-triggers the same fence.
		if errors.Is(attemptErr, errCLIToolSurface) {
			return retry.Stop(attemptErr)
		}

		// A resume would rejoin a worker that is gone.
		if errors.Is(attemptErr, tree.ErrNoAccess) {
			return retry.Stop(attemptErr)
		}

		return retry.StopOnDeadlineAs(ctx, attemptCtx, attemptErr, outcome.Fail)
	}

	runErr := runCLIMessages(ctx, prepared, state, &nudges, &spent, &sent, attempts)

	// The conversation the child had, as the recorder captured it off the
	// stream. Attached however the step ended, like the hosted path attaches
	// its own — a step that died mid-task is the one whose trace is needed
	// most.
	return state.result(prepared.ri.ModelName, prepared.conv.recorder), runErr
}

// runCLIMessages asks the step's messages in turn, each one resuming the same
// session the last was answered in.
//
// A child that finished is woken for a new question exactly as it is woken for
// a missing file: the transcript, the working directory and the task are all
// intact, and it is told the one thing it has not heard. That is what makes
// this the same conversation rather than a second one — a CLI agent has no
// other way to be asked twice, since the child owns its own turn loop and
// exits when it is done.
//
// Two things reset at a message boundary and two deliberately do not.
//
// Required-tool satisfaction resets, for the reason the hosted path resets it:
// carrying it forward would let the child answer the last question without
// calling the verdict tool again, and the step would route on a decision made
// about something else. A required tool whose max_calls: is spent is the
// exception, as it is there (carriedSatisfaction).
//
// The invocation budget resets, because attempts: means "retries for this
// ask". Pooling it across messages would leave a child that died answering the
// third question with nothing left to retry on, having spent the allowance on
// the first.
//
// max_turns: does NOT reset: it bounds the whole conversation, exactly as it
// does on the hosted path, and remainingTurns already tracks it per step.
// Neither do max_calls:/max_questions: budgets, for the same reason
// (state.callCounts).
func runCLIMessages(
	ctx context.Context, prepared preparedAgentStep, state *cliStepState,
	nudges, spent, sent *int, attempts func(int) error,
) error {
	messages := prepared.conv.messages
	if len(messages) == 0 {
		messages = []string{""}
	}

	for i := range messages {
		*sent = i

		if i > 0 {
			*spent = 0
			*nudges = 0
			state.satisfied = state.carriedSatisfaction(prepared.conv.tools.maxCalls)
		}

		err := runCLIRounds(ctx, prepared, state, nudges, spent, i == len(messages)-1, attempts)
		if err != nil {
			return err
		}
	}

	return nil
}

// runCLIRounds spends the step's attempts:, and then keeps waking the child
// for as long as the files its step declared are missing.
//
// The hosted path can interrupt a model mid-conversation because it owns the
// turn loop; here the child owns it, so the equivalent moment is the one
// after it exits. Resuming its session is what makes that the same thing
// rather than a restart — the transcript, the working directory and the task
// are all still there, and the child is told the one fact it could not see
// (cliContinuationPrompt already says exactly that of a failed attempt).
//
// nudges is the caller's, because the attempt closure reads it to decide
// whether it is opening the session or rejoining it.
func runCLIRounds(
	ctx context.Context, prepared preparedAgentStep, state *cliStepState,
	nudges, spent *int, last bool, attempts func(int) error,
) error {
	for ; ; *nudges++ {
		err := retry.Do(ctx, cliRoundAttempts(prepared.ri.Attempts, *spent), attempts)

		// Files are owed by the STEP, so a message with another after it is
		// not the moment to ask for them: the question that produces the file
		// may be the one still unasked.
		if err != nil || !last || !nudgeCLIForOwed(ctx, prepared, state, *nudges) {
			//nolint:wrapcheck // the attempt already wrapped and classified its own failure
			return err
		}
	}
}

// markDelivered records that the child has had the message, once it actually
// has.
//
// Recording at prompt-composition time would let a failure BEFORE delivery
// (bridge config, a pipe, the spawn) make the retry tell the child to continue
// a question it never received, silently skipping that message.
//
// Erring the other way is the safe direction: a delivery this fails to record
// is re-asked, which the child can see and handle. A question dropped is a
// step that answered less than it was told to and said nothing about it.
func markDelivered(state *cliStepState, sent int, pending bool, attemptErr error) {
	if pending && attemptErr == nil {
		state.asked = sent
	}
}

// recordCLIOpening records the system prompt and opening prompt exactly once
// per step — the CLI-path analogue of buildAgentRequest's hosted "fresh
// branch" (conversation.go).
//
// plan.resume is false exactly once across a step's whole life: attempt 0,
// nudges 0, sent 0. Every later invocation rejoins the session (attempt,
// nudges, and sent only ever increase — see rejoiningCLISession), so gating
// on it here, unconditionally of the attempt's outcome, records what was
// sent to the child exactly once, the same way buildAgentRequest records the
// hosted opening before knowing whether the request will succeed.
func recordCLIOpening(prepared preparedAgentStep, plan cliAttempt) {
	if plan.resume {
		return
	}

	prepared.conv.recorder.system(prepared.conv.system)
	prepared.conv.recorder.user(plan.prompt)
}

// recordCLIMessageDelivery records whatever this invocation actually put to
// the child, once delivery succeeds — every resumed invocation (plan.resume,
// which recordCLIOpening's own gate already excludes), not just a real
// messages: entry.
//
// A resumed invocation says one of three things: a genuine messages: entry
// (pendingCLIMessage), a "your previous attempt did not finish" continuation
// after a dead attempt, or a files-nudge. All three are prompt text the child
// is actually told and none of them was ever gated for the same reason
// pendingCLIMessage isn't; gating on `pending` alone would drop the
// continuation and nudge text the child's recorded reply was answering.
//
// Gated on success for the same reason markDelivered is: a failed attempt's
// prompt is retried, and recording it before delivery succeeds would leave a
// duplicate (or, for the eventually-abandoned case, a phantom) turn in the
// transcript.
//
// Recorded at pendingAt — reserved by the caller BEFORE runCLIAttempt ran —
// rather than appended now: by the time delivery is known to have succeeded,
// runCLIAttempt has already streamed the child's whole reply into this same
// recorder (parseCLIStream, clistream.go), so appending here would place the
// prompt in the persisted transcript AFTER the answer it prompted. See
// transcriptRecorder.insertUserAt.
func recordCLIMessageDelivery(prepared preparedAgentStep, plan cliAttempt, attemptErr error, pendingAt int) {
	if plan.resume && attemptErr == nil {
		prepared.conv.recorder.insertUserAt(pendingAt, plan.prompt)
	}
}

// rejoiningCLISession reports whether this invocation continues a session
// rather than opening one.
//
// Three reasons to wake a child that is already there, and the child cannot
// tell them apart from the flag alone: the last attempt died, the step still
// owes files, or there is another message to put to it. What differs is only
// what it is told (see cliAttemptPrompt); that it is the same conversation is
// true in every case.
func rejoiningCLISession(attempt, nudges, sent int) bool {
	return attempt > 0 || nudges > 0 || sent > 0
}

// cliRoundAttempts is what one round may spend out of a budget the whole step
// shares.
//
// The two limits answer different questions — attempts: retries a child that
// DIED, a nudge round wakes one that finished owing files — and nothing stops
// a round from doing both, so handing each round a fresh attempts: budget
// MULTIPLIES them: attempts: 3 against five nudges is eighteen real
// invocations of a model, each paid for, under a promise of five chances.
// They pool instead, at attempts + maxNudges for the step, which leaves
// the common attempts: 1 case exactly where it was and stops a retry taken in
// one round from being handed back in the next.
//
// Never below 1: a round that has arrived here is a round that is going to
// run, and zero would make retry.Do's meaning the caller's problem.
func cliRoundAttempts(attempts, spent int) int {
	return max(min(attempts, attempts+maxNudges-spent), 1)
}

// cliAttemptPrompt is what one invocation is told.
//
// A resumed attempt is NOT re-sent the task: the session already holds the
// prompt, the recap and the context blocks, and repeating them invites
// redoing finished work. It is told the one fact it cannot see instead —
// which is the missing file when there is one, and otherwise that its
// predecessor died.
//
// retrying separates the two reasons a session is rejoined, because they are
// not interchangeable: a nudge round wakes a child that FINISHED, so the
// missing file is the whole message; a retry wakes one that DIED, and telling
// it only about the file drops both "continue, do not start over" and the
// verdict-tool reminder cliContinuationPrompt carries. A retry that also owes
// files gets both.
//
// The unmet set is recomputed here rather than captured when the round
// opened: an attempt that wrote one of two declared files and then died
// should be told about the one still missing, not both.
func cliAttemptPrompt(resume, retrying bool, sent int, state *cliStepState, prepared preparedAgentStep) string {
	if !resume {
		return renderCLIPrompt(prepared.conv)
	}

	// A message the child has not been asked yet outranks both other reasons
	// to rejoin: it did not die, and whatever it still owes belongs to the
	// step rather than to this question. Only the message text is sent — the
	// session already holds the task, the context blocks and the upstream
	// decisions, and re-sending them is what invites redoing finished work.
	if next, ok := pendingCLIMessage(prepared, sent, state); ok {
		return next
	}

	_, owed := prepared.conv.expect.owed(state.trajectory)

	if retrying {
		prompt := cliContinuationPrompt(state, prepared)
		if owed != "" {
			prompt += " " + owed
		}

		return prompt
	}

	if owed != "" {
		return owed
	}

	return cliContinuationPrompt(state, prepared)
}

// pendingCLIMessage is the message this invocation is opening, when it is one
// the child has not seen.
//
// Every invocation for message N after the first is a retry of that same
// message, and a retry must not re-ask it — the child either died mid-answer,
// in which case it is told to continue, or it owes a file. The distinction is
// whether anything has been absorbed since the boundary, which turns is the
// only per-invocation counter that survives it.
func pendingCLIMessage(prepared preparedAgentStep, sent int, state *cliStepState) (string, bool) {
	if sent <= 0 || sent >= len(prepared.conv.messages) {
		return "", false
	}

	if state.asked >= sent {
		return "", false
	}

	return prepared.conv.messages[sent], true
}

// nudgeCLIForOwed reports whether the child should be woken again because
// its step still owes something it opted into being told about.
//
// False when nothing is owed, when the allowance is spent, or when the step
// has no turns left to spend on another round — after which
// assertAgentResponse reports the mismatch exactly as it would have anyway.
// The nudge buys the model chances; it never changes the verdict on them.
func nudgeCLIForOwed(ctx context.Context, prepared preparedAgentStep, state *cliStepState, nudges int) bool {
	unmet, _ := prepared.conv.expect.owed(state.trajectory)
	if len(unmet) == 0 || nudges >= maxNudges {
		return false
	}

	if remainingTurns(prepared.ri.MaxTurns, state.turns) == 0 {
		return false
	}

	slog.InfoContext(ctx, "agent.cli.nudge",
		"agent", prepared.ri.AgentName,
		"cli", prepared.ri.CLI,
		"round", nudges+1,
		"of", maxNudges,
		"unmet", strings.Join(unmet, "; "))

	return true
}

// remainingTurns is what is left of the step's turn budget, shared by the hosted and CLI paths, with
// max_turns: 0 carried through as the sentinel rather than turned into a
// number — subtracting spent turns from "no cap" is how an uncapped step
// would have acquired one.
//
// An overspent budget floors at 0 rather than going negative, because the
// sentinel IS a negative number and the two must never collide: the CLI
// reports num_turns in its own units (see clistream.go), so a capped step can
// legitimately come back having spent MORE than its ceiling, and a bare
// subtraction lands on exactly -1 often enough to matter. That value would
// read as "uncapped" and hand the next attempt no --max-turns at all — the
// precise opposite of the exhausted budget it represents.
func remainingTurns(maxTurns, spent int) int {
	if maxTurns == 0 {
		return unlimitedTurns
	}

	return max(maxTurns-spent, 0)
}

// remainingBudget is the step's dollar ceiling less what earlier attempts
// spent, with an undeclared budget carried through as the sentinel rather than
// turned into a number — for the same reason remainingTurns does it, and
// with the same collision to avoid. Here the collision is sharper: 0 is
// already the "no budget declared" spelling on the way in (cliArgs omits the
// flag), so a plain subtraction reaching 0 would read as "spend freely" —
// the exact opposite of the exhausted ceiling it represents.
//
// An overspent budget floors at 0, which outOfBudget then reads as exhausted.
// A CLI can legitimately come back having spent more than it was given: the
// flag is a circuit breaker it trips mid-conversation, not a hard cap, and the
// call in flight when it trips is still paid for.
func remainingBudget(budgetUSD, spent float64) float64 {
	if budgetUSD <= 0 {
		return unlimitedBudget
	}

	return max(budgetUSD-spent, 0)
}

// cliAttempt is one invocation's session state: which conversation it joins,
// whether it is starting or continuing it, what it may still spend, and what
// it is told.
type cliAttempt struct {
	session  string
	resume   bool
	maxTurns int
	// budgetUSD is what is LEFT of the step's dollar ceiling, or
	// unlimitedBudget when it declared none.
	budgetUSD float64
	prompt    string
}

// cliCeilingError reports a step that ran into one of its two pooled
// ceilings, saying which message it was asking when it did and naming the
// failure that caused it only when there is one.
//
// Both halves were wrong in the same failure, and both were wrong precisely in
// the case the ceilings exist for. max_turns: and budget: usd do not reset at
// a message boundary, so the ordinary way to exhaust one is for an EARLIER
// message to finish cleanly having spent it — which leaves lastErr nil, and
// wrapping nil with %w printed the literal "%!w(<nil>)" as the last word of
// the one line a reader has to explain the failure. The attempt counter has
// the mirror problem: it belongs to the message being asked NOW, so a step
// that spent a whole conversation answering message one reported "across 0
// attempt(s)" and read as a step that never started. It is the number of
// attempts at THIS message that failed before the ceiling was found spent,
// and when that is none the sentence says so in words — "0 attempt(s)" is
// what read as a step that never started.
//
// sent is zero-based; the message is named from one, as an author counts the
// list they wrote.
func cliCeilingError(agent, ceiling string, sent, messages, attempt int, lastErr error) error {
	// A step with only a prompt: still sends one message — runCLIMessages
	// substitutes a single empty entry for an empty messages: — so the count
	// has to agree with it, or the overwhelmingly common case reads "on
	// message 1 of 0".
	messages = max(messages, 1)

	tries := fmt.Sprintf("after %d failed attempt(s) at it", attempt)
	if attempt == 0 {
		tries = "before its first attempt at it"
	}

	where := fmt.Sprintf("agent %q: exhausted %s on message %d of %d, %s",
		agent, ceiling, sent+1, messages, tries)

	// Not merely omitted from the text: %w is what lets a consumer reach past
	// the ceiling for the outage underneath, so it stays whenever there is one.
	if lastErr == nil {
		return errors.New(where)
	}

	return fmt.Errorf("%s; last failure: %w", where, lastErr)
}

// outOfTurns reports whether earlier attempts have spent the step's whole
// turn budget. An uncapped step never has, which is why the sentinel is
// tested before the number: unlimitedTurns is negative, and would otherwise
// read as the most exhausted budget of all.
func (p cliAttempt) outOfTurns() bool {
	return p.maxTurns != unlimitedTurns && p.maxTurns <= 0
}

// outOfBudget reports whether earlier attempts have spent the step's whole
// dollar ceiling. Sentinel before number, exactly as outOfTurns does it.
func (p cliAttempt) outOfBudget() bool {
	return p.budgetUSD != unlimitedBudget && p.budgetUSD <= 0
}

// cliStepState is everything a step has observed across its attempts.
//
// It accumulates because the attempts share one conversation. Under the old
// restart semantics a per-attempt view was right — attempt 2 redid the work,
// so attempt 1's verdict was stale. Resuming inverts that, exactly as it
// inverted the session-identity reasoning in #20: a verdict the model emitted
// before the process died is still THIS conversation's verdict, and a resumed
// model that can see it already called the tool has no reason to call it
// again. Discarding it would fail the step for an obligation it met.
//
// The same holds for the trajectory: a resumed CLI reports only its new
// events, so the calls a step actually made are the concatenation, not the
// last slice.
type cliStepState struct {
	// asked is the highest message index already put to the child, so a retry
	// of that message resumes it rather than asking it twice.
	asked        int
	text         string
	turns        int
	trajectory   []recordedToolCall
	verdict      string
	note         string
	satisfied    map[string]bool
	callCounts   map[string]int
	cachedTokens int
	costUSD      float64
	finishReason string
}

func newCLIStepState() *cliStepState {
	return &cliStepState{satisfied: map[string]bool{}, callCounts: map[string]int{}}
}

// absorb folds one attempt's observations in. The model is needed only to
// price an attempt that died before reporting its own spend — see attemptCost.
func (s *cliStepState) absorb(ctx context.Context, model string, run cliRunResult, bridge *cliBridge) {
	verdict, note, satisfied, bridgeCalls := bridge.observed()

	s.turns += run.turns
	s.callCounts = bridge.spentCalls()
	s.trajectory = append(s.trajectory, mergeCLITrajectory(run.trajectory, bridgeCalls)...)

	// Accumulated like everything else here: the attempts share one
	// conversation, so what a resumed run spent adds to what the first one
	// did rather than replacing it.
	s.cachedTokens += run.cachedTokens
	s.costUSD += attemptCost(ctx, model, run)

	// Last non-empty wins, matching the answer and the verdict below: a
	// crashed attempt reports no subtype and must not erase how an earlier
	// one finished.
	if run.errSubtype != "" {
		s.finishReason = run.errSubtype
	}

	// A provider error reports subtype "success" too (that IS the bug this
	// guards against), which would otherwise draw "success — step failed" in
	// the spend panel with a tooltip explaining the wrong thing
	// (internal/web/model.go's FailedAfter). "error" is self-explanatory
	// there already. A later, genuinely successful attempt still overwrites
	// it via the rule above.
	if cliProviderErrored(run) {
		s.finishReason = "error"
	}

	// Last non-empty wins for the answer and the decision: a later attempt
	// speaks for the conversation, but a crashed one that said nothing must
	// not erase what an earlier one said. An is_error run's text is never
	// taken as the answer at all — a retry recovering with an empty result
	// would otherwise report the error sentence (a usage limit, say) as the
	// step's own answer.
	if run.text != "" && !run.isError {
		s.text = run.text
	}

	if verdict != "" {
		s.verdict, s.note = verdict, note
	}

	for name := range satisfied {
		s.satisfied[name] = true
	}
}

// carriedSatisfaction is the CLI side of agentConversation.carriedSatisfaction: across a message boundary only a required tool whose max_calls: is spent stays satisfied, since requiring it again would require a call the budget refuses.
func (s *cliStepState) carriedSatisfaction(maxCalls map[string]int) map[string]bool {
	carried := map[string]bool{}

	for name := range s.satisfied {
		budget, capped := maxCalls[name]
		if capped && s.callCounts[name] >= budget {
			carried[name] = true
		}
	}

	return carried
}

// result is what the step reports, however many attempts it took.
func (s *cliStepState) result(modelName string, rec *transcriptRecorder) conversationResult {
	return conversationResult{
		text:       s.text,
		turns:      s.turns,
		trajectory: s.trajectory,
		model:      modelName,
		verdict:    s.verdict,
		note:       s.note,
		transcript: rec.recorded(),
	}
}

// cliContinuationPrompt is what a resumed attempt is told.
//
// It names what went wrong and nothing else. This is deliberately NOT the
// prompt-text workaround the hosted path's restart semantics needed: there the
// model had lost its memory and had to be talked around the resulting
// incoherence, whereas here the conversation is intact and this is simply the
// one fact the model cannot see — the failure happened outside its transcript.
func cliContinuationPrompt(state *cliStepState, prepared preparedAgentStep) string {
	var out strings.Builder

	out.WriteString("Your previous attempt did not finish. ")

	if len(state.trajectory) > 0 {
		fmt.Fprintf(&out, "You had made %d tool call(s) before it stopped. ", len(state.trajectory))
	}

	out.WriteString("Your conversation and your working directory are both intact. " +
		"Continue from where you stopped — do not start the task over, and do not repeat work you have already done.")

	if names := prepared.step.VerdictNames(); len(names) > 0 {
		fmt.Fprintf(&out, " When you are done, call the %s tool with one of: %s.",
			verdictToolName, strings.Join(names, ", "))
	}

	return out.String()
}

// newCLISessionID mints a random RFC 4122 version 4 UUID, the form
// --session-id requires.
func newCLISessionID() (string, error) {
	var buf [16]byte

	_, err := rand.Read(buf[:])
	if err != nil {
		return "", fmt.Errorf("generating a cli session id: %w", err)
	}

	buf[6] = (buf[6] & 0x0f) | 0x40 // version 4
	buf[8] = (buf[8] & 0x3f) | 0x80 // variant 10

	return fmt.Sprintf("%x-%x-%x-%x-%x", buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:16]), nil
}

// cleanupCLISession removes the transcript the CLI persisted for this step.
//
// Persistence has to stay on — it is what makes a retry able to resume — but a
// pipeline should not accumulate a dead session file per agent step in the
// operator's home directory. Matching on the session id we minted rather than on a derived
// directory name keeps the deletion precise: the only file that can match is
// one this step created, whatever layout the CLI uses around it.
//
// Best effort throughout. A step that did its work must not fail over tidying,
// and a CLI that stores transcripts somewhere else simply leaves nothing to
// find.
func cleanupCLISession(ctx context.Context, session string) {
	// ponytail: hardcodes claude's ~/.claude/projects/*/<id>.jsonl layout because cliProviders has only "claude"; add a per-CLI profile (transcript glob) when a second CLI appears.
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}

	matches, err := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", session+".jsonl"))
	if err != nil {
		return
	}

	for _, match := range matches {
		err := os.Remove(match)
		if err != nil {
			slog.DebugContext(ctx, "agent.cli.session_cleanup_failed", "path", match, "error", err)
		}
	}
}

// runCLIAttempt is one subprocess: bridge up, process run, transcript read,
// obligations checked. What it observed goes into state rather than into a
// return value, so an attempt that fails before producing anything cannot
// erase what earlier attempts of the same conversation already established.
//
// The bridge itself is still per-attempt — it has to be, since each one binds
// its own port — but its captures are not.
func runCLIAttempt(
	ctx context.Context,
	prepared preparedAgentStep,
	plan cliAttempt,
	state *cliStepState,
) error {
	bridge, err := newCLIBridge(ctx, prepared.conv, state.trajectory)
	if err != nil {
		return err
	}

	bridge.seedCounts(state.callCounts)

	defer func() { _ = bridge.Close(ctx) }()

	mcpConfig, err := bridge.writeConfig()
	if err != nil {
		return err
	}

	defer func() { _ = os.Remove(mcpConfig) }()

	expected := cliToolPermissions(prepared.conv)

	run, runErr := execCLI(ctx, prepared, mcpConfig, plan, expected)

	state.absorb(ctx, prepared.ri.ModelName, run, bridge)
	prepared.conv.usage.addTokens(run.inputTokens, run.outputTokens)

	// The latch the HTTP loop checks after each turn (conversation.go), ahead of runErr: a placed agent whose worker went away has nothing a resume or a nudge could reach, and the child's own exit is a symptom of that.
	// ponytail: the child only stops when it exits; cancel execCLI from the bridge handler once a call notes the loss, so it does not spend to max_turns first.
	lost := prepared.conv.env.lost.Taken()
	if lost != nil {
		return lost //nolint:wrapcheck // the latch's error is the failure, returned bare as the hosted loop does
	}

	if runErr != nil {
		return runErr
	}

	// The same latch the HTTP loop checks after each turn, read here because
	// this path has no turns of its own: a bridged ask_user that expired with
	// no declared default ends the attempt rather than letting the child carry
	// on from a fact nobody supplied. Before the obligations check, since a
	// step that never got its answer has no business being told which tool it
	// still owes.
	abortErr := prepared.conv.env.ask.state.aborted()
	if abortErr != nil {
		return abortErr
	}

	// Checked against the STEP's satisfied set, not this attempt's: a verdict
	// emitted before an earlier attempt died still counts, and the resumed
	// model can see it already called the tool.
	return checkCLIObligations(prepared, run, state.satisfied)
}

// errCLIProviderError is the sentinel a step-level error wraps when the CLI's
// own subtype says its loop ended on its own terms (success) despite
// is_error being set — a usage limit, an API error, or an auth failure the
// model itself never got a turn to answer. Deliberately a plain error rather
// than outcome.Fail: the attempt closure in runCLIConversation lets anything
// that is not a *outcome.Failure or errCLIToolSurface through to retry, so
// wrapping this sentinel is what fires on_error, keeps it out of failure:
// routing, and resumes the same session on the next attempt — mirroring
// errCLIToolSurface's own reasoning for staying out of outcome.Fail.
var errCLIProviderError = errors.New("reported by the cli, not authored by its model")

// cliReasonMaxBytes bounds a sanitized reason so the step's own sentence
// stays ahead of errCLIProviderError's text within the store's 2 KiB stored
// error cap (store.MaxStoredErrorBytes).
const cliReasonMaxBytes = 512

// cliProviderErrored reports whether a terminal is_error result is the
// provider failing mid-turn rather than the model answering its task.
// Claude Code uses subtype "success" when its own loop ended on its own
// terms and error_max_turns (and friends) when steps' own limits stopped
// it — so is_error together with subtype "success" is a structural signal
// that the last turn was an error the model did not author, with no
// matching on the CLI's prose required.
func cliProviderErrored(run cliRunResult) bool {
	return run.isError && run.errSubtype == "success"
}

// cliReason sanitizes a candidate error reason before it reaches an
// operator. Unlike ordinary tool output, this text is now shown on the
// terminal and in slog lines — neither sanitizes the way the web UI's
// html/template does — so it is cut to its first line, stripped of control
// runes (stops ANSI escape / CR injection), and capped on a rune boundary.
// Empty input (nothing to sanitize) and whitespace-only input both return
// "", so a blank candidate falls through to the next one in the caller's
// fallback chain rather than winning as "the" reason.
func cliReason(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}

	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}

	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}

		return r
	}, s)

	s = strings.TrimSpace(s)
	if len(s) <= cliReasonMaxBytes {
		return s
	}

	cut := cliReasonMaxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}

	return s[:cut]
}

// checkCLIObligations turns what the CLI reported, plus what the bridge saw,
// into the step's outcome.
//
// The verdict check is the one that matters. On the HTTP path a required tool
// is forced through tool_choice, which does not exist here — so the
// enforcement moves to the exit: a step that declared verdicts: and got none
// failed, full stop. That is stricter than prompting for one and hoping, and
// it is what lets `to:` routing mean the same thing either way.
func checkCLIObligations(prepared preparedAgentStep, run cliRunResult, satisfied map[string]bool) error {
	if run.isError {
		// The CLI's own sentence first (errors[0]), then its reported result
		// text — where a provider error such as a usage limit lands, since
		// the CLI reports no errors[] entry for one — then its
		// machine-readable subtype, then a generic line. "success" is
		// skipped as a subtype fallback: it is the very subtype that marks a
		// provider error (see cliProviderErrored), and showing it verbatim
		// as the reason is the original bug this guards against
		// ("agent \"x\": success"). An operator reading a failed step should
		// not otherwise have to look up error_max_turns.
		reason := cliReason(run.errMessage)
		if reason == "" {
			reason = cliReason(run.text)
		}

		if reason == "" && run.errSubtype != "success" {
			reason = run.errSubtype
		}

		if reason == "" {
			reason = "the cli reported the task as failed"
		}

		if cliProviderErrored(run) {
			return fmt.Errorf("agent %q: %s: %w", prepared.ri.AgentName, reason, errCLIProviderError)
		}

		//nolint:wrapcheck // outcome.Fail is the intended failure marker, not an opaque external error
		return outcome.Fail(fmt.Errorf("agent %q: %s", prepared.ri.AgentName, reason))
	}

	// The first unsatisfied obligation is the one reported: they are sorted,
	// and a step that skipped two required tools is not more informative than
	// one that skipped one.
	missing := unsatisfiedRequiredTools(prepared.conv.tools.required, satisfied)
	if len(missing) == 0 {
		return nil
	}

	if missing[0] == prepared.conv.verdictTool {
		//nolint:wrapcheck // outcome.Fail is the intended failure marker, not an opaque external error
		return outcome.Fail(fmt.Errorf("agent %q: finished without calling the %s tool; declared verdicts: %s",
			prepared.ri.AgentName, verdictToolName, strings.Join(prepared.step.VerdictNames(), ", ")))
	}

	//nolint:wrapcheck // outcome.Fail is the intended failure marker, not an opaque external error
	return outcome.Fail(fmt.Errorf("agent %q: finished without a successful call to required tool %q",
		prepared.ri.AgentName, missing[0]))
}

// mergeCLITrajectory combines what the CLI reported calling with what the
// bridge saw called. The CLI's own stream is authoritative for order; the
// bridge contributes the ARGUMENTS of bridged calls, which the stream reports
// too — so the stream alone would do, except when it was truncated. Bridged
// calls the stream never mentioned are appended, since a call the parent
// executed definitely happened.
//
// Both sides are already BARE names by the time they reach here — the stream
// side because recordCLIToolCalls de-namespaces as it parses (clistream.go),
// the bridge side because a bridged call is always captured under the tool's
// own declared name (clibridge.go's handler) — so this dedupes on bare names
// directly, with no bridgedToolName round trip.
//
// A call a run_js script made is the exception to all of it: the stream never names it, so it is never one of the stream's calls under another count, and it is captured ahead of the run_js that made it. Each run of them is filed behind the stream's matching run_js, which is where the hosted loop puts them.
func mergeCLITrajectory(streamed, bridged []recordedToolCall) []recordedToolCall {
	seen := map[string]int{}
	for _, call := range streamed {
		seen[call.name]++
	}

	var (
		scripts          [][]recordedToolCall
		pending, unnamed []recordedToolCall
	)

	for _, call := range bridged {
		if call.scripted {
			pending = append(pending, call)

			continue
		}

		if call.name == config.RunJSBuiltinName {
			scripts, pending = append(scripts, pending), nil
		}

		if seen[call.name] > 0 {
			seen[call.name]--

			continue
		}

		unnamed = append(unnamed, recordedToolCall{name: call.name, args: call.args, ok: call.ok})
	}

	// A fresh slice rather than an alias of streamed: appending to the
	// caller's slice would write bridge-only calls into run.trajectory's
	// spare capacity, so the two records would stop being independent.
	merged := make([]recordedToolCall, 0, len(streamed)+len(bridged))

	for _, call := range streamed {
		merged = append(merged, call)

		if call.name == config.RunJSBuiltinName && len(scripts) > 0 {
			merged, scripts = append(merged, scripts[0]...), scripts[1:]
		}
	}

	// What the stream gave no place to: a script whose run_js it was cut off before naming, or one stopped before its run_js was captured.
	for _, script := range scripts {
		merged = append(merged, script...)
	}

	return append(append(merged, pending...), unnamed...)
}
