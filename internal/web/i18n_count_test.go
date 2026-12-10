package web

import "testing"

// TestAPluralCountGroupsOnlyWhereItAsks: %s on a plural's count writes it as the page writes a suite's size, and every form that said %d before still prints bare digits.
func TestAPluralCountGroupsOnlyWhereItAsks(t *testing.T) {
	t.Parallel()

	loc := englishLocale()

	if got := loc.count("step.tests.failed", 1298, "2"); got != "2 of 1,298 tests failed" {
		t.Errorf("grouped count = %q", got)
	}

	if got := loc.count("step.tests.failed", 1, "1"); got != "1 of 1 test failed" {
		t.Errorf("singular = %q", got)
	}

	if got := loc.count("step.cells", 1298); got != "1298 steps" {
		t.Errorf("a %%d count = %q", got)
	}
}
