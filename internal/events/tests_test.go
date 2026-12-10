package events

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTestSummaryLineIsWhatATerminalPrints(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		summary TestSummary
		want    string
	}{
		{TestSummary{Tests: 1298, Failed: 2, Skipped: 12, Reports: 3}, "tests: 2 of 1,298 failed (3 reports)"},
		{TestSummary{Tests: 412, Skipped: 3, Reports: 1}, "tests: 409 of 412 passed (1 report)"},
		{TestSummary{Reports: 2}, "tests: none ran (2 reports)"},
	} {
		if got := tc.summary.Line(); got != tc.want {
			t.Errorf("Line() = %q, want %q", got, tc.want)
		}
	}
}

// TestEncodeTestsFitsTheColumnThatKeepsIt: run_events cuts a column at 64 KB without regard to JSON, so a summary whose escaping grew it past that would decode to nothing after a reload. The worst case is every byte escaped: quotes and backslashes in every name and message.
func TestEncodeTestsFitsTheColumnThatKeepsIt(t *testing.T) {
	t.Parallel()

	worst := TestSummary{Tests: 30000, Failed: 312, Reports: 16}
	for range MaxTestFailures {
		worst.Failures = append(worst.Failures, TestCase{
			Name:    strings.Repeat(`"\`, maxTestNameBytes),
			Suite:   strings.Repeat(`<é>`, maxTestNameBytes),
			Message: strings.Repeat(`"\<`, MaxTestMessageBytes),
		})
	}

	encoded := EncodeTests(worst)
	if len(encoded) > maxTestSummaryBytes {
		t.Fatalf("encoded %d bytes, over %d", len(encoded), maxTestSummaryBytes)
	}

	got, ok := DecodeTests(encoded)
	if !ok || got.Failed != 312 || got.Tests != 30000 || len(got.Failures) != MaxTestFailures {
		t.Fatalf("decoded ok=%v failed=%d tests=%d kept=%d; want the totals whole and every case kept", ok, got.Failed, got.Tests, len(got.Failures))
	}

	if message := got.Failures[0].Message; message == "" || len(message) >= MaxTestMessageBytes {
		t.Errorf("the message is %d bytes; want it shortened to make room, not dropped", len(message))
	}

	if small := EncodeTests(TestSummary{Tests: 2, Failed: 1, Failures: []TestCase{{Name: "a<b"}}}); !strings.Contains(small, `"a<b"`) {
		t.Errorf("a small summary was shortened or HTML-escaped: %s", small)
	}
}

func TestCleanTestMessageKeepsWhatAReaderCanRead(t *testing.T) {
	t.Parallel()

	if got := CleanTestMessage("\x1b[31mred\x1b[0m\r\nnext\x07 \x1b(Blink\u202e"); got != "red\nnext Blink" {
		t.Errorf("CleanTestMessage = %q", got)
	}

	long := CleanTestMessage(strings.Repeat("é", MaxTestMessageBytes))
	if len(long) > MaxTestMessageBytes || !utf8.ValidString(long) || len(long) < MaxTestMessageBytes-1 {
		t.Errorf("a long message was cut to %d bytes (valid UTF-8: %v)", len(long), utf8.ValidString(long))
	}
}

func TestDecodeTestsRefusesWhatIsNotASummary(t *testing.T) {
	t.Parallel()

	if _, ok := DecodeTests("{cut"); ok {
		t.Error("a cut document decoded")
	}

	got, ok := DecodeTests(`{"tests":-5,"failed":1,"failures":[{"name":"x\u001b[31m"}]}`)
	if !ok || got.Tests != 0 || got.Failures[0].Name != "x[31m" {
		t.Errorf("decoded %+v", got)
	}
}
