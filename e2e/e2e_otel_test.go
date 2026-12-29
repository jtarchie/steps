package e2e

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// otlpCollector is a fake OTLP/HTTP endpoint: it keeps every span it is sent and the service.name each came under, every metric export, and every log record.
type otlpCollector struct {
	mu      sync.Mutex
	spans   []*tracepb.Span
	service map[*tracepb.Span]string
	metrics []*metricpb.Metric
	logs    []*logspb.LogRecord
}

func newOTLPCollector(t *testing.T) *otlpCollector {
	t.Helper()

	collector := &otlpCollector{service: map[*tracepb.Span]string{}}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		switch r.URL.Path {
		case "/v1/traces":
			var req collectortrace.ExportTraceServiceRequest

			err = proto.Unmarshal(body, &req)
			if err == nil {
				collector.add(&req)
			}
		case "/v1/metrics":
			var req collectormetrics.ExportMetricsServiceRequest

			err = proto.Unmarshal(body, &req)
			if err == nil {
				collector.addMetrics(&req)
			}
		case "/v1/logs":
			var req collectorlogs.ExportLogsServiceRequest

			err = proto.Unmarshal(body, &req)
			if err == nil {
				collector.addLogs(&req)
			}
		default:
			err = fmt.Errorf("no such signal %s", r.URL.Path)
		}

		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")

	return collector
}

func (c *otlpCollector) add(req *collectortrace.ExportTraceServiceRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, rs := range req.GetResourceSpans() {
		service := ""

		for _, attr := range rs.GetResource().GetAttributes() {
			if attr.GetKey() == "service.name" {
				service = attr.GetValue().GetStringValue()
			}
		}

		for _, ss := range rs.GetScopeSpans() {
			for _, span := range ss.GetSpans() {
				c.spans = append(c.spans, span)
				c.service[span] = service
			}
		}
	}
}

func (c *otlpCollector) addMetrics(req *collectormetrics.ExportMetricsServiceRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, rm := range req.GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			c.metrics = append(c.metrics, sm.GetMetrics()...)
		}
	}
}

func (c *otlpCollector) addLogs(req *collectorlogs.ExportLogsServiceRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			c.logs = append(c.logs, sl.GetLogRecords()...)
		}
	}
}

func (c *otlpCollector) logRecords() []*logspb.LogRecord {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]*logspb.LogRecord(nil), c.logs...)
}

// latest is the newest export of the named metric; exports are cumulative, so it holds the totals.
func (c *otlpCollector) latest(name string) *metricpb.Metric {
	c.mu.Lock()
	defer c.mu.Unlock()

	for i := len(c.metrics) - 1; i >= 0; i-- {
		if c.metrics[i].GetName() == name {
			return c.metrics[i]
		}
	}

	return nil
}

func (c *otlpCollector) snapshot() ([]*tracepb.Span, map[*tracepb.Span]string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]*tracepb.Span(nil), c.spans...), c.service
}

// TestOTelTracesASetAcrossTheWire: with an OTLP endpoint in the environment, `steps pipeline set` and the daemon it talks to export one trace — the client's span, and the daemon's span for the route it handled, parented across the HTTP boundary.
func TestOTelTracesASetAcrossTheWire(t *testing.T) {
	collector := newOTLPCollector(t)

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	reloadPipeline(t, path, "build")

	served := startWebFor(t, path)
	served.get(t, "/healthz")
	// After the set's own command ended in this process: its shutdown must hand the daemon back its provider, or everything after is traced into a dead one and the health check above passes for nothing.
	served.get(t, "/p/"+cli.PipelineName(path))
	// Stopping is what flushes the daemon's spans; the set's were flushed when its command returned.
	served.stop(t)

	spans, service := collector.snapshot()

	for _, span := range spans {
		if strings.Contains(span.GetName(), "/healthz") {
			t.Errorf("a health check was traced (%s): a platform polls it every few seconds", span.GetName())
		}
	}
	findSpan(t, spans, tracepb.Span_SPAN_KIND_SERVER, "GET /p/:pipeline")
	server := findSpan(t, spans, tracepb.Span_SPAN_KIND_SERVER, "PUT /api/pipelines/:pipeline")
	client := findSpan(t, spans, tracepb.Span_SPAN_KIND_CLIENT, "PUT")

	if string(server.GetTraceId()) != string(client.GetTraceId()) || string(server.GetParentSpanId()) != string(client.GetSpanId()) {
		t.Errorf("the daemon's span is not the set's child: the trace context did not cross the wire")
	}

	if service[server] != "steps" || service[client] != "steps" {
		t.Errorf("service.name = %q (server), %q (client), want steps for both", service[server], service[client])
	}
}

func findSpan(t *testing.T, spans []*tracepb.Span, kind tracepb.Span_SpanKind, name string) *tracepb.Span {
	t.Helper()

	names := make([]string, 0, len(spans))

	for _, span := range spans {
		if span.GetKind() == kind && span.GetName() == name {
			return span
		}

		names = append(names, span.GetKind().String()+" "+span.GetName())
	}

	t.Fatalf("no %s span named %q among %q", kind, name, names)

	return nil
}

// TestOTelRefusesAProtocolItWouldIgnore: a grpc setting would otherwise be ignored by the HTTP exporter, and a misconfigured backend would look configured while receiving nothing.
func TestOTelRefusesAProtocolItWouldIgnore(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")

	path := pipelinePath(t, t.TempDir())
	reloadPipeline(t, path, "build")

	err := stepsRun(t, []string{"validate", path})
	if err == nil || !strings.Contains(err.Error(), "grpc") {
		t.Fatalf("validate with OTLP over grpc = %v, want a refusal naming grpc", err)
	}
}

// TestOTelTracesARunAsItsStepTree: a run is one trace — the job's span at the root, each step under the container it ran in, a skip and a tolerated failure each saying so — and a command sees TRACEPARENT naming its own step's span.
func TestOTelTracesARunAsItsStepTree(t *testing.T) {
	collector := newOTLPCollector(t)

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	seen := filepath.Join(dir, "traceparent")

	writePipelineFile(t, path, `jobs:
- name: build
  plan:
  - do:
    - task: hello
      run: echo "$TRACEPARENT" > `+seen+`
  - task: guarded
    when: "false"
    run: echo never
  - try:
      task: broken
      run: "false"
`)

	err := stepsRun(t, []string{"run", path, "--job", "build"})
	if err != nil {
		t.Fatalf("steps run: %v", err)
	}

	spans, _ := collector.snapshot()
	job := findSpan(t, spans, tracepb.Span_SPAN_KIND_SERVER, "RUN build")
	do := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "do")
	hello := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task hello")
	guarded := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task guarded")
	broken := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task broken")

	assertUnder(t, job, job, do)
	assertUnder(t, job, do, hello)
	assertUnder(t, job, job, guarded)
	assertUnder(t, job, nil, broken)

	if got := spanAttr(job, "cicd.pipeline.result"); got != "success" {
		t.Errorf("the run's result = %q, want success", got)
	}

	if got := spanAttr(guarded, "cicd.pipeline.task.run.result"); got != "skip" {
		t.Errorf("the guarded step's result = %q, want skip", got)
	}

	if got := spanAttr(broken, "cicd.pipeline.task.run.result"); got != "failure" || broken.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR {
		t.Errorf("the tolerated failure reads result=%q status=%s, want failure and an error status", got, broken.GetStatus().GetCode())
	}

	raw, err := os.ReadFile(seen) //nolint:gosec // this test's own temp file
	if err != nil {
		t.Fatal(err)
	}

	want := fmt.Sprintf("00-%x-%x-01", hello.GetTraceId(), hello.GetSpanId())
	if got := strings.TrimSpace(string(raw)); got != want {
		t.Errorf("the command saw TRACEPARENT=%q, want its own step's span %q", got, want)
	}
}

// TestOTelHangsAFlatPlansStepsUnderTheRun: a plan opening with a get is still flat in its trace (#400) — each step under the run, not under the get whose build the rest of the plan runs in, while the get's own hook stays under the get and a do:'s step under the do:. The get's span is its fetch, as Concourse times a get, so a later step's failure is not the get's; the run's record still folds the build under the get.
func TestOTelHangsAFlatPlansStepsUnderTheRun(t *testing.T) {
	collector := newOTLPCollector(t)

	path := pipelinePath(t, t.TempDir())
	writePipelineFile(t, path, `resource_types:
- name: dummy
  config:
    check: echo '[{"ref":"v1"}]'
    in: echo fetched > fetched.txt

resources:
- name: repo
  type: dummy
  source: {}

jobs:
- name: build
  plan:
  - get: repo
    ensure:
      task: tidy
      run: echo tidy
  - task: first
    run: echo first
  - do:
    - task: nested
      run: echo nested
  - task: last
    run: exit 1
`)

	err := stepsRun(t, []string{"run", path, "--job", "build"})
	if err == nil {
		t.Fatal("steps run succeeded, want the last task's failure")
	}

	spans, _ := collector.snapshot()
	run := findSpan(t, spans, tracepb.Span_SPAN_KIND_SERVER, "RUN build")
	get := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "get repo")
	first := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task first")

	if get.GetEndTimeUnixNano() > first.GetStartTimeUnixNano() {
		t.Errorf("get repo ends at %d, after task first starts at %d, want it ended by then", get.GetEndTimeUnixNano(), first.GetStartTimeUnixNano())
	}

	if get.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR || spanAttr(get, "cicd.pipeline.task.run.result") != "success" {
		t.Errorf("get repo ended %v (%s), want the fetch's success", get.GetStatus(), spanAttr(get, "cicd.pipeline.task.run.result"))
	}

	gets := 0

	for _, span := range spans {
		if span.GetName() == "get repo" {
			gets++
		}
	}

	if gets != 1 {
		t.Errorf("%d get repo spans, want 1", gets)
	}

	measured := collector.latest("steps.step.duration")
	if got := histogramCount(measured, map[string]string{"steps.step.kind": "get", "cicd.pipeline.task.run.result": "success"}); got != 1 {
		t.Errorf("steps.step.duration counted %d get successes, want 1", got)
	}

	if got := histogramCount(measured, map[string]string{"steps.step.kind": "get", "cicd.pipeline.task.run.result": "failure"}); got != 0 {
		t.Errorf("steps.step.duration counted %d get failures, want 0", got)
	}

	assertGetFoldsItsBuild(t, path)
	do := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "do")

	assertUnder(t, run, run, get)
	assertUnder(t, run, run, findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task first"))
	assertUnder(t, run, run, do)
	assertUnder(t, run, do, findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task nested"))
	assertUnder(t, run, run, findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task last"))
	assertUnder(t, run, get, findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "hook ensure · task tidy"))
}

// assertGetFoldsItsBuild: the run's record, which the web transcript folds, still has the get containing its build and ending with it, failed; its step_fetched is recorded beside that, which runview's TestAGetsFetchChangesNoTranscript folds to nothing.
func assertGetFoldsItsBuild(t *testing.T, path string) {
	t.Helper()

	finished, fetched := endsRecorded(t, path)

	get := finished["get repo"]
	if len(fetched) != 1 || fetched[0].StepID != get.StepID || fetched[0].Status != events.StatusSucceeded {
		t.Errorf("recorded step_fetched %+v, want the get's one, succeeded", fetched)
	}
	if get.Status != events.StatusFailed {
		t.Errorf("the get's recorded status = %q, want %q: its row ends with its build", get.Status, events.StatusFailed)
	}

	for _, name := range []string{"task first", "do ", "task last"} {
		if finished[name].ParentStepID != get.StepID || get.StepID == 0 {
			t.Errorf("%s is recorded under step %d, want the get's %d", name, finished[name].ParentStepID, get.StepID)
		}
	}
}

// endsRecorded is the run's step_finished rows by kind and name, and its step_fetched rows.
func endsRecorded(t *testing.T, path string) (map[string]store.RunEventRow, []store.RunEventRow) {
	t.Helper()

	finished := map[string]store.RunEventRow{}

	var fetched []store.RunEventRow

	for _, row := range stepEvents(t, path) {
		switch row.Type {
		case events.TypeStepFinished:
			finished[row.StepKind+" "+row.StepName] = row
		case events.TypeStepFetched:
			fetched = append(fetched, row)
		}
	}

	return finished, fetched
}

// assertUnder checks child is in the run's trace and, when parent is given, directly under it.
func assertUnder(t *testing.T, run, parent, child *tracepb.Span) {
	t.Helper()

	if string(child.GetTraceId()) != string(run.GetTraceId()) {
		t.Errorf("%s is not in the run's trace", child.GetName())
	}

	if parent != nil && string(child.GetParentSpanId()) != string(parent.GetSpanId()) {
		t.Errorf("%s is not under %s", child.GetName(), parent.GetName())
	}
}

func spanAttr(span *tracepb.Span, key string) string {
	for _, attr := range span.GetAttributes() {
		if attr.GetKey() == key {
			return attr.GetValue().GetStringValue()
		}
	}

	return ""
}

// TestOTelPutsADockerCallUnderItsStep: the docker client traces itself against whatever span the context carries, so the call that reads a containerized step's command must land under that step, not as a trace of its own.
func TestOTelPutsADockerCallUnderItsStep(t *testing.T) {
	requireDockerE2E(t)

	collector := newOTLPCollector(t)

	path := pipelinePath(t, t.TempDir())
	writePipelineFile(t, path, `jobs:
- name: build
  plan:
  - task: boxed
    image: alpine:3.20
    run: echo hi
`)

	err := stepsRun(t, []string{"run", path, "--job", "build"})
	if err != nil {
		t.Fatalf("steps run: %v", err)
	}

	spans, _ := collector.snapshot()
	boxed := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task boxed")

	for _, span := range spans {
		if span.GetKind() == tracepb.Span_SPAN_KIND_CLIENT && strings.HasSuffix(span.GetName(), "/logs") {
			if string(span.GetParentSpanId()) != string(boxed.GetSpanId()) {
				t.Errorf("the step's command (%s) is not under the step's span", span.GetName())
			}

			return
		}
	}

	t.Fatal("no docker logs span was exported")
}

// TestOTelPutsADockerTeardownInItsStepsTrace: a session is closed with no context to carry a span, so the removal of its container and volumes was a root span apiece, a trace of one call that named nothing it belonged to.
func TestOTelPutsADockerTeardownInItsStepsTrace(t *testing.T) {
	requireDockerE2E(t)

	collector := newOTLPCollector(t)

	path := pipelinePath(t, t.TempDir())
	writePipelineFile(t, path, `jobs:
- name: build
  plan:
  - task: boxed
    image: alpine:3.20
    run: echo hi
`)

	err := stepsRun(t, []string{"run", path, "--job", "build"})
	if err != nil {
		t.Fatalf("steps run: %v", err)
	}

	spans, _ := collector.snapshot()
	boxed := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task boxed")
	removed := false

	for _, span := range spans {
		if span.GetKind() != tracepb.Span_SPAN_KIND_CLIENT || !strings.HasPrefix(span.GetName(), "DELETE /") {
			continue
		}

		removed = removed || strings.HasPrefix(span.GetName(), "DELETE /containers/")

		if string(span.GetTraceId()) != string(boxed.GetTraceId()) || len(span.GetParentSpanId()) == 0 {
			t.Errorf("%s is a trace of its own, not part of the run that made it", span.GetName())
		}
	}

	if !removed {
		t.Fatal("no container removal span was exported")
	}
}

// TestOTelMeasuresARun: a run's duration and outcome, how many runs are active, and each step's duration by kind and result — which is where a cache's hit ratio comes from.
func TestOTelMeasuresARun(t *testing.T) {
	collector := newOTLPCollector(t)

	path := pipelinePath(t, t.TempDir())
	writePipelineFile(t, path, `jobs:
- name: build
  plan:
  - task: hello
    run: echo hi
  - task: guarded
    when: "false"
    run: echo never
`)

	err := stepsRun(t, []string{"run", path, "--job", "build"})
	if err != nil {
		t.Fatalf("steps run: %v", err)
	}

	runs := histogramCount(collector.latest("cicd.pipeline.run.duration"), map[string]string{"cicd.pipeline.name": "build", "cicd.pipeline.result": "success", "steps.pipeline": cli.PipelineName(path)})
	if runs != 1 {
		t.Errorf("cicd.pipeline.run.duration counted %d successful runs of build, want 1", runs)
	}

	if active := sumValue(collector.latest("cicd.pipeline.run.active"), map[string]string{"cicd.pipeline.name": "build"}); active != 0 {
		t.Errorf("cicd.pipeline.run.active = %d after the run ended, want 0", active)
	}

	steps := collector.latest("steps.step.duration")
	if got := histogramCount(steps, map[string]string{"steps.step.kind": "task", "cicd.pipeline.task.run.result": "success"}); got != 1 {
		t.Errorf("steps.step.duration counted %d task successes, want 1", got)
	}

	if got := histogramCount(steps, map[string]string{"cicd.pipeline.task.run.result": "skip", "steps.skip.reason": "when: guard was false"}); got != 1 {
		t.Errorf("steps.step.duration counted %d guard skips, want 1", got)
	}
}

// TestOTelGaugesTheDaemonsQueue: a build waiting behind a running one is visible as it waits, per pipeline.
func TestOTelGaugesTheDaemonsQueue(t *testing.T) {
	collector := newOTLPCollector(t)
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "100")

	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	hold := filepath.Join(dir, "hold")

	err := os.WriteFile(hold, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	path := pipelinePath(t, dir)
	writePipelineFile(t, path, `jobs:
- name: build
  plan:
  - task: hold
    run: touch `+started+`; while [ -e `+hold+` ]; do sleep 0.05; done
- name: lint
  plan:
  - task: check
    run: echo ok
`)

	served := startWebFor(t, path)
	defer served.stopIfRunning(t)
	// Deferred after the stop so it runs first: the held build ends before SIGINT instead of outliving the shutdown wait.
	defer func() { _ = os.Remove(hold) }()

	name := cli.PipelineName(path)
	served.trigger(t, name, "build")

	deadline := time.Now().Add(10 * time.Second)
	for !fileExists(started) {
		if time.Now().After(deadline) {
			t.Fatal("the first build never started")
		}

		time.Sleep(20 * time.Millisecond)
	}

	// Only once the first build holds the pipeline's one worker: a build triggered while another is still pending merges into it (idx_trigger_queue_pending_job), so pending would read 1.
	served.trigger(t, name, "build")
	served.trigger(t, name, "lint")

	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if gaugeValue(collector.latest("steps.queue.pending"), map[string]string{"steps.pipeline": name}) == 2 {
			return
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("steps.queue.pending never read 2 for %s: %v", name, collector.latest("steps.queue.pending"))
}

func pointMatches(attrs []*commonpb.KeyValue, want map[string]string) bool {
	matched := 0

	for _, attr := range attrs {
		if value, ok := want[attr.GetKey()]; ok && attr.GetValue().GetStringValue() == value {
			matched++
		}
	}

	return matched == len(want)
}

func histogramCount(metric *metricpb.Metric, want map[string]string) uint64 {
	var count uint64

	for _, point := range metric.GetHistogram().GetDataPoints() {
		if pointMatches(point.GetAttributes(), want) {
			count += point.GetCount()
		}
	}

	return count
}

// sumValue is -1 when no point matches, so a missing metric never reads as a zero.
func sumValue(metric *metricpb.Metric, want map[string]string) int64 {
	total := int64(-1)

	for _, point := range metric.GetSum().GetDataPoints() {
		if pointMatches(point.GetAttributes(), want) {
			total = max(total, 0) + point.GetAsInt()
		}
	}

	return total
}

func gaugeValue(metric *metricpb.Metric, want map[string]string) int64 {
	for _, point := range metric.GetGauge().GetDataPoints() {
		if pointMatches(point.GetAttributes(), want) {
			return point.GetAsInt()
		}
	}

	return -1
}

// TestOTelTracesAnAgentsTurnsAndTools: each model call is a GenAI chat span under the agent's invoke_agent span, itself under the step, the HTTP request it made sits under that, each tool call is an execute_tool span, and the provider's reported tokens become both span attributes and gen_ai.client.token.usage.
func TestOTelTracesAnAgentsTurnsAndTools(t *testing.T) {
	collector := newOTLPCollector(t)

	dir := t.TempDir()
	fake := newFakeLLM(t,
		callsTool("write_file", map[string]any{"path": "answer/reply.md", "content": "hi"}).spending(100),
		says("Written.").spending(50),
	)

	path := writePipeline(t, dir, fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

agents:
- name: responder
  source:
    endpoint: %s/v1/
    model: test-model
    api_key_env: STEPS_TEST_AGENT_API_KEY
  tools: [write_file]

jobs:
- name: build
  plan:
  - agent: responder
    outputs: [answer]
    messages:
      - Write hi to answer/reply.md.
`, fake.URL))

	mustRun(t, path)

	spans, _ := collector.snapshot()
	step := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "agent responder")
	invoked := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "invoke_agent responder")
	tool := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "execute_tool write_file")

	assertUnder(t, step, step, invoked)

	var chats []*tracepb.Span

	for _, span := range spans {
		if span.GetKind() == tracepb.Span_SPAN_KIND_CLIENT && span.GetName() == "chat test-model" {
			chats = append(chats, span)
		}
	}

	if len(chats) != 2 {
		t.Fatalf("want a chat span per model call (2), got %d", len(chats))
	}

	for _, chat := range chats {
		assertUnder(t, step, invoked, chat)

		if !hasChild(spans, chat, tracepb.Span_SPAN_KIND_CLIENT, "POST") {
			t.Errorf("chat span %x has no HTTP request under it", chat.GetSpanId())
		}
	}

	assertUnder(t, step, invoked, tool)

	if got := intAttr(chats[0], "gen_ai.usage.input_tokens") + intAttr(chats[1], "gen_ai.usage.input_tokens"); got != 120 {
		t.Errorf("the chat spans report %d input tokens, want 120 (80 + 40)", got)
	}

	usage := collector.latest("gen_ai.client.token.usage")
	if got := histogramSum(usage, map[string]string{"gen_ai.token.type": "input", "gen_ai.request.model": "test-model"}); got != 120 {
		t.Errorf("gen_ai.client.token.usage input = %v, want 120", got)
	}

	if got := histogramSum(usage, map[string]string{"gen_ai.token.type": "output"}); got != 30 {
		t.Errorf("gen_ai.client.token.usage output = %v, want 30", got)
	}
}

func hasChild(spans []*tracepb.Span, parent *tracepb.Span, kind tracepb.Span_SpanKind, name string) bool {
	for _, span := range spans {
		if span.GetKind() == kind && span.GetName() == name && string(span.GetParentSpanId()) == string(parent.GetSpanId()) {
			return true
		}
	}

	return false
}

func intAttr(span *tracepb.Span, key string) int64 {
	for _, attr := range span.GetAttributes() {
		if attr.GetKey() == key {
			return attr.GetValue().GetIntValue()
		}
	}

	return 0
}

func histogramSum(metric *metricpb.Metric, want map[string]string) float64 {
	var sum float64

	for _, point := range metric.GetHistogram().GetDataPoints() {
		if pointMatches(point.GetAttributes(), want) {
			sum += point.GetSum()
		}
	}

	return sum
}

// TestOTelRecordsNoTokensAProviderDidNotReport: a provider that omits usage must not read as a call that cost nothing, so its call is timed and its tokens are left unrecorded.
func TestOTelRecordsNoTokensAProviderDidNotReport(t *testing.T) {
	collector := newOTLPCollector(t)

	fake := newFakeLLM(t, says("Nothing to do."))
	path := writePipeline(t, t.TempDir(), fmt.Sprintf(`
defaults:
  preflight:
    disabled: true

agents:
- name: quiet
  source:
    endpoint: %s/v1/
    model: test-model
    api_key_env: STEPS_TEST_AGENT_API_KEY

jobs:
- name: build
  plan:
  - agent: quiet
    messages:
      - Say nothing.
`, fake.URL))

	mustRun(t, path)

	if got := histogramCount(collector.latest("gen_ai.client.operation.duration"), map[string]string{"gen_ai.request.model": "test-model"}); got != 1 {
		t.Fatalf("gen_ai.client.operation.duration counted %d calls, want 1", got)
	}

	if usage := collector.latest("gen_ai.client.token.usage"); usage != nil {
		t.Errorf("a call that reported no usage recorded tokens: %v", usage)
	}
}

// TestOTelPutsAnMCPCallUnderItsTool: a remote MCP tool's HTTP request sits under the execute_tool span that made it, so a slow tool call shows which server it waited on.
func TestOTelPutsAnMCPCallUnderItsTool(t *testing.T) {
	collector := newOTLPCollector(t)

	srv := startDocMCPServer(t, docMCPTool{name: "echo", reply: func(map[string]any) string { return "echoed" }})
	fake := newFakeLLM(t,
		callsTool("hb__echo", map[string]any{}),
		says("done"),
	)

	path := writePipeline(t, t.TempDir(), `
defaults:
  preflight:
    disabled: true

mcp_servers:
- name: hb
  endpoint: `+srv.URL+`

agents:
- name: oncall
  source: { model: openai/test-model, endpoint: `+fake.URL+`/v1/, api_key_env: STEPS_TEST_AGENT_API_KEY }
  tools:
  - mcp: hb

jobs:
- name: triage
  plan:
  - agent: oncall
    messages:
      - Echo.
`)
	mustRun(t, "run", path)

	spans, _ := collector.snapshot()
	tool := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "execute_tool hb__echo")

	if !hasChild(spans, tool, tracepb.Span_SPAN_KIND_CLIENT, "POST") {
		t.Error("the MCP tool call made no HTTP request under its execute_tool span")
	}
}

// TestOTelTracesARunThatFailsBeforeItsFirstStep: a run refused by preflight never publishes an event, and is still a trace — an errored RUN span with the probe that failed it underneath, counted in the run metrics.
func TestOTelTracesARunThatFailsBeforeItsFirstStep(t *testing.T) {
	collector := newOTLPCollector(t)

	fake := newRepeatingFakeLLM(t, failsWith(http.StatusUnauthorized))
	path := writePipeline(t, t.TempDir(), fmt.Sprintf(`
agents:
- name: locked
  source:
    endpoint: %s/v1/
    model: test-model
    api_key_env: STEPS_TEST_AGENT_API_KEY

jobs:
- name: build
  plan:
  - agent: locked
    messages:
      - Hello.
`, fake.URL))

	err := stepsRun(t, []string{"run", path, "--job", "build"})
	if err == nil || !strings.Contains(err.Error(), "preflight") {
		t.Fatalf("steps run = %v, want the preflight refusal", err)
	}

	spans, _ := collector.snapshot()
	run := findSpan(t, spans, tracepb.Span_SPAN_KIND_SERVER, "RUN build")

	if run.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR || spanAttr(run, "cicd.pipeline.result") == "success" {
		t.Errorf("the refused run reads status=%s result=%q, want an error", run.GetStatus().GetCode(), spanAttr(run, "cicd.pipeline.result"))
	}

	if !hasChild(spans, run, tracepb.Span_SPAN_KIND_CLIENT, "chat test-model") {
		t.Error("the preflight probe is not under the run it refused")
	}

	assertGenAIIdentity(t, findSpan(t, spans, tracepb.Span_SPAN_KIND_CLIENT, "chat test-model"), "locked", spanAttr(run, "cicd.pipeline.run.id"))

	if got := histogramCount(collector.latest("cicd.pipeline.run.duration"), map[string]string{"cicd.pipeline.name": "build", "cicd.pipeline.result": spanAttr(run, "cicd.pipeline.result")}); got != 1 {
		t.Errorf("the refused run was counted %d times in cicd.pipeline.run.duration, want 1", got)
	}
}

// TestOTelPutsAStepsNotesOnItsSpan: what a step says while it runs (here, a retry) is a span event on that step, so a slow step's trace shows that it was retried.
func TestOTelPutsAStepsNotesOnItsSpan(t *testing.T) {
	collector := newOTLPCollector(t)

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	marker := filepath.Join(dir, "tried")

	writePipelineFile(t, path, `jobs:
- name: build
  plan:
  - task: flaky
    attempts: 2
    run: test -f `+marker+` || { touch `+marker+`; exit 1; }
`)

	err := stepsRun(t, []string{"run", path, "--job", "build"})
	if err != nil {
		t.Fatalf("steps run: %v", err)
	}

	spans, _ := collector.snapshot()
	flaky := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task flaky")

	for _, event := range flaky.GetEvents() {
		if event.GetName() != "steps.note" {
			continue
		}

		for _, kv := range event.GetAttributes() {
			if kv.GetKey() == "steps.note.text" && strings.Contains(kv.GetValue().GetStringValue(), "attempt") {
				return
			}
		}
	}

	t.Errorf("the retried step's span carries no note of the retry: %v", flaky.GetEvents())
}

// TestOTelSendsARunsLogLinesUnderItsTrace: with an OTLP endpoint in the environment, what a run logs reaches the collector as log records, each naming the span it was logged under and carrying its attributes as attributes rather than as text.
func TestOTelSendsARunsLogLinesUnderItsTrace(t *testing.T) {
	collector := newOTLPCollector(t)

	dir := t.TempDir()
	path := pipelinePath(t, dir)

	writePipelineFile(t, path, `jobs:
- name: build
  plan:
  - task: hello
    run: echo hi
`)

	err := stepsRun(t, []string{"--log-level", "debug", "run", path, "--job", "build"})
	if err != nil {
		t.Fatalf("steps run: %v", err)
	}

	spans, _ := collector.snapshot()
	job := findSpan(t, spans, tracepb.Span_SPAN_KIND_SERVER, "RUN build")

	var started *logspb.LogRecord

	for _, record := range collector.logRecords() {
		if record.GetBody().GetStringValue() == "job.run" {
			started = record
		}

		// Debug prints rendered commands and their output, which is where a credential in a resource's source would be.
		if record.GetSeverityNumber() < logspb.SeverityNumber_SEVERITY_NUMBER_INFO {
			t.Errorf("a %s record was exported at --log-level debug: %q", record.GetSeverityText(), record.GetBody().GetStringValue())
		}
	}

	if started == nil {
		t.Fatalf("the collector was sent no job.run record among %d", len(collector.logRecords()))
	}

	if string(started.GetTraceId()) != string(job.GetTraceId()) || string(started.GetSpanId()) != string(job.GetSpanId()) {
		t.Errorf("job.run was logged under trace %x span %x, want the job's %x %x", started.GetTraceId(), started.GetSpanId(), job.GetTraceId(), job.GetSpanId())
	}

	attrs := map[string]string{}
	for _, attr := range started.GetAttributes() {
		attrs[attr.GetKey()] = attr.GetValue().GetStringValue()
	}

	if attrs["job"] != "build" {
		t.Errorf("job.run carries job=%q among %v, want build", attrs["job"], attrs)
	}
}

func hasSpanAttr(span *tracepb.Span, key string) bool {
	for _, attr := range span.GetAttributes() {
		if attr.GetKey() == key {
			return true
		}
	}

	return false
}

// onlySpanWith is the one span carrying key.
func onlySpanWith(t *testing.T, collector *otlpCollector, key string) *tracepb.Span {
	t.Helper()

	spans, _ := collector.snapshot()

	var found []*tracepb.Span

	for _, span := range spans {
		if hasSpanAttr(span, key) {
			found = append(found, span)
		}
	}

	if len(found) != 1 {
		t.Fatalf("%d spans carry %s, want one", len(found), key)
	}

	return found[0]
}

// TestOTelMeasuresAnAcrossWidth: how full a matrix kept its slots decided what to change in a long run, and had to be rebuilt from each cell's times; its span carries the cells, the limit, and the cell time average use follows from.
func TestOTelMeasuresAnAcrossWidth(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		failing     bool
		limit       int64
	}{
		{name: "concurrent", extra: "\n    max_in_flight: 2", limit: 2},
		{name: "serial", limit: 1},
		{name: "per variable", extra: "\n      max_in_flight: 2", limit: 2},
		{name: "fail_fast", extra: "\n    max_in_flight: 2\n    fail_fast: true", failing: true, limit: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collector := newOTLPCollector(t)

			run := `sleep 0.2`
			if tc.failing {
				run = `sleep 0.2; [ "{{ .vars.n }}" != 2 ]`
			}

			path := pipelinePath(t, t.TempDir())
			writePipelineFile(t, path, `jobs:
- name: build
  plan:
  - task: cell
    across:
    - var: n
      values: [1, 2, 3, 4]`+tc.extra+`
    run: '`+run+`'
`)

			err := stepsRun(t, []string{"run", path, "--job", "build"})
			if (err != nil) != tc.failing {
				t.Fatalf("steps run: %v, want failing=%v", err, tc.failing)
			}

			matrix := onlySpanWith(t, collector, "steps.across.cells")

			if got := intAttr(matrix, "steps.across.cells"); got != 4 {
				t.Errorf("steps.across.cells = %d, want 4", got)
			}

			if got := intAttr(matrix, "steps.across.max_in_flight"); got != tc.limit {
				t.Errorf("steps.across.max_in_flight = %d, want %d", got, tc.limit)
			}

			cellTime := doubleAttr(matrix, "steps.across.cell_time_s")
			span := float64(matrix.GetEndTimeUnixNano()-matrix.GetStartTimeUnixNano()) / 1e9

			if tc.failing {
				if cellTime < 0.2 {
					t.Errorf("steps.across.cell_time_s = %v, want at least the one cell that ran", cellTime)
				}

				return
			}

			if cellTime < 0.8 || cellTime > 2.5*span {
				t.Errorf("steps.across.cell_time_s = %v over a %vs span, want at least the 0.8s the cells slept and at most %v slots' worth", cellTime, span, 2.5)
			}
		})
	}
}

// TestOTelTracesAnExecsOutputStream: a tool call's docker calls covered a fraction of its time, and the rest, reading the command's output, was under no span; a remote worker's per-call overhead lives there.
func TestOTelTracesAnExecsOutputStream(t *testing.T) {
	requireDockerE2E(t)

	collector := newOTLPCollector(t)

	const (
		secret = "sk-stream-secret-4b1d"
		script = "sleep 0.3; echo stream-marker-done"
	)

	t.Setenv("STEPS_TEST_PASSED_THROUGH", secret)

	fake := newFakeLLM(t,
		callsTool("run_shell", map[string]any{"command": script}),
		says("done"),
	)

	mustRun(t, dockerAgentPipeline(t, t.TempDir(), fake.URL))

	spans, _ := collector.snapshot()
	tool := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "execute_tool run_shell")

	stream, start := execSpansUnder(spans, tool)
	if stream == nil || start == nil {
		t.Fatalf("under the tool call: stream span %v, start span %v; want both", stream != nil, start != nil)
	}

	if lasted := time.Unix(0, int64(stream.GetEndTimeUnixNano())).Sub(time.Unix(0, int64(stream.GetStartTimeUnixNano()))); lasted < 300*time.Millisecond { //nolint:gosec // unix nanoseconds fit an int64 until 2262
		t.Errorf("the stream span lasted %v, want at least the 300ms the command took", lasted)
	}

	if stream.GetStartTimeUnixNano() < start.GetStartTimeUnixNano() {
		t.Error("the stream span starts before the exec was started")
	}

	if got := intAttr(stream, "steps.exec.output_bytes"); got <= 0 {
		t.Errorf("steps.exec.output_bytes = %d, want the bytes the command printed", got)
	}

	assertCommandNotExported(t, spans, stream, secret, "stream-marker")
}

// execSpansUnder is the exec stream and start spans directly under parent, either nil when missing.
func execSpansUnder(spans []*tracepb.Span, parent *tracepb.Span) (stream, start *tracepb.Span) {
	for _, span := range spans {
		if string(span.GetParentSpanId()) != string(parent.GetSpanId()) {
			continue
		}

		switch span.GetName() {
		case "docker exec stream":
			stream = span
		case "POST /exec/{id}/start":
			start = span
		}
	}

	return stream, start
}

// assertCommandNotExported fails on any span carrying secret, or an engine span (or stream) carrying script; the tool span may carry its arguments when content capture is on.
func assertCommandNotExported(t *testing.T, spans []*tracepb.Span, stream *tracepb.Span, secret, script string) {
	t.Helper()

	for _, span := range spans {
		texts := []string{span.GetStatus().GetMessage()}
		for _, attr := range span.GetAttributes() {
			texts = append(texts, attr.GetValue().GetStringValue())
		}

		for _, event := range span.GetEvents() {
			for _, attr := range event.GetAttributes() {
				texts = append(texts, attr.GetValue().GetStringValue())
			}
		}

		engine := span.GetKind() != tracepb.Span_SPAN_KIND_INTERNAL || span == stream

		for _, text := range texts {
			if strings.Contains(text, secret) {
				t.Errorf("span %q carries the command's environment", span.GetName())
			}

			if engine && strings.Contains(text, script) {
				t.Errorf("span %q carries the command's script", span.GetName())
			}
		}
	}
}
