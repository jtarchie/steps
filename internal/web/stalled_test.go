package web

import (
	"testing"
	"time"
)

func TestAStallBeforeTodayCarriesItsDate(t *testing.T) {
	t.Parallel()

	at := func(since time.Time) string {
		return stalledOf(&Pipeline{Stalled: func(string) (string, time.Time, bool) { return "box", since, true }}, "feed").At
	}

	now := time.Now()
	if got, want := at(now), now.Local().Format("15:04"); got != want {
		t.Errorf("a stall today reads %q, want %q", got, want)
	}

	earlier := now.AddDate(0, 0, -2)
	if got, want := at(earlier), earlier.Local().Format("Jan 2 15:04"); got != want {
		t.Errorf("a stall two days ago reads %q, want %q", got, want)
	}
}
