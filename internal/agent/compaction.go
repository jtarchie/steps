package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
)

const (
	// compactionRecentRatio is the percentage of conv.compactAfterTokens kept
	// verbatim (the "recent window") when a compaction pass fires; the rest
	// is summarized away. Ported from adk-utils-go's contextguard plugin.
	compactionRecentRatio = 30

	// compactionMaxResultBytes caps how much of a single tool result's text
	// enters the summarization prompt. Sized to survive a spill-file pointer
	// message intact (~2000 bytes: a short header plus a 2000-byte preview,
	// see internal/shell's spillPreviewBytes) with headroom to spare, so a
	// compacted agent can still read_file the file a spilled tool result
	// pointed at — losing the pointer itself would make that unrecoverable.
	compactionMaxResultBytes = 4000
)

// summarizeSystemPrompt is the persona given to the agent's own model when
// it's asked to summarize its own conversation. Adapted from adk-utils-go's
// contextguard plugin, minus its todo-list preservation (steps has no todos
// tool/state) and its dynamic word-limit sentence (that plugin derives a
// limit from a real context-window number via a ModelRegistry; steps has no
// such registry — see maybeCompact's doc comment).
const summarizeSystemPrompt = `You are summarizing a conversation to preserve context for continuing later.

Critical: this summary will be the ONLY context available when the conversation resumes. Assume every message being summarized will be lost. Be thorough.

Required sections:

## Current State

- What was being worked on (the exact request, if apparent)
- Current progress and what has been completed
- What was being addressed right now (incomplete work or an open thread)
- What remains to be done (specific, not vague)

## Key Information

- Facts and specific details mentioned (names, paths, commands, identifiers)
- Findings from tool calls: what files were read, what commands were run, and what they returned
- Decisions made and why; alternatives considered and discarded
- Any blockers, risks, or open questions identified

## Exact Next Steps

Be specific. Don't write "continue with the task" — write exactly what should happen next, with enough detail that someone reading only this summary could pick up without asking questions.

Tone: write as if briefing a colleague taking over mid-conversation.`

// maybeCompact is runAgentConversation's per-turn compaction check (see
// conversation.go). It sizes req.Contents in tokens (reportedSize) and, once that
// exceeds conv.compactAfterTokens, summarizes everything older than a recent
// window (compactionRecentRatio% of the budget) via the agent's own model,
// replacing the older turns with the summary. state.summary carries forward
// the running summary from a prior pass (folded into the next one, so
// multiple passes across a long conversation stay coherent); state.stalled,
// once true, suppresses all further attempts for the rest of this
// conversation; state.compactions counts the passes that took effect, which
// the step's recorded result reports.
//
// stalled exists for one specific case: a single recent turn (e.g. one huge
// tool result) that by itself exceeds the whole budget. Summarizing again
// immediately wouldn't shrink it — replaceSummary keeps the recent window
// verbatim, only the older portion gets truncated (via buildSummarizePrompt's
// compactionMaxResultBytes cap) — so retrying every subsequent turn would
// just pay for LLM calls that cannot fix the actual problem. This does give
// up a compaction opportunity that could in principle appear later (once
// enough further turns accumulate that the oversized turn finally ages out
// of the recent window and gets swept into a future summary), which is a
// known, accepted limitation for a first version: an operator who hits this
// should lower compact_after_tokens or a tool's own output budget, not rely
// on an automatic retry to eventually work around it.
//
// The summary request is a real model call, so its reported usage counts
// toward the step's spend and both ceilings. A summary that crosses one
// stops the step (the only error returned): unlike a final answer, which is
// kept because nothing is spent after it, a summary always has another
// request behind it. The breached summary is not applied — the model never
// worked from it — so no marker is recorded either.
//
// Any other summarization failure (a transport error, a cancelled context)
// is logged and passed through unchanged — matching the codebase's existing
// rule that a tool failure is data the model reacts to, never a reason to
// abort the attempt. It stays log-only because a failed pass is not stalled
// and retries every turn, where a step note would repeat on each.
// maybeCompact only ever reads/mutates req.Contents, size and state's
// compaction fields; it never touches turn counting, trajectory, or verdict
// tracking.
func maybeCompact(ctx context.Context, llm model.LLM, req *model.LLMRequest, conv agentConversation, size *reportedSize, state *resumeCheckpoint) error {
	// compactAfterTokens == 0 is compaction switched off outright (an explicit
	// compact_after_tokens: 0 — resolution never produces it from an unset
	// field). The guard lives here rather than at the call site so the turn
	// loop states its own business once.
	if state.stalled || conv.compactAfterTokens <= 0 {
		return nil
	}

	if size.of(req.Contents) <= conv.compactAfterTokens {
		return nil
	}

	recentBudget := conv.compactAfterTokens * compactionRecentRatio / 100

	splitIdx := findSplitIndex(req.Contents, recentBudget)
	oldContents := req.Contents[:splitIdx]
	recentContents := req.Contents[splitIdx:]

	if len(oldContents) == 0 {
		// Over budget, but nothing old enough yet to summarize away (a very
		// short conversation whose few turns already fit the recent window).
		// Not stalled: as soon as another turn is appended, req.Contents
		// grows and this is re-evaluated fresh.
		return nil
	}

	summarized, overBudget, err := summarizeConversation(ctx, llm, conv.usage, oldContents, state.summary)
	if err != nil {
		slog.WarnContext(ctx, "agent.compaction_failed", "error", err)

		return nil
	}

	if overBudget {
		return conv.usage.exceededError()
	}

	replaceSummary(req, summarized, recentContents)
	// The reported count described the history just replaced; until the next response reports again, the estimate is the only honest size.
	*size = reportedSize{}
	// The FIRST message, not whichever one is being answered: compaction
	// summarizes the OLD turns and keeps the recent ones, so a later message is
	// still verbatim in the history. The opening task is the one at risk of
	// being summarized into a paraphrase, and it is the one the model must not
	// lose.
	injectContinuation(req, conv.opening())

	state.summary = summarized
	state.compactions++

	conv.env.transcript.compaction(compactionLabel(len(oldContents), len(recentContents)), summarized)

	slog.InfoContext(ctx, "agent.compaction", "summarized_turns", len(oldContents), "recent_turns", len(recentContents))

	if recent := estimateContentTokens(recentContents); recent > conv.compactAfterTokens {
		// Name the budget and the field that changes it. The message used to
		// describe the mechanism ("recent window alone exceeds the budget")
		// and nothing else, so the first symptom of a budget set 10x too low
		// for the model read like a bug in the agent loop rather than a
		// setting anyone could fix.
		events.Note(ctx, events.NoteWarn, fmt.Sprintf(
			"compaction stalled: the most recent turns alone (~%d tokens) exceed compact_after_tokens: %d, so summarizing again cannot help; "+
				"compaction is off for the rest of this conversation. Raise compact_after_tokens: on this agent "+
				"(or lower a tool's own output budget, if one result is oversized)",
			recent, conv.compactAfterTokens))

		state.stalled = true
	}

	return nil
}

// compactionLabel says what a compaction did. The marker lands after every
// turn so far, but the recent window was KEPT, not summarized — a label naming
// only the summarized count would repeat the very lie the marker exists to
// fix. "messages", not turns: these are genai contents, including a previous
// pass's summary and continuation message.
func compactionLabel(summarized, kept int) string {
	if kept == 0 {
		return fmt.Sprintf("compacted: %d messages summarized", summarized)
	}

	return fmt.Sprintf("compacted: %d older messages summarized, last %d kept verbatim", summarized, kept)
}

// findSplitIndex walks contents backward, accumulating estimated tokens,
// until recentBudget is reached, then hands the candidate boundary to
// safeSplitIndex so the split never lands mid tool-call/tool-response pair.
// Returns 0 (nothing to compact — the whole conversation already fits the
// recent budget) when contents is empty or the walk never reaches the
// budget.
func findSplitIndex(contents []*genai.Content, recentBudget int) int {
	tokens := 0

	for i := len(contents) - 1; i >= 0; i-- {
		if contents[i] == nil {
			continue
		}

		for _, part := range contents[i].Parts {
			tokens += estimatePartTokens(part)
		}

		if tokens >= recentBudget {
			return safeSplitIndex(contents, i)
		}
	}

	return safeSplitIndex(contents, 0)
}

// safeSplitIndex adjusts a candidate split index so it never lands in the
// middle of a tool-call/tool-response pair. It deviates from the
// adk-utils-go reference this is ported from in two places, both found while
// building this port's own tests:
//
//  1. It always clamps to [0, len(contents)] on entry. The reference returns
//     an out-of-range idx unchanged; its own caller can pass a negative index
//     whenever its recentKeep floor exceeds the current content length, and
//     contents[:idx] on a negative idx panics — reachable here for a small
//     compact_after_tokens.
//  2. It allows idx == len(contents) as a final result. The reference clamps
//     that down to len(contents)-1, which can reintroduce the exact
//     dangling-FunctionCall split this function exists to prevent: when
//     walkForwardToPairBoundary legitimately returns len(contents) (the
//     trailing pair(s) all need to move to "old" together), forcing idx back
//     one splits that last pair's FunctionCall from its FunctionResponse
//     again, right after walking forward had correctly kept them together.
//
// It first tries walking backward to a clean boundary (a plain-text turn, or
// the start of a tool pair); if that regresses all the way to 0, it walks
// forward instead, so a conversation made entirely of tool-call/tool-response
// pairs still finds a valid split rather than collapsing everything into
// "recent."
func safeSplitIndex(contents []*genai.Content, idx int) int {
	if idx < 0 {
		idx = 0
	}

	if idx > len(contents) {
		idx = len(contents)
	}

	if idx <= 0 || idx >= len(contents) {
		return idx
	}

	origIdx := idx

	idx = walkBackToPairBoundary(contents, idx)
	if idx <= 0 {
		idx = walkForwardToPairBoundary(contents, origIdx)
	}

	// Unlike the reference, do not clamp idx == len(contents) down to
	// len(contents)-1 here. walkForwardToPairBoundary can legitimately
	// return len(contents) when the trailing pair(s) all need to move to
	// "old" together — that is a safe, valid split (recentContents ends up
	// empty; everything gets swept into the summary cleanly). The
	// reference's own clamp reintroduces exactly the dangling-FunctionCall
	// split this function exists to prevent: forcing idx back to
	// len(contents)-1 there would split the last pair's FunctionCall from
	// its FunctionResponse again, right after walkForwardToPairBoundary had
	// correctly moved past both together.
	if idx < 0 {
		idx = 0
	}

	if idx > len(contents) {
		idx = len(contents)
	}

	return idx
}

// walkBackToPairBoundary walks backward from idx while it sits in the middle
// of a tool-call/tool-response pair (a model turn with a FunctionCall, or the
// user turn carrying its matching FunctionResponse), returning the adjusted
// index — 0 if it exhausted every preceding turn.
func walkBackToPairBoundary(contents []*genai.Content, idx int) int {
	for idx > 0 {
		c := contents[idx]
		if c == nil {
			break
		}

		if c.Role == genai.RoleUser && contentHasFunctionResponse(c) {
			idx--

			continue
		}

		if c.Role == genai.RoleModel && contentHasFunctionCall(c) {
			idx--

			continue
		}

		break
	}

	return idx
}

// walkForwardToPairBoundary walks forward from idx to the nearest complete
// pair boundary — past a model turn's FunctionCall and its matching user
// FunctionResponse — used when walking backward regressed all the way to 0
// (an all-tool-pairs conversation with no plain-text turn to land on).
func walkForwardToPairBoundary(contents []*genai.Content, idx int) int {
	for idx < len(contents) {
		c := contents[idx]
		if c == nil {
			break
		}

		if c.Role == genai.RoleModel && contentHasFunctionCall(c) {
			idx++

			continue
		}

		if c.Role == genai.RoleUser && contentHasFunctionResponse(c) {
			idx++

			break
		}

		break
	}

	return idx
}

func contentHasFunctionCall(c *genai.Content) bool {
	for _, part := range c.Parts {
		if part != nil && part.FunctionCall != nil {
			return true
		}
	}

	return false
}

func contentHasFunctionResponse(c *genai.Content) bool {
	for _, part := range c.Parts {
		if part != nil && part.FunctionResponse != nil {
			return true
		}
	}

	return false
}

// summarizeConversation asks llm to summarize oldContents (folding in
// previousSummary, if this isn't the first pass) via a fresh, tool-less
// request, reusing generateOnce/collectParts exactly as the main
// conversation loop does for an ordinary turn. An empty response (some
// providers return no text for an unusual request shape) falls back to
// buildFallbackSummary rather than losing the turns being compacted away
// entirely.
//
// The response's usage is recorded before its text is looked at, so an empty
// answer that falls back is still counted; overBudget reports that it
// crossed a ceiling.
func summarizeConversation(
	ctx context.Context, llm model.LLM, usage *stepUsage, oldContents []*genai.Content, previousSummary string,
) (summary string, overBudget bool, err error) {
	req := &model.LLMRequest{
		Contents: []*genai.Content{
			{Role: genai.RoleUser, Parts: []*genai.Part{{Text: buildSummarizePrompt(oldContents, previousSummary)}}},
		},
		Config: &genai.GenerateContentConfig{
			SystemInstruction: &genai.Content{Parts: []*genai.Part{{Text: summarizeSystemPrompt}}},
		},
	}

	resp, err := generateOnce(ctx, llm, req)
	if err != nil {
		return "", false, fmt.Errorf("agent: summarize conversation: %w", err)
	}

	usage.warnUnmetered(ctx, resp)
	overBudget = usage.recordSummary(resp)

	_, text := collectParts(resp.Content)
	if text == "" {
		return buildFallbackSummary(oldContents, previousSummary), overBudget, nil
	}

	return text, overBudget, nil
}

// buildSummarizePrompt renders oldContents as a transcript for the
// summarizer model. Unlike the adk-utils-go reference this is adapted from —
// which renders a FunctionCall/FunctionResponse as a bare "[called tool: X]"
// / "[tool X returned a result]" label, discarding the actual arguments and
// results — this includes both, truncated to compactionMaxResultBytes per
// result. For a tool-driven coding agent (steps' primary use case: read
// files, run commands, edit code via run_shell/custom tools) the reference's
// label-only rendering would discard everything the agent actually learned,
// producing a summary like "called repo_shell 15 times" with none of what
// those calls returned — worse than not compacting at all, since the agent
// would confidently continue from a summary that preserved none of its
// findings.
func buildSummarizePrompt(contents []*genai.Content, previousSummary string) string {
	var sb strings.Builder

	sb.WriteString("Provide a detailed summary of the following conversation.\n\n")

	if previousSummary != "" {
		sb.WriteString("[Previous summary for context]\n")
		sb.WriteString(previousSummary)
		sb.WriteString("\n[End previous summary]\n\n")
		sb.WriteString("Incorporate the previous summary into your new summary, updating anything that has changed.\n\n")
	}

	sb.WriteString("[Conversation to summarize]\n")

	for _, content := range contents {
		if content == nil {
			continue
		}

		role := content.Role
		if role == "" {
			role = "unknown"
		}

		for _, part := range content.Parts {
			writeSummarizePart(&sb, role, part)
		}
	}

	sb.WriteString("[End of conversation]\n")

	return sb.String()
}

func writeSummarizePart(sb *strings.Builder, role string, part *genai.Part) {
	if part == nil {
		return
	}

	switch {
	case part.Text != "":
		fmt.Fprintf(sb, "%s: %s\n", role, part.Text)
	case part.FunctionCall != nil:
		fmt.Fprintf(sb, "%s: [called %s with args %v]\n", role, part.FunctionCall.Name, part.FunctionCall.Args)
	case part.FunctionResponse != nil:
		result := truncateForSummary(fmt.Sprintf("%v", part.FunctionResponse.Response))
		fmt.Fprintf(sb, "%s: [%s returned: %s]\n", role, part.FunctionResponse.Name, result)
	}
}

// truncateForSummary caps s at compactionMaxResultBytes, matching
// truncateToolOutput's own marker format (internal/agent/tools.go) so a
// truncated result reads the same way here as it would have in the live
// conversation.
func truncateForSummary(s string) string {
	if len(s) <= compactionMaxResultBytes {
		return s
	}

	return s[:compactionMaxResultBytes] + fmt.Sprintf("\n... [truncated %d bytes]", len(s)-compactionMaxResultBytes)
}

// buildFallbackSummary produces a best-effort summary without calling the
// model — used when summarizeConversation's LLM call returns empty text —
// by concatenating each turn's text (capped at 200 chars apiece). Ported
// from the adk-utils-go reference verbatim.
func buildFallbackSummary(contents []*genai.Content, previousSummary string) string {
	var sb strings.Builder

	if previousSummary != "" {
		sb.WriteString(previousSummary)
		sb.WriteString("\n\n---\n\n")
	}

	for _, content := range contents {
		if content == nil {
			continue
		}

		role := content.Role
		if role == "" {
			role = "unknown"
		}

		for _, part := range content.Parts {
			if part == nil || part.Text == "" {
				continue
			}

			text := part.Text
			if len(text) > 200 {
				text = text[:200] + "..."
			}

			fmt.Fprintf(&sb, "%s: %s\n", role, text)
		}
	}

	return sb.String()
}

// replaceSummary rewrites req.Contents to [summary, recentContents...],
// discarding everything older than the split point maybeCompact computed.
func replaceSummary(req *model.LLMRequest, summary string, recentContents []*genai.Content) {
	summaryContent := &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{
			{Text: fmt.Sprintf("[Previous conversation summary]\n%s\n[End of summary — conversation continues below]", summary)},
		},
	}

	req.Contents = append([]*genai.Content{summaryContent}, recentContents...)
}

// injectContinuation appends a message telling the model the conversation
// was just compacted and it should carry on rather than treat the summary as
// a new, unrelated request. prompt, when non-empty (the step's own prompt:,
// via conv.prompt), is echoed back for grounding.
func injectContinuation(req *model.LLMRequest, prompt string) {
	msg := "[System: the conversation was compacted because it exceeded the context budget. " +
		"The summary above contains all prior context. Continue working without asking to repeat anything.]"

	if prompt != "" {
		msg = fmt.Sprintf(
			"[System: the conversation was compacted because it exceeded the context budget. "+
				"The summary above contains all prior context. The original request was: `%s`. "+
				"Continue working on it without asking to repeat anything.]", prompt)
	}

	req.Contents = append(req.Contents, &genai.Content{
		Role:  genai.RoleUser,
		Parts: []*genai.Part{{Text: msg}},
	})
}

// estimatePartTokens returns a rough token count for a single Part, using
// the same ~4-chars-per-token heuristic the rest of this feature is built
// on. It is the whole count only when the provider reports no usage; otherwise it covers what was appended since the last report (reportedSize).
// Covers only the Part kinds steps' own conversation loop ever produces
// (Text, FunctionCall, FunctionResponse, and the InlineData an image read_file
// result carries); the adk-utils-go reference also accounts for
// ToolCall/ToolResponse/PartMetadata, none of which steps sets anywhere.
func estimatePartTokens(part *genai.Part) int {
	if part == nil {
		return 0
	}

	// An image costs what its pixels cost, not what its bytes would as text:
	// len/4 of a megabyte screenshot is a quarter of a million tokens, enough
	// to compact the conversation on the spot.
	if part.InlineData != nil {
		return imageTokenEstimate
	}

	total := 0

	if part.Text != "" {
		total += len(part.Text) / 4
	}

	if part.FunctionCall != nil {
		total += len(part.FunctionCall.Name) / 4

		for k, v := range part.FunctionCall.Args {
			total += len(k) / 4
			total += len(fmt.Sprintf("%v", v)) / 4
		}
	}

	if part.FunctionResponse != nil {
		total += len(part.FunctionResponse.Name) / 4
		total += len(fmt.Sprintf("%v", part.FunctionResponse.Response)) / 4
	}

	return total
}

// imageTokenEstimate is about what one image costs once a provider has scaled
// it: Anthropic's ceiling (a long side of 1568 pixels, at width*height/750
// tokens), which is in the same range as OpenAI's tiled count.
const imageTokenEstimate = 1600

// reportedSize is what the provider last said the conversation cost: the prompt it read plus the completion now appended to it, covering req.Contents[:upTo]. It counts the system prompt and tool schemas with the provider's own tokenizer, which the len/4 estimate cannot; the estimate only covers what was appended since. Zero tokens means nothing was reported.
type reportedSize struct {
	tokens int
	upTo   int
}

// observe keeps the previous report when a response carries none: its upTo still marks a prefix of the history, and the estimate covers the rest.
func (r *reportedSize) observe(resp *model.LLMResponse, contents int) {
	if resp == nil || resp.UsageMetadata == nil || resp.UsageMetadata.PromptTokenCount <= 0 {
		return
	}

	// Candidates, not Total: Total includes thinking tokens, which are not resent.
	*r = reportedSize{
		tokens: int(resp.UsageMetadata.PromptTokenCount) + int(resp.UsageMetadata.CandidatesTokenCount),
		upTo:   contents,
	}
}

func (r *reportedSize) of(contents []*genai.Content) int {
	if r.tokens <= 0 || r.upTo > len(contents) {
		return estimateContentTokens(contents)
	}

	return r.tokens + estimateContentTokens(contents[r.upTo:])
}

// estimateContentTokens sums estimatePartTokens across contents. It sees req.Contents only, never the system prompt or tool schemas, which is why reportedSize prefers the provider's count when there is one.
func estimateContentTokens(contents []*genai.Content) int {
	total := 0

	for _, content := range contents {
		if content == nil {
			continue
		}

		for _, part := range content.Parts {
			total += estimatePartTokens(part)
		}
	}

	return total
}

// logCompactionBudget states the conversation-size budget in force, once per
// agent step, alongside the model's context window when it is known.
//
// It exists because the budget was previously discoverable only by reading
// the source. Compaction is ON by default, so an agent pointed at a 1M-context
// model compacted at 102,400 tokens — a tenth of capacity — silently and
// forever, paying for a summarization call each time that bought nothing. The
// first visible symptom was a stall warning that read like an agent-loop bug.
func logCompactionBudget(ctx context.Context, ri config.ResolvedInvocation) {
	if ri.CompactAfterTokens <= 0 {
		slog.DebugContext(ctx, "agent.compaction_budget", "agent", ri.AgentName, "model", ri.ModelName, "compaction", "disabled")

		return
	}

	fields := []any{
		"agent", ri.AgentName,
		"model", ri.ModelName,
		"compact_after_tokens", ri.CompactAfterTokens,
	}

	if ri.ContextWindow > 0 {
		fields = append(fields, "context_window", ri.ContextWindow)
	} else {
		// Unrecognized model: the budget is an assumption, and saying so is
		// the difference between "this is tuned for my model" and "nobody
		// knows how big my model's window is".
		fields = append(fields, "context_window", "unknown", "assumed_window", defaultContextWindowNote)
	}

	slog.InfoContext(ctx, "agent.compaction_budget", fields...)
}

// defaultContextWindowNote describes the fallback in the one place a log line
// needs to name it. internal/config owns the number itself.
const defaultContextWindowNote = "128000 (set context_window: if your model differs)"
