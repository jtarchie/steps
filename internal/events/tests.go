package events

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NoteTests names the note a task's test_reports: summary is said with: Text is the line a terminal prints, Detail the TestSummary as JSON for a reader that draws it.
const NoteTests = "tests"

// The bounds on what one step's reports keep. Passed tests are counted and never listed, so the record is bounded however large the suite is.
const (
	MaxTestFailures     = 20
	MaxTestMessageBytes = 2048
	maxTestNameBytes    = 512
	minTestMessageBytes = 128
	// Below store.MaxEventTextBytes, which cuts the column blindly: a cut JSON document decodes to nothing.
	maxTestSummaryBytes = 60 << 10
)

// TestCase is one failing test as a reader is shown it.
type TestCase struct {
	Name    string  `json:"name"`
	Suite   string  `json:"suite,omitempty"`
	Seconds float64 `json:"seconds,omitempty"`
	Message string  `json:"message,omitempty"`
}

// TestSummary is what a step's test reports said, merged: true totals, and the first MaxTestFailures failing cases. Failed counts errors too: a test that could not run is not one that passed.
type TestSummary struct {
	Tests    int        `json:"tests"`
	Failed   int        `json:"failed"`
	Skipped  int        `json:"skipped"`
	Reports  int        `json:"reports"`
	Seconds  float64    `json:"seconds"`
	Failures []TestCase `json:"failures,omitempty"`
}

// Passed is every test that neither failed nor was skipped.
func (s TestSummary) Passed() int { return max(s.Tests-s.Failed-s.Skipped, 0) }

// Line is the summary as one terminal line.
func (s TestSummary) Line() string {
	reports := "1 report"
	if s.Reports != 1 {
		reports = Thousands(s.Reports) + " reports"
	}

	switch {
	case s.Tests == 0:
		return "tests: none ran (" + reports + ")"
	case s.Failed > 0:
		return "tests: " + Thousands(s.Failed) + " of " + Thousands(s.Tests) + " failed (" + reports + ")"
	default:
		return "tests: " + Thousands(s.Passed()) + " of " + Thousands(s.Tests) + " passed (" + reports + ")"
	}
}

// TestsNote says summary on the step ctx names.
func TestsNote(ctx context.Context, summary TestSummary) {
	note(ctx, Event{Status: NoteInfo, Text: summary.Line(), Name: NoteTests, Detail: EncodeTests(summary)})
}

// EncodeTests is summary as a tests note carries it, cleaned and shortened from the tail until it fits the column that stores it.
func EncodeTests(summary TestSummary) string {
	summary = cleanTests(summary)
	limit := MaxTestMessageBytes

	for {
		var out bytes.Buffer

		encoder := json.NewEncoder(&out)
		encoder.SetEscapeHTML(false)

		err := encoder.Encode(summary)
		if err != nil {
			return ""
		}

		if out.Len() <= maxTestSummaryBytes || len(summary.Failures) == 0 {
			return strings.TrimSpace(out.String())
		}

		// Messages give way before cases do: the names are the answer to "which test", and a shortened message still says why.
		if limit > minTestMessageBytes {
			limit /= 2

			for i := range summary.Failures {
				summary.Failures[i].Message = cutRunes(summary.Failures[i].Message, limit)
			}

			continue
		}

		summary.Failures = summary.Failures[:len(summary.Failures)-1]
	}
}

// cutRunes is text cut to at most limit bytes on a rune boundary.
func cutRunes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}

	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}

	return text[:limit]
}

// DecodeTests reads what EncodeTests wrote; anything unreadable is no summary, since it is shown and never acted on.
func DecodeTests(encoded string) (TestSummary, bool) {
	var summary TestSummary

	err := json.Unmarshal([]byte(encoded), &summary)
	if err != nil {
		return TestSummary{}, false
	}

	return cleanTests(summary), true
}

func cleanTests(summary TestSummary) TestSummary {
	summary.Tests, summary.Failed, summary.Skipped, summary.Reports = max(summary.Tests, 0), max(summary.Failed, 0), max(summary.Skipped, 0), max(summary.Reports, 0)
	summary.Seconds = max(summary.Seconds, 0)

	failures := make([]TestCase, 0, min(len(summary.Failures), MaxTestFailures))
	for _, failure := range summary.Failures[:min(len(summary.Failures), MaxTestFailures)] {
		failures = append(failures, TestCase{
			Name:    cleanFactText(failure.Name, maxTestNameBytes),
			Suite:   cleanFactText(failure.Suite, maxTestNameBytes),
			Seconds: max(failure.Seconds, 0),
			Message: CleanTestMessage(failure.Message),
		})
	}

	summary.Failures = failures

	return summary
}

// CleanTestMessage is a failure message as steps keeps it: valid UTF-8, terminal escapes and control characters but tab and newline gone, cut to MaxTestMessageBytes on a rune boundary. Escapes are dropped rather than drawn because a report is read as text, and a colour code in one is a test runner forgetting it was writing to a file.
func CleanTestMessage(text string) string {
	text = strings.ToValidUTF8(text, "�")
	text = strings.ReplaceAll(text, "\r\n", "\n")

	var out strings.Builder

	for i := 0; i < len(text) && out.Len() < MaxTestMessageBytes; {
		r, size := utf8.DecodeRuneInString(text[i:])
		i += size

		switch {
		case r == 0x1b:
			i = SkipEscape(text, i)
		case r == '\t' || r == '\n':
			out.WriteRune(r)
		case r == '\r':
			out.WriteByte('\n')
		case unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r):
		default:
			if out.Len()+size > MaxTestMessageBytes {
				return strings.TrimSpace(out.String())
			}

			out.WriteRune(r)
		}
	}

	return strings.TrimSpace(out.String())
}

// SkipEscape returns where the escape sequence whose ESC ends just before i ends: a CSI's final byte, or the one byte after any other.
func SkipEscape(text string, i int) int {
	if i >= len(text) || text[i] != '[' {
		return min(i+1, len(text))
	}

	for i++; i < len(text); i++ {
		if text[i] >= 0x40 && text[i] <= 0x7e {
			return i + 1
		}
	}

	return len(text)
}

// Thousands groups n's digits by three, as the run page writes a count.
func Thousands(n int) string {
	digits := strconv.Itoa(n)

	sign := ""
	if strings.HasPrefix(digits, "-") {
		sign, digits = "-", digits[1:]
	}

	var out strings.Builder

	out.WriteString(sign)

	for i, digit := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out.WriteByte(',')
		}

		out.WriteRune(digit)
	}

	return out.String()
}
