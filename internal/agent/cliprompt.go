package agent

import (
	"fmt"
	"strings"
)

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
