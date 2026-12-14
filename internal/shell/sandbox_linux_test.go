package shell

import (
	"errors"
	"testing"
)

// A test binary never registers; SandboxAvailable refusing too is what lets a default-fenced guard degrade rather than error.
func TestLandlockRefusesAnUnregisteredBinary(t *testing.T) {
	t.Parallel()

	_, err := landlockBox{}.command(sandboxPolicy{network: true}, []string{"sh", "-c", ":"})
	if !errors.Is(err, errNoSandboxHelper) {
		t.Errorf("command = %v; want errNoSandboxHelper", err)
	}

	err = SandboxAvailable()
	if !errors.Is(err, errNoSandboxHelper) {
		t.Errorf("SandboxAvailable = %v; want errNoSandboxHelper", err)
	}
}
