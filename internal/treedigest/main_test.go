package treedigest_test

import (
	"os"
	"testing"

	"github.com/jtarchie/steps/internal/testdocker"
)

// TestMain takes back every container and volume the docker tests labelled, and fails the run on one it cannot (#330).
func TestMain(m *testing.M) {
	os.Exit(testdocker.Sweeping(m, os.Stderr).Run())
}
