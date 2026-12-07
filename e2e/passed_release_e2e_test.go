package e2e

import (
	"testing"
)

const gatedChainPipeline = `
defaults:
  preflight:
    disabled: true
resource_types:
- name: feed
  config:
    check: cat FEED
    in: echo {{ .version.n | shellquote }} > n.txt
resources:
- name: items
  type: feed
  source: {}
jobs:
- name: unit
  plan:
  - get: items
    trigger: true
- name: integration
  plan:
  - get: items
    trigger: true
    passed: [unit]
- name: deploy
  plan:
  - get: items
    trigger: true
    passed: [integration]
  - task: work
    inputs: [items]
    run: echo "deploy-$(cat items/n.txt)" >> PROCESSED
`

// TestWebReleasesAGatedJobWhenItsUpstreamGoesGreen: the release used to wait for the next poll, so each passed: hop cost a whole --interval (a hundred-job chain took 199s at 2s). The interval here is an hour: only the first poll ever runs, and deploy is two hops from it.
func TestWebReleasesAGatedJobWhenItsUpstreamGoesGreen(t *testing.T) {
	t.Parallel()

	fixture := newWatchFixture(t, gatedChainPipeline)
	fixture.write(t, fixture.feed, `[{"n":"1"}]`)

	fixture.served = startWeb(t, "--db", fixture.db, "--interval", "1h")
	t.Cleanup(func() { fixture.served.stopIfRunning(t) })
	fixture.served.set(t, fixture.name, fixture.pipeline)

	waitForNthRun(t, fixture.db, fixture.name, "deploy", 1)
	waitForLines(t, fixture.processed, 1)

	fixture.assertDid(t, "deploy-1")
}
