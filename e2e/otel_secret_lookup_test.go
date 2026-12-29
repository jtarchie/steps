package e2e

import (
	"testing"

	"github.com/jtarchie/steps/internal/cli"

	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// TestOTelTracesASecretLookup: a source's command was time no span covered, about a second of every check that used one (#409). A second use answers from the run's memo and is no lookup.
func TestOTelTracesASecretLookup(t *testing.T) {
	collector := newOTLPCollector(t)

	_, path, config, vault := cliSecretsFixture(t, nil)
	writeVault(t, vault, map[string]string{cli.PipelineName(path) + "/gh_token": e2eSecretValue})

	writePipelineFile(t, path, `jobs:
- name: build
  plan:
  - task: first
    secrets: {TOKEN: ((ci:gh_token))}
    run: test -n "$TOKEN"
  - task: second
    secrets: {TOKEN: ((ci:gh_token))}
    run: test -n "$TOKEN"
`)

	err := stepsRun(t, []string{"run", "--config", config, path, "--job", "build"})
	if err != nil {
		t.Fatalf("steps run: %v", err)
	}

	spans, _ := collector.snapshot()

	first := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task first")
	if !hasChild(spans, first, tracepb.Span_SPAN_KIND_INTERNAL, "secret lookup") {
		t.Error("the lookup is not under the step that asked for it")
	}

	second := findSpan(t, spans, tracepb.Span_SPAN_KIND_INTERNAL, "task second")
	if hasChild(spans, second, tracepb.Span_SPAN_KIND_INTERNAL, "secret lookup") {
		t.Error("a remembered answer was traced as a lookup")
	}
}
