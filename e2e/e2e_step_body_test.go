package e2e

import (
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
)

// A passed agent's transcript is not on its run's page; opening the row fetches it (#433). A 215-agent audit's page was 24 MB of rows nobody had opened.
func TestAPassedAgentsTranscriptLoadsWhenOpened(t *testing.T) {
	t.Parallel()

	fake := newFakeLLM(t,
		callsTool("probe", map[string]any{}),
		says("REVIEW-ANSWER: the change is fine."),
	)

	path := writePipeline(t, t.TempDir(), `
defaults:
  preflight:
    disabled: true

agents:
- name: reviewer
  source: {endpoint: `+fake.URL+`/v1/, model: test-model, api_key_env: STEPS_TEST_AGENT_API_KEY}
  tools:
  - name: probe
    description: Probe the change.
    run: echo probed

jobs:
- name: review
  plan:
  - agent: reviewer
    messages: [review the change]
`)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)
	served.trigger(t, name, "review")

	runID := newestRun(t, served.state, name, "review").ID
	waitForRunStatus(t, served.state, name, runID, "succeeded")

	code, page := served.get(t, "/p/"+name+"/runs/"+runID)
	if code != http.StatusOK {
		t.Fatalf("the run page = %d", code)
	}

	if !strings.Contains(page, `<span class="name">reviewer</span>`) {
		t.Fatalf("the run page does not draw the agent's row:\n%s", page)
	}

	if strings.Contains(page, "REVIEW-ANSWER") || strings.Contains(page, "<code>probe</code>") {
		t.Errorf("the run page draws a closed, passed agent's transcript:\n%s", page)
	}

	src := regexp.MustCompile(`<div class="steplazy" hx-get="([^"]+)"`).FindStringSubmatch(page)
	if src == nil {
		t.Fatalf("the agent's row has no placeholder to load its transcript from:\n%s", page)
	}

	code, body := served.get(t, html.UnescapeString(src[1]))
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d:\n%s", src[1], code, body)
	}

	for _, want := range []string{"<code>probe</code>", "REVIEW-ANSWER: the change is fine."} {
		if !strings.Contains(body, want) {
			t.Errorf("opening the row does not show %s:\n%s", want, body)
		}
	}

	if strings.Contains(body, "<html") {
		t.Errorf("the transcript is a page, not a fragment for the row:\n%s", body)
	}
}
