package e2e

// test_reports: a task's JUnit XML read when its command ends, and shown on the run page (steps#319).

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// goReport is shaped like gotestsum's --junitfile: suite attributes claim more than it lists, and each failure's detail is in its body under a generic message.
const goReport = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites tests="99" failures="9" errors="0" time="2.731">
	<testsuite tests="99" failures="9" time="2.731" name="example.com/app/internal/checkout" timestamp="2026-12-09T20:18:59Z">
		<properties><property name="go.version" value="go1.25.0 darwin/arm64"></property></properties>
		<testcase classname="example.com/app/internal/checkout" name="TestCartAdds" time="0.010"></testcase>
		<testcase classname="example.com/app/internal/checkout" name="TestCheckoutAppliesCoupon" time="0.030">
			<failure message="Failed" type="">=== RUN   TestCheckoutAppliesCoupon
    checkout_test.go:88: total = 4200, want 3780 &lt;coupon SPRING10&gt;
--- FAIL: TestCheckoutAppliesCoupon (0.03s)</failure>
		</testcase>
		<testcase classname="example.com/app/internal/checkout" name="TestRefundIsSkipped" time="0.000"><skipped message="=== RUN   TestRefundIsSkipped"></skipped></testcase>
	</testsuite>
</testsuites>
`

// pyReport is shaped like pytest's --junitxml: a <testsuites> wrapping one suite, the assertion in the failure's message attribute.
const pyReport = `<?xml version="1.0" encoding="utf-8"?>
<testsuites><testsuite name="pytest" errors="0" failures="1" skipped="0" tests="2" time="0.05">
<testcase classname="tests.test_orders" name="test_total" time="0.001" />
<testcase classname="tests.test_orders" name="test_refund" time="0.002"><failure message="assert 3 == 4">def test_refund():
&gt;       assert stock() == 4
E       assert 3 == 4</failure></testcase>
</testsuite></testsuites>
`

// testReportsPipeline writes a one-task pipeline whose command copies the given reports into reports/ and ends as tail says.
func testReportsPipeline(t *testing.T, dir, extra, tail string, reports map[string]string) string {
	t.Helper()

	fixtures := filepath.Join(dir, "fixtures")

	err := os.MkdirAll(fixtures, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	copyAll := "true"

	if len(reports) > 0 {
		for name, body := range reports {
			err = os.WriteFile(filepath.Join(fixtures, name), []byte(body), 0o600)
			if err != nil {
				t.Fatal(err)
			}
		}

		copyAll = "cp " + fixtures + "/*.xml reports/"
	}

	path := pipelinePath(t, dir)
	writeE2EPipeline(t, path, fmt.Sprintf(`jobs:
  - name: build
    plan:
      - task: unit
        test_reports: [reports/*.xml]%s
        run: mkdir -p reports && %s && %s
`, extra, copyAll, tail))

	return path
}

// runPageOf is the run page of the build job's newest run, as a reader loads it afresh: everything on it was read back from the state database.
func runPageOf(t *testing.T, path string) string {
	t.Helper()

	server, pipeline := webServerFor(t, path)

	runs, err := pipeline.Store.ListRuns(t.Context(), "build", 1)
	if err != nil || len(runs) == 0 {
		t.Fatalf("ListRuns = %v, %v", runs, err)
	}

	code, page := webGet(t, server, "/p/"+pipeline.Slug+"/runs/"+runs[0].ID)
	if code != http.StatusOK {
		t.Fatalf("run page = %d", code)
	}

	return page
}

// TestAFailedStepsTestReportShowsOnTheRunPage is the feature: a step that writes two reports and exits 1 fails as it always did, the terminal says how many tests failed, and the run page, read back from the store, names each failing test, folded, with what it said, above the log.
func TestAFailedStepsTestReportShowsOnTheRunPage(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := testReportsPipeline(t, dir, "", "echo suite done && exit 1", map[string]string{"go.xml": goReport, "py.xml": pyReport})

	var runErr error

	out := captureStdout(t, func() { runErr = stepsRun(t, []string{"run", path, "--job", "build"}) })
	if runErr == nil {
		t.Fatal("a step that exited 1 passed: the report must never decide the verdict")
	}

	if !strings.Contains(out, "tests: 2 of 5 failed (2 reports)") {
		t.Errorf("the terminal does not say how many tests failed:\n%s", out)
	}

	page := runPageOf(t, path)

	if head := stepHead(t, page, "unit"); !strings.Contains(head, "2 of 5 tests failed") {
		t.Errorf("the row's head does not say how many tests failed: %q", head)
	}

	block := stepBlock(t, page, "unit")

	for _, want := range []string{
		`<span class="case">TestCheckoutAppliesCoupon</span><span class="suite">example.com/app/internal/checkout</span>`,
		`<span class="case">test_refund</span><span class="suite">tests.test_orders</span>`,
		"total = 4200, want 3780 &lt;coupon SPRING10&gt;",
		"assert 3 == 4",
		"<b>2</b> failed", "<b>2</b> passed", "<b>1</b> skipped", "2 reports",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("the step's tests block lacks %q:\n%s", want, block)
		}
	}

	// Passed tests are counted, never listed, and no case is opened for the reader, who scans the names first.
	for _, absent := range []string{"TestCartAdds", "test_total", "<details open"} {
		if strings.Contains(block, absent) {
			t.Errorf("the step's tests block shows %q", absent)
		}
	}

	if !regexp.MustCompile(`(?s)class="tests".*suite done`).MatchString(block) {
		t.Error("the tests block is not above the step's log")
	}
}

// TestAPassingStepsTestReportIsCountedNotListed: every test passed, so the head says so and nothing is listed.
func TestAPassingStepsTestReportIsCountedNotListed(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	report := strings.Replace(strings.Replace(pyReport, `<failure message="assert 3 == 4">`, "<system-out>", 1), "</failure>", "</system-out>", 1)
	path := testReportsPipeline(t, dir, "", "true", map[string]string{"py.xml": report})

	mustRun(t, "run", path, "--job", "build")

	page := runPageOf(t, path)

	if head := stepHead(t, page, "unit"); !strings.Contains(head, "2 tests passed") {
		t.Errorf("the row's head does not say every test passed: %q", head)
	}

	if block := stepBlock(t, page, "unit"); strings.Contains(block, "<details") || !strings.Contains(block, "<b>2</b> passed") {
		t.Errorf("a passing report should be one summary line and no list:\n%s", block)
	}
}

// TestAFailedStepWithNoReportSaysSo: a crash before the report was written must not read as "no failures", so it gets a warning and no tests block.
func TestAFailedStepWithNoReportSaysSo(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := testReportsPipeline(t, dir, "", "exit 2", nil)

	if stepsRun(t, []string{"run", path, "--job", "build"}) == nil {
		t.Fatal("a step that exited 2 passed")
	}

	block := stepBlock(t, runPageOf(t, path), "unit")

	if !strings.Contains(block, "reports/*.xml matched no file, so there are no test results for this step") || !strings.Contains(block, "notice warn") {
		t.Errorf("a failed step with no report does not warn:\n%s", block)
	}

	if strings.Contains(block, `class="tests"`) {
		t.Error("a step with no report drew a tests block")
	}
}

// TestARetriedStepDoesNotReportAnEarlierAttempt: the second attempt crashes before writing its report, and the first attempt's file must not be shown as its result.
func TestARetriedStepDoesNotReportAnEarlierAttempt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker, report := filepath.Join(dir, "attempted"), filepath.Join(dir, "go.xml")

	err := os.WriteFile(report, []byte(goReport), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	path := pipelinePath(t, dir)
	writeE2EPipeline(t, path, fmt.Sprintf(`jobs:
  - name: build
    plan:
      - task: unit
        attempts: 2
        test_reports: [reports/*.xml]
        run: |
          if [ -f %[1]s ]; then exit 3; fi
          touch %[1]s
          mkdir -p reports && cp %[2]s reports/
          exit 1
`, marker, report))

	if stepsRun(t, []string{"run", path, "--job", "build"}) == nil {
		t.Fatal("a step whose every attempt failed passed")
	}

	block := stepBlock(t, runPageOf(t, path), "unit")

	if strings.Contains(block, `class="tests"`) || strings.Contains(block, "tests failed") {
		t.Errorf("the last attempt wrote no report, yet the page shows one:\n%s", block)
	}

	if !strings.Contains(block, "matched no file") {
		t.Errorf("the last attempt's missing report is not said:\n%s", block)
	}
}

// TestATimedOutStepReadsNoReport: a timed-out step brings nothing back, its reports included, as docs/infra.md says of every timed-out or cancelled step.
func TestATimedOutStepReadsNoReport(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := testReportsPipeline(t, dir, "\n        timeout: 1s", "sleep 10", map[string]string{"go.xml": goReport})

	if stepsRun(t, []string{"run", path, "--job", "build"}) == nil {
		t.Fatal("a step that timed out passed")
	}

	block := stepBlock(t, runPageOf(t, path), "unit")

	if strings.Contains(block, `class="tests"`) || strings.Contains(block, "test_reports:") {
		t.Errorf("a timed-out step read its reports:\n%s", block)
	}
}

// TestATestReportIsNeverReadThroughASymlink: a report path that leaves the step's directory, by a symlinked file or a symlinked directory, is not read, so a report is always a file the step wrote under its own tree.
func TestATestReportIsNeverReadThroughASymlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")

	err := os.MkdirAll(outside, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(outside, "secret.xml"), []byte(goReport), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	path := pipelinePath(t, dir)
	writeE2EPipeline(t, path, fmt.Sprintf(`jobs:
  - name: build
    plan:
      - task: unit
        test_reports: [reports/*.xml, linked/*.xml]
        run: mkdir -p reports && ln -s %[1]s/secret.xml reports/a.xml && ln -s %[1]s linked && exit 1
`, outside))

	if stepsRun(t, []string{"run", path, "--job", "build"}) == nil {
		t.Fatal("a step that exited 1 passed")
	}

	block := stepBlock(t, runPageOf(t, path), "unit")

	if strings.Contains(block, "TestCheckoutAppliesCoupon") || strings.Contains(block, `class="tests"`) {
		t.Errorf("a report outside the step's directory was read through a symlink:\n%s", block)
	}
}

// TestAContainerStepsTestReportComesHome: in an image:, the step's tree lives in docker volumes and a failed step's undeclared files never come home with its outputs, so the report is read through the step's own session before it closes.
func TestAContainerStepsTestReportComesHome(t *testing.T) {
	t.Parallel()
	dockerSlot(t)

	requireDockerE2E(t)

	path := pipelinePath(t, t.TempDir())
	writeE2EPipeline(t, path, `jobs:
  - name: build
    plan:
      - task: unit
        image: alpine
        test_reports: [reports/*.xml]
        outputs: [out]
        run: |
          mkdir -p reports out
          cat > reports/py.xml <<'EOF'
`+indent(strings.TrimSuffix(pyReport, "\n"), "          ")+`
          EOF
          exit 1
`)

	var runErr error

	out := captureStdout(t, func() { runErr = stepsRun(t, []string{"run", path, "--job", "build"}) })
	if runErr == nil {
		t.Fatal("a step that exited 1 passed")
	}

	if !strings.Contains(out, "tests: 1 of 2 failed (1 report)") {
		t.Errorf("the terminal does not say what the container's report held:\n%s", out)
	}

	block := stepBlock(t, runPageOf(t, path), "unit")
	if !strings.Contains(block, `<span class="case">test_refund</span>`) || !strings.Contains(block, "assert 3 == 4") {
		t.Errorf("the container step's report did not reach the run page:\n%s", block)
	}
}

// TestAnOverCapReportIsBoundedAndSurvivesAReload: more failures than the page keeps, each with a message that JSON-escapes past its size, still reads back from the store whole: the totals true, the cases that fit listed, and a line saying how many were left out.
func TestAnOverCapReportIsBoundedAndSurvivesAReload(t *testing.T) {
	t.Parallel()

	var report strings.Builder

	report.WriteString("<testsuite name=\"browser\">")

	for i := range 25 {
		fmt.Fprintf(&report, `<testcase classname="spec/%[1]s_spec.rb" name="case %02[2]d &quot;%[1]s&quot;" time="1.5"><failure message="m">%[3]s</failure></testcase>`,
			strings.Repeat("é\\", 200), i, strings.Repeat(`&quot;&lt;é\`, 1000))
	}

	report.WriteString(`<testcase name="fine"/></testsuite>`)

	dir := t.TempDir()
	path := testReportsPipeline(t, dir, "", "exit 1", map[string]string{"browser.xml": report.String()})

	if stepsRun(t, []string{"run", path, "--job", "build"}) == nil {
		t.Fatal("a step that exited 1 passed")
	}

	page := runPageOf(t, path)
	block := stepBlock(t, page, "unit")

	if head := stepHead(t, page, "unit"); !strings.Contains(head, "25 of 26 tests failed") {
		t.Errorf("the head does not carry the true totals: %q", head)
	}

	// Twenty even when every case is this large: messages are shortened before a case is dropped.
	listed := strings.Count(block, "<details>")
	if listed != 20 {
		t.Errorf("%d failing cases listed, want 20", listed)
	}

	if !strings.Contains(block, fmt.Sprintf("%d of 25 failures shown", listed)) {
		t.Errorf("the cap is not said:\n%s", visibleText(block))
	}
}

// TestAReportAlreadyThereIsReadOnTheFirstAttempt: nothing is cleared before the first attempt, which is also what a restarted steps re-enters to rejoin a command that has already written its reports.
func TestAReportAlreadyThereIsReadOnTheFirstAttempt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := pipelinePath(t, dir)
	writeE2EPipeline(t, path, `jobs:
  - name: build
    plan:
      - task: earlier
        outputs: [reports]
        run: echo '<testsuite><testcase name="kept"><failure message="was here"/></testcase></testsuite>' > reports/a.xml
      - task: unit
        inputs: [reports]
        test_reports: [reports/*.xml]
        run: exit 1
`)

	if stepsRun(t, []string{"run", path, "--job", "build"}) == nil {
		t.Fatal("a step that exited 1 passed")
	}

	if head := stepHead(t, runPageOf(t, path), "unit"); !strings.Contains(head, "1 of 1 test failed") {
		t.Errorf("the report that was there before the command ran was not read: %q", head)
	}
}
