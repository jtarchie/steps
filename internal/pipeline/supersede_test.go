package pipeline

import (
	"errors"
	"reflect"
	"testing"

	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/store"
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

// Two pushes landing in one tick: the cause names the one that will build, not the one dropped behind it.
func TestASupersededRunIsNamedForTheNewestOfItsGroup(t *testing.T) {
	t.Parallel()

	candidates := []map[string]any{
		{"number": "7", "sha": "a"},
		{"number": "7", "sha": "b"},
		{"number": "8", "sha": "c"},
		{"number": "7", "sha": "d"},
	}
	orders := map[store.VersionKey]int64{}

	for i, order := range []int64{1, 2, 3, 4} {
		key, _ := encodeVersion(candidates[i])
		orders[key] = order
	}

	newer, found := newestInGroupAfter(candidates, orders, 1, "number", `"7"`)
	if want, _ := encodeVersion(candidates[3]); !found || newer != want {
		t.Errorf("newestInGroupAfter = %s, %v; want %s, the newest push to 7", newer, found, want)
	}

	if _, found := newestInGroupAfter(candidates, orders, 4, "number", `"7"`); found {
		t.Error("the newest push of a group was found superseded by nothing newer")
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
