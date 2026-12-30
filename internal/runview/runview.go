// Package runview folds a run's recorded events into the step tree a reader
// sees. It is the one fold both front ends draw from — the browser transcript
// (internal/web) and the terminal — so the two cannot disagree about what a
// run looked like.
//
// A run's events arrive as a flat ordered log (because that is what actually
// happened, including concurrent steps interleaving), and a reader needs them
// as steps with their traffic underneath. Everything here does that reshaping
// and nothing else — no queries, no rendering — so the shapes are testable
// without a server or a terminal.
package runview

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// Transcript is the part of a run the event log alone determines.
type Transcript struct {
	Run store.RunRow
	// Steps is every step of the run in start order, flat. The page renders
	// Roots instead; this is what the run-level questions (what changed, what
	// was cached) are still asked of, because they are about the run and not
	// about its shape.
	Steps []*Step
	// Roots are the steps at the top of the plan, each holding its subtree.
	Roots    []*Step
	JobError string
	// Notes are the run's notes that belong to no step it recorded: said at the job level, or by a step whose start never reached the log.
	Notes []Note
	// LastSeq is the highest event sequence this view already renders, and it
	// is what the live stream must resume AFTER.
	//
	// Without it the stream opened at ?after=0 and replayed events the page
	// had already drawn, appending a second copy of every turn and every line
	// of output a run had produced before the tab was opened — visible on
	// exactly the page a person opens while a run is in flight.
	LastSeq int64
}

// Running reports a run still in flight, which is what decides whether the page opens a live event stream.
func (r Transcript) Running() bool { return r.Run.Status == store.RunRunning }

// ended reports a run whose status is one FinishRun writes. An allow-list,
// not !Running: the terminal live view folds against a ZERO RunRow while the
// run is in flight, and an unknown status must keep a live step live — a
// stuck clock is the lesser wrong than a running step drawn as dead.
func (r Transcript) ended() bool {
	switch r.Run.Status {
	case store.RunSucceeded, store.RunFailed, store.RunErrored, store.RunAborted, store.RunSuperseded:
		return true
	case store.RunRunning:
		return false
	default:
		return false
	}
}

// HasSkipped reports whether any step replayed from cache. The page explains
// folding only when there is something folded — an explanation of a mechanism
// the reader cannot see on the page is noise.
func (r Transcript) HasSkipped() bool {
	for _, step := range r.Steps {
		if step.Skipped() {
			return true
		}
	}

	return false
}

// Step is one step of a run, with whatever the step produced beneath it —
// including, for a block step, the steps that ran inside it.
type Step struct {
	// ID and ParentID are the run's display tree (see events.Event). Zero on
	// a run recorded before the tree existed, which folds back to the flat
	// list this page used to be.
	ID       int64
	ParentID int64
	// Children are the steps that ran inside this one, in start order.
	Children []*Step
	// FirstSeq is the sequence of the event that PUT this step on the page,
	// which is what the live stream asks when deciding whether the reader
	// already has the row. Not always a step.started: a step swallowed by a
	// chain skip is opened by its step.skipped, and asking about starts alone
	// meant such a row was swapped over an id that was never drawn — an
	// out-of-band swap htmx drops in silence.
	FirstSeq int64
	Index    int
	Name     string
	Kind     string
	Status   string
	Hash     string
	Reason   string // why it was skipped, when it was
	Error    string
	// Worker is where the step's commands ran, "tag (address)", empty for
	// this machine. Drawn because a red step on a fleet otherwise names no
	// machine — see events.Event.Worker.
	Worker   string
	Duration time.Duration
	Started  time.Time
	// Deadline is when a running agent step's resolved timeout: expires —
	// Started plus the ceiling. Never set by the fold: the caller holding the configuration fills it in (web's attachStepDeadlines).
	// Zero (HasDeadline false) for a finished or non-agent step, an
	// unlimited timeout, or a run whose configuration no longer matches
	// what is loaded — the same "unknowable, not uncapped" reasoning
	// web's runView.Ceilings documents.
	Deadline time.Time
	// Timeout is the agent step's resolved per-attempt timeout:, finished or
	// not — what Slow measures a request against. Never set by the fold: the
	// caller holding the configuration fills it in (web's
	// attachStepDeadlines). Zero for unlimited, unknowable or non-agent.
	Timeout time.Duration
	// Ended is when the step's end event was recorded, zero while it runs.
	Ended time.Time
	// Turns is agent conversation traffic that arrived while this step was
	// the one running. Empty for every other kind.
	Turns []Turn
	// Result is the node's recorded result, decoded — the verdict, the
	// response, the trajectory. Nil when the step recorded none.
	Result map[string]any
	// Outputs is what the step printed, one entry per output event.
	//
	// A slice rather than a string because a step with attempts: publishes one
	// output per attempt, and the live stream appends a block for each. Held as
	// a single overwritten string, the page a reader watched three attempts on
	// would silently drop two of them at the closing reload.
	Outputs []string
	// KeptOutputs is, beside each of Outputs, the ordinal its whole is stored under when the record elided it, or "".
	KeptOutputs []string
	// Streaming is what a running step has printed so far, a chunk per event (TypeStepOutputChunk). Emptied by the step's TypeStepOutput, which records the same bytes whole.
	Streaming []string
	// Notes is what the step's machinery said about it, in order.
	Notes []Note
	// RoutedTo is where a to:/verdicts: route sent the plan after this step, from its route note; empty when it went on to the next step.
	RoutedTo string
	// routedSeq is the route note's sequence: when a loop GroupLoops builds became news to a reader.
	routedSeq int64
	// relayed is a container's error that a step inside it already carries; see Relayed.
	relayed bool
	// tolerated is set by a try:'s note; see Tolerated.
	tolerated bool
	// expected is how many cells a matrix said it expanded to, and cached how many of those it passed over as unchanged, which never open a row; see Rollup.
	expected, cached int
	// attempts marks where each attempt after the first began; see Attempts.
	attempts []attemptMark
	// synthetic is the key and anchor of a row GroupLoops made, which no event names.
	synthetic string
	// Facts is what a get's or put's resource said about the version it fetched or published, in order.
	Facts []Fact
	// Tests is what the step's test_reports: said, from its last attempt; nil when it said nothing.
	Tests *events.TestSummary
	// ImageSource is the artifact the step's image: named, when it named one, and ImageNote the note that said so. Held apart from Notes because the page says it on the step's placement line, which already carries the reference the note would repeat; a step that failed before it was placed has no such line, and shows the note.
	ImageSource string
	ImageNote   Note
	// unreported is set by settle, never by the fold: see Unreported.
	unreported bool
	// collateral is set by settle: an abort beside a sibling that really
	// failed, which is what fail_fast does to the rest of its branches.
	collateral bool
	// superseded is set by settle: an abort under a run a newer version replaced, which stopped the step without it failing.
	superseded bool
	// pending is when each conversation depth last sent the model a request
	// still unanswered. On the step rather than rebuilt per View because the
	// live Folder folds in batches and a request can straddle two.
	//
	// ponytail: two sub-agents running concurrently at one depth share a
	// slot and can misattribute; key it by delegation if that shows up.
	pending map[int]time.Time
	// calling is when each depth's unanswered tool batch was called, for Ran; on the step for pending's reason.
	calling map[int]time.Time
}

// slowShare is the fraction of a step's timeout (1/slowShare) above which one
// model request is flagged: a handful of those is the whole budget.
const slowShare = 10

// Slow reports a request that took more than a tenth of the step's timeout.
// Never with no known timeout — unknowable, not uncapped, as for Deadline.
func (s Step) Slow(took time.Duration) bool {
	return s.Timeout > 0 && took*slowShare > s.Timeout
}

// observe times a turn against the request that produced it. Only the first
// model turn after a request is sent carries the time: the text and calls of
// one response share a request, and repeating the number would read as the
// time multiplied.
func observe(s *Step, turn *Turn) {
	switch turn.Type {
	case events.TypeAgentSystem, events.TypeAgentUser, events.TypeAgentResult,
		events.TypeAgentText, events.TypeAgentCall, events.TypeAgentCompaction:
		// A depth speaking again means every conversation below it is over:
		// a sub-agent that died mid-request never answers, and its slot
		// would otherwise be what Unanswered blames for the parent's end.
		forgetDeeper(s.pending, turn.Depth)
		forgetDeeper(s.calling, turn.Depth)
	}

	timeTool(s, turn)

	switch turn.Type {
	case events.TypeAgentText, events.TypeAgentCall, events.TypeAgentCompaction:
		if sent, ok := s.pending[turn.Depth]; ok {
			if !turn.At.IsZero() {
				turn.Took = max(turn.At.Sub(sent), 0)
			}

			delete(s.pending, turn.Depth)
		}
	}

	switch turn.Type {
	// A compaction is a request of its own (the summary call), and the next
	// one is sent after it: counting from before it would bill the summary
	// to the request that follows.
	case events.TypeAgentSystem, events.TypeAgentUser, events.TypeAgentResult, events.TypeAgentCompaction:
		// Cleared, not kept: the old boundary is not when this request went out.
		if turn.At.IsZero() {
			delete(s.pending, turn.Depth)

			return
		}

		if s.pending == nil {
			s.pending = map[int]time.Time{}
		}

		s.pending[turn.Depth] = turn.At
	}
}

func forgetDeeper(sent map[int]time.Time, depth int) {
	for d := range sent {
		if d > depth {
			delete(sent, d)
		}
	}
}

// timeTool sets Ran on the first result after a batch of calls; a zero timestamp on either side times nothing.
func timeTool(s *Step, turn *Turn) {
	switch turn.Type {
	case events.TypeAgentCall:
		if _, open := s.calling[turn.Depth]; open || turn.At.IsZero() {
			return
		}

		if s.calling == nil {
			s.calling = map[int]time.Time{}
		}

		s.calling[turn.Depth] = turn.At
	case events.TypeAgentResult:
		called, ok := s.calling[turn.Depth]
		if !ok {
			return
		}

		delete(s.calling, turn.Depth)

		if !turn.At.IsZero() {
			turn.Ran = max(turn.At.Sub(called), 0)
		}
	}
}

// Unanswered is the request a failed step ended waiting on, as a turn whose
// Took is how long it had been in flight — the number a timed-out step is
// read for, which no recorded turn carries because the reply never came. The
// zero Turn when the step did not fail, or was not waiting on the model.
// Failed only: a step that passed was not cut off.
//
// ponytail: a tool result is taken as the next request going out, so a
// step failed by what the loop decided right after one (loop detection, a
// required tool never satisfied, an expired question) is drawn as waiting on
// a request never sent. The events carry no "request sent" marker; the agent
// already times each request in nextResponse, and publishing that is the fix.
func (s Step) Unanswered() Turn {
	if !s.Failed() || s.Ended.IsZero() {
		return Turn{}
	}

	var (
		newest time.Time
		depth  int
		found  bool
	)

	// The newest, because that is the request the end interrupted; the
	// deeper on a tie, because a delegation's request goes out after its
	// parent's. Chosen before Took is judged, so map order cannot decide it.
	for d, sent := range s.pending {
		if !found || sent.After(newest) || (sent.Equal(newest) && d > depth) {
			newest, depth, found = sent, d, true
		}
	}

	if !found || !s.Ended.After(newest) {
		return Turn{}
	}

	return Turn{Depth: depth, At: s.Ended, Took: s.Ended.Sub(newest)}
}

// Note is one TypeStepNote, as a reader sees it.
type Note struct {
	Level string
	Text  string
	At    time.Time
}

// Warn reports a note worth a reader's attention, not only their record.
func (n Note) Warn() bool { return n.Level == events.NoteWarn }

// Fact is one name/value pair a resource reported, as a reader sees it.
type Fact struct {
	Name  string
	Value string
	// Published is a put's: what the run published, rather than what it fetched.
	Published bool
}

// Link is the value as a link a reader may follow, or "" for one that is not an http or https address.
func (f Fact) Link() string {
	link, _ := events.FactLink(f.Value)

	return link
}

// Published is one link a run published, and the step that published it.
type Published struct {
	Step string
	Fact Fact
}

// Published is every link the run's puts reported, in the order the steps ran.
func (r Transcript) Published() []Published {
	var published []Published

	for _, step := range r.Steps {
		for _, fact := range step.Facts {
			if fact.Published && fact.Link() != "" {
				published = append(published, Published{Step: step.Name, Fact: fact})
			}
		}
	}

	return published
}

// Running reports a step that started and has not reported an end, on a run
// that has not ended either.
func (s Step) Running() bool { return s.open() && !s.unreported }

// Unreported reports a step the run ended without hearing the end of. Neither
// running nor the run's outcome: it never said how it did, and claiming
// "failed" for it would be as much a guess as the clock that kept ticking.
func (s Step) Unreported() bool { return s.unreported }

// stepRunning is a step Status nothing publishes today (no events constant); kept so a foreign or stored "running" row still reads as open.
const stepRunning = "running"

// open is Running as the events alone answer it. The fold asks this rather
// than Running, so what it decides never depends on the row the last View
// happened to be handed.
func (s Step) open() bool { return s.Status == "" || s.Status == stepRunning }

// Elapsed is how long a running step has been running, for the row's own
// clock. The page's timer script keeps it counting; this is what it reads
// before the first tick, and what a reader with scripting off sees.
func (s Step) Elapsed() time.Duration {
	if s.Started.IsZero() {
		return 0
	}

	return time.Since(s.Started)
}

// HasDeadline reports whether Deadline could be resolved for this step.
func (s Step) HasDeadline() bool { return !s.Deadline.IsZero() }

// Remaining is how long until Deadline, for the row's own clock — the
// countdown counterpart to Elapsed, floored at 0 rather than going negative
// for the rare page load that lands after the deadline technically passed
// but before the step's own end event has arrived.
func (s Step) Remaining() time.Duration {
	if s.Deadline.IsZero() {
		return 0
	}

	if remaining := time.Until(s.Deadline); remaining > 0 {
		return remaining
	}

	return 0
}

// Skipped reports a step that did not execute.
func (s Step) Skipped() bool { return s.Status == events.StatusSkipped }

// Failed reports a step that ended badly, by any classification.
func (s Step) Failed() bool {
	return s.Status == events.StatusFailed || s.Status == events.StatusErrored || s.Status == events.StatusAborted && !s.superseded
}

// Superseded reports a step stopped because a newer version replaced its run: aborted, and no failure of its own.
func (s Step) Superseded() bool { return s.superseded }

// Routed reports a failure a to: route consumed: the step failed, and the plan went where the route said instead of failing the job.
func (s Step) Routed() bool { return s.Status == events.StatusFailed && s.RoutedTo != "" }

// Broke reports a failure that was not routed: the kind that turns a run red, opens a row, and is what f finds.
func (s Step) Broke() bool { return s.Failed() && !s.Routed() && !s.Tolerated() }

// Container reports a step that ran other steps inside it, hooks included:
// it is what draws a subtree at all.
func (s Step) Container() bool { return len(s.Children) > 0 }

// Hook reports a hook's own row — an on_failure/ensure/… that ran after the
// step or job it guards, rather than a step of the plan.
func (s Step) Hook() bool { return s.Kind == events.KindHook }

// Block reports a step that contains plan steps, as distinct from a step
// whose only children are its hooks: a task with an ensure: is still a task,
// and the questions a block answers (open it, roll it up, leave its output to
// the steps inside) are wrong for it.
func (s Step) Block() bool {
	for _, child := range s.Children {
		if !child.Hook() {
			return true
		}
	}

	return false
}

// OpenByDefault reports a row the page draws expanded: only the path to a
// failure or to live work, because a reader opening a finished run came for
// what broke, and every passed transcript drawn open buries it. Everything
// else is one click (or e) away.
//
// An abort beside a sibling that really failed does not open: fail_fast
// aborts the rest of its branches, and opening each would rebuild the wall
// around the one real failure. Any other abort does — a timeout or a user
// abort is the failure, and its output is why the run stopped. A passed
// block never opens for what is inside it — a failure under one was
// tolerated by design (a try:, a race: loser), the rollup still says so, and
// f still finds it. A running hook does not open its step: the row would
// fold shut under the reader the moment the hook passed. A put opens on the
// version it produced.
func (s Step) OpenByDefault() bool {
	switch {
	case s.Broke() && !s.collateral,
		s.Unreported(),
		s.Kind == "put",
		s.Running() && (len(s.Turns) > 0 || s.Block()):
		return true
	}

	return s.openedByChild()
}

// openedByChild reports a child that opens its parent: a failed hook, or a
// plan step still at work or never heard from again. The second covers a
// finish the store sink dropped, which leaves a running child under a
// finished block — unreported once the run ends — and neither may be folded
// away under a passed block.
func (s Step) openedByChild() bool {
	for _, child := range s.Children {
		if child.Hook() && child.Failed() || !child.Hook() && (child.Active() || child.stalled()) {
			return true
		}
	}

	return false
}

// stalled reports an unreported step at or under s.
func (s Step) stalled() bool {
	if s.Unreported() {
		return true
	}

	for _, child := range s.Children {
		if child.stalled() {
			return true
		}
	}

	return false
}

// InnermostFailure is the step that actually broke: the first failed step,
// in plan order, with no failed step inside it. Every failed ancestor is
// red only because of it, which is why the page's f key and its header
// both point here rather than at the outermost block. Nil on a run with no
// failure.
//
// Hooks bend that in two directions. A failed step's hooks only reacted to
// its failure, so a hook that broke too is not the cause. A green step whose
// on_success or ensure failed was turned red by that hook, while its own row
// stays green: there, the hook IS the cause.
func (r Transcript) InnermostFailure() *Step {
	var walk func(steps []*Step, hooks bool) *Step

	walk = func(steps []*Step, hooks bool) *Step {
		for _, step := range steps {
			// A routed or tolerated failure's hooks, and what failed inside it, only made a decision the run went on from: none is a cause.
			if hooks && !step.Hook() || step.Routed() || step.Tolerated() {
				continue
			}

			if !step.Failed() {
				if step.Hook() {
					continue
				}

				if hook := walk(step.Children, true); hook != nil {
					return hook
				}

				continue
			}

			if inner := walk(plainChildren(step), false); inner != nil {
				return inner
			}

			return step
		}

		return nil
	}

	return walk(r.Roots, false)
}

// plainChildren is a step's children without its hooks.
func plainChildren(step *Step) []*Step {
	var out []*Step

	for _, child := range step.Children {
		if !child.Hook() {
			out = append(out, child)
		}
	}

	return out
}

// Active reports a step still running, or holding something that is.
//
// It is what lights the rail down the branch the work is actually on, so a
// reader who has folded half the page still knows where to look. Recursive
// rather than a flag set at fold time, because a container's own status stays
// running until every child has finished — the two answers agree, and this
// one needs no second pass to maintain. The children are asked first because
// a step's hooks run after it has finished.
func (s Step) Active() bool {
	for _, child := range s.Children {
		if child.Active() {
			return true
		}
	}

	// A container whose children have all finished while it has not is
	// between its last child and its own finish event. Nothing is running
	// inside it, so nothing about it should read as running.
	return s.Running() && !s.Container()
}

// Tally counts how a container's subtree came out, for the row itself. A
// folded block still has to answer "where does this stand", and the rows that
// would otherwise answer are folded away with it.
type Tally struct {
	Cells      int
	Passed     int
	Failed     int
	Routed     int
	Tolerated  int
	Running    int
	Skipped    int
	Superseded int
	Unreported int
	// Waiting is a running matrix's cells that have not started, and NotRun the ones it ended without starting: a fail_fast:, a budget or a deadline stopped it.
	Waiting int
	NotRun  int
}

// Empty reports a Tally with nothing to say, which is not rendered.
//
// A container holding ONE step says nothing a reader cannot read off that
// step's own row — a try: wrapping a task would otherwise carry a permanent
// "1 step · 1 passed" that is pure furniture. Unless something inside went
// wrong: a failure has to survive the fold, however few steps it took.
func (r Tally) Empty() bool { return r.Cells == 0 || (r.Cells == 1 && r.Failed == 0) }

// Rollup summarises the step's DIRECT children — the unit a reader counts —
// and, for a matrix, the cells it has yet to start.
// A matrix reports its cells, not the tasks and agents inside them, which is
// the number the pipeline itself printed when it fanned out.
func (s Step) Rollup() Tally {
	var out Tally

	for _, child := range s.Children {
		if child.Hook() {
			continue
		}

		out.Cells++
		*bucket(&out, child)++
	}

	out.Cells += s.cached
	out.Skipped += s.cached

	// Never negative: a run recorded before a matrix said its width has none, and counts what started.
	unstarted := max(s.expected-out.Cells, 0)
	out.Cells += unstarted

	if s.Running() {
		out.Waiting = unstarted
	} else {
		out.NotRun = unstarted
	}

	return out
}

// bucket is the count a child step's outcome adds to.
func bucket(t *Tally, child *Step) *int {
	switch {
	case child.Skipped():
		return &t.Skipped
	case child.Routed():
		return &t.Routed
	case child.Tolerated():
		return &t.Tolerated
	case child.Failed():
		return &t.Failed
	case child.Superseded():
		return &t.Superseded
	case child.Unreported():
		return &t.Unreported
	case child.Running():
		return &t.Running
	default:
		return &t.Passed
	}
}

// HasBody reports whether the step produced anything to show under its own
// row — as distinct from the steps that ran INSIDE it, which are a subtree.
//
// The two are separate because the body is rendered at all only when there is
// one: an empty .stepbody still carries its padding, which on a container
// opened a visible gap between the block and the first step inside it.
func (s Step) HasBody() bool {
	return len(s.Turns) > 0 ||
		len(s.Trajectory()) > 0 ||
		len(s.Outputs) > 0 ||
		len(s.Streaming) > 0 ||
		s.said() ||
		s.ImageNote.Text != "" ||
		s.Error != "" ||
		s.Response() != "" ||
		s.Note() != "" ||
		s.Reason != ""
}

// said reports whether the step's machinery said anything about it: a note, a fact, its test results.
func (s Step) said() bool {
	return len(s.Notes)+len(s.Facts) > 0 || s.Tests != nil
}

// HasDetail reports whether the step has anything to show when expanded.
// A step with no body must not be foldable: an expandable row that opens onto
// nothing reads as a broken page, and a chevron that promises detail there
// isn't is worse than no chevron.
func (s Step) HasDetail() bool {
	return s.Container() || s.HasBody()
}

// Anchor is the step's own id in the page, and the target of the # link
// beside its name.
//
// Built on the step occurrence rather than on (index, name), because those
// two are shared: a try: and the step inside it produced the SAME anchor, so
// the page carried duplicate ids and a link pasted at someone opened the
// wrapper instead of the step they meant. The slug stays for a human reading
// the URL; the id is what makes it point at one row.
func (s Step) Anchor() string {
	if s.synthetic != "" {
		return s.synthetic
	}

	if s.ID == 0 {
		return fmt.Sprintf("step-%d-%s", s.Index, Slug(s.Name))
	}

	return fmt.Sprintf("step-%d-%s", s.ID, Slug(s.Name))
}

// Key identifies this row to the live stream, which must find the row the
// server already drew rather than appending a second one. Mirrors stepKey.
func (s Step) Key() string {
	if s.synthetic != "" {
		return s.synthetic
	}

	if s.ID != 0 {
		return "#" + strconv.FormatInt(s.ID, 10)
	}

	return fmt.Sprintf("%d/%s", s.Index, s.Name)
}

// Call is one recorded tool call read back from a node's result.
type Call struct {
	Name     string
	OK       bool
	ArgsJSON string
}

// Trajectory is the tool calls a step's node recorded, for the steps whose
// conversation never reached the event bus.
//
// A CLI-backed agent (source.model: "@claude/sonnet") owns its own tool loop
// in a subprocess, so it publishes no turns — but the calls it made are
// parsed out of the CLI's stream and stored in the node's result either way.
// The page showed the final answer and nothing about how it got there, while
// the record of exactly that sat one field away in a map it had already
// decoded.
//
// Empty when the step DID publish turns: those are the same calls, live and
// in order, and rendering both would show every tool call twice.
func (s Step) Trajectory() []Call {
	if len(s.Turns) > 0 || s.Result == nil {
		return nil
	}

	recorded, _ := s.Result["trajectory"].([]any)

	calls := make([]Call, 0, len(recorded))

	for _, entry := range recorded {
		call, ok := entry.(map[string]any)
		if !ok {
			continue
		}

		name, _ := call["name"].(string)
		if name == "" {
			continue
		}

		// A call whose "ok" is absent reads as having run, matching how the
		// CLI stream records one it never saw a result block for.
		succeeded, present := call["ok"].(bool)

		calls = append(calls, Call{
			Name:     name,
			OK:       succeeded || !present,
			ArgsJSON: encodeArgs(call["args"]),
		})
	}

	return calls
}

// encodeArgs renders a recorded call's arguments back to JSON, so they render
// through the same jsonValue path a live tool call's do.
func encodeArgs(args any) string {
	if args == nil {
		return ""
	}

	encoded, err := json.Marshal(args)
	if err != nil {
		return ""
	}

	return string(encoded)
}

// Verdict pulls the routing verdict out of an agent step's result.
func (s Step) Verdict() string { return s.resultString("verdict") }

// Note pulls the verdict's note.
func (s Step) Note() string { return s.resultString("note") }

// WrappedUp reports a step whose conversation ran out of turns and was asked
// to answer from what it had already gathered.
//
// Worth its own marker for the reason the runner records it at all: the
// answer is degraded, and afterwards it is indistinguishable from a confident
// one. It is the counterpart of Truncated() on the spend panel — that one is
// the model's output being cut off mid-sentence, this one is the step's turn
// budget running out — and reading them together is how an author tells "the
// model had nothing more to say" from "the model was stopped".
func (s Step) WrappedUp() bool {
	if s.Result == nil {
		return false
	}

	wrapped, _ := s.Result["wrapped_up"].(bool)

	return wrapped
}

// Compactions is how many times the step's conversation had its older turns
// summarized away, 0 when it never did. A result decoded from the store
// carries JSON's float64; one built in process carries an int.
func (s Step) Compactions() int {
	switch n := s.Result["compactions"].(type) {
	case float64:
		return int(n)
	case int:
		return n
	default:
		return 0
	}
}

// CompactionStalled reports a conversation whose recent turns alone
// outgrew the compaction budget, so compaction gave up for the rest of it.
func (s Step) CompactionStalled() bool {
	stalled, _ := s.Result["compaction_stalled"].(bool)

	return stalled
}

// Response pulls the agent's final answer.
func (s Step) Response() string { return s.resultString("response") }

func (s Step) resultString(key string) string {
	if s.Result == nil {
		return ""
	}

	value, _ := s.Result[key].(string)

	return value
}

// Conversation is the step's turns with the one redundant turn dropped: the
// model's last text is normally the answer the Response block already shows in
// full, and printing a whole response twice on one page — once mid-transcript,
// once labeled — is noise exactly where a reader is trying to find the answer.
//
// Only that turn, and only when it matches: a model's running commentary
// mid-conversation is not the answer, and a response the model never said in a
// text turn (a wrapped-up conversation, a verdict-only step) still has to
// appear.
func (s Step) Conversation() []Turn {
	i, dropped := s.answerIndex()
	if !dropped {
		return s.Turns
	}

	return append(s.Turns[:i:i], s.Turns[i+1:]...)
}

// AnswerTurn is the turn Conversation dropped for duplicating the Response,
// so the answer block can still say how long its request took — often the
// longest of the step. The zero Turn when nothing was dropped.
func (s Step) AnswerTurn() Turn {
	i, dropped := s.answerIndex()
	if !dropped {
		return Turn{}
	}

	return s.Turns[i]
}

// answerIndex finds the model's last text when it is the Response verbatim.
func (s Step) answerIndex() (int, bool) {
	response := strings.TrimSpace(s.Response())
	if response == "" {
		return 0, false
	}

	// The last text, not the last turn: a model that emits text AND a tool call
	// in one message records the result after the text, so keying on the
	// trailing turn let the answer through twice.
	for i := len(s.Turns) - 1; i >= 0; i-- {
		if s.Turns[i].Type != events.TypeAgentText {
			continue
		}

		return i, strings.TrimSpace(s.Turns[i].Text) == response
	}

	return 0, false
}

// Turn is one piece of agent conversation traffic.
type Turn struct {
	// Seq is the event this turn was folded from, which is how the run page
	// fetches a result's body only when a reader opens it.
	Seq    int64
	Type   string
	Text   string
	Name   string
	Detail string
	Depth  int
	At     time.Time
	// Took is how long the model request this turn answered was in flight,
	// set by the fold on the first model turn after the request was sent;
	// zero on every other turn and whenever a timestamp is missing.
	Took time.Duration
	// Ran is how long the tools of one response ran, on the first result of the batch only, as Took is.
	Ran time.Duration
}

// Sent is when the request this turn answered went out.
func (t Turn) Sent() time.Time { return t.At.Add(-t.Took) }

// Called is when the batch a result's Ran measures was called.
func (t Turn) Called() time.Time { return t.At.Add(-t.Ran) }

// Nested reports a turn belonging to a delegated sub-agent rather than the
// step's own conversation.
func (t Turn) Nested() bool { return t.Depth > 0 }

// IsMessage reports a turn that was SENT to the model — a system prompt or a
// user message — as opposed to one it wrote. The template branches on this
// rather than on a third copy of the type-string list, so run.html and
// node.html can agree on which turns are shown literally and coloured
// versus rendered as prose (see prose.go's file comment).
func (t Turn) IsMessage() bool {
	return t.Type == events.TypeAgentSystem || t.Type == events.TypeAgentUser
}

// IsCompaction reports the point older turns were replaced by a summary —
// drawn as a boundary, since from there on the summary is what the model had.
func (t Turn) IsCompaction() bool { return t.Type == events.TypeAgentCompaction }

// IsLazy reports a tool call or its answer, the turns whose payload the run
// page fetches only when a reader opens it.
func (t Turn) IsLazy() bool {
	return t.Type == events.TypeAgentCall || t.Type == events.TypeAgentResult
}

// IsModelText reports the model's own running commentary or final answer.
func (t Turn) IsModelText() bool { return t.Type == events.TypeAgentText }

// Build folds a run's ordered events into steps.
//
// Steps are keyed by (index, name) rather than index alone: an across: cell
// and its siblings all report their parent's plan index, and collapsing them
// onto it would render a fan-out as one flickering step instead of the
// several concurrent ones it is.
func Build(run store.RunRow, rows []store.RunEventRow, results map[string]store.NodeRow) Transcript {
	folder := NewFolder()
	folder.Add(rows, results)

	return folder.View(run)
}

// Folder is the fold itself, kept open.
//
// The page reads a run once and folds every event in one go; the live stream
// folds each flush into the view it already has, which is the only way it can
// render a delta without re-reading the whole run 2.5 times a second — and
// without stopping dead at runEventLimit, which is what a re-read does to a
// run longer than that. Both go through this type rather than through two
// folds that would have to agree.
type Folder struct {
	run   Transcript
	index map[string]int
}

// NewFolder is an empty fold.
func NewFolder() *Folder {
	return &Folder{index: map[string]int{}}
}

// Change is what one batch of events did to a step's row, in the terms
// the live stream decides by: whether the row itself came or went, how many
// turns were hung under it, and whether anything else about it moved.
//
// Turns are counted rather than flagged because they are the one change the
// stream can send as an APPEND — the turn's own markup, not the row's — and
// only when nothing else about the row moved in the same batch. An agent step
// that spoke three hundred times used to be re-sent whole on each of them.
type Change struct {
	Opened bool
	Closed bool
	Other  bool
	Turns  int
	// Streamed counts output chunks that arrived, which like Turns a reader's copy can be appended to rather than redrawn.
	Streamed int
}

// Merge folds a later change on the same row into this one.
func (c Change) Merge(other Change) Change {
	return Change{
		Opened:   c.Opened || other.Opened,
		Closed:   c.Closed || other.Closed,
		Other:    c.Other || other.Other,
		Turns:    c.Turns + other.Turns,
		Streamed: c.Streamed + other.Streamed,
	}
}

// Any reports whether the change moved anything a reader would see.
func (c Change) Any() bool { return c.Opened || c.Closed || c.Other || c.Turns > 0 || c.Streamed > 0 }

// Add folds one batch of events in, in order, reporting what changed on
// which steps' rows as a result.
//
// The fold reports it rather than the caller reading it off the events,
// because the two disagree exactly where it matters: a sub-agent's turns
// carry the CHILD's name, and attachTurn hangs them on the plan step still
// running. A caller deriving the set from stepKey(row) alone therefore holds
// a key belonging to no row — and the live stream, which sends only the rows
// its batch named, sent NOTHING for the whole of a sub-agent conversation.
func (f *Folder) Add(rows []store.RunEventRow, results map[string]store.NodeRow) map[string]Change {
	touched := make(map[string]Change, len(rows))

	for _, row := range rows {
		if row.Seq > f.run.LastSeq {
			f.run.LastSeq = row.Seq
		}

		if position, change := f.fold(row, results); change.Any() {
			key := f.run.Steps[position].Key()
			touched[key] = touched[key].Merge(change)
		}
	}

	return touched
}

// fold applies one event, reporting the position of the step whose row it
// changed — which is not always the step the event names — and how. See Add.
func (f *Folder) fold(row store.RunEventRow, results map[string]store.NodeRow) (int, Change) {
	switch row.Type {
	case events.TypeJobFinished:
		if row.Text != "" {
			f.run.JobError = row.Text
		}
	case events.TypeStepStarted:
		openStep(&f.run, f.index, row)

		return f.index[stepKey(row)], Change{Opened: true}
	case events.TypeStepFinished, events.TypeStepSkipped:
		if position, closed := closeStep(&f.run, f.index, row, results); closed {
			return position, Change{Closed: true}
		}
	case events.TypeStepOutput:
		attachOutput(&f.run, f.index, row)

		return f.index[stepKey(row)], Change{Other: true}
	case events.TypeStepOutputChunk:
		position := attachStep(&f.run, f.index, row)
		f.run.Steps[position].Streaming = append(f.run.Steps[position].Streaming, row.Text)

		return position, Change{Streamed: 1}
	case events.TypeStepNote:
		return attachNote(&f.run, f.index, row)
	default:
		return hangTurn(&f.run, f.index, row)
	}

	return 0, Change{}
}

// Steps is every step folded so far, flat and in start order, without
// re-hanging the tree the way View does.
func (f *Folder) Steps() []*Step { return f.run.Steps }

// View is what has been folded so far, with the tree hung and the run row as
// it stands — the row keeps changing under a live fold, and it is read for
// the job error the step template asks each row about. Safe to call after
// every batch: linkTree rebuilds the parent links rather than adding to them,
// and settle recomputes which steps went unreported, so a close that lands
// after the run row went terminal still wins on the next call.
func (f *Folder) View(run store.RunRow) Transcript {
	f.run.Run = run
	linkTree(&f.run)
	settle(&f.run)

	return f.run
}

// attachOutput hangs one of a step's printed outputs on it. The event can
// arrive before the step finishes, so the step is opened if it is not on the
// list yet — the same tolerance closeStep has for a chain-skipped step.
func attachOutput(view *Transcript, index map[string]int, row store.RunEventRow) {
	position := attachStep(view, index, row)

	// The record holds what the chunks showed, so the chunks go: a reader keeps one copy of the output, and a reload — where the store has already dropped the chunks — draws the same.
	view.Steps[position].Streaming = nil
	view.Steps[position].Outputs = append(view.Steps[position].Outputs, row.Text)
	view.Steps[position].KeptOutputs = append(view.Steps[position].KeptOutputs, row.Detail)
}

// attachStep finds the row an event belongs on, opening one when the event arrived before the step's start did.
func attachStep(view *Transcript, index map[string]int, row store.RunEventRow) int {
	position, seen := index[stepKey(row)]
	if !seen {
		openStep(view, index, row)
		position = index[stepKey(row)]
	}

	return position
}

// attachNote hangs a note on the step it names, or on the run when it names none the fold has seen, reporting the row it changed.
func attachNote(view *Transcript, index map[string]int, row store.RunEventRow) (int, Change) {
	if isUsageReport(row) {
		return 0, Change{}
	}

	note := Note{Level: row.Status, Text: row.Text, At: row.At}

	// Only by id: a note carries no name, so the (index, name) fallback would file every one under whatever step held index 0.
	if position, seen := index[stepKey(row)]; seen && row.StepID != 0 {
		return position, attachStepNote(view.Steps[position], row, note)
	}

	if events.IsFactName(row.Name) {
		note.Text = row.Detail + ": " + row.Text
	}

	view.Notes = append(view.Notes, note)

	return 0, Change{}
}

// attachStepNote hangs a note on the step it names, by what the note is.
func attachStepNote(step *Step, row store.RunEventRow, note Note) Change {
	switch {
	case row.Name == events.NoteImage:
		step.ImageSource, step.ImageNote = row.Detail, note
	case row.Name == events.NoteRoute:
		step.Notes = append(step.Notes, note)
		step.RoutedTo, step.routedSeq = row.Detail, row.Seq

		// Reported as a close: it moves the row's outcome from failed to routed, and with it the rollup of the block above, which only a close or an open re-sends.
		return Change{Closed: true}
	case row.Name == events.NoteTolerated:
		step.Notes = append(step.Notes, note)
		step.tolerated = true

		return Change{Closed: true}
	case row.Name == events.NoteCells, row.Name == events.NoteCellCached:
		step.Notes = append(step.Notes, note)
		countCells(step, row)
	case row.Name == events.NoteAttempt:
		markAttempt(step, row.Detail)

		// A retry's reports are its own: an earlier attempt's summary left standing would be read as this one's.
		step.Tests = nil
	case row.Name == events.NoteTests:
		if summary, ok := events.DecodeTests(row.Detail); ok {
			step.Tests = &summary
		}
	case events.IsFactName(row.Name):
		step.Facts = append(step.Facts, Fact{Name: row.Detail, Value: row.Text, Published: row.Name == events.NotePublished})
	default:
		step.Notes = append(step.Notes, note)
	}

	return Change{Other: true}
}

// countCells folds what a matrix says about cells no row stands for: how many there are, and each one it passed over.
func countCells(step *Step, row store.RunEventRow) {
	if row.Name == events.NoteCellCached {
		step.cached++

		return
	}

	cells, err := strconv.Atoi(row.Detail)
	if err == nil {
		step.expected = cells
	}
}

// isUsageReport is the job's usage note, by name — or, for a run recorded before the note had one, by the words reportJobUsage has always opened it with.
func isUsageReport(row store.RunEventRow) bool {
	if row.Name == events.NoteUsage {
		return true
	}

	return row.Name == "" && row.StepID == 0 && strings.HasPrefix(row.Text, "usage: ") && strings.Contains(row.Text, " tokens across ")
}

// hangTurn folds agent conversation traffic in; anything unrecognized is ignored rather than rendered, so an event type added later cannot break an older reader.
func hangTurn(view *Transcript, index map[string]int, row store.RunEventRow) (int, Change) {
	if !isAgentTraffic(row.Type) {
		return 0, Change{}
	}

	if position, hung := attachTurn(view, index, row); hung {
		return position, Change{Turns: 1}
	}

	return 0, Change{}
}

// isAgentTraffic reports conversation events, which hang under a step rather
// than being one.
func isAgentTraffic(eventType string) bool {
	switch eventType {
	case events.TypeAgentSystem, events.TypeAgentUser,
		events.TypeAgentText, events.TypeAgentCall, events.TypeAgentResult, events.TypeAgentSubagent,
		events.TypeAgentCompaction:
		return true
	default:
		return false
	}
}

// openStep records a step's start, ignoring a repeat (a step re-entered by a
// to: loop keeps its first position rather than appearing twice).
func openStep(view *Transcript, index map[string]int, row store.RunEventRow) {
	key := stepKey(row)
	if _, seen := index[key]; seen {
		return
	}

	index[key] = len(view.Steps)
	view.Steps = append(view.Steps, &Step{
		ID:       row.StepID,
		ParentID: row.ParentStepID,
		Index:    row.StepIndex,
		Name:     row.StepName,
		Kind:     row.StepKind,
		Started:  row.At,
		FirstSeq: row.Seq,
	})
}

// closeStep records how a step ended, folding in whatever its node recorded,
// and reports the position it wrote to.
func closeStep(
	view *Transcript, index map[string]int, row store.RunEventRow, results map[string]store.NodeRow,
) (int, bool) {
	position, seen := index[stepKey(row)]
	if !seen {
		// A step swallowed by a chain skip never started, so there is no row
		// to close — open one now. Dropping it instead would end the
		// transcript at the cache hit and leave every later step of the plan
		// unaccounted for, which reads as a truncated run rather than a
		// cached one.
		if row.Type != events.TypeStepSkipped {
			return 0, false
		}

		openStep(view, index, row)
		position = index[stepKey(row)]
	}

	step := view.Steps[position]
	step.Status = row.Status
	step.Hash = row.Hash
	step.Duration = time.Duration(row.DurationMS) * time.Millisecond
	step.Ended = row.At

	// Only when set: a finished step's row carries it, and the events that
	// precede it do not, so an unconditional assignment would blank it.
	if row.Worker != "" {
		step.Worker = row.Worker
	}

	if row.Type == events.TypeStepSkipped {
		step.Reason = row.Text
	} else if step.Failed() {
		step.Error = row.Text
	}

	// Not for a failure: nodes is last-write-wins per hash, so a failed row
	// whose content a green run shares would draw that run's result.
	if node, ok := results[row.Hash]; ok && node.Result != "" && !step.Failed() {
		step.Result = decodeResult(node.Result)
	}

	return position, true
}

// attachTurn hangs one conversation event on the step it belongs to, and
// reports which step that was — which is not always the one the row names. A
// turn whose step is not in the transcript is dropped rather than inventing a
// step for it — a run recorded before fix: was removed has such turns, a fix conversation having had no row of its own.
func attachTurn(view *Transcript, index map[string]int, row store.RunEventRow) (int, bool) {
	position, seen := index[stepKey(row)]
	if !seen {
		// A sub-agent's turns carry the CHILD's name, not the plan step's, so
		// fall back to the most recent agent step still running.
		position, seen = lastRunningAgent(view)
		if !seen {
			return 0, false
		}
	}

	turn := Turn{
		Seq:    row.Seq,
		Type:   row.Type,
		Text:   row.Text,
		Name:   row.Name,
		Detail: row.Detail,
		Depth:  parseDepth(row.Status),
		At:     row.At,
	}
	observe(view.Steps[position], &turn)
	view.Steps[position].Turns = append(view.Steps[position].Turns, turn)

	return position, true
}

// lastRunningAgent finds the newest agent step that has not finished.
func lastRunningAgent(view *Transcript) (int, bool) {
	for i := len(view.Steps) - 1; i >= 0; i-- {
		if view.Steps[i].Kind == "agent" && view.Steps[i].open() {
			return i, true
		}
	}

	return 0, false
}

// parseDepth reads the "depth:N" marker a nested conversation's events carry.
func parseDepth(status string) int {
	if !strings.HasPrefix(status, "depth:") {
		return 0
	}

	var depth int

	_, err := fmt.Sscanf(status, "depth:%d", &depth)
	if err != nil {
		return 0
	}

	return depth
}

// stepKey identifies one step occurrence within a run.
//
// The minted id when there is one, because it is the only thing that tells a
// try: apart from the step it wraps — those publish the same index and the
// same name, and keying on that pair folded them into a single row that
// reported the wrapper's kind and the wrapped step's nothing.
//
// A run recorded before ids existed has none, and falls back to the pair.
// That run renders exactly as it did then: flat, with the collision it always
// had. Better than one row swallowing the whole plan, which is what keying
// every such step on id 0 would do.
func stepKey(row store.RunEventRow) string {
	if row.StepID != 0 {
		return "#" + strconv.FormatInt(row.StepID, 10)
	}

	return fmt.Sprintf("%d/%s", row.StepIndex, row.StepName)
}

// linkTree hangs each step under the container it named, leaving the steps
// with no container (or one this run never recorded) as roots.
//
// Order is start order throughout: the flat list is appended to as steps
// open, and a child is appended to its parent as it is linked, so a matrix's
// cells appear in the order they began rather than the order they finished.
func linkTree(view *Transcript) {
	// Rebuilt, not appended to: the live stream re-hangs the tree after every
	// flush, and appending would give a container a second copy of each of its
	// children per batch.
	view.Roots = view.Roots[:0]

	for _, step := range view.Steps {
		step.Children = step.Children[:0]
	}

	byID := make(map[int64]*Step, len(view.Steps))

	for _, step := range view.Steps {
		if step.ID != 0 {
			byID[step.ID] = step
		}
	}

	for _, step := range view.Steps {
		parent, nested := byID[step.ParentID]
		// A step cannot contain itself, and a malformed pair must not build a
		// cycle the template would recurse through forever.
		if !nested || parent == step {
			view.Roots = append(view.Roots, step)

			continue
		}

		parent.Children = append(parent.Children, step)
	}
}

// settle marks every step still open on an ended run as unreported, giving it
// the time from its start to the run's finish. The status is left alone —
// only a close event writes that. Duration falls to 0 (drawn as —) when
// either end is unknown or skewed: the run's finish is the store's clock and
// the start is the event's, which a placed step need not share.
func settle(view *Transcript) {
	ended := view.ended()

	for _, step := range view.Steps {
		step.superseded = view.Run.Status == store.RunSuperseded && step.Status == events.StatusAborted
		// Cleared as well as set: a step closed since the last View keeps
		// the flag otherwise, and a late close would lose to the guard.
		step.unreported = ended && step.open()
		if !step.open() {
			continue
		}

		step.Duration = 0

		if step.unreported && !step.Started.IsZero() && !view.Run.FinishedAt.IsZero() {
			step.Duration = max(view.Run.FinishedAt.Sub(step.Started), 0)
		}
	}

	markCollateral(view.Roots)

	for _, step := range view.Steps {
		step.relayed = slices.ContainsFunc(step.Children, func(child *Step) bool {
			return child.Error != "" && strings.Contains(step.Error, child.Error)
		})
	}
}

// Relayed reports a container whose error is one a step inside it already shows: the wrap adds only the container's name, which its row carries.
func (s Step) Relayed() bool { return s.relayed }

// markCollateral marks each aborted step among siblings one of which failed
// on its own, all the way down. Siblings rather than the whole run: a
// failure in one branch says nothing about an abort in another.
func markCollateral(siblings []*Step) {
	failed := false

	for _, step := range siblings {
		if !step.Hook() && step.Broke() && step.Status != events.StatusAborted {
			failed = true
		}
	}

	for _, step := range siblings {
		step.collateral = failed && step.Status == events.StatusAborted
		markCollateral(step.Children)
	}
}

// decodeResult decodes a node's stored result JSON, yielding nil rather than
// failing: a result that will not parse is a diagnostic curiosity, not a
// reason for the page not to render.
func decodeResult(raw string) map[string]any {
	var result map[string]any

	err := json.Unmarshal([]byte(raw), &result)
	if err != nil {
		return nil
	}

	return result
}

// Slug renders a step name as a URL fragment: lowercase, with every run of
// non-alphanumerics collapsed to a single dash. An across: cell named
// review[security] becomes review-security, so a step is linkable by name
// rather than by position alone.
func Slug(name string) string {
	var out strings.Builder

	dashed := false

	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			out.WriteRune(r)

			dashed = false

			continue
		}

		if !dashed && out.Len() > 0 {
			out.WriteByte('-')

			dashed = true
		}
	}

	return strings.TrimSuffix(out.String(), "-")
}
