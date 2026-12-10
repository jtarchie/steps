package events

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestBusFansOutToSubscribersAndSink covers the bus's whole job: every
// published event reaches every subscriber and the sink, in order, stamped
// with a monotonic sequence.
func TestBusFansOutToSubscribersAndSink(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		sunk   []Event
		wgSink sync.WaitGroup
	)

	wgSink.Add(3)

	bus := New(func(e Event) {
		mu.Lock()
		sunk = append(sunk, e)
		mu.Unlock()
		wgSink.Done()
	})

	first, cancelFirst := bus.Subscribe()
	defer cancelFirst()

	second, cancelSecond := bus.Subscribe()
	defer cancelSecond()

	for _, name := range []string{"a", "b", "c"} {
		bus.Publish(Event{Type: TypeStepStarted, StepName: name})
	}

	assertReceivesInOrder(t, first)
	assertReceivesInOrder(t, second)

	wgSink.Wait()
	bus.Close()

	mu.Lock()
	defer mu.Unlock()

	if len(sunk) != 3 {
		t.Fatalf("sink saw %d events, want 3", len(sunk))
	}

	if sunk[0].Seq >= sunk[1].Seq || sunk[1].Seq >= sunk[2].Seq {
		t.Errorf("sequence numbers not monotonic: %d %d %d", sunk[0].Seq, sunk[1].Seq, sunk[2].Seq)
	}
}

// TestSlowSubscriberNeverBlocksPublish is the guarantee the pipeline depends
// on: a browser that stopped reading must not be able to stall a running job.
// Publishing far past a subscriber's buffer has to keep returning.
func TestSlowSubscriberNeverBlocksPublish(t *testing.T) {
	t.Parallel()

	bus := New(nil)

	_, cancel := bus.Subscribe()
	defer cancel()

	done := make(chan struct{})

	go func() {
		defer close(done)

		for range subscriberBuffer * 4 {
			bus.Publish(Event{Type: TypeStepStarted})
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("publishing blocked on a subscriber that never read")
	}
}

// TestNilBusIsUsable pins the no-op contract every execution package relies
// on: off the web path there is no bus, and nothing may panic.
func TestNilBusIsUsable(t *testing.T) {
	t.Parallel()

	var bus *Bus

	bus.Publish(Event{Type: TypeStepStarted})
	bus.Close()

	ch, cancel := bus.Subscribe()
	cancel()

	if _, open := <-ch; open {
		t.Error("a nil bus handed out an open subscription")
	}

	// The context helpers behave the same way.
	ctx := context.Background()
	Publish(ctx, Event{Type: TypeStepStarted})

	if got := FromContext(ctx); got != nil {
		t.Errorf("FromContext on a bare context = %v, want nil", got)
	}

	if id := RunID(ctx); id != "" {
		t.Errorf("RunID on a bare context = %q, want empty", id)
	}
}

// TestRunIDRoundTrip covers the seam that lets internal/agent stamp events
// with a run id owned by internal/pipeline.
func TestRunIDRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := WithRunID(context.Background(), "run-42")

	if got := RunID(ctx); got != "run-42" {
		t.Errorf("RunID = %q, want run-42", got)
	}
}

// TestUnsubscribeStopsDelivery checks a canceled subscription is closed and
// removed, so a finished stream stops costing anything.
func TestUnsubscribeStopsDelivery(t *testing.T) {
	t.Parallel()

	bus := New(nil)

	ch, cancel := bus.Subscribe()
	cancel()

	if _, open := <-ch; open {
		t.Error("cancel did not close the subscription channel")
	}

	// Publishing afterwards must not panic on the closed channel.
	bus.Publish(Event{Type: TypeStepFinished})
}

// assertReceivesInOrder drains one subscription and checks it saw every
// event, in order, stamped.
func assertReceivesInOrder(t *testing.T, ch <-chan Event) {
	t.Helper()

	for i, want := range []string{"a", "b", "c"} {
		select {
		case got := <-ch:
			if got.StepName != want {
				t.Errorf("event %d = %q, want %q", i, got.StepName, want)
			}

			if got.Seq == 0 {
				t.Error("published event carries no sequence number")
			}

			if got.At.IsZero() {
				t.Error("published event carries no timestamp")
			}
		case <-time.After(time.Second):
			t.Fatalf("subscriber did not receive event %d", i)
		}
	}
}

// TestPublishDuringCloseIsSafe covers the shutdown path: `steps web` closes
// its bus while a job it started is still publishing. Before the close flag,
// the concurrent send raced Close's close(sink) and panicked with "send on a
// closed channel", taking the process down instead of shutting it down.
func TestPublishDuringCloseIsSafe(t *testing.T) {
	t.Parallel()

	for range 50 {
		bus := New(func(Event) {})

		var wg sync.WaitGroup

		wg.Add(2)

		go func() {
			defer wg.Done()

			for range 200 {
				bus.Publish(Event{Type: TypeStepStarted})
			}
		}()

		go func() {
			defer wg.Done()

			bus.Close()
		}()

		wg.Wait()

		// Idempotent: a second Close must not double-close the sink.
		bus.Close()

		// And a publish after close is a no-op, not a panic.
		bus.Publish(Event{Type: TypeStepFinished})
	}
}

// TestObserverSeesEveryEventInOrder is the observer's whole reason to exist:
// a subscriber may be dropped from, and a terminal that drops a line has lost
// it for good. Concurrent publishers and a slow observer still deliver every
// event, in sequence order.
func TestObserverSeesEveryEventInOrder(t *testing.T) {
	t.Parallel()

	bus := New(nil)

	var seen []int64

	cancel := bus.Observe(func(event Event) {
		if len(seen)%97 == 0 {
			time.Sleep(time.Millisecond)
		}

		seen = append(seen, event.Seq)
	})
	defer cancel()

	const publishers, each = 8, 100

	var wg sync.WaitGroup

	for range publishers {
		wg.Go(func() {
			for range each {
				bus.Publish(Event{Type: TypeStepNote})
			}
		})
	}

	wg.Wait()

	if len(seen) != publishers*each {
		t.Fatalf("observer saw %d events, want %d — it must never be dropped from", len(seen), publishers*each)
	}

	for i := 1; i < len(seen); i++ {
		if seen[i] <= seen[i-1] {
			t.Fatalf("observer saw seq %d after %d, want sequence order", seen[i], seen[i-1])
		}
	}
}

// TestObserverCancelStopsDelivery checks a cancelled observer is called no
// more, and that a nil bus hands out a usable cancel.
func TestObserverCancelStopsDelivery(t *testing.T) {
	t.Parallel()

	bus := New(nil)

	calls := 0
	cancel := bus.Observe(func(Event) { calls++ })

	bus.Publish(Event{})
	cancel()
	bus.Publish(Event{})

	if calls != 1 {
		t.Errorf("observer called %d times, want 1", calls)
	}

	var none *Bus

	none.Observe(func(Event) { t.Error("a nil bus called its observer") })()
}

// TestNoteStampsTheRunAndStep covers the seam every package without a step
// identity of its own publishes a note through: the run and the step come
// off the context, so a note lands under the step that was running.
func TestNoteStampsTheRunAndStep(t *testing.T) {
	t.Parallel()

	bus := New(nil)

	var got []Event

	defer bus.Observe(func(event Event) { got = append(got, event) })()

	ctx := WithRunID(WithBus(context.Background(), bus), "run-7")
	Note(WithStepID(ctx, 3), NoteWarn, "pulling image alpine")
	Note(ctx, NoteInfo, "job-level")

	if len(got) != 2 {
		t.Fatalf("got %d events, want 2", len(got))
	}

	step := got[0]
	if step.Type != TypeStepNote || step.RunID != "run-7" || step.StepID != 3 ||
		step.Status != NoteWarn || step.Text != "pulling image alpine" {
		t.Errorf("step note = %+v", step)
	}

	if job := got[1]; job.StepID != 0 || job.StepIndex != -1 || job.Status != NoteInfo {
		t.Errorf("job note = %+v, want no step and StepIndex -1", job)
	}
}

// TestImageNoteSaysTheLineAndCarriesItsParts: every reader of notes prints the line it always printed, and the page, which draws the image on the step's placement line instead, reads which artifact it came from without parsing that line.
func TestImageNoteSaysTheLineAndCarriesItsParts(t *testing.T) {
	t.Parallel()

	bus := New(nil)

	var got []Event

	defer bus.Observe(func(event Event) { got = append(got, event) })()

	ImageNote(WithStepID(WithRunID(WithBus(context.Background(), bus), "run-7"), 3), "toolchain", "alpine@sha256:abc")

	want := Event{Type: TypeStepNote, RunID: "run-7", StepID: 3, Status: NoteInfo, Text: "image: toolchain → alpine@sha256:abc", Name: NoteImage, Detail: "toolchain"}
	if len(got) != 1 || got[0].Type != want.Type || got[0].RunID != want.RunID || got[0].StepID != want.StepID ||
		got[0].Status != want.Status || got[0].Text != want.Text || got[0].Name != want.Name || got[0].Detail != want.Detail {
		t.Errorf("image note = %+v, want %+v", got, want)
	}

	var printed bytes.Buffer

	ImageNote(WithOutput(context.Background(), Output{Stdout: &printed}), "toolchain", "alpine@sha256:abc")

	if printed.String() != "image: toolchain → alpine@sha256:abc\n" {
		t.Errorf("an image note with no bus printed %q", printed.String())
	}
}

// TestOutputDefaultsToTheProcessStreams covers the seam every package writes human-facing bytes through: the process's own streams unless a renderer installed its writers.
func TestOutputDefaultsToTheProcessStreams(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	if Stdout(ctx) != os.Stdout || Stderr(ctx) != os.Stderr {
		t.Error("a bare context does not write to the process's streams")
	}

	var out, errs strings.Builder

	ctx = WithOutput(ctx, Output{Stdout: &out, Stderr: &errs})
	_, _ = Stdout(ctx).Write([]byte("o"))
	_, _ = Stderr(ctx).Write([]byte("e"))

	if out.String() != "o" || errs.String() != "e" {
		t.Errorf("installed writers got %q/%q", out.String(), errs.String())
	}
}

// TestHeadlessOutputReachesNobody: a daemon's runs are read from their record, so a headless context discards every writer — even ones also set — and says there is no one to prompt.
func TestHeadlessOutputReachesNobody(t *testing.T) {
	t.Parallel()

	var out strings.Builder

	ctx := WithOutput(context.Background(), Output{Stdout: &out, Headless: true})

	w, release := Hold(ctx)
	release()

	if Stdout(ctx) != io.Discard || Stderr(ctx) != io.Discard || w != io.Discard {
		t.Error("a headless context still writes somewhere")
	}

	if !Headless(ctx) || Headless(context.Background()) {
		t.Error("Headless does not answer from the installed output")
	}
}

// TestNoteWithNoBusIsStillSaid covers the code that runs outside any run — a worker given back at shutdown, a replay being forked — where a published note would reach nobody.
func TestNoteWithNoBusIsStillSaid(t *testing.T) {
	t.Parallel()

	var out strings.Builder

	ctx := WithOutput(context.Background(), Output{Stdout: &out})
	Note(ctx, NoteInfo, "worker parked")
	Note(ctx, NoteWarn, "could not give it back")

	if want := "worker parked\nwarning: could not give it back\n"; out.String() != want {
		t.Errorf("printed %q, want %q", out.String(), want)
	}
}

// TestOutputRoutesByStepAndHolds covers the two hooks a live renderer needs: it is told whose bytes it is writing, and a prompt can take the terminal from it until the person has answered.
func TestOutputRoutesByStepAndHolds(t *testing.T) {
	t.Parallel()

	var raw strings.Builder

	steps := map[int64]*strings.Builder{}
	held := 0

	ctx := WithOutput(context.Background(), Output{
		Step: func(id int64, _ bool) io.Writer {
			if steps[id] == nil {
				steps[id] = &strings.Builder{}
			}

			return steps[id]
		},
		Hold: func() (io.Writer, func()) {
			held++

			return &raw, func() { held-- }
		},
	})

	_, _ = Stdout(WithStepID(ctx, 4)).Write([]byte("four"))
	_, _ = Stderr(WithStepID(ctx, 5)).Write([]byte("five"))

	if steps[4].String() != "four" || steps[5].String() != "five" {
		t.Errorf("step writers got %q/%q", steps[4], steps[5])
	}

	w, release := Hold(ctx)
	_, _ = w.Write([]byte("question 1> "))

	if held != 1 || raw.String() != "question 1> " {
		t.Errorf("hold = %d, raw = %q", held, raw.String())
	}

	release()

	if held != 0 {
		t.Error("release did not give the terminal back")
	}

	var plain strings.Builder

	w, release = Hold(WithOutput(context.Background(), Output{Stdout: &plain}))
	_, _ = w.Write([]byte("x"))
	release()

	if plain.String() != "x" {
		t.Error("with no renderer to hold, Hold is just Stdout")
	}
}

// TestNoteOnAClosedBusIsStillSaid: a job's worker release is deferred past the close of the bus it attached, and "terminated i-…" is the line that makes a leaked machine findable.
func TestNoteOnAClosedBusIsStillSaid(t *testing.T) {
	t.Parallel()

	bus := New(nil)
	bus.Close()

	var out strings.Builder

	ctx := WithBus(WithOutput(context.Background(), Output{Stdout: &out}), bus)
	Note(ctx, NoteInfo, "worker w: terminated i-1")

	if want := "worker w: terminated i-1\n"; out.String() != want {
		t.Errorf("printed %q, want %q", out.String(), want)
	}
}

// logLine writes one Info line through a LogHandler-wrapped text handler.
func logLine(ctx context.Context, wrap func(slog.Handler) slog.Handler, args ...any) string {
	var buf bytes.Buffer

	slog.New(wrap(slog.NewTextHandler(&buf, nil))).InfoContext(ctx, "msg", args...)

	return buf.String()
}

func TestLogAttrsComeFirstAndTheCallSiteWins(t *testing.T) {
	t.Parallel()

	ctx := WithLogAttrs(t.Context(), "pipeline", "app", "job", "build")
	line := logLine(ctx, LogHandler, "job", "other", "n", 1)

	if !strings.Contains(line, "msg=msg pipeline=app job=other n=1") {
		t.Fatalf("line = %q", line)
	}

	if strings.Count(line, "job=") != 1 {
		t.Fatalf("job printed twice: %q", line)
	}
}

func TestLogAttrsReplaceAndEmptyClears(t *testing.T) {
	t.Parallel()

	ctx := WithLogAttrs(t.Context(), "step", "build", "index", 0)
	ctx = WithLogAttrs(ctx, "index", 2, "step", "")
	line := logLine(ctx, LogHandler)

	if strings.Contains(line, "step=") || !strings.Contains(line, "index=2") || strings.Count(line, "index=") != 1 {
		t.Fatalf("line = %q", line)
	}
}

func TestLogAttrsSiblingsDoNotShare(t *testing.T) {
	t.Parallel()

	parent := WithLogAttrs(t.Context(), "run", "1", "job", "j", "step", "p")

	var wg sync.WaitGroup

	lines := make([]string, 2)

	for i, step := range []string{"a", "b"} {
		wg.Go(func() {
			lines[i] = logLine(WithLogAttrs(parent, "step", step), LogHandler)
		})
	}

	wg.Wait()

	if !strings.Contains(lines[0], "step=a") || strings.Contains(lines[0], "step=b") ||
		!strings.Contains(lines[1], "step=b") || strings.Contains(lines[1], "step=a") {
		t.Fatalf("lines = %q", lines)
	}
}

func TestLogAttrsSurviveLoggerWith(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	ctx := WithLogAttrs(t.Context(), "run", "7")
	slog.New(LogHandler(slog.NewTextHandler(&buf, nil))).With("x", 1).InfoContext(ctx, "msg")

	if !strings.Contains(buf.String(), "run=7") {
		t.Fatalf("line = %q", buf.String())
	}
}

func TestLogAttrsYieldToLoggerWith(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	ctx := WithLogAttrs(t.Context(), "job", "ctx", "run", "7")
	slog.New(LogHandler(slog.NewTextHandler(&buf, nil))).With("job", "with").InfoContext(ctx, "msg")

	if line := buf.String(); strings.Count(line, "job=") != 1 || !strings.Contains(line, "job=with") || !strings.Contains(line, "run=7") {
		t.Fatalf("line = %q", line)
	}
}

func TestLogHandlerKeepsTheSource(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	ctx := WithLogAttrs(t.Context(), "run", "7")
	slog.New(LogHandler(slog.NewTextHandler(&buf, &slog.HandlerOptions{AddSource: true}))).InfoContext(ctx, "msg")

	if !strings.Contains(buf.String(), "events_test.go:") {
		t.Fatalf("line = %q", buf.String())
	}
}

func TestLogHandlerWrappedTwiceWritesOnce(t *testing.T) {
	t.Parallel()

	ctx := WithLogAttrs(t.Context(), "run", "7")
	line := logLine(ctx, func(h slog.Handler) slog.Handler { return LogHandler(LogHandler(h)) })

	if strings.Count(line, "run=7") != 1 {
		t.Fatalf("line = %q", line)
	}
}

func TestLogHandlerToleratesANilContext(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	r := slog.NewRecord(time.Now(), slog.LevelInfo, "msg", 0)
	//nolint:staticcheck // the nil context is the case under test
	err := LogHandler(slog.NewTextHandler(&buf, nil)).Handle(nil, r)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(buf.String(), "msg=msg") {
		t.Fatalf("line = %q", buf.String())
	}
}

// A daemon's terminal is slog only, so a note with no bus to tell is logged there rather than discarded with the daemon's stdout, and printed as before anywhere a person reads the streams. Not parallel: slog's default is the process's.
func TestHeadlessNoteWithNoBusIsLogged(t *testing.T) {
	var logged, printed bytes.Buffer

	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	Note(WithOutput(context.Background(), Output{Headless: true}), NoteWarn, "under the daemon")
	Note(WithOutput(context.Background(), Output{Stdout: &printed}), NoteInfo, "under steps run")

	if !strings.Contains(logged.String(), `level=WARN msg=note text="under the daemon"`) {
		t.Errorf("a headless note with no bus was not logged: %q", logged.String())
	}

	if printed.String() != "under steps run\n" || strings.Contains(logged.String(), "under steps run") {
		t.Errorf("a note under steps run: logged %q, printed %q", logged.String(), printed.String())
	}
}

// A task's command runs under Tee, so a Tee that forgot Headless sent the daemon's bus-less notes to a discarded stdout instead of slog — and the recording wrapper must still see the bytes it then discards. Not parallel: slog's default is the process's.
func TestTeeUnderHeadlessStillLogsAndRecords(t *testing.T) {
	var logged bytes.Buffer

	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	var recorded strings.Builder

	ctx := Tee(WithOutput(context.Background(), Output{Headless: true}), func(_ bool, inner io.Writer) io.Writer {
		return io.MultiWriter(&recorded, inner)
	})

	if !Headless(ctx) {
		t.Error("Tee dropped Headless")
	}

	Note(ctx, NoteWarn, "inside a task")

	if !strings.Contains(logged.String(), `text="inside a task"`) {
		t.Errorf("a teed headless note with no bus was not logged: %q", logged.String())
	}

	_, _ = io.WriteString(Stdout(ctx), "bytes")
	if recorded.String() != "bytes" {
		t.Errorf("the tee recorded %q under a headless context", recorded.String())
	}
}

// Tee replaces Step and nothing else, so a field added to Output later is carried through without anyone remembering to.
func TestTeeKeepsEveryOtherOutputField(t *testing.T) {
	t.Parallel()

	out := everyFieldSet(t)
	v := reflect.ValueOf(out)

	got, _ := Tee(WithOutput(context.Background(), out), func(_ bool, inner io.Writer) io.Writer { return inner }).Value(outputKey{}).(Output)

	g := reflect.ValueOf(got)
	for i := range v.NumField() {
		name := v.Type().Field(i).Name
		if name == "Step" {
			continue
		}

		want, have := v.Field(i), g.Field(i)

		var same bool
		if want.Kind() == reflect.Func {
			same = !have.IsNil() && want.Pointer() == have.Pointer()
		} else {
			same = want.Interface() == have.Interface()
		}

		if !same {
			t.Errorf("Tee dropped Output.%s", name)
		}
	}
}

func everyFieldSet(t *testing.T) Output {
	t.Helper()

	var out Output

	v := reflect.ValueOf(&out).Elem()
	for i := range v.NumField() {
		f := v.Field(i)

		switch f.Kind() { //nolint:exhaustive // the default fails the test for any kind not taught here
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Func:
			typ := f.Type()
			f.Set(reflect.MakeFunc(typ, func([]reflect.Value) []reflect.Value {
				results := make([]reflect.Value, typ.NumOut())
				for j := range results {
					results[j] = reflect.Zero(typ.Out(j))
				}

				return results
			}))
		case reflect.Interface:
			f.Set(reflect.ValueOf(&strings.Builder{}))
		default:
			t.Fatalf("Output.%s: teach this test to set a %s", v.Type().Field(i).Name, f.Kind())
		}
	}

	return out
}

// TestABackedUpSinkSaysItDropped: a sink a whole buffer behind drops events from run_events (by design: the run must not stall), and that used to be silent — a transcript missing rows with nothing anywhere saying so. Not parallel: slog's default is the process's.
func TestABackedUpSinkSaysItDropped(t *testing.T) {
	var logged bytes.Buffer

	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	took := make(chan struct{})
	release := make(chan struct{})

	var once sync.Once

	bus := New(func(Event) {
		once.Do(func() {
			close(took)
			<-release
		})
	})

	bus.Publish(Event{Type: TypeStepStarted})
	<-took

	for range sinkBuffer {
		bus.Publish(Event{Type: TypeStepOutputChunk})
	}

	for range 3 {
		bus.Publish(Event{Type: TypeStepNote})
	}

	if got := bus.sinkDropped.Load(); got != 3 {
		t.Errorf("dropped = %d, want 3", got)
	}

	close(release)
	bus.Close()

	if got := strings.Count(logged.String(), "msg=events.sink_dropped "); got != 1 {
		t.Errorf("drop warnings = %d, want one per bus:\n%s", got, logged.String())
	}

	if !strings.Contains(logged.String(), "type="+TypeStepNote) {
		t.Errorf("the warning does not name the event it dropped:\n%s", logged.String())
	}

	if !strings.Contains(logged.String(), "msg=events.sink_dropped_total dropped=3") {
		t.Errorf("closing did not report how many were dropped:\n%s", logged.String())
	}
}
