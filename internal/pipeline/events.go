package pipeline

// Publishing what a run is doing, as it does it — see internal/events.
//
// The pipeline already knew all of this; it just told only the terminal. Each
// helper here is a no-op unless something put a bus on the context, so
// `steps run` in a shell behaves exactly as it did before this file existed.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/store"
)

// StoreSink returns the bus sink that persists a run's events.
//
// It lives here, not in the web layer, because recording what a run did is
// the RUNNER's job. A run's story must not depend on who happened to be
// watching: a job started from a terminal and the same job started from the
// UI have to leave the same record, or "open the run that failed last night"
// works only for runs that were being watched at the time.
func StoreSink(st store.Events) func(events.Event) {
	return func(event events.Event) {
		// Only the newest count is worth a row; one per line of output otherwise.
		if event.Type == events.TypeCommandOffset && event.StepID != 0 {
			err := st.DeleteStepEvents(context.Background(), event.RunID, event.StepID, events.TypeCommandOffset)
			if err != nil {
				slog.Warn("run.event_collapse", "run", event.RunID, "step", event.StepID, "error", err)
			}
		}

		// Here, on the sink's one goroutine, so no chunk still queued behind this record can outlive it.
		if event.Type == events.TypeStepOutput && event.StepID != 0 {
			err := st.DeleteStepEvents(context.Background(), event.RunID, event.StepID, events.TypeStepOutputChunk)
			if err != nil {
				slog.Warn("run.event_collapse", "run", event.RunID, "step", event.StepID, "error", err)
			}
		}

		err := st.AppendRunEvent(context.Background(), store.RunEventRow{
			RunID:        event.RunID,
			Type:         event.Type,
			StepIndex:    event.StepIndex,
			StepName:     event.StepName,
			StepKind:     event.StepKind,
			StepID:       event.StepID,
			ParentStepID: event.ParentStepID,
			Status:       event.Status,
			Hash:         event.Hash,
			Text:         event.Text,
			Name:         event.Name,
			Detail:       event.Detail,
			DurationMS:   event.DurationMS,
			Worker:       event.Worker,
			At:           event.At,
		})
		if err != nil {
			slog.Warn("run.event_persist", "run", event.RunID, "type", event.Type, "error", err)
		}
	}
}

// attachEventBus makes sure the run publishes somewhere. A caller that
// already installed a bus (the web server, which also fans events out to live
// viewers) keeps theirs, and prints what it chooses to; everyone else gets a
// bus that records the run and draws it with the renderer the caller named
// (events.WithRenderer), so it is readable both while it happens and
// afterwards, regardless of how it was started. With no renderer the run is
// recorded and drawn by nobody: choosing how a run looks is the caller's.
//
// The returned func must be called when the run ends: it drains the sink so
// the last events land before the process moves on.
func attachEventBus(ctx context.Context, st store.Events) (context.Context, func()) {
	if events.FromContext(ctx) != nil {
		return ctx, func() {}
	}

	bus := events.New(StoreSink(st))

	stopPrinting := func() {}
	if render := events.Renderer(ctx); render != nil {
		stopPrinting = bus.Observe(render)
	}

	return events.WithBus(ctx, bus), func() {
		stopPrinting()
		bus.Close()
	}
}

// notef tells the run something about the step ctx names, as a step_note — which the terminal prints and the transcript keeps.
func notef(ctx context.Context, format string, args ...any) {
	events.Note(ctx, events.NoteInfo, fmt.Sprintf(format, args...))
}

// warnf is notef for something the reader should act on.
func warnf(ctx context.Context, format string, args ...any) {
	events.Note(ctx, events.NoteWarn, fmt.Sprintf(format, args...))
}

// runIDFrom returns the current run's id, or "" when there is no resume state
// (a run started without one, such as a unit test driving a runner directly).
func runIDFrom(ctx context.Context) string {
	resume := resumeFrom(ctx)
	if resume == nil {
		return ""
	}

	return resume.id
}

// publishStepStarted announces a step that is about to execute, and returns
// the mark identifying it — which its finish event reports again, and which a
// container hands to what it runs (see steptree.go).
func publishStepStarted(ctx context.Context, jobName string, i int, step config.Step) stepMark {
	return publishStartedOn(ctx, jobName, i, eventStepName(step), stepKindName(step), placementOf(ctx, step))
}

func publishStarted(ctx context.Context, jobName string, i int, name, kind string) stepMark {
	return publishStartedOn(ctx, jobName, i, name, kind, "")
}

// publishStartedOn names the worker at the start too, so a step still running can be counted where it runs.
func publishStartedOn(ctx context.Context, jobName string, i int, name, kind, worker string) stepMark {
	mark := markStep(ctx)

	events.Publish(ctx, events.Event{
		Type:         events.TypeStepStarted,
		RunID:        runIDFrom(ctx),
		Job:          jobName,
		StepIndex:    i,
		StepName:     name,
		StepKind:     kind,
		StepID:       mark.id,
		ParentStepID: mark.parent,
		Worker:       worker,
	})

	return mark
}

// publishStepFinished announces how a step ended, with the hash it produced
// so a consumer can link straight to the node.
//
// It is also the one place a step's completion reaches slog — an operator
// reading `--log-level` output, not the event bus/web UI, otherwise saw a
// step START (the dispatchers' own "job.step" Debug line) and never learned
// how long it ran or whether it succeeded.
func publishStepFinished(
	ctx context.Context, jobName string, i int, step config.Step, mark stepMark,
	hash string, started time.Time, err error,
) {
	publishFinished(ctx, jobName, i, eventStepName(step), stepKindName(step), placementOf(ctx, step), mark, hash, started, err)
}

func publishFinished(
	ctx context.Context, jobName string, i int, name, kind, worker string, mark stepMark,
	hash string, started time.Time, err error,
) {
	event := endEvent(ctx, events.TypeStepFinished, jobName, i, name, kind, worker, mark, hash, started, err)

	logged := []any{"status", event.Status, "duration", time.Since(started)}
	if err != nil {
		// The log is the one record `steps test` leaves of an error its outcome: assertion accepted: a guard that could not run read only status=errored on the release gate (#371).
		logged = append(logged, "error", event.Text)
	}

	slog.InfoContext(ctx, "job.step.finished", logged...)

	events.Publish(ctx, event)
}

// publishGetFetched says a triggering get's fetch (and its hooks) ended, before the build it contains runs: the get's step_finished waits for that build, and a trace times the get by this instead (#400).
func publishGetFetched(ctx context.Context, jobName string, i int, step config.Step, mark stepMark, hash string, started time.Time, err error) {
	events.Publish(ctx, endEvent(ctx, events.TypeStepFetched, jobName, i, eventStepName(step), stepKindName(step), placementOf(ctx, step), mark, hash, started, err))
}

// endEvent is how a step, or its fetch, ended.
func endEvent(
	ctx context.Context, eventType, jobName string, i int, name, kind, worker string, mark stepMark,
	hash string, started time.Time, err error,
) events.Event {
	status := events.StatusSucceeded
	text := ""

	if err != nil {
		status = string(outcome.Classify(ctx, err))
		// Masked here, once, for the event and the log alike: a handler that exports before it scrubs would otherwise ship it raw.
		text = redact.Command(redact.SecretsFrom(ctx).String(err.Error()))
	}

	return events.Event{
		Type:         eventType,
		RunID:        runIDFrom(ctx),
		Job:          jobName,
		StepIndex:    i,
		StepName:     name,
		StepKind:     kind,
		StepID:       mark.id,
		ParentStepID: mark.parent,
		Status:       status,
		Hash:         hash,
		Text:         text,
		DurationMS:   time.Since(started).Milliseconds(),
		Worker:       worker,
		ErrorType:    ErrorType(ctx, err),
	}
}

// publishHookStarted opens a hook's own row, under whatever container ctx
// names: the step it guards, or nothing for a job hook, which then reads as a
// root after the plan. It has no plan position, hence index -1.
func publishHookStarted(ctx context.Context, jobName, label string) stepMark {
	return publishStarted(ctx, jobName, -1, label, events.KindHook)
}

// publishHookFinished closes the row publishHookStarted opened. No hash: a
// hook records no node.
func publishHookFinished(
	ctx context.Context, jobName, label string, body config.Step, mark stepMark, started time.Time, err error,
) {
	publishFinished(ctx, jobName, -1, label, events.KindHook, placementOf(ctx, body), mark, "", started, err)
}

// hookRowName is a hook's row label: which hook fired, then what it ran —
// "on_failure · task explain-failure". One slot for the name, so both halves
// share it; the first is what a reader scans for.
func hookRowName(hook string, body config.Step) string {
	name := eventStepName(body)
	if name == "" {
		return hook
	}

	return fmt.Sprintf("%s · %s %s", hook, stepKindName(body), name)
}

// publishStepSkipped announces a step that did not execute, carrying WHY —
// a merkle cache hit, a when: guard, or a resume. The reason is the whole
// value of the event: "nothing happened" is not actionable, "replayed from
// cache" is.
//
// mark is the caller's, not one minted here, because a skip is not always the
// first anyone hears of the step: a when: guard and an in-place get both
// publish step_started before they know the step will be skipped, and the
// context inside such a step already names that start as the container. A
// fresh mark there closes nothing and nests the skip under its own start, so
// the consumer holds an entry that never ends. A step nobody announced — a
// chain skip — passes markStep(ctx) itself.
func publishStepSkipped(
	ctx context.Context, jobName string, i int, step config.Step, mark stepMark, hash, reason string,
) {
	events.Publish(ctx, events.Event{
		Type:         events.TypeStepSkipped,
		RunID:        runIDFrom(ctx),
		Job:          jobName,
		StepIndex:    i,
		StepName:     eventStepName(step),
		StepKind:     stepKindName(step),
		StepID:       mark.id,
		ParentStepID: mark.parent,
		Status:       events.StatusSkipped,
		Hash:         hash,
		Text:         reason,
	})
}

// stepIdentityKey carries which plan step is currently executing, so the
// frames that actually hold a command's output can publish it without five
// intermediate signatures growing a parameter to carry the index down. It is
// the same context-threading the package already uses for resume state, the
// execution log, and the force flag.
type stepIdentityKey struct{}

type stepIdentity struct {
	job   string
	index int
	step  config.Step
	// label is a hook's row name, set only by withHookIdentity: a hook's
	// output is published under the hook's row, not a plan step.
	label string
}

// withStepIdentity tags ctx with the step about to run. Set per dispatch, so
// concurrent branches of an in_parallel or across each carry their own.
func withStepIdentity(ctx context.Context, jobName string, i int, step config.Step) context.Context {
	return context.WithValue(ctx, stepIdentityKey{}, stepIdentity{job: jobName, index: i, step: step})
}

// withHookIdentity tags ctx for a hook body: the job it belongs to, the
// hook's row label, but no plan position.
//
// Both halves matter, and each was previously wrong in a different
// direction. A hook inherited whatever stepIdentity its enclosing step had
// left behind, so a STEP-level hook's fix agent published under the step's
// own index — the identity currentStepRef's contract says a hook must not
// claim. And a JOB-level hook inherited nothing at all, so its fix agent
// published under an empty job name, filing a real conversation under no job
// in the browser.
func withHookIdentity(ctx context.Context, jobName, label string) context.Context {
	return context.WithValue(ctx, stepIdentityKey{}, stepIdentity{job: jobName, index: -1, label: label})
}

// currentStepRef is which plan step is executing, for the frames that must
// hand that identity to another package rather than merely log it — a fix
// agent's conversation publishes events under the step that invoked it (see
// agent.RunFix).
//
// index -1 means there is no plan position: a hook or a fix running outside
// the plan walk. Inventing one would file the conversation under an
// unrelated step. The JOB is still reported in that case — it is known, and
// losing it files the conversation under nothing at all.
func currentStepRef(ctx context.Context) (jobName string, index int) {
	identity, ok := ctx.Value(stepIdentityKey{}).(stepIdentity)
	if !ok {
		return "", -1
	}

	return identity.job, identity.index
}

// publishForCurrentStep publishes text of one output type against whichever step the context says is running, and does nothing at all when no run put an identity on the context; a hook body's output goes to the hook's own row, named and kinded like the row runMatchedHook opened. An empty text publishes nothing: an empty log block is worse than no log block.
func publishForCurrentStep(ctx context.Context, eventType, status, text string) {
	publishStepText(ctx, eventType, status, text, "")
}

// publishStepText is publishForCurrentStep with a Detail: for a step's output, the file its whole was kept in.
func publishStepText(ctx context.Context, eventType, status, text, detail string) {
	identity, ok := ctx.Value(stepIdentityKey{}).(stepIdentity)
	if !ok || text == "" {
		return
	}

	name, kind := eventStepName(identity.step), stepKindName(identity.step)
	if identity.label != "" {
		name, kind = identity.label, events.KindHook
	}

	events.Publish(ctx, events.Event{
		Type:      eventType,
		RunID:     runIDFrom(ctx),
		Job:       identity.job,
		StepIndex: identity.index,
		StepName:  name,
		StepKind:  kind,
		StepID:    events.StepID(ctx),
		Status:    status,
		Text:      text,
		Detail:    detail,
	})
}

// maxPublishedOutputBytes bounds what one step contributes to a run's event
// log. Generous enough for the output a person actually reads — 32KB, the
// same bound a tool result gets inline, so a failing command's tail is not
// cut shorter in the UI than the model itself would have seen — while a
// runaway command still cannot turn the transcript into a copy of its own
// stdout.
const maxPublishedOutputBytes = 32_000

// publishJobStarted / publishJobFinished bracket a whole run.
func publishJobStarted(ctx context.Context, jobName string) {
	events.Publish(ctx, events.Event{
		Type:      events.TypeJobStarted,
		RunID:     runIDFrom(ctx),
		Job:       jobName,
		StepIndex: -1,
	})
}

// runOutcome is how a run ended, as its finish event and its span both report it.
func runOutcome(ctx context.Context, err error) (string, string) {
	// The cause, not err: err is a step's context canceled, and the cause names the version that replaced the run.
	if err != nil && outcome.Classify(ctx, err) == outcome.Aborted && outcome.Superseded(ctx) {
		return events.StatusSuperseded, context.Cause(ctx).Error()
	}

	if err != nil {
		return string(outcome.Classify(ctx, err)), err.Error()
	}

	return events.StatusSucceeded, ""
}

func publishJobFinished(ctx context.Context, jobName string, started time.Time, err error) {
	status, text := runOutcome(ctx, err)

	events.Publish(ctx, events.Event{
		Type:       events.TypeJobFinished,
		RunID:      runIDFrom(ctx),
		Job:        jobName,
		StepIndex:  -1,
		Status:     status,
		Text:       text,
		DurationMS: time.Since(started).Milliseconds(),
	})
}

// skipReason turns a non-running disposition into the words a reader needs.
// "skipped" alone is the least useful thing a transcript can say — a
// when: guard and a merkle cache hit look identical and mean opposite things.
func skipReason(disposition stepDisposition) string {
	switch disposition {
	case stepChainSkipped:
		return "unchanged — replayed from cache"
	case stepCacheHit:
		return "same inputs as an earlier run — outputs reused"
	case stepGuardSkipped:
		return "when: guard was false"
	case stepRan, stepResumed:
		return ""
	}

	return ""
}

// eventStepName is the name an event reports a step under.
//
// It is executedStepName plus a name for GET steps, which that function
// deliberately leaves blank — the execution log records a get by its resource
// separately, but an event has only this one field, and a transcript of
// unnamed steps is unreadable. A get is known by the artifact it produces
// (step.Get), which is also what the plan's later steps refer to it as.
func eventStepName(step config.Step) string {
	if name := executedStepName(step); name != "" {
		return name
	}

	if step.Get != "" {
		return step.Get
	}

	return step.Resource
}

// stepKindName is the step's kind as a display string, falling back to the
// empty string for a step whose kind does not resolve (already an error on
// the execution path; here it just means the event says less).
func stepKindName(step config.Step) string {
	// across: is a modifier rather than a kind, so Kind() reports what each
	// CELL will be — but the step publishing here is the block, which is what
	// dispatchNonGetStep resolves it to before it ever asks for a kind. Left
	// as the cell kind, a matrix and its cells were three rows all labelled
	// "try", with nothing on the page saying which one was the matrix.
	// Through cellBlockKind, so the web UI and the CLI transcript agree on
	// the author's word for a parallelism: block.
	if len(step.Across) > 0 {
		return cellBlockKind(step)
	}

	kind, ok := step.Kind()
	if !ok {
		return ""
	}

	return string(kind)
}
