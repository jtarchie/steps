package testpostgres

import (
	"os"
	"testing"
)

// TestMain drops the run's skip marker: this package's own tests fake unavailable servers on purpose, and a marker written by one would tell the commit stamp the whole Postgres tier skipped.
func TestMain(m *testing.M) {
	_ = os.Unsetenv(unavailableMarkerEnv)

	os.Exit(m.Run())
}
