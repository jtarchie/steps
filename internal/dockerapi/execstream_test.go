package dockerapi

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// execDaemon answers an exec the way a daemon does: create, a hijacked start that writes output after delay and then holds the stream open until held is closed (nil holds nothing), and an inspect.
func execDaemon(t *testing.T, output string, delay time.Duration, held <-chan struct{}) (*Client, *tracetest.InMemoryExporter) {
	t.Helper()

	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")

		switch {
		case strings.HasSuffix(r.URL.Path, "/exec") && strings.Contains(r.URL.Path, "/containers/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"exec-1"}`))
		case strings.HasSuffix(r.URL.Path, "/start"):
			conn, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}

			defer func() { _ = conn.Close() }()

			_, _ = buffered.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_ = buffered.Flush()

			time.Sleep(delay)

			_, _ = conn.Write(stdoutFrame(output))

			if held != nil {
				<-held
			}
		case strings.HasSuffix(r.URL.Path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ExitCode":0}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(daemon.Close)

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	host := "tcp://" + strings.TrimPrefix(daemon.URL, "http://")

	api, err := connect(client.WithHost(host), client.WithTraceProvider(provider))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = api.Close() })

	return &Client{api: api, host: host, traces: provider}, exporter
}

// stdoutFrame is output as the daemon multiplexes it: a stream byte, three zeros, and a big-endian length.
func stdoutFrame(output string) []byte {
	frame := make([]byte, 8, 8+len(output))
	frame[0] = 1
	binary.BigEndian.PutUint32(frame[4:], uint32(len(output))) //nolint:gosec // a test's few bytes

	return append(frame, output...)
}

func streamSpan(t *testing.T, exporter *tracetest.InMemoryExporter) sdktrace.ReadOnlySpan {
	t.Helper()

	for _, span := range exporter.GetSpans().Snapshots() {
		if span.Name() == "docker exec stream" {
			return span
		}
	}

	t.Fatalf("no docker exec stream span among %v", spanNames(exporter))

	return nil
}

func spanValue(span sdktrace.ReadOnlySpan, key string) attribute.Value {
	for _, kv := range span.Attributes() {
		if string(kv.Key) == key {
			return kv.Value
		}
	}

	return attribute.Value{}
}

// The start's own span ends at its headers, so the stream's time was under no span; this one covers it, under the caller's, and ends before the inspect.
func TestAnExecsOutputStreamIsASpan(t *testing.T) {
	t.Parallel()

	docker, exporter := execDaemon(t, "hello\n", 150*time.Millisecond, nil)

	ctx, caller := docker.traces.Tracer("test").Start(t.Context(), "execute_tool run_shell")

	var stdout strings.Builder

	code, err := docker.Exec(ctx, "box", ExecOptions{
		Cmd:        []string{"sh", "-c", "echo sk-script-secret"},
		Env:        []string{"TOKEN=sk-env-secret"},
		WorkingDir: "/secret/dir",
		Stdout:     &stdout,
	})

	caller.End()

	if err != nil || code != 0 {
		t.Fatalf("Exec = %d, %v; want 0, nil", code, err)
	}

	span := streamSpan(t, exporter)

	if span.Parent().SpanID() != caller.SpanContext().SpanID() {
		t.Error("the stream span is not under the caller's span")
	}

	// The daemon's 150ms starts before the client's span does, so the bound sits well under it: a span that ended at the headers lasts microseconds.
	if got := span.EndTime().Sub(span.StartTime()); got < 100*time.Millisecond {
		t.Errorf("the stream span lasted %v, want most of the 150ms the output took", got)
	}

	if got := spanValue(span, "steps.exec.output_bytes"); got.AsInt64() != int64(len("hello\n")) {
		t.Errorf("output_bytes = %v, want %d", got.String(), len("hello\n"))
	}

	if got := spanValue(span, "steps.exec.cut_off"); got.AsBool() {
		t.Error("a stream that ran to its end says it was cut off")
	}

	if span.Status().Code == codes.Error {
		t.Errorf("a complete stream has error status %q", span.Status().Description)
	}

	assertNothingFromTheCommand(t, exporter, span)
	assertInspectAfterStream(t, exporter, span)
}

// assertInspectAfterStream: the inspect has its own engine span, so one started inside the stream's is time counted twice.
func assertInspectAfterStream(t *testing.T, exporter *tracetest.InMemoryExporter, span sdktrace.ReadOnlySpan) {
	t.Helper()

	for _, recorded := range exporter.GetSpans().Snapshots() {
		if strings.HasSuffix(recorded.Name(), "/json") && recorded.StartTime().Before(span.EndTime()) {
			t.Error("the inspect started inside the stream span, so its time counts twice")
		}
	}
}

// assertNothingFromTheCommand fails on any span carrying the test command's script, environment or directory, or a stream span naming its exec or container.
func assertNothingFromTheCommand(t *testing.T, exporter *tracetest.InMemoryExporter, span sdktrace.ReadOnlySpan) {
	t.Helper()

	for _, recorded := range exporter.GetSpans().Snapshots() {
		for _, kv := range recorded.Attributes() {
			for _, secret := range []string{"sk-script-secret", "sk-env-secret", "/secret/dir"} {
				if strings.Contains(kv.Value.String(), secret) {
					t.Errorf("span %q attribute %s carries %q from the command", recorded.Name(), kv.Key, secret)
				}
			}
		}
	}

	// The engine's own spans name the exec in their URL; this one adds nothing that does.
	for _, kv := range span.Attributes() {
		if strings.Contains(kv.Value.String(), "exec-1") || strings.Contains(kv.Value.String(), "box") {
			t.Errorf("the stream span's %s names the exec or container: %q", kv.Key, kv.Value.String())
		}
	}

	if len(span.Attributes()) != 2 {
		t.Errorf("the stream span carries %d attributes, want only output_bytes and cut_off", len(span.Attributes()))
	}
}

type cancelOnFirstWrite struct {
	cancel context.CancelFunc
}

func (w cancelOnFirstWrite) Write(p []byte) (int, error) {
	w.cancel()

	return len(p), nil
}

// A caller giving up is the case someone investigates, so the span says so, and it is not an error.
func TestACutOffExecStreamSaysSo(t *testing.T) {
	t.Parallel()

	held := make(chan struct{})
	t.Cleanup(func() { close(held) })

	docker, exporter := execDaemon(t, "started\n", 0, held)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	code, err := docker.Exec(ctx, "box", ExecOptions{Cmd: []string{"true"}, Stdout: cancelOnFirstWrite{cancel}})
	if err != nil || code != SignalledExitCode {
		t.Fatalf("Exec = %d, %v; want the cut-off as a status", code, err)
	}

	span := streamSpan(t, exporter)

	if got := spanValue(span, "steps.exec.cut_off"); !got.AsBool() {
		t.Error("a cut-off stream does not say it was cut off")
	}

	if span.Status().Code == codes.Error {
		t.Errorf("a cut-off stream has error status %q", span.Status().Description)
	}
}

// A stream that broke on its own is the error, bounded, and only the socket's words.
func TestABrokenExecStreamIsAnErrorWithABoundedMessage(t *testing.T) {
	t.Parallel()

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	_, span := provider.Tracer("test").Start(t.Context(), "docker exec stream")
	endStreamSpan(span, 12, errors.New(strings.Repeat("é", streamStatusLimit)), false)
	span.End()

	recorded := streamSpan(t, exporter)

	if recorded.Status().Code != codes.Error {
		t.Fatal("a broken stream is not an error")
	}

	if got := recorded.Status().Description; len(got) > streamStatusLimit+100 || !strings.Contains(got, "truncated") {
		t.Errorf("status is %d bytes, want it cut to about %d and saying so", len(got), streamStatusLimit)
	}

	if got := spanValue(recorded, "steps.exec.output_bytes"); got.AsInt64() != 12 {
		t.Errorf("output_bytes = %v, want the 12 that arrived before the break", got.String())
	}
}
