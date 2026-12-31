package agent

import (
	"encoding/json"
	"fmt"
	"sync"

	"google.golang.org/genai"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/redact"
)

// maxRecordedResultBytes caps how much of a single tool result a run's record
// keeps. Results are already bounded by maxToolOutputBytes for what the
// model sees; this cap keeps a transcript from becoming a second full copy of
// every tool's output while staying close enough to what the model actually
// read (16KB vs the 32KB inline cap) that a transcript reader is rarely
// looking at a truncation marker where the decisive evidence was.
const maxRecordedResultBytes = 16_384

// transcriptRecorder publishes a conversation's turns, in order, to the run's event bus, which is their one record: the run page reads them back from run_events, live or afterwards (steps#446).
//
// runAgentConversation threads it through toolEnv so a sub-agent's turns are published one level under its parent's. All methods are nil-safe: a toolImpl invoked outside a conversation (tests, direct calls) carries no recorder.
type transcriptRecorder struct {
	// mu guards fork: on the CLI path the stream parser opens and closes it while bridged tool calls read it from the HTTP server's goroutine.
	mu sync.Mutex
	// fork is the CLI subagent currently open, if any — see openFork.
	fork *cliFork
	// live carries the bus plus the identity every published event needs.
	// Zero value publishes nowhere, which is what a test or a terminal run
	// gets.
	live liveContext
}

// liveContext is what the recorder needs in order to publish an event that
// means something to a reader: which run, job, and step the conversation
// belongs to.
//
// It holds the BUS, not the context that carried it. A context stored in a
// struct outlives the call it belongs to and quietly carries a cancellation
// nobody expects; the bus is the only thing actually needed here, and
// resolving it once at construction is both cheaper and honest about the
// lifetime.
type liveContext struct {
	bus       *events.Bus
	runID     string
	job       string
	stepIndex int
	stepName  string
	// stepID is the step's place in the run's display tree, so a turn hangs
	// under the step that produced it rather than being matched back by
	// (index, name) — a pair a try: shares with the step inside it.
	stepID int64
	// depth is how deep in the sub-agent tree this conversation sits. A
	// child's events are published too — a delegation that takes a minute is
	// the thing a watcher most wants to see progressing — and depth is how a
	// reader tells them from the parent's own.
	depth int
	// secrets is the run's own set, not a copy: a value resolved after the conversation started is masked too.
	secrets *redact.Secrets
}

// liveIdentity returns r's live context, or the zero value when r is nil —
// what a toolImpl invoked outside a conversation (a test, a direct call)
// sees. Lets a log call site read job/step/run identity without its own nil
// check on the recorder.
func (r *transcriptRecorder) liveIdentity() liveContext {
	if r == nil {
		return liveContext{}
	}

	return r.live
}

// publish sends one recorded event to the bus, if there is one.
func (r *transcriptRecorder) publish(eventType, text, name, detail string) {
	if r == nil || r.live.bus == nil {
		return
	}

	// Bus.Publish, unlike events.Publish, applies no scrub of its own.
	text, detail = r.live.secrets.String(text), r.live.secrets.String(detail)

	r.live.bus.Publish(events.Event{
		Type:      eventType,
		RunID:     r.live.runID,
		Job:       r.live.job,
		StepIndex: r.live.stepIndex,
		StepName:  r.live.secrets.String(r.live.stepName),
		StepID:    r.live.stepID,
		StepKind:  "agent",
		Text:      text,
		Name:      name,
		Detail:    detail,
		// Depth rides in Status rather than growing the event for one
		// consumer: a reader only ever asks "is this nested", and the field
		// is unused for agent traffic otherwise.
		Status: depthLabel(r.live.depth),
	})
}

// depthLabel renders sub-agent nesting depth, empty at the top level so the
// common case carries nothing.
func depthLabel(depth int) string {
	if depth <= 0 {
		return ""
	}

	return fmt.Sprintf("depth:%d", depth)
}

// text records the model's visible text for a turn, including text that
// accompanies tool calls mid-conversation — that running commentary is
// exactly what the bounded trajectory drops.
func (r *transcriptRecorder) text(text string) {
	if r == nil || text == "" {
		return
	}

	r.publish(events.TypeAgentText, text, "", "")
}

// system records the system prompt a conversation started with. Called once,
// from buildAgentRequest's fresh branch (never on a failover resume, which
// reuses the same conversation rather than starting a new one) — the same
// placement user() uses, for the same reason.
//
// Bounded the same as a tool result: a system_file: can be arbitrarily large,
// and on the CLI path this is also where the whole rendered prompt lands
// (recordCLIOpening), which folds in every upstream/context block with no
// cap of its own (renderCLIPrompt). Capping here, once, protects every
// caller instead of relying on each one to remember to.
func (r *transcriptRecorder) system(text string) {
	if r == nil || text == "" {
		return
	}

	text = r.bounded(text)

	r.publish(events.TypeAgentSystem, text, "", "")
}

// user records a user/task message: the opening message a conversation
// starts with, or a later message: entry sent mid-conversation via advance.
// Both call sites fire exactly once per real message — see buildAgentRequest
// and advance in conversation.go.
//
// Bounded like system(): the CLI path's recordCLIOpening/
// recordCLIMessageDelivery record the fully-rendered prompt here, which can
// carry an unbounded context_paths:/upstream block folded in by
// renderCLIPrompt.
func (r *transcriptRecorder) user(text string) {
	if r == nil || text == "" {
		return
	}

	text = r.bounded(text)

	r.publish(events.TypeAgentUser, text, "", "")
}

// compaction records the point older turns were replaced by summary. Its own
// type rather than a user event, so a reader draws a boundary instead of
// something somebody said — and from here on the summary is what the model
// had, so the transcript must carry it.
func (r *transcriptRecorder) compaction(label, summary string) {
	if r == nil {
		return
	}

	summary = r.bounded(summary)

	r.publish(events.TypeAgentCompaction, summary, label, "")
}

// call records one model-authored tool call, with over-long argument values
// elided the same way the trajectory elides them (truncateArgs).
func (r *transcriptRecorder) call(name string, args map[string]any) {
	if r == nil {
		return
	}

	bounded := truncateArgs(args, r.live.secrets)
	r.publish(events.TypeAgentCall, "", name, renderArgs(bounded, r.live.secrets))
}

// renderArgs renders a call's arguments as the one string an event carries, masked before it is cut: truncateArgs masks only top-level strings, and a secret straddling the cut would keep its head.
func renderArgs(args map[string]any, secrets *redact.Secrets) string {
	if len(args) == 0 {
		return ""
	}

	data, err := json.Marshal(args)
	if err != nil {
		return ""
	}

	return truncateToolOutputLimit(secrets.String(string(data)), maxRecordedResultBytes)
}

// results records the tool results a turn produced, in order.
func (r *transcriptRecorder) results(parts []*genai.Part) {
	if r == nil {
		return
	}

	for _, part := range parts {
		if part.FunctionResponse == nil {
			continue
		}

		r.result(part.FunctionResponse.Name, renderResultContent(part.FunctionResponse.Response, r.live.secrets))
	}
}

// result records ONE tool result already rendered to text AND already bounded
// by whoever rendered it — renderResultContent below on the hosted path,
// recordCLIResults on the CLI one.
//
// The seam between the two paths: the hosted loop arrives with genai parts and
// flattens them above, while a CLI transcript arrives as a name and a content
// string it read off the child's stream (see clistream.go). Both land here, so
// there is one place a result becomes an event and no way for the two to
// drift.
//
// It deliberately does not cap again. truncateToolOutputLimit appends a marker
// naming how much it dropped, so re-capping an already-marked string cuts that
// marker off and replaces it with one reporting the MARKER's own size — a
// 100KB result then claims 25 bytes were truncated.
func (r *transcriptRecorder) result(name, content string) {
	if r == nil || name == "" {
		return
	}

	r.publish(events.TypeAgentResult, "", name, content)
}

// bounded masks text and then caps it for the transcript. In that order: masking replaces only a whole value, so a secret straddling a cut made first would be kept with all but its tail in clear.
func (r *transcriptRecorder) bounded(text string) string {
	if r != nil {
		text = r.live.secrets.String(text)
	}

	return truncateToolOutputLimit(text, maxRecordedResultBytes)
}

// subagent records one delegation, under the parent's own depth; the child's turns were published one level deeper as it took them. Called for a failed child too, whose trace is needed most.
func (r *transcriptRecorder) subagent(agent, request string) {
	if r == nil {
		return
	}

	r.publish(events.TypeAgentSubagent, request, agent, "")
}

// childRecorder returns a recorder for a delegated conversation, publishing
// to the same bus one level deeper. This is what makes
// a sub-agent's work visible while it happens rather than only in the parent's
// summary of it afterwards.
//
// It keeps the PARENT's step identity. A consumer groups events by the step
// they belong to, and a child's turns belong to the step that delegated them;
// republishing them under the child agent's name detaches them from that
// step, which under a concurrent fan-out lands them on whichever sibling cell
// happened to be running. Depth marks the nesting, and the delegation event
// itself already names the agent.
func (r *transcriptRecorder) childRecorder() *transcriptRecorder {
	if r == nil {
		return &transcriptRecorder{}
	}

	child := &transcriptRecorder{live: r.live}
	child.live.depth = r.live.depth + 1

	return child
}

// renderResultContent flattens a tool's FunctionResponse map to a bounded
// string for the transcript.
//
// The string values are capped BEFORE marshaling, not after. A read_file
// result carries up to maxReadFileBytes (100,000) and this keeps 4,096 of it,
// so marshaling first meant JSON-escaping ~100KB on every tool result of every
// turn purely to throw almost all of it away — work that scaled with turns ×
// concurrent cells while the output never exceeded the cap. Capping first
// bounds what the encoder ever touches.
//
// Masked before each cut, as bounded is: a secret straddling one would keep its head.
//
// truncateToolOutputLimit is the package's existing "cap and say so" helper,
// used here rather than a third spelling of the same marker.
func renderResultContent(response map[string]any, secrets *redact.Secrets) string {
	bounded := make(map[string]any, len(response))

	for key, value := range response {
		if text, ok := value.(string); ok {
			bounded[key] = truncateToolOutputLimit(secrets.String(text), maxRecordedResultBytes)

			continue
		}

		bounded[key] = value
	}

	data, err := json.Marshal(bounded)
	if err != nil {
		return fmt.Sprintf("%v", bounded)
	}

	// A non-string value (a big structured MCP result) can still overshoot, so
	// the whole rendering is capped too — now on something already close to
	// the bound rather than on an unbounded blob.
	return truncateToolOutputLimit(secrets.String(string(data)), maxRecordedResultBytes)
}
