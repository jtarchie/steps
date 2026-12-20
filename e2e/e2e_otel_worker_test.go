package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/testsshd"
)

// TestOTelNamesTheWorkerAndWhyACheckFailed: a poll's check placed on a worker that does not answer is a CHECK span naming the worker by its address and classed worker_unreachable, not an invalid worker; steps.check.duration times it under the same class; and nothing exported carries the mapping's credentials.
func TestOTelNamesTheWorkerAndWhyACheckFailed(t *testing.T) {
	collector := newOTLPCollector(t)
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "100")

	server := testsshd.New(t)
	dead := deadTCPAddress(t)
	worker := strings.Replace(server.URLWithHostKeyPin(t), server.Addr(), dead, 1)

	dir := t.TempDir()
	path := writePipeline(t, dir, probeType+`
resources:
- name: repo
  type: probe
  tags: [vpc]
  source: {}

jobs:
- name: build
  plan:
  - get: repo
    trigger: true
`)

	served := startWebFor(t, path, "--interval", "50ms", "--worker", "vpc="+worker)
	defer served.stopIfRunning(t)

	check := waitForSpan(t, collector, "CHECK repo")
	served.stop(t)

	if got := spanAttr(check, "steps.worker"); !strings.HasPrefix(got, "vpc (ssh://"+dead) {
		t.Errorf("steps.worker = %q, want the tag and the address it dials", got)
	}

	if got := spanAttr(check, "error.type"); got != "worker_unreachable" {
		t.Errorf("error.type = %q, want worker_unreachable", got)
	}

	status := check.GetStatus().GetMessage()
	if strings.Contains(status, "invalid worker") || !strings.Contains(status, "unreachable worker") {
		t.Errorf("status = %q, want it to say the worker could not be reached, not that it is invalid", status)
	}

	failed := map[string]string{"steps.pipeline": cli.PipelineName(path), "steps.resource.type": "probe", "error.type": "worker_unreachable"}
	if got := histogramCount(collector.latest("steps.check.duration"), failed); got == 0 {
		t.Errorf("steps.check.duration counted no unreachable checks of a probe: %v", collector.latest("steps.check.duration"))
	}

	assertNoCredentialsExported(t, collector)
}

// TestOTelTracesACheckReachingItsDockerWorker: a poll's check on a docker+ssh worker spends its first moments dialling ssh and pinging the daemon through the forward, and neither has an engine span of its own (the ping is filtered), so each is a span under the CHECK. The daemon socket names nothing here, so no docker is needed: the ping fails, and its span says so.
func TestOTelTracesACheckReachingItsDockerWorker(t *testing.T) {
	collector := newOTLPCollector(t)
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "100")

	server := testsshd.New(t)
	query := url.Values{
		"identity":    {server.Identity},
		"known_hosts": {server.KnownHosts},
		"ssh_config":  {"none"},
		"sock":        {filepath.Join(t.TempDir(), "no-docker.sock")},
	}

	dir := t.TempDir()
	path := writePipeline(t, dir, `
resource_types:
- name: probe
  image: alpine:3
  config:
    check: echo '[]'

resources:
- name: repo
  type: probe
  tags: [box]
  source: {}

jobs:
- name: build
  plan:
  - get: repo
    trigger: true
`)

	served := startWebSetDirectly(t, path, "--interval", "50ms", "--worker", "box=docker+ssh://"+server.Addr()+"?"+query.Encode())
	defer served.stopIfRunning(t)

	// Every 50ms poll is a CHECK of its own and a batch can export a CHECK's children before the CHECK, so wait for one CHECK whose two phases have both arrived.
	var dial, ping *tracepb.Span

	deadline := time.Now().Add(20 * time.Second)
	for dial == nil || ping == nil {
		if time.Now().After(deadline) {
			t.Fatal("no CHECK repo span was exported with both ssh connect and docker ping under it")
		}

		time.Sleep(50 * time.Millisecond)

		dial, ping = checkPhases(collector)
	}

	served.stop(t)

	if dial.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR {
		t.Errorf("ssh connect failed: %q", dial.GetStatus().GetMessage())
	}

	if ping.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR {
		t.Errorf("docker ping at a socket nothing listens on is status %v, want an error", ping.GetStatus())
	}
}

// TestOTelDialsADockerWorkerOncePerConnection: every poll's check on a docker+ssh worker rides the one ssh connection the daemon keeps to it, so only the first CHECK has an ssh connect under it (#409); a connection that dies is dialled again once, by the next check that needs it.
func TestOTelDialsADockerWorkerOncePerConnection(t *testing.T) {
	collector := newOTLPCollector(t)
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "100")

	server := testsshd.New(t)
	query := url.Values{
		"identity":    {server.Identity},
		"known_hosts": {server.KnownHosts},
		"ssh_config":  {"none"},
		"sock":        {pingOnlyDaemon(t)},
	}

	path := writePipeline(t, t.TempDir(), `
resource_types:
- name: probe
  image: alpine:3
  config:
    check: echo '[]'

resources:
- name: repo
  type: probe
  tags: [box]
  source: {}

jobs:
- name: build
  plan:
  - get: repo
    trigger: true
`)

	served := startWebSetDirectly(t, path, "--interval", "50ms", "--worker", "box=docker+ssh://"+server.Addr()+"?"+query.Encode())
	defer served.stopIfRunning(t)

	waitForPings(t, collector, 3)

	if got := server.Handshakes.Load(); got != 1 {
		t.Fatalf("three checks made %d ssh handshakes, want the one connection they share", got)
	}

	server.DropAll()
	waitForPings(t, collector, countSpans(collector, "docker ping")+3)

	if got := server.Handshakes.Load(); got != 2 {
		t.Errorf("after the connection dropped, checks made %d handshakes in all, want exactly one more", got)
	}

	served.stop(t)

	if got := countSpans(collector, "ssh connect"); got != 2 {
		t.Errorf("%d ssh connect spans, want one per real dial: the first and the redial", got)
	}
}

// startWebSetDirectly sets path's pipeline with a bare PUT, not an in-process steps pipeline set: that command installs its own process-wide tracer until it returns, so the daemon's first checks, which start before it does, would be traced into a provider that shuts down mid-check. Only the first check dials a shared connection, so it is the one such a test cannot lose.
func startWebSetDirectly(t *testing.T, path string, args ...string) *webProcess {
	t.Helper()

	served := startWebFor(t, path, append(args, "--skip-set")...)

	source, err := os.ReadFile(path) //nolint:gosec // a pipeline this test wrote
	if err != nil {
		t.Fatal(err)
	}

	body, err := json.Marshal(map[string]string{"source": string(source)})
	if err != nil {
		t.Fatal(err)
	}

	status, reply := served.put(t, "/api/pipelines/"+cli.PipelineName(path), body)
	if status/100 != 2 {
		t.Fatalf("PUT the pipeline = %d: %s", status, reply)
	}

	return served
}

// pingOnlyDaemon is a unix socket answering the engine API's ping and nothing else, so a check reaches its daemon and then fails, never as an unanswered worker that would stall.
func pingOnlyDaemon(t *testing.T) string {
	t.Helper()

	// Short, under macOS's 104-byte limit on a socket path.
	dir, err := os.MkdirTemp("", "pd")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	socket := filepath.Join(dir, "d.sock")

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/_ping") {
			http.NotFound(w, r)

			return
		}

		_, _ = w.Write([]byte("OK"))
	})}

	go func() { _ = server.Serve(listener) }()

	t.Cleanup(func() { _ = server.Close() })

	return socket
}

// waitForPings waits for want docker ping spans that succeeded.
func waitForPings(t *testing.T, collector *otlpCollector, want int) {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)
	for countSpans(collector, "docker ping") < want {
		if time.Now().After(deadline) {
			t.Fatalf("%d docker ping spans that succeeded, want %d", countSpans(collector, "docker ping"), want)
		}

		time.Sleep(50 * time.Millisecond)
	}
}

// countSpans counts the exported spans named name that did not fail.
func countSpans(collector *otlpCollector, name string) int {
	spans, _ := collector.snapshot()

	n := 0

	for _, span := range spans {
		if span.GetName() == name && span.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR {
			n++
		}
	}

	return n
}

// TestOTelClassesAPlacedStepsWorkerFailureAndUncountsIt: a step whose worker does not answer is an error-typed span on that worker, and steps.step.active, which counted it from its start, reads zero once the run is over.
func TestOTelClassesAPlacedStepsWorkerFailureAndUncountsIt(t *testing.T) {
	collector := newOTLPCollector(t)

	server := testsshd.New(t)
	dead := deadTCPAddress(t)
	worker := strings.Replace(server.URLWithHostKeyPin(t), server.Addr(), dead, 1)

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - task: remote
    tags: [box]
    run: "true"
`)

	err := stepsRun(t, []string{"run", path, "--job", "build", "--worker", "box=" + worker})
	if err == nil {
		t.Fatal("a step on a worker nothing answers for succeeded")
	}

	spans, _ := collector.snapshot()
	remote := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task remote")

	if got := spanAttr(remote, "error.type"); got != "worker_unreachable" {
		t.Errorf("error.type = %q, want worker_unreachable", got)
	}

	if got := spanAttr(remote, "steps.worker"); !strings.HasPrefix(got, "box (ssh://"+dead) {
		t.Errorf("steps.worker = %q, want the tag and the address it dials", got)
	}

	where := map[string]string{"cicd.pipeline.name": "build", "cicd.pipeline.task.name": "remote", "steps.worker": spanAttr(remote, "steps.worker")}
	if got := sumValue(collector.latest("steps.step.active"), where); got != 0 {
		t.Errorf("steps.step.active for the remote step = %d after the run, want 0 (and -1 means it was never counted)", got)
	}

	assertNoCredentialsExported(t, collector)
}

// assertNoCredentialsExported fails on any span attribute, event attribute, status or metric attribute carrying a worker URL's query: ?identity= and ?hostkey= say how to authenticate.
func assertNoCredentialsExported(t *testing.T, collector *otlpCollector) {
	t.Helper()

	leaks := func(where, text string) {
		if strings.Contains(text, "identity=") || strings.Contains(text, "hostkey=") {
			t.Errorf("%s carries a worker's credentials: %q", where, text)
		}
	}

	spans, _ := collector.snapshot()
	for _, span := range spans {
		leaks(span.GetName()+" status", span.GetStatus().GetMessage())

		for _, attr := range span.GetAttributes() {
			leaks(span.GetName()+" "+attr.GetKey(), attr.GetValue().GetStringValue())
		}

		for _, event := range span.GetEvents() {
			for _, attr := range event.GetAttributes() {
				leaks(span.GetName()+" event "+attr.GetKey(), attr.GetValue().GetStringValue())
			}
		}
	}

	for where, value := range metricAttributes(collector) {
		leaks(where, value)
	}
}

// metricAttributes is every histogram and sum point attribute exported, keyed by metric, point and attribute name.
func metricAttributes(collector *otlpCollector) map[string]string {
	collector.mu.Lock()
	defer collector.mu.Unlock()

	all := map[string]string{}

	for _, metric := range collector.metrics {
		points := make([][]*commonpb.KeyValue, 0, len(metric.GetHistogram().GetDataPoints())+len(metric.GetSum().GetDataPoints()))
		for _, point := range metric.GetHistogram().GetDataPoints() {
			points = append(points, point.GetAttributes())
		}

		for _, point := range metric.GetSum().GetDataPoints() {
			points = append(points, point.GetAttributes())
		}

		for i, attrs := range points {
			for _, attr := range attrs {
				all[fmt.Sprintf("%s[%d] %s", metric.GetName(), i, attr.GetKey())] = attr.GetValue().GetStringValue()
			}
		}
	}

	return all
}

func waitForSpan(t *testing.T, collector *otlpCollector, name string) *tracepb.Span {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		spans, _ := collector.snapshot()
		for _, span := range spans {
			if span.GetName() == name {
				return span
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("no %s span was exported", name)

	return nil
}

// deadTCPAddress is a loopback port that was just listening and no longer is.
func deadTCPAddress(t *testing.T) string {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	address := listener.Addr().String()
	_ = listener.Close()

	return address
}

// checkPhases is the ssh connect and docker ping spans of the first exported CHECK repo span that has both as direct children.
func checkPhases(collector *otlpCollector) (dial, ping *tracepb.Span) {
	spans, _ := collector.snapshot()
	for _, check := range spans {
		if check.GetName() != "CHECK repo" {
			continue
		}

		dial, ping = nil, nil
		for _, span := range spans {
			if !bytes.Equal(span.GetParentSpanId(), check.GetSpanId()) || !bytes.Equal(span.GetTraceId(), check.GetTraceId()) {
				continue
			}

			switch span.GetName() {
			case "ssh connect":
				dial = span
			case "docker ping":
				ping = span
			}
		}

		if dial != nil && ping != nil {
			return dial, ping
		}
	}

	return nil, nil
}

// assertBytesOnSpan holds a placed step's span to the bytes its placement row records, which is what steps runs where shows.
func assertBytesOnSpan(t *testing.T, span *tracepb.Span, placed store.Placement) {
	t.Helper()

	if got := intAttr(span, "steps.worker.bytes_sent"); got != placed.BytesSent || got == 0 {
		t.Errorf("%s steps.worker.bytes_sent = %d, want the recorded %d (and not 0)", span.GetName(), got, placed.BytesSent)
	}

	if got := intAttr(span, "steps.worker.bytes_received"); !hasSpanAttr(span, "steps.worker.bytes_received") || got != placed.BytesReceived {
		t.Errorf("%s steps.worker.bytes_received = %d, want the recorded %d", span.GetName(), got, placed.BytesReceived)
	}

	// An ssh:// worker weighs no volumes, and nothing weighed is not zero.
	if placed.VolumeBytes == nil && hasSpanAttr(span, "steps.worker.volume_bytes") {
		t.Errorf("%s carries steps.worker.volume_bytes = %d for volumes nothing weighed", span.GetName(), intAttr(span, "steps.worker.volume_bytes"))
	}
}

// TestOTelPutsAPlacedStepsBytesOnItsSpan: a slow placed step could not be told from one waiting on a transfer, because the bytes it moved were only in the state database.
func TestOTelPutsAPlacedStepsBytesOnItsSpan(t *testing.T) {
	collector := newOTLPCollector(t)

	worker := testsshd.New(t).URLWithHostKeyPin(t)

	path := writePipeline(t, t.TempDir(), `
jobs:
- name: build
  plan:
  - task: here
    outputs: [seed]
    run: head -c 4096 /dev/urandom > seed/blob
  - task: remote
    tags: [box]
    inputs: [seed]
    outputs: [back]
    run: cp seed/blob back/blob
`)

	err := stepsRun(t, []string{"run", path, "--job", "build", "--worker", "box=" + worker})
	if err != nil {
		t.Fatalf("steps run: %v", err)
	}

	spans, _ := collector.snapshot()
	assertBytesOnSpan(t, findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task remote"), placementNamed(t, runPlacements(t, path), "remote"))

	if here := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task here"); hasSpanAttr(here, "steps.worker.bytes_sent") {
		t.Error("a step that ran here carries worker bytes")
	}

	assertNoCredentialsExported(t, collector)
}

// TestOTelPutsATriggeredGetsBytesOnTheGet: a plan opening with a get fetches it inside the build it triggers, whose context names the build's steps, so the fetch's bytes must be steered onto the get's span and never the run's.
func TestOTelPutsATriggeredGetsBytesOnTheGet(t *testing.T) {
	collector := newOTLPCollector(t)

	worker := testsshd.New(t).URLWithHostKeyPin(t)
	path := resourceWorkerPipeline(t, t.TempDir())

	err := stepsRun(t, []string{"run", path, "--job", "build", "--worker", "vpc=" + worker})
	if err != nil {
		t.Fatalf("steps run: %v", err)
	}

	spans, _ := collector.snapshot()
	placements := runPlacements(t, path)

	assertBytesOnSpan(t, findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "get src"), placementNamed(t, placements, "src"))
	assertBytesOnSpan(t, findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "put repo"), placementNamed(t, placements, "repo"))

	for _, span := range spans {
		if span.GetName() != "get src" && span.GetName() != "put repo" && hasSpanAttr(span, "steps.worker.bytes_sent") {
			t.Errorf("%s carries worker bytes that were the get's or the put's", span.GetName())
		}
	}

	assertNoCredentialsExported(t, collector)
}
