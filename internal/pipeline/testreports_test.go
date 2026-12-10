package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/shell"
)

// gotestsumReport is gotestsum --junitfile: the suite claims more than it lists, and the detail is in the body under a generic message.
const gotestsumReport = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites tests="40" failures="7" errors="0" time="2.731">
	<testsuite tests="40" failures="7" time="2.731" name="example.com/app/checkout" timestamp="2026-12-09T20:18:59Z">
		<properties><property name="go.version" value="go1.25.0"></property></properties>
		<testcase classname="example.com/app/checkout" name="TestCartAdds" time="0.010"></testcase>
		<testcase classname="example.com/app/checkout" name="TestCoupon" time="0.030">
			<failure message="Failed" type="">=== RUN   TestCoupon
    checkout_test.go:88: total = 4200, want 3780
--- FAIL: TestCoupon (0.03s)</failure>
		</testcase>
		<testcase classname="example.com/app/checkout" name="TestRefund" time="0.000"><skipped message="=== RUN   TestRefund"></skipped></testcase>
	</testsuite>
</testsuites>`

// pytestReport is pytest --junitxml.
const pytestReport = `<?xml version="1.0" encoding="utf-8"?><testsuites><testsuite name="pytest" errors="0" failures="1" skipped="1" tests="3" time="0.05"><testcase classname="tests.test_orders" name="test_total" time="0.001" /><testcase classname="tests.test_orders" name="test_refund" time="0.002"><failure message="assert 3 == 4">def test_refund():
&gt;       assert stock() == 4
E       assert 3 == 4</failure></testcase><testcase classname="tests.test_orders" name="test_later" time="0.000"><skipped type="pytest.skip" message="later">tests/test_orders.py:9: later</skipped></testcase></testsuite></testsuites>`

// rspecReport is rspec_junit_formatter: a bare <testsuite> root.
const rspecReport = `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="rspec" tests="2" skipped="0" failures="1" errors="0" time="7.82" timestamp="2026-12-09T20:18:59+00:00" hostname="ci">
<properties><property name="seed" value="1234"/></properties>
<testcase classname="spec.system.checkout_spec" name="checkout applies a coupon before tax" file="./spec/system/checkout_spec.rb" time="4.10"><failure message="expected to find text &quot;Total $37.80&quot; in &quot;Total $42.00&quot;" type="RSpec::Expectations::ExpectationNotMetError">Failure/Error: expect(page).to have_text("Total $37.80")
  expected to find text "Total $37.80" in "Total $42.00"
./spec/system/checkout_spec.rb:12:in 'block (2 levels)'</failure></testcase>
<testcase classname="spec.system.checkout_spec" name="checkout shows the saved card" file="./spec/system/checkout_spec.rb" time="3.72"></testcase>
</testsuite>`

// vitestReport is vitest's junit reporter, with an <error> beside a <failure>.
const vitestReport = `<?xml version="1.0" encoding="UTF-8" ?>
<testsuites name="vitest tests" tests="3" failures="1" errors="1" time="0.512">
    <testsuite name="src/cart.test.ts" timestamp="2026-12-09T20:18:59.000Z" hostname="ci" tests="3" failures="1" errors="1" skipped="0" time="0.012">
        <testcase classname="src/cart.test.ts" name="cart &gt; adds an item" time="0.002">
        </testcase>
        <testcase classname="src/cart.test.ts" name="cart &gt; totals" time="0.003">
            <failure message="expected 42 to be 37.8 // Object.is equality" type="AssertionError">
AssertionError: expected 42 to be 37.8 // Object.is equality
 ❯ src/cart.test.ts:14:20
            </failure>
        </testcase>
        <testcase classname="src/cart.test.ts" name="cart &gt; loads" time="0.001">
            <error message="fetch failed" type="TypeError"></error>
        </testcase>
    </testsuite>
</testsuites>`

// nestedReport is the JUnit 5 / ant shape: suites inside suites, cases with no classname taking the nearest suite's name.
const nestedReport = `<testsuites><testsuite name="outer"><testsuite name="inner"><testcase name="a"><failure message="m"/></testcase></testsuite><testcase name="b"><failure>in outer</failure></testcase></testsuite></testsuites>`

func TestParseJUnitReadsWhatEachProducerWrites(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		report                 string
		tests, failed, skipped int
		want                   []events.TestCase
	}{
		"gotestsum counts cases, not the suite's claim": {gotestsumReport, 3, 1, 1, []events.TestCase{{
			Name: "TestCoupon", Suite: "example.com/app/checkout", Seconds: 0.03,
			Message: "Failed\n=== RUN   TestCoupon\n    checkout_test.go:88: total = 4200, want 3780\n--- FAIL: TestCoupon (0.03s)",
		}}},
		"pytest": {pytestReport, 3, 1, 1, []events.TestCase{{
			Name: "test_refund", Suite: "tests.test_orders", Seconds: 0.002,
			Message: "def test_refund():\n>       assert stock() == 4\nE       assert 3 == 4",
		}}},
		"rspec, a bare testsuite whose body already says the message": {rspecReport, 2, 1, 0, []events.TestCase{{
			Name: "checkout applies a coupon before tax", Suite: "spec.system.checkout_spec", Seconds: 4.1,
			Message: "Failure/Error: expect(page).to have_text(\"Total $37.80\")\n  expected to find text \"Total $37.80\" in \"Total $42.00\"\n./spec/system/checkout_spec.rb:12:in 'block (2 levels)'",
		}}},
		"vitest, an error counted as a failure": {vitestReport, 3, 2, 0, []events.TestCase{
			{Name: "cart > totals", Suite: "src/cart.test.ts", Seconds: 0.003, Message: "AssertionError: expected 42 to be 37.8 // Object.is equality\n ❯ src/cart.test.ts:14:20"},
			{Name: "cart > loads", Suite: "src/cart.test.ts", Seconds: 0.001, Message: "fetch failed"},
		}},
		"nested suites name their own cases": {nestedReport, 2, 2, 0, []events.TestCase{
			{Name: "a", Suite: "inner", Message: "m"},
			{Name: "b", Suite: "outer", Message: "in outer"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := parseJUnit([]byte(tc.report))
			if err != nil {
				t.Fatalf("parseJUnit: %v", err)
			}

			if got.Tests != tc.tests || got.Failed != tc.failed || got.Skipped != tc.skipped {
				t.Errorf("tests/failed/skipped = %d/%d/%d, want %d/%d/%d", got.Tests, got.Failed, got.Skipped, tc.tests, tc.failed, tc.skipped)
			}

			if !slices.Equal(got.Failures, tc.want) {
				t.Errorf("failures:\n got %#v\nwant %#v", got.Failures, tc.want)
			}
		})
	}
}

// TestParseJUnitReadsAColouredReport: a test runner writing colour codes and stray bytes into a report is common, and encoding/xml would refuse the whole file over any one of them.
func TestParseJUnitReadsAColouredReport(t *testing.T) {
	t.Parallel()

	report := "<testsuite><testcase name=\"t\"><failure>\x1b[31mred\x1b[0m &#27;[1mbold &#x1B;x \xffend\x01</failure></testcase></testsuite>"

	got, err := parseJUnit([]byte(report))
	if err != nil {
		t.Fatalf("parseJUnit refused a coloured report: %v", err)
	}

	if len(got.Failures) != 1 || got.Failures[0].Message != "red [1mbold x �end" {
		t.Errorf("failures = %#v", got.Failures)
	}
}

func TestParseJUnitRefusesWhatIsNotAReport(t *testing.T) {
	t.Parallel()

	for name, report := range map[string]string{
		"nested past any real report": strings.Repeat("<testsuite>", maxReportDepth+1) + strings.Repeat("</testsuite>", maxReportDepth+1),
		"another document":            "<html><body>hi</body></html>",
		"an entity it would expand":   `<!DOCTYPE testsuite [<!ENTITY e "zzzz">]><testsuite><testcase name="&e;"/></testsuite>`,
		"no element at all":           "not xml",
		"cut off":                     "<testsuites><testsuite><testcase name=\"a\">",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := parseJUnit([]byte(report))
			if err == nil {
				t.Error("parseJUnit read it")
			}
		})
	}

	_, err := parseJUnit([]byte(strings.Repeat("<testsuite>", maxReportDepth+1)))
	if !errors.Is(err, errReportTooDeep) {
		t.Errorf("a deep document: %v, want errReportTooDeep", err)
	}
}

// TestSummarizeReportsKeepsTheTrueTotalsAndTheFirstTwentyByName: several reports merge, counts stay true past the cap, and which twenty are kept does not depend on the order a shell listed the files in.
func TestSummarizeReportsKeepsTheTrueTotalsAndTheFirstTwentyByName(t *testing.T) {
	t.Parallel()

	failing := func(prefix string, n int) []byte {
		var out strings.Builder

		out.WriteString("<testsuite>")

		for i := range n {
			fmt.Fprintf(&out, `<testcase name="%s%02d" time="0.5"><failure message="no"/></testcase>`, prefix, i)
		}

		out.WriteString(`<testcase name="ok"/></testsuite>`)

		return []byte(out.String())
	}

	files := []reportFile{{"z.xml", failing("z", 15)}, {"bad.xml", []byte("<html/>")}, {"a.xml", failing("a", 15)}}

	got, problems := summarizeReports(files)

	if totals := [4]float64{float64(got.Reports), float64(got.Tests), float64(got.Failed), got.Seconds}; totals != [4]float64{2, 32, 30, 15} {
		t.Errorf("reports/tests/failed/seconds = %d/%d/%d/%v, want 2/32/30/15", got.Reports, got.Tests, got.Failed, got.Seconds)
	}

	names := make([]string, 0, len(got.Failures))
	for _, failure := range got.Failures {
		names = append(names, failure.Name)
	}

	if want := []string{"a00", "a01", "a02", "a03", "a04", "a05", "a06", "a07", "a08", "a09", "a10", "a11", "a12", "a13", "a14", "z00", "z01", "z02", "z03", "z04"}; !slices.Equal(names, want) {
		t.Errorf("kept %q, want %q", names, want)
	}

	if len(problems) != 1 || !strings.Contains(problems[0], "bad.xml is not a JUnit XML report") {
		t.Errorf("problems = %q", problems)
	}
}

// hostRunner is a runner over dir on this machine, the shell a local task's command runs in.
func hostRunner(t *testing.T, dir string) shell.Runner {
	t.Helper()

	runner, err := shell.NewRunner(shell.RunnerSpec{Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}

	return runner
}

func writeReport(t *testing.T, dir, name string, data []byte) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(dir, name), data, 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// TestFetchReportsBringsEachMatchOnceThroughTheShell: every byte of a glob but its wildcards reaches the shell quoted, two globs matching one file read it once, and a file under the step's directory that is not a match is not read.
func TestFetchReportsBringsEachMatchOnceThroughTheShell(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeReport(t, dir, "it's $HOME/a b.xml", []byte("<testsuite/>"))
	writeReport(t, dir, "it's $HOME/c.txt", []byte("not a report"))
	writeReport(t, dir, "deep/x/r.xml", []byte("<testsuites/>"))

	files, problems, err := fetchReports(t.Context(), hostRunner(t, dir), []string{"it's $HOME/*.xml", "it's $HOME/a ?.xml", "deep/*/r.xml"})
	if err != nil || len(problems) > 0 {
		t.Fatalf("fetchReports = %v, %q", err, problems)
	}

	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, file.name+"="+string(file.data))
	}

	want := []string{"it's $HOME/a b.xml=<testsuite/>", "deep/x/r.xml=<testsuites/>"}
	if !slices.Equal(names, want) {
		t.Errorf("read %q, want %q", names, want)
	}
}

// The step's code writes these bytes and this process reads them, so the count, each file and the whole are cut where they arrive, and each cut is said.
func TestFetchReportsReadsAtMostItsFileCount(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for i := range maxReportFiles + 2 {
		writeReport(t, dir, fmt.Sprintf("r/%03d.xml", i), []byte("<testsuite/>"))
	}

	files, problems, err := fetchReports(t.Context(), hostRunner(t, dir), []string{"r/*.xml"})
	if err != nil || len(files) != maxReportFiles || len(problems) != 1 || !strings.Contains(problems[0], "more than 256 reports") {
		t.Errorf("read %d files, problems %q, err %v", len(files), problems, err)
	}
}

func TestFetchReportsSkipsAnOversizedFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeReport(t, dir, "r/big.xml", []byte(strings.Repeat("\x00", maxReportFileBytes+1)))
	writeReport(t, dir, "r/ok.xml", []byte("<testsuite/>"))

	files, problems, err := fetchReports(t.Context(), hostRunner(t, dir), []string{"r/*.xml"})
	if err != nil || len(files) != 1 || files[0].name != "r/ok.xml" || len(problems) != 1 || !strings.Contains(problems[0], "r/big.xml is over 16 MB") {
		t.Errorf("read %d files, problems %q, err %v", len(files), problems, err)
	}
}

func TestFetchReportsStopsAtItsTotal(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, name := range []string{"r/1.xml", "r/2.xml", "r/3.xml"} {
		writeReport(t, dir, name, []byte(strings.Repeat("x", 12<<20)))
	}

	files, problems, err := fetchReports(t.Context(), hostRunner(t, dir), []string{"r/*.xml"})
	if err != nil || len(files) != 2 || len(files[1].data) != 12<<20 || len(problems) != 1 || !strings.Contains(problems[0], "over 32 MB together") {
		t.Errorf("read %d files, problems %q, err %v", len(files), problems, err)
	}
}

// TestClearTestReportsRemovesOnlyMatches: before an attempt, what the globs match goes, symlinks included, and nothing else does.
func TestClearTestReportsRemovesOnlyMatches(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeReport(t, dir, "reports/a.xml", []byte("<testsuite/>"))
	writeReport(t, dir, "reports/keep.txt", []byte("kept"))

	err := os.Symlink(filepath.Join(dir, "reports", "keep.txt"), filepath.Join(dir, "reports", "link.xml"))
	if err != nil {
		t.Fatal(err)
	}

	clearTestReports(t.Context(), hostRunner(t, dir), []string{"reports/*.xml"})

	left, err := os.ReadDir(filepath.Join(dir, "reports"))
	if err != nil {
		t.Fatal(err)
	}

	if len(left) != 1 || left[0].Name() != "keep.txt" {
		t.Errorf("left %v, want only keep.txt", left)
	}
}

func TestFailureMessageIsLedByWhatTheBodyDoesNotSay(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ attr, body, want string }{
		{"m", "", "m"},
		{"", " b ", "b"},
		{"assert 1", "x: assert 1 failed", "x: assert 1 failed"},
		{"Failed", "trace", "Failed\ntrace"},
	} {
		if got := failureMessage(tc.attr, tc.body); got != tc.want {
			t.Errorf("failureMessage(%q, %q) = %q, want %q", tc.attr, tc.body, got, tc.want)
		}
	}
}

func TestSanitizeXMLKeepsValidUTF8(t *testing.T) {
	t.Parallel()

	got := sanitizeXML([]byte("a\x1b[1;31mb\x1b]0;t\x07c\xfe\x00\td\r\n"))
	if !utf8.Valid(got) || string(got) != "ab0;tc�\td\r\n" {
		t.Errorf("sanitizeXML = %q", got)
	}
}

// brokenShell answers every command as an image with no sh would: nothing printed, a nonzero exit.
type brokenShell struct{}

func (brokenShell) Exec(context.Context, shell.Command) (shell.Result, error) {
	return shell.Result{Code: 127, Stderr: "sh: not found"}, nil
}

func (b brokenShell) WithLabel(string) shell.Runner { return b }

func (brokenShell) Close() error { return nil }

// TestFetchReportsSaysAReadThatCouldNotRun: a read that exited nonzero printed no trailer, and without the exit check that read as reports over the size bound.
func TestFetchReportsSaysAReadThatCouldNotRun(t *testing.T) {
	t.Parallel()

	_, problems, err := fetchReports(t.Context(), brokenShell{}, []string{"reports/*.xml"})
	if err == nil || !strings.Contains(err.Error(), "exited 127") || len(problems) != 0 {
		t.Errorf("err=%v problems=%v; want the exit named and no size complaint", err, problems)
	}
}
