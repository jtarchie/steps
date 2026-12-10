package pipeline

// test_reports: — reading a task's JUnit XML when its command ends, pass or fail (steps#319).

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/shell"
)

// The bounds on what a step's reports may bring home. The bytes are written by the step's own code and parsed by this process, so they are cut where they arrive.
const (
	maxReportFiles     = 256
	maxReportFileBytes = 16 << 20
	maxReportBytes     = 32 << 20
	maxReportDepth     = 64
)

// errReportTooDeep refuses a document nested past any real test report, which is how a hostile one would make the parse expensive.
var errReportTooDeep = fmt.Errorf("nested deeper than %d elements", maxReportDepth)

// reportsReadable is whether the command's end leaves reports worth reading: it ran to an exit or an assert: verdict. Classify asks ctx first, so a timeout, an abort or a machine that went away brings nothing back, as docs/infra.md says of every timed-out or cancelled step.
func reportsReadable(ctx context.Context, runErr error) bool {
	return runErr == nil || outcome.Classify(ctx, runErr) == outcome.Failed
}

// clearTestReports removes what the globs match before an attempt, so an attempt that dies before writing its report is not credited with an earlier one's. Through the runner because the files are wherever the command runs; read-only to the venue because what it removes is never an output worth a transfer.
func clearTestReports(ctx context.Context, runner shell.Runner, globs []string) {
	if len(globs) == 0 {
		return
	}

	script := "for f in " + shellGlobs(globs) + `; do if [ -f "$f" ] || [ -L "$f" ]; then rm -f "./$f"; fi; done`

	_, err := runner.WithLabel("").Exec(shell.ReadOnly(ctx), shell.Command{Script: script, Capture: true, ExitAsData: true})
	if err != nil {
		events.Note(ctx, events.NoteWarn, "test_reports: could not clear the last attempt's reports: "+err.Error())
	}
}

// betweenAttempts clears the reports before every attempt but the first: its tree is new, and a restarted steps re-enters there to rejoin a command that may already have written its reports.
func betweenAttempts(runner shell.Runner, globs []string) func(context.Context) {
	attempts := 0

	return func(ctx context.Context) {
		if attempts++; attempts > 1 {
			clearTestReports(ctx, runner, globs)
		}
	}
}

// readTestReports reads the reports a finished command wrote and says what they hold on the step. Never an error: a report describes the step's work and never decides its verdict.
func readTestReports(ctx context.Context, runner shell.Runner, globs []string, runErr error) {
	if len(globs) == 0 || !reportsReadable(ctx, runErr) {
		return
	}

	files, problems, err := fetchReports(ctx, runner, globs)
	if err != nil {
		events.Note(ctx, events.NoteWarn, "test_reports: could not read the reports: "+err.Error())

		return
	}

	if len(files) == 0 && len(problems) == 0 {
		if runErr != nil {
			events.Note(ctx, events.NoteWarn, "test_reports: "+strings.Join(globs, ", ")+" matched no file, so there are no test results for this step")
		}

		return
	}

	summary, parseProblems := summarizeReports(files)

	for _, problem := range append(problems, parseProblems...) {
		events.Note(ctx, events.NoteWarn, "test_reports: "+problem)
	}

	if summary.Reports > 0 {
		events.TestsNote(ctx, summary)
	}
}

// reportFile is one matched report as it arrived.
type reportFile struct {
	name string
	data []byte
}

// fetchReports runs reportScript where the step ran and splits what it printed. The read runs with the step's own privileges in its own container or fence, so a symlink can reach nothing the command could not have printed to its log; the script refuses them anyway, so a report is always a file the step wrote under its directory.
func fetchReports(ctx context.Context, runner shell.Runner, globs []string) ([]reportFile, []string, error) {
	token := rand.Text()

	res, err := runner.WithLabel("").Exec(shell.ReadOnly(ctx), shell.Command{Script: reportScript(globs, token), Capture: true, Limit: maxReportBytes, ExitAsData: true})
	if err != nil {
		return nil, nil, fmt.Errorf("%w", err)
	}

	// Before the trailer is missed for size: a script that could not run (no sh or head in the image) prints no trailer either.
	if res.Code != 0 {
		return nil, nil, fmt.Errorf("the read exited %d: %s", res.Code, strings.TrimSpace(res.Stderr))
	}

	var problems []string

	listing, complete := strings.CutSuffix(res.Stdout, "\x00"+token+"\x00")
	if !complete {
		problems = append(problems, fmt.Sprintf("the reports are over %d MB together; the last one read was cut and is skipped", maxReportBytes>>20))
	}

	entries := strings.Split(listing, "\x00"+token+" ")[1:]
	if !complete && len(entries) > 0 {
		entries = entries[:len(entries)-1]
	}

	seen := map[string]bool{}
	files := make([]reportFile, 0, len(entries))

	for _, entry := range entries {
		name, data, _ := strings.Cut(entry, "\x00")

		if seen[name] {
			continue
		}

		if len(files) == maxReportFiles {
			problems = append(problems, fmt.Sprintf("more than %d reports matched; only the first %d were read", maxReportFiles, maxReportFiles))

			break
		}

		if len(data) > maxReportFileBytes {
			problems = append(problems, fmt.Sprintf("%s is over %d MB and was not read", name, maxReportFileBytes>>20))
			seen[name] = true

			continue
		}

		seen[name] = true
		files = append(files, reportFile{name: name, data: []byte(data)})
	}

	return files, problems, nil
}

// reportScript prints, for each regular file the globs match under the working directory, NUL, token, a space, its name, NUL and its bytes, and ends with NUL, token, NUL. Framed by a token minted after the command ended rather than by byte counts, because the secret scrubber rewrites bytes, and the capture's bound cuts them, and either breaks a count; a report cannot forge a token it never saw. head -c bounds each file at the source, one byte over the limit so an oversized file is told from one exactly at it.
func reportScript(globs []string, token string) string {
	return `TOKEN=` + token + `
root=$(pwd -P) || exit 1
n=0
for f in ` + shellGlobs(globs) + `; do
  [ -f "$f" ] && [ ! -L "$f" ] || continue
  case $f in */*) d=${f%/*} ;; *) d=. ;; esac
  d=$(cd -P -- "$d" && pwd -P) || continue
  case "$d/" in "$root"/*) ;; *) continue ;; esac
  n=$((n+1))
  [ "$n" -le ` + strconv.Itoa(maxReportFiles+1) + ` ] || break
  printf '\000%s %s\000' "$TOKEN" "$f"
  head -c ` + strconv.Itoa(maxReportFileBytes+1) + ` < "$f"
done
printf '\000%s\000' "$TOKEN"`
}

// shellGlobs is each glob as a sh word that expands it: every byte quoted but * and ?, which config.TestReportGlobValid has made the only wildcards a glob can hold.
func shellGlobs(globs []string) string {
	words := make([]string, 0, len(globs))

	for _, glob := range globs {
		var word, literal strings.Builder

		flush := func() {
			if literal.Len() > 0 {
				word.WriteString("'" + strings.ReplaceAll(literal.String(), "'", `'\''`) + "'")
				literal.Reset()
			}
		}

		for _, r := range path.Clean(glob) {
			if r == '*' || r == '?' {
				flush()
				word.WriteRune(r)

				continue
			}

			literal.WriteRune(r)
		}

		flush()
		words = append(words, word.String())
	}

	return strings.Join(words, " ")
}

// summarizeReports merges files in name order, so the failures kept do not depend on the order a shell listed them. A file that is not a report adds nothing and is named among the problems.
func summarizeReports(files []reportFile) (events.TestSummary, []string) {
	slices.SortFunc(files, func(a, b reportFile) int { return strings.Compare(a.name, b.name) })

	var (
		summary  events.TestSummary
		problems []string
	)

	for _, file := range files {
		one, err := parseJUnit(file.data)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s is not a JUnit XML report (%v); its tests are not counted", file.name, err))

			continue
		}

		summary.Reports += one.Reports
		summary.Tests += one.Tests
		summary.Failed += one.Failed
		summary.Skipped += one.Skipped
		summary.Seconds += one.Seconds
		summary.Failures = append(summary.Failures, one.Failures[:min(len(one.Failures), events.MaxTestFailures-len(summary.Failures))]...)
	}

	return summary, problems
}

// openCase is the testcase being read.
type openCase struct {
	events.TestCase

	failed, skipped bool
	attrMessage     string
	body            strings.Builder
	inBody          bool
}

// junitParser is one report's walk: the suites it is inside, the case it is in, and what it has counted.
type junitParser struct {
	summary events.TestSummary
	suites  []string
	current *openCase
	depth   int
}

// parseJUnit counts one report from its <testcase> elements, never its suites' attributes: those are the producer's claim, and a merged or hand-edited file can disagree with what it lists. Streamed, so a thirty-thousand-case file is never held as a tree.
func parseJUnit(data []byte) (events.TestSummary, error) {
	decoder := xml.NewDecoder(bytes.NewReader(sanitizeXML(data)))

	var parser junitParser

	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return events.TestSummary{}, fmt.Errorf("%w", err)
		}

		err = parser.take(token)
		if err != nil {
			return events.TestSummary{}, err
		}
	}

	if parser.depth != 0 || parser.summary.Reports == 0 {
		return events.TestSummary{}, errors.New("it holds no <testsuites> or <testsuite>")
	}

	return parser.summary, nil
}

// take folds one token in. Reports counts root elements seen, so a document with none is told from an empty report.
func (p *junitParser) take(token xml.Token) error {
	switch token := token.(type) {
	case xml.StartElement:
		return p.enter(token)
	case xml.EndElement:
		p.depth--
		p.close(token)
	case xml.CharData:
		if p.current != nil && p.current.inBody && p.current.body.Len() < 2*events.MaxTestMessageBytes {
			p.current.body.Write(token)
		}
	}

	return nil
}

func (p *junitParser) enter(token xml.StartElement) error {
	p.depth++
	if p.depth > maxReportDepth {
		return errReportTooDeep
	}

	if p.depth == 1 && token.Name.Local != "testsuites" && token.Name.Local != "testsuite" {
		return fmt.Errorf("its root is <%s>, not <testsuites> or <testsuite>", token.Name.Local)
	}

	p.summary.Reports = 1
	p.open(token)

	return nil
}

func (p *junitParser) open(token xml.StartElement) {
	switch token.Name.Local {
	case "testsuite":
		p.suites = append(p.suites, attr(token, "name"))
	case "testcase":
		suite := attr(token, "classname")
		if suite == "" && len(p.suites) > 0 {
			suite = p.suites[len(p.suites)-1]
		}

		p.current = &openCase{TestCase: events.TestCase{Name: attr(token, "name"), Suite: suite, Seconds: seconds(attr(token, "time"))}}
	case "failure", "error":
		if p.current != nil {
			p.current.failed = true
			p.current.inBody = true
			p.current.attrMessage = cmp.Or(p.current.attrMessage, attr(token, "message"))
		}
	case "skipped":
		if p.current != nil {
			p.current.skipped = true
		}
	}
}

func (p *junitParser) close(token xml.EndElement) {
	switch token.Name.Local {
	case "testsuite":
		p.suites = p.suites[:max(len(p.suites)-1, 0)]
	case "failure", "error":
		if p.current != nil {
			p.current.inBody = false
		}
	case "testcase":
		if p.current != nil {
			p.count(p.current)
		}

		p.current = nil
	}
}

func (p *junitParser) count(finished *openCase) {
	p.summary.Tests++
	p.summary.Seconds += finished.Seconds

	switch {
	case finished.failed:
		p.summary.Failed++

		if len(p.summary.Failures) < events.MaxTestFailures {
			finished.Message = failureMessage(finished.attrMessage, finished.body.String())
			p.summary.Failures = append(p.summary.Failures, finished.TestCase)
		}
	case finished.skipped:
		p.summary.Skipped++
	}
}

// failureMessage is what a reader is shown of a failure: its body, which most producers fill with the assertion and a trace, led by the message attribute when the body does not already say it.
func failureMessage(attrMessage, body string) string {
	attrMessage, body = strings.TrimSpace(attrMessage), strings.TrimSpace(body)

	switch {
	case body == "":
		return attrMessage
	case attrMessage == "" || strings.Contains(body, attrMessage):
		return body
	default:
		return attrMessage + "\n" + body
	}
}

func attr(token xml.StartElement, name string) string {
	for _, a := range token.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}

	return ""
}

// seconds reads a time attribute; anything that is not a finite, non-negative number of seconds is none.
func seconds(raw string) float64 {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || value < 0 || math.IsInf(value, 0) || math.IsNaN(value) {
		return 0
	}

	return value
}

// illegalCharRef is a character reference to a control character XML 1.0 forbids, which encoding/xml refuses outright.
var illegalCharRef = regexp.MustCompile(`&#(?:[xX]0*(?:[0-8bBcCeEfF]|1[0-9a-fA-F])|0*(?:[0-8]|1[124-9]|2[0-9]|3[01]));`)

// sanitizeXML makes a report encoding/xml will read: invalid UTF-8 becomes U+FFFD and the control characters XML forbids are dropped, escape sequences whole. A test runner writing colour codes into a report is common, and encoding/xml would otherwise refuse the whole file over one of them.
func sanitizeXML(data []byte) []byte {
	text := illegalCharRef.ReplaceAllString(strings.ToValidUTF8(string(data), "\uFFFD"), "")

	var out bytes.Buffer

	out.Grow(len(text))

	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		i += size

		switch {
		case r == 0x1b:
			i = events.SkipEscape(text, i)
		case r < 0x20 && r != '\t' && r != '\n' && r != '\r', r == 0xFFFE, r == 0xFFFF:
		default:
			out.WriteString(text[i-size : i])
		}
	}

	return out.Bytes()
}
