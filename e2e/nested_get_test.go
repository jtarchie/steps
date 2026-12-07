package e2e

// A get inside in_parallel: is an input of the build like any other: Concourse's JobConfig.Inputs walks every step of the plan, so the scheduler picks its version, records it, and a trigger: or passed: on it means what it means at the top of the plan (steps#339).

import (
	"path/filepath"
	"strings"
	"testing"
)

// nestedFixedResources is a second resource type beside the cursor feed, with one version that never moves.
const nestedFixedResources = `
defaults:
  preflight:
    disabled: true
resource_types:
- name: feed
  config:
    check: |
      cursor='{{ index .version "n" | default "0" }}'
      awk -v c="$cursor" 'BEGIN{printf "["} $1+0 > c+0 {printf "%s{\"n\":\"%s\"}", (k++?",":""), $1} END{printf "]"}' FEED
    in: echo {{ .version.n | shellquote }} > n.txt
- name: fixed
  config:
    check: printf '[{"n":"c"}]'
    in: echo {{ .version.n | shellquote }} > n.txt
resources:
- name: items
  type: feed
  source: {}
- name: config
  type: fixed
  source: {}
`

// TestEndToEndGetsInsideInParallelAreFetchedForTheBuild is the pipeline most Concourse users write first: fetch every input at once, then work on them.
func TestEndToEndGetsInsideInParallelAreFetchedForTheBuild(t *testing.T) {
	t.Parallel()

	fixture := newBindingFixture(t, nestedFixedResources+`
jobs:
- name: build
  plan:
  - in_parallel:
    - get: items
    - get: config
  - task: work
    inputs: [items, config]
    run: echo "$(cat items/n.txt)-$(cat config/n.txt)" >> PROCESSED
`)
	fixture.items(t, 2)

	fixture.run(t, "build")
	fixture.assertDid(t, "2-c")
}

// TestEndToEndAnEveryGetInsideInParallelBuildsEachVersion: a nested every-get advances its own cursor one build at a time, in step with the fixed get beside it.
func TestEndToEndAnEveryGetInsideInParallelBuildsEachVersion(t *testing.T) {
	t.Parallel()

	fixture := newBindingFixture(t, nestedFixedResources+`
jobs:
- name: build
  plan:
  - task: before
    run: "true"
  - in_parallel:
    - get: items
      version: every
    - get: config
  - task: work
    inputs: [items, config]
    run: echo "$(cat items/n.txt)-$(cat config/n.txt)" >> PROCESSED
`)
	fixture.items(t, 3)

	fixture.run(t, "build")
	fixture.assertDid(t, "1-c", "2-c", "3-c")

	// Nothing new: the cursor took all three, so a second pass builds nothing.
	fixture.run(t, "build")
	fixture.assertDid(t, "1-c", "2-c", "3-c")
}

// TestEndToEndAGetInsideInParallelAfterTheFirstGetBindsTheSameBuild: the block sits inside the build a get above it opened, and its gets bind that build's set.
func TestEndToEndAGetInsideInParallelAfterTheFirstGetBindsTheSameBuild(t *testing.T) {
	t.Parallel()

	fixture := newBindingFixture(t, nestedFixedResources+`
jobs:
- name: build
  plan:
  - get: items
    version: every
  - in_parallel:
      steps:
      - get: config
      - get: baseline
        resource: items
        version: {n: "1"}
  - task: work
    inputs: [items, config, baseline]
    run: echo "$(cat items/n.txt)-$(cat config/n.txt)-$(cat baseline/n.txt)" >> PROCESSED
`)
	fixture.items(t, 2)

	fixture.run(t, "build")
	fixture.assertDid(t, "1-c-1", "2-c-1")
}

const nestedGatedChain = `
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
- name: other
  type: feed
  source: {}
jobs:
- name: unit
  plan:
  - in_parallel:
    - get: items
      trigger: true
    - get: other
- name: deploy
  plan:
  - in_parallel:
    - get: items
      trigger: true
      passed: [unit]
    - get: other
      passed: [unit]
  - task: work
    inputs: [items, other]
    run: echo "deploy-$(cat items/n.txt)-$(cat other/n.txt)" >> PROCESSED
`

// TestWebTriggersAndReleasesOnGetsInsideInParallel: the poll finds the nested trigger, unit's green build records both nested versions as passed, and that releases deploy, whose nested gets resolve among them. The interval is an hour, so only the first poll runs.
func TestWebTriggersAndReleasesOnGetsInsideInParallel(t *testing.T) {
	t.Parallel()

	fixture := newWatchFixture(t, nestedGatedChain)
	fixture.write(t, fixture.feed, `[{"n":"1"}]`)

	fixture.served = startWeb(t, "--db", fixture.db, "--interval", "1h")
	t.Cleanup(func() { fixture.served.stopIfRunning(t) })
	fixture.served.set(t, fixture.name, fixture.pipeline)

	waitForNthRun(t, fixture.db, fixture.name, "deploy", 1)
	waitForLines(t, fixture.processed, 1)

	fixture.assertDid(t, "deploy-1-1")
}

// TestResumeKeepsWhatGetsInsideAFinishedInParallelFetched: the block finished in the first attempt, so the resume skips it whole, and the build still counts its gets as inputs: the put reads both artifacts and the versions go green.
func TestResumeKeepsWhatGetsInsideAFinishedInParallelFetched(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	feed := filepath.Join(dir, "feed.json")
	processed := filepath.Join(dir, "processed.txt")
	flag := filepath.Join(dir, "fixed")

	writePipelineFile(t, feed, `[{"n":"1"}]`)

	body := strings.NewReplacer("FEED", feed, "PROCESSED", processed, "FLAG", flag).Replace(`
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
- name: other
  type: feed
  source: {}
jobs:
- name: build
  plan:
  - in_parallel:
    - get: items
    - get: other
  - task: fragile
    run: test -f FLAG
  - task: work
    inputs: [items, other]
    run: echo "$(cat items/n.txt)-$(cat other/n.txt)" >> PROCESSED
- name: after
  plan:
  - in_parallel:
    - get: items
      passed: [build]
    - get: other
      passed: [build]
  - task: work
    inputs: [items, other]
    run: echo "after-$(cat items/n.txt)-$(cat other/n.txt)" >> PROCESSED
`)
	path := writePipeline(t, dir, body)

	var failed error

	out := captureStdout(t, func() { failed = stepsRun(t, []string{"run", path, "--job", "build"}) })
	if failed == nil {
		t.Fatalf("the first attempt was supposed to fail at fragile:\n%s", out)
	}

	writePipelineFile(t, feed, `[{"n":"1"},{"n":"2"}]`)
	writePipelineFile(t, flag, "")

	mustRun(t, "run", path, "--job", "build", "--resume", lastRunID(t, path))
	mustRun(t, "run", path, "--job", "after")

	if got := strings.Fields(readLog(t, processed)); strings.Join(got, " ") != "1-1 after-1-1" {
		t.Errorf("processed %v, want the resumed build on version 1 and after gated to it", got)
	}
}

// TestEndToEndAGetInsideInParallelAfterAPutFetchesWhatThePutRecorded: a get after a put binds that put's version wherever the build fetches it, a block included, with no check.
func TestEndToEndAGetInsideInParallelAfterAPutFetchesWhatThePutRecorded(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	log := filepath.Join(dir, "log")

	path := writePipeline(t, dir, getAfterPutType(log)+`
jobs:
- name: publish
  plan:
  - put: releases
  - in_parallel:
    - get: releases
  - task: read
    inputs: [releases]
    run: cat releases/ref
    assert:
      stdout: v2
`)

	mustRun(t, "run", path, "--job", "publish")

	if got := readLog(t, log); got != "out\nin v2\n" {
		t.Errorf("the resource ran %q, want the put's out and then one in of v2, and no check", got)
	}
}
