package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/testsshd"
)

// failingCheckPipeline's check says why it failed on stderr and exits 3. The arithmetic is there so the script and what it printed differ: "$((40+2))" on the page would be the script, "42" is the reason.
const failingCheckPipeline = `
resource_types:
- name: flaky
  config:
    check: |
      echo "fatal: unable to reach upstream $((40+2))" >&2
      exit 3
resources:
- name: feed
  type: flaky
  source: {}%s
jobs:
- name: build
  plan:
  - get: feed
    trigger: true
`

// TestEndToEndAFailingCheckSaysWhyOnItsPage: a failing check's page leads with the exit status and shows what the command wrote to stderr, never the script the reader did not write — here and on a worker.
func TestEndToEndAFailingCheckSaysWhyOnItsPage(t *testing.T) {
	t.Parallel()

	cases := map[string]func(t *testing.T) (tags string, args []string){
		"here": func(*testing.T) (string, []string) { return "", nil },
		"on a worker": func(t *testing.T) (string, []string) {
			return "\n  tags: [vpc]", []string{"--worker", "vpc=" + testsshd.New(t).URL}
		},
	}

	for name, placement := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tags, args := placement(t)
			path := writePipeline(t, t.TempDir(), fmt.Sprintf(failingCheckPipeline, tags))

			served := startWebFor(t, path, append([]string{"--interval", "50ms"}, args...)...)
			defer served.stop(t)

			page := "/p/" + cli.PipelineName(path) + "/resources/feed"
			headline := "<pre>trigger resource &#34;feed&#34;: check &#34;flaky&#34; exited with status 3\nfatal: unable to reach upstream 42</pre>"

			body := ""
			for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
				_, body = served.get(t, page)
				if strings.Contains(body, `<div class="checkfail">`) {
					break
				}
			}

			if !strings.Contains(body, headline) {
				t.Fatalf("GET %s does not lead with the status and stderr %q:\n%s", page, headline, body)
			}

			if strings.Contains(body, "$((40+2))") {
				t.Errorf("GET %s shows the check's script:\n%s", page, body)
			}
		})
	}
}
