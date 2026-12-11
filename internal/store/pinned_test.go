package store

import (
	"slices"
	"testing"
)

// TestPinnedVersionsMatchesAsTheGetDoes: a pin is text and a version may hold a number, so a wide id must match by its exact digits, and a version missing a pinned field is not pinned.
func TestPinnedVersionsMatchesAsTheGetDoes(t *testing.T) {
	t.Parallel()

	versions := []VersionKey{
		`{"id":12345678901234567890,"ref":"a"}`,
		`{"id":2,"ref":"b"}`,
		`{"ref":"c"}`,
		`{"id":3,"ref":"d"}`,
	}

	got, err := PinnedVersions(versions, []string{`{"id":"12345678901234567890"}`, `{"ref":"d","id":"3"}`})
	if err != nil {
		t.Fatal(err)
	}

	if want := []VersionKey{versions[0], versions[3]}; !slices.Equal(got, want) {
		t.Errorf("PinnedVersions = %v, want %v", got, want)
	}

	_, err = PinnedVersions(versions, []string{`not json`})
	if err == nil {
		t.Error("an unreadable pin must refuse the prune rather than spare nothing")
	}
}

// TestHeldVersionsKeepsWhatTheGetWouldTake: a standing pin keeps the one version its get selects, the newest it matches, so --pin branch=main on a daemon does not hold every main build past the cap; and a pin naming a resource keeps nothing of another's.
func TestHeldVersionsKeepsWhatTheGetWouldTake(t *testing.T) {
	t.Parallel()

	versions := []VersionKey{
		`{"branch":"main","sha":"a"}`,
		`{"branch":"main","sha":"b"}`,
		`{"branch":"dev","sha":"c"}`,
	}

	got, err := HeldVersions(versions, []HeldPin{
		{Fields: map[string]string{"branch": "main"}},
		{Resource: "other", Fields: map[string]string{"sha": "c"}},
	}, "repo")
	if err != nil {
		t.Fatal(err)
	}

	if want := []VersionKey{versions[1]}; !slices.Equal(got, want) {
		t.Errorf("HeldVersions = %v, want %v", got, want)
	}
}
