package pipeline

import (
	"errors"
	"reflect"
	"testing"

	"github.com/jtarchie/steps/internal/outcome"
)

func TestNewestPerGroupKeepsTheLastOfEachGroupInBuildOrder(t *testing.T) {
	t.Parallel()

	waiting := []map[string]any{
		{"number": "1", "sha": "a"},
		{"number": "2", "sha": "b"},
		{"sha": "nogroup1"},
		{"number": "1", "sha": "c"},
		{"number": 1.0, "sha": "d"},
		{"sha": "nogroup2"},
		{"number": nil, "sha": "e"},
	}

	kept, dropped := newestPerGroup(waiting, "number")

	want := waiting[1:]

	if !reflect.DeepEqual(kept, want) || dropped != 1 {
		t.Errorf("newestPerGroup = %v (dropped %d), want %v (dropped 1): pr 1@a alone is replaced; a version without the field, and the number 1 against the string, are no group of it", kept, dropped, want)
	}
}

// Wrapping the caller's abort is what keeps the scheduler finalizing the run as stopped rather than leaving it for a restart.
func TestASupersededCauseIsBothSupersededAndTheAbort(t *testing.T) {
	t.Parallel()

	abort := errors.New("aborted on request")
	cause := &Superseded{Reason: `pr number="7": newer version {"sha":"b2"}`, Abort: abort}

	if !errors.Is(cause, outcome.ErrSuperseded) || !errors.Is(cause, abort) {
		t.Errorf("%v is not both superseded and the abort", cause)
	}
}
