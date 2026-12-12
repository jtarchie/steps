package e2e

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/jtarchie/steps/internal/cli"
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
