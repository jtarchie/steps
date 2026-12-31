// Package events is the run-event bus: a stdlib-only leaf that carries what
// a run is doing, as it does it, from the packages executing a job to
// whatever is watching.
//
// It exists because a run's story was only ever told to a terminal. The
// merkle store answers "what content has succeeded" and nodes.result answers
// "what did this step produce", but neither answers "what is happening right
// now, in plan order" — the question a web UI, a progress display, or a live
// log tail is entirely made of.
//
// Two consumers, one stream. A subscriber (the web UI's SSE handler) sees
// events as they happen; a sink (the store) persists the same events so the
// run reads back identically after it ends. That is deliberate: a live view
// and a post-hoc view built from different sources drift, and the drift is
// always discovered in the middle of an incident.
//
// The bus travels on the context, like the pipeline's own resume and exec-log
// state, so publishing costs no signature changes in the packages that
// execute steps. A context with no bus makes every Publish a no-op, which is
// what `steps run` in a terminal gets.
package events

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Event types. A consumer switches on Type, so these are the vocabulary.
const (
	TypeJobStarted   = "job_started"
	TypeJobFinished  = "job_finished"
	TypeStepStarted  = "step_started"
	TypeStepFinished = "step_finished"
	TypeStepSkipped  = "step_skipped"
	// TypeStepFetched is a triggering get's fetch ending, carrying what step_finished does; that get's step_finished comes only when the build it contains ends. Only a trace reads it, to time the get as Concourse does; every view folds the build under the get, as before.
	TypeStepFetched = "step_fetched"
	// TypeStepOutput carries what a step printed. Published once when the
	// step ends rather than streamed line by line: a transcript wants the
	// output, and one bounded event per step costs a row instead of
	// thousands.
	TypeStepOutput = "step_output"
	// TypeStepOutputChunk is a piece of what a RUNNING step is printing, Status naming the stream (stdout/stderr). Temporary by design: the step's TypeStepOutput replaces every chunk recorded for it, so a finished build costs what it did before chunks existed, and a build that died mid-step keeps them as the only record.
	TypeStepOutputChunk = "step_output_chunk"
	// TypeCommandOffset is how many bytes of each stream of a reattachable command were shown, through the last whole line ("<stdout> <stderr>" in Text, the command's container in Detail): what a restarted steps resumes its output from (steps#306). Only the newest is kept per step; no view draws it.
	TypeCommandOffset = "command_offset"
	// TypeStepNote is what a step's machinery said about it, not its own output — an image pulled, a worker acquired; Status is the level, Text the message. These were fmt.Printf lines once, told to the terminal alone.
	TypeStepNote = "step_note"
	// Agent conversation traffic, mirroring the persisted transcript's own
	// event vocabulary (see internal/agent/transcript.go) so a live view and
	// a stored transcript render through the same code path.
	TypeAgentSystem   = "agent_system"
	TypeAgentUser     = "agent_user"
	TypeAgentText     = "agent_text"
	TypeAgentCall     = "agent_call"
	TypeAgentResult   = "agent_result"
	TypeAgentSubagent = "agent_subagent"
	// TypeAgentCompaction marks where older turns were replaced by a
	// summary; Name is the label, Text the summary the model worked from.
	TypeAgentCompaction = "agent_compaction"
)

// Note levels, carried in Status of a TypeStepNote event.
const (
	NoteInfo = "info"
	NoteWarn = "warn"
)

// Finish statuses, carried in Status of a TypeStepFinished, TypeStepSkipped or TypeJobFinished event. The first four are internal/outcome's Class spellings (a pipeline test holds them equal, since this leaf cannot import it). Status is one field for four vocabularies — these, the note levels above, an output chunk's stream below and an agent turn's depth label — so it is not a named type: that would claim a vocabulary the field does not have, and splitting it would change the run_events column and every SSE frame.
const (
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusErrored   = "errored"
	StatusAborted   = "aborted"
	StatusSkipped   = "skipped"
	// StatusSuperseded is a run's status alone, never a step's: its steps were aborted, and the run was aborted because a newer version replaced it.
	StatusSuperseded = "superseded"
)

// Output streams, carried in Status of a TypeStepOutputChunk event.
const (
	StreamStdout = "stdout"
	StreamStderr = "stderr"
)

// KindHook is the StepKind a hook's row is published under; every other kind is a config.StepKind spelling, which this leaf cannot import.
const KindHook = "hook"

// Event is one thing that happened during a run.
//
// Flat rather than a type union: it is serialized to sqlite and to SSE, and
// a flat row keeps both ends free of a discriminated-union decoder for what
// is, in practice, a handful of optional strings.
type Event struct {
	// Seq orders events within a bus. Assigned on publish, monotonic, so a
	// subscriber that reconnects can ask for everything after what it has.
	Seq   int64     `json:"seq"`
	At    time.Time `json:"at"`
	Type  string    `json:"type"`
	RunID string    `json:"run_id"`
	Job   string    `json:"job"`
	// StepIndex is the plan index the event belongs to, -1 for job-level
	// events. A fan-out cell reports its parent's index and distinguishes
	// itself by StepName, matching how across: cells are already named.
	StepIndex int    `json:"step_index"`
	StepName  string `json:"step_name,omitempty"`
	StepKind  string `json:"step_kind,omitempty"`
	// StepID identifies this OCCURRENCE of a step within its run, and
	// ParentStepID the container it ran inside — 0 at the top of a plan.
	// Together they are the display tree: what a reader sees folded under
	// what.
	//
	// Deliberately not the merkle chain, which cannot answer this. An
	// across: cell hashes under the MATRIX'S predecessor rather than under
	// the matrix, so nodes.parent_hash records the three cells and the block
	// that owns them as siblings; a when:-skipped step's own hash IS its
	// parent's, which would graft it onto itself; and a step's hash is not
	// known when it STARTS, because load_var substitution rewrites the step
	// inside the dispatch. Minted per run, none of which applies.
	//
	// Also what tells a try: apart from the step it wraps: those publish the
	// same index and the same name, and keying a step by that pair folded the
	// two into one row.
	StepID       int64  `json:"step_id,omitempty"`
	ParentStepID int64  `json:"parent_step_id,omitempty"`
	Status       string `json:"status,omitempty"`
	Hash         string `json:"hash,omitempty"`
	// Text carries model output, a log line, or an error message depending on
	// Type; Name and Detail carry a tool call's name and its arguments or
	// result. Kept as three generic fields rather than a per-type struct for
	// the reason the type itself is flat.
	Text       string `json:"text,omitempty"`
	Name       string `json:"name,omitempty"`
	Detail     string `json:"detail,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	// Worker names where a step's commands ran, as "tag (address)", and is
	// EMPTY for a step that ran on this machine. Absence is the signal:
	// spelling out "local" would put a worker on every row of every pipeline
	// that has none, and the interesting rows are the ones that left.
	//
	// Recorded because nothing else can answer it after the fact. tags: is
	// deliberately outside the merkle hash — placement decides where a step
	// runs, not what it produces — so the cache cannot say, and a hash that
	// matched a local run is exactly the case where the question gets asked.
	//
	// The ADDRESS, not the mapping as written: a worker URL carries
	// ?identity= and ?hostkey= query parameters that describe how to
	// authenticate, and a record rendered in a browser is the wrong place for
	// them.
	Worker string `json:"worker,omitempty"`
	// ErrorType classes a finished step's error for telemetry (error.type), read by the tracer inline; never serialized, since the transcript already has the error's own text.
	ErrorType string `json:"-"`
}

// subscriberBuffer bounds how far behind a subscriber may fall before its
// events start being dropped. A slow reader must never be able to stall the
// run producing the events — a browser tab that stopped reading is not a
// reason for a pipeline step to block.
const subscriberBuffer = 256

// sinkBuffer bounds the persistence queue. Same contract as above, one step
// stronger: the sink is drained by a single goroutine, which also serializes
// the sqlite writes rather than having concurrent steps contend for the
// write lock.
const sinkBuffer = 1024

// Bus fans one run's events out to live subscribers and, optionally, to a
// persistence sink. The zero value is not usable; call New.
type Bus struct {
	mu     sync.Mutex
	subs   map[int64]chan Event
	nextID int64
	seq    atomic.Int64

	// observeMu serializes publishing, which is what hands an observer every event in sequence order. Taken before mu.
	observeMu    sync.Mutex
	observers    map[int64]func(Event)
	nextObserver int64

	sink     chan Event
	sinkDone chan struct{}
	// sinkDropped counts events the full sink queue refused: the first is warned about as it happens, the total when the bus closes.
	sinkDropped atomic.Int64
	// closed guards against publishing to a sink Close has already closed.
	// Both are read and written under mu.
	closed bool
}

// New returns a bus. When sink is non-nil it is called for every published
// event, in order, on a single goroutine — the caller does not need its own
// locking. Close stops that goroutine.
func New(sink func(Event)) *Bus {
	bus := &Bus{subs: map[int64]chan Event{}, observers: map[int64]func(Event){}}

	if sink != nil {
		// The goroutine ranges over its OWN copy of the channel, never over
		// bus.sink: Close nils that field before closing the channel, and a
		// `range bus.sink` evaluated after the nil would range over nil and
		// block forever, leaving Close waiting on a sinkDone that never comes.
		queue := make(chan Event, sinkBuffer)
		bus.sink = queue
		bus.sinkDone = make(chan struct{})

		go func() {
			defer close(bus.sinkDone)

			for event := range queue {
				sink(event)
			}
		}()
	}

	return bus
}

// Publish stamps an event and delivers it to every observer, subscriber and the sink. Only an observer can hold it up: a subscriber whose buffer is full misses the event rather than stalling the run.
func (b *Bus) Publish(event Event) {
	b.publish(event)
}

// publish is Publish, reporting false when the bus was already closed and nothing received the event.
func (b *Bus) publish(event Event) bool {
	if b == nil {
		return false
	}

	b.observeMu.Lock()
	defer b.observeMu.Unlock()

	event.Seq = b.seq.Add(1)

	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}

	if !b.fanOut(event) {
		return false
	}

	for _, observe := range b.observers {
		observe(event)
	}

	return true
}

// fanOut hands event to the subscribers and the sink, reporting false once the bus is closed.
func (b *Bus) fanOut(event Event) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return false
	}

	for _, ch := range b.subs {
		select {
		case ch <- event:
		default: // slow subscriber: drop rather than stall the run
		}
	}

	// Sent under the same lock Close takes, because the alternative is a
	// send on a channel Close is concurrently closing — a panic, not a lost
	// event. The send is still non-blocking, so holding the lock costs a
	// bounded push and never waits on the sink's writer.
	if b.sink != nil {
		select {
		case b.sink <- event:
		default: // sink backed up: the live view still got it, run_events did not
			if b.sinkDropped.Add(1) == 1 {
				slog.Warn("events.sink_dropped", "run", event.RunID, "type", event.Type, "seq", event.Seq, "reason", "the store's writer fell a whole queue behind; run_events will be missing events")
			}
		}
	}

	return true
}

// Observe calls fn for every later event, synchronously and in sequence order — what a terminal needs, where a dropped event is a line never seen. A slow fn slows the run, as the fmt.Printf it replaces did; fn must not Publish or cancel itself.
func (b *Bus) Observe(fn func(Event)) (cancel func()) {
	if b == nil {
		return func() {}
	}

	b.observeMu.Lock()
	id := b.nextObserver
	b.nextObserver++
	b.observers[id] = fn
	b.observeMu.Unlock()

	return func() {
		b.observeMu.Lock()
		delete(b.observers, id)
		b.observeMu.Unlock()
	}
}

// Subscribe returns a channel of subsequent events and a cancel func that
// closes it. The caller must call cancel, or the bus keeps feeding a channel
// nobody reads.
func (b *Bus) Subscribe() (<-chan Event, func()) {
	if b == nil {
		closed := make(chan Event)
		close(closed)

		return closed, func() {}
	}

	ch := make(chan Event, subscriberBuffer)

	b.mu.Lock()
	id := b.nextID
	b.nextID++
	b.subs[id] = ch
	b.mu.Unlock()

	return ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()

		if existing, ok := b.subs[id]; ok {
			delete(b.subs, id)
			close(existing)
		}
	}
}

// Close drains and stops the sink goroutine, and makes every later Publish a
// no-op. Subscribers are left alone — each owns its own cancel.
//
// Idempotent, and safe against concurrent publishers: a run still finishing
// when the process shuts down would otherwise be sending on the very channel
// this closes.
func (b *Bus) Close() {
	if b == nil {
		return
	}

	b.mu.Lock()

	if b.closed {
		b.mu.Unlock()

		return
	}

	b.closed = true
	sink := b.sink
	b.sink = nil
	b.mu.Unlock()

	if sink == nil {
		return
	}

	close(sink)
	<-b.sinkDone

	if dropped := b.sinkDropped.Load(); dropped > 0 {
		slog.Warn("events.sink_dropped_total", "dropped", dropped)
	}
}

// busKey is the context key for the bus. Unexported and of a private type,
// so nothing outside this package can collide with it.
type busKey struct{}

// WithBus returns a context carrying bus, so the packages that execute steps
// can publish without every call site growing a parameter.
func WithBus(ctx context.Context, bus *Bus) context.Context {
	return context.WithValue(ctx, busKey{}, bus)
}

// FromContext returns the bus carried by ctx, or nil. A nil *Bus is a valid
// receiver for every method here, so callers need not check.
func FromContext(ctx context.Context) *Bus {
	bus, _ := ctx.Value(busKey{}).(*Bus)

	return bus
}

// Publish publishes to whatever bus ctx carries. It is the form the
// execution packages use: one call, no nil checks, no-op off the web path.
func Publish(ctx context.Context, event Event) {
	FromContext(ctx).Publish(traceEvent(ctx, scrubEvent(ctx, event)))
}

// Note publishes a TypeStepNote under the run and step ctx names, or the job (StepIndex -1) outside a step. With no bus to tell — none installed, or one already closed, which is where a job's deferred worker release speaks — it writes the line to Stdout(ctx) instead, or logs it when ctx is Headless, because a note is often the only record of what it says.
func Note(ctx context.Context, level, text string) {
	note(ctx, Event{Status: level, Text: text})
}

// NoteImage names the note a step's image: resolution makes; its Detail is the artifact the image: named.
const NoteImage = "image"

// ImageNote is the note that a step's image: named the artifact source and ran in ref. Its Text is the line every note reader has always printed; Name and Detail are for a reader that draws the image beside the step's placement instead, and would otherwise say the reference twice.
func ImageNote(ctx context.Context, source, ref string) {
	note(ctx, Event{Status: NoteInfo, Text: "image: " + source + " → " + ref, Name: NoteImage, Detail: source})
}

// NoteRoute names the note a to:/verdicts: route makes when it sends the plan somewhere other than the next step; its Detail is the step it went to ("end of plan" past the last). Said under the routing step's id, so a reader can draw the decision on that step's row.
const NoteRoute = "route"

// RouteNote is a route's note, said as Note would and named NoteRoute.
func RouteNote(ctx context.Context, text, target string) {
	note(ctx, Event{Status: NoteInfo, Text: text, Name: NoteRoute, Detail: target})
}

// NoteAttempt names the note a retried step says as an attempt after its first begins; its Detail is "n/m". Each one marks where that attempt's output starts, so a reader can show one attempt at a time.
const NoteAttempt = "attempt"

// AttemptNote is an attempt's note, said as Note would and named NoteAttempt.
func AttemptNote(ctx context.Context, text string, attempt, total int) {
	note(ctx, Event{Status: NoteInfo, Text: text, Name: NoteAttempt, Detail: fmt.Sprintf("%d/%d", attempt, total)})
}

// NoteCells names the note a matrix says before its first cell runs; its Detail is how many cells it expanded to. A cell reports nothing until it starts, so this is the only word on how much work is left.
const NoteCells = "cells"

// CellsNote is a matrix's width, said as Note would and named NoteCells.
func CellsNote(ctx context.Context, text string, cells int) {
	note(ctx, Event{Status: NoteInfo, Text: text, Name: NoteCells, Detail: strconv.Itoa(cells)})
}

// NoteCellCached names the note a matrix says, under its own id, for a cell it passed over as unchanged: that cell never starts, so nothing else counts it.
const NoteCellCached = "cell_cached"

// CellCachedNote is a passed-over cell's note, said as Note would and named NoteCellCached.
func CellCachedNote(ctx context.Context, text string) {
	note(ctx, Event{Status: NoteInfo, Text: text, Name: NoteCellCached})
}

// NoteTolerated names the note a try: says when it ate its step's failure, under the try's own id.
const NoteTolerated = "tolerated"

// ToleratedNote is a try:'s note, said as Note would and named NoteTolerated.
func ToleratedNote(ctx context.Context, text string) {
	note(ctx, Event{Status: NoteInfo, Text: text, Name: NoteTolerated})
}

// NoteUsage names the job's end-of-run usage report. A reader that already draws each step's spend on its row and the total in its head skips it, or it says every number a third time.
const NoteUsage = "usage"

// UsageNote is the job's usage report, said as Note would and named NoteUsage.
func UsageNote(ctx context.Context, text string) {
	note(ctx, Event{Status: NoteInfo, Text: text, Name: NoteUsage})
}

func note(ctx context.Context, event Event) {
	scrub := scrubFrom(ctx)
	level, text := event.Status, scrub(event.Text)
	event.Type, event.RunID, event.StepID, event.Text, event.Detail = TypeStepNote, RunID(ctx), StepID(ctx), text, scrub(event.Detail)

	if event.StepID == 0 {
		event.StepIndex = -1
	}

	if FromContext(ctx).publish(traceEvent(ctx, event)) {
		return
	}

	if IsFactName(event.Name) {
		text = event.Detail + ": " + text
	}

	// A headless process's stdout is discarded, and the note is often the only record of what it says.
	if Headless(ctx) {
		logLevel := slog.LevelInfo
		if level == NoteWarn {
			logLevel = slog.LevelWarn
		}

		slog.Log(ctx, logLevel, "note", "text", text)

		return
	}

	say(Stdout(ctx), level, text)
}

func say(w io.Writer, level, text string) {
	if level == NoteWarn {
		text = "warning: " + text
	}

	_, _ = io.WriteString(w, text+"\n")
}

// runIDKey is the context key for the current run's id.
type runIDKey struct{}

// WithRunID tags ctx with the run every subsequent event belongs to.
//
// The id lives here rather than in the package that mints it because the
// packages that need to STAMP it (agent, publishing a conversation turn) must
// not import the package that owns the plan walk. A stdlib-only leaf both
// already depend on is the one place they can meet.
func WithRunID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, runIDKey{}, id)
}

// RunID returns the run id carried by ctx, or "".
func RunID(ctx context.Context) string {
	id, _ := ctx.Value(runIDKey{}).(string)

	return id
}

// stepIDKey is the context key for the step a conversation belongs to.
type stepIDKey struct{}

// WithStepID tags ctx with the display-tree id of the step now executing, so
// a package that cannot import the pipeline — internal/agent, publishing a
// conversation's turns — can still say which step's subtree its events hang
// under. Without it every turn a nested agent produced had to be matched back
// to a step by (index, name), which a try: and the agent it wraps share.
func WithStepID(ctx context.Context, id int64) context.Context {
	return traceScope(context.WithValue(ctx, stepIDKey{}, id), id)
}

// StepID returns the step id carried by ctx, or 0 outside a step.
func StepID(ctx context.Context) int64 {
	id, _ := ctx.Value(stepIDKey{}).(int64)

	return id
}

// logAttrsKey is the context key for the attributes every log line under ctx
// carries.
type logAttrsKey struct{}

// WithLogAttrs returns a context whose log lines carry args — key/value pairs
// read the way slog reads them — so every package executing a step logs under
// the pipeline/run/job/step it belongs to without that identity being threaded
// through its signatures. A key ctx already carries is replaced, not repeated.
//
// It lives beside WithRunID, and for the same reason: which run a line
// belongs to is known by the package that owns the plan walk, and needed by
// packages that must not import it. A stdlib-only leaf both already depend on
// is the one place they can meet — and this stays stdlib-only, since log/slog
// is stdlib. Only attributes travel, not a *slog.Logger: a logger captured
// here would pin whatever slog.Default() was at the time, while LogHandler
// reads them when each line is written, through whichever handler is current.
//
// An empty string value is kept, and means absent: LogHandler never writes
// it, so adding a key with "" clears what a parent context set — how a
// nameless nested step stops reporting its parent's step=.
//
// The alternative — a jobName/index parameter pair on every function that
// might log — makes a diagnostic concern dictate the shape of everything it
// touches, and spreads exactly as far as the logging does.
func WithLogAttrs(ctx context.Context, args ...any) context.Context {
	parent, _ := ctx.Value(logAttrsKey{}).([]slog.Attr)
	// Cloned, never appended in place: in_parallel and across branches add
	// to one parent concurrently, and a shared backing array would race.
	attrs := slices.Clone(parent)

	for _, attr := range slog.Group("", args...).Value.Group() {
		if i := slices.IndexFunc(attrs, func(a slog.Attr) bool { return a.Key == attr.Key }); i >= 0 {
			attrs[i] = attr
		} else {
			attrs = append(attrs, attr)
		}
	}

	return context.WithValue(ctx, logAttrsKey{}, attrs)
}

// LogHandler wraps inner so every record written with a context carries that
// context's WithLogAttrs attributes, ahead of the call site's own — identity
// first, where the eye scans for it. A key the call site passed, or a
// Logger.With in the same group added, wins over the context's, so no key is
// printed twice, and wrapping twice writes each attribute once for the same
// reason. Attributes land inside any group the logger has open; nothing here
// opens one.
func LogHandler(inner slog.Handler) slog.Handler {
	return ctxHandler{inner: inner}
}

type ctxHandler struct {
	inner slog.Handler
	// preset is the keys WithAttrs already gave inner in the innermost open
	// group, which is where a context attribute would land beside them.
	preset []string
}

func (h ctxHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h ctxHandler) Handle(ctx context.Context, r slog.Record) error {
	if ctx == nil {
		return h.inner.Handle(ctx, r) //nolint:wrapcheck // a pass-through: the wrapped handler's error is the answer
	}

	attrs, _ := ctx.Value(logAttrsKey{}).([]slog.Attr)
	scrub, scrubbing := ctx.Value(scrubKey{}).(func(string) string)

	if len(attrs) == 0 && !scrubbing {
		return h.inner.Handle(ctx, r) //nolint:wrapcheck // a pass-through: the wrapped handler's error is the answer
	}

	// A new record rather than r.AddAttrs, which only appends; PC carried so
	// AddSource still names the call site.
	out := slog.NewRecord(r.Time, r.Level, scrubFrom(ctx)(r.Message), r.PC)

	for _, a := range attrs {
		if !a.Value.Equal(slog.StringValue("")) && !slices.Contains(h.preset, a.Key) && !recordHas(r, a.Key) {
			out.AddAttrs(a)
		}
	}

	r.Attrs(func(a slog.Attr) bool {
		if scrubbing {
			a = scrubAttr(a, scrub)
		}

		out.AddAttrs(a)

		return true
	})

	return h.inner.Handle(ctx, out) //nolint:wrapcheck // a pass-through: the wrapped handler's error is the answer
}

type scrubKey struct{}

// WithScrub masks what is published or logged under ctx: a run's resolved secrets, in every event's text and every log line, whoever wrote it. A func rather than a type so this leaf needs no import to carry it.
func WithScrub(ctx context.Context, scrub func(string) string) context.Context {
	return context.WithValue(ctx, scrubKey{}, scrub)
}

func scrubFrom(ctx context.Context) func(string) string {
	if scrub, ok := ctx.Value(scrubKey{}).(func(string) string); ok {
		return scrub
	}

	return func(text string) string { return text }
}

func scrubEvent(ctx context.Context, event Event) Event {
	scrub := scrubFrom(ctx)
	event.Text, event.Detail = scrub(event.Text), scrub(event.Detail)
	// An across: cell's label carries its axis values.
	event.StepName = scrub(event.StepName)

	return event
}

// scrubAttr renders a non-string value (an error, a Stringer, a map, a slice, bytes) to text first, since that is the form a handler would print it in.
func scrubAttr(a slog.Attr, scrub func(string) string) slog.Attr {
	value := a.Value.Resolve()

	switch value.Kind() { //nolint:exhaustive // only text can carry a secret
	case slog.KindString:
		return slog.String(a.Key, scrub(value.String()))
	case slog.KindGroup:
		group := value.Group()

		scrubbed := make([]slog.Attr, len(group))
		for i, member := range group {
			scrubbed[i] = scrubAttr(member, scrub)
		}

		return slog.Attr{Key: a.Key, Value: slog.GroupValue(scrubbed...)}
	case slog.KindAny:
		switch typed := value.Any().(type) {
		case error:
			return slog.String(a.Key, scrub(typed.Error()))
		case fmt.Stringer:
			return slog.String(a.Key, scrub(typed.String()))
		case []byte:
			return scrubRendered(a, string(typed), scrub)
		default:
			return scrubRendered(a, fmt.Sprintf("%+v", typed), scrub)
		}
	}

	return a
}

// scrubRendered swaps the value for its masked text only when masking changed it, so a clean map stays a map for a JSON handler.
func scrubRendered(a slog.Attr, text string, scrub func(string) string) slog.Attr {
	if masked := scrub(text); masked != text {
		return slog.String(a.Key, masked)
	}

	return a
}

// recordHas scans rather than indexing into a map: a line carries a handful
// of attributes, and this runs for every one written.
func recordHas(r slog.Record, key string) bool {
	found := false

	r.Attrs(func(a slog.Attr) bool {
		found = a.Key == key

		return !found
	})

	return found
}

func (h ctxHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	preset := slices.Clip(h.preset)
	for _, a := range attrs {
		preset = append(preset, a.Key)
	}

	return ctxHandler{inner: h.inner.WithAttrs(attrs), preset: preset}
}

func (h ctxHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}

	return ctxHandler{inner: h.inner.WithGroup(name)}
}

// Output is where a run's human-facing bytes go: a command's streamed output, an agent's answer, a prompt a person must see.
type Output struct {
	Stdout io.Writer
	Stderr io.Writer
	// Step, when set, is the writer for one step's bytes, so a renderer that draws per step knows whose they are. It wins over Stdout/Stderr.
	Step func(stepID int64, stderr bool) io.Writer
	// Hold, when set, stops the renderer drawing and hands back the raw terminal until release is called — for a prompt a person has to read and answer.
	Hold func() (w io.Writer, release func())
	// Headless says nobody reads this process's streams — a daemon, whose runs are read from their record — so every writer here is io.Discard and nothing prompts.
	Headless bool
}

type outputKey struct{}

// WithOutput installs a renderer's writers, so nothing below it writes to the process's streams behind the renderer's back.
func WithOutput(ctx context.Context, out Output) context.Context {
	return context.WithValue(ctx, outputKey{}, out)
}

// Tee installs wrap over each of ctx's output streams: it is handed the writer the stream resolves to today and returns the one to use instead, so a caller can watch a step's bytes on their way to whatever renderer is installed. Only Step is replaced; Hold, Headless and the rest are kept.
func Tee(ctx context.Context, wrap func(stderr bool, inner io.Writer) io.Writer) context.Context {
	out, _ := ctx.Value(outputKey{}).(Output)
	stdout, stderr := wrap(false, stream(ctx, false)), wrap(true, stream(ctx, true))

	out.Step = func(_ int64, isStderr bool) io.Writer {
		if isStderr {
			return stderr
		}

		return stdout
	}

	return WithOutput(ctx, out)
}

// Stdout is where ctx's human-facing output goes, the process's own stdout when no renderer installed one.
func Stdout(ctx context.Context) io.Writer {
	return stream(ctx, false)
}

// Stderr is Stdout's twin for the error stream.
func Stderr(ctx context.Context) io.Writer {
	return stream(ctx, true)
}

func stream(ctx context.Context, stderr bool) io.Writer {
	out, _ := ctx.Value(outputKey{}).(Output)

	// Step before Headless: under a daemon Step is only ever a Tee, whose writers already end in io.Discard but must see the bytes on the way.
	switch {
	case out.Step != nil:
		return out.Step(StepID(ctx), stderr)
	case out.Headless:
		return io.Discard
	case stderr && out.Stderr != nil:
		return out.Stderr
	case stderr:
		return os.Stderr
	case out.Stdout != nil:
		return out.Stdout
	default:
		return os.Stdout
	}
}

// Headless reports whether ctx's output reaches nobody, so there is no person to prompt.
func Headless(ctx context.Context) bool {
	out, _ := ctx.Value(outputKey{}).(Output)

	return out.Headless
}

// Hold takes the terminal for a prompt: the returned writer reaches the person directly, and nothing else draws until release. With no renderer to pause it is Stdout.
func Hold(ctx context.Context) (io.Writer, func()) {
	if out, _ := ctx.Value(outputKey{}).(Output); out.Hold != nil {
		return out.Hold()
	}

	return Stdout(ctx), func() {}
}

type rendererKey struct{}

// WithRenderer names what should draw a run started under ctx: the observer a bus the runner attaches will call. A run with none is recorded and drawn by nobody.
func WithRenderer(ctx context.Context, render func(Event)) context.Context {
	return context.WithValue(ctx, rendererKey{}, render)
}

// Renderer is the observer WithRenderer named, or nil.
func Renderer(ctx context.Context) func(Event) {
	render, _ := ctx.Value(rendererKey{}).(func(Event))

	return render
}
