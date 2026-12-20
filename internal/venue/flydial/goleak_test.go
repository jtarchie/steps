package flydial

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain holds the package to the no-leaked-goroutines rule: a tunnel runs wireguard-go's device workers and gVisor's netstack, and a Close that left either alive would strand them for the life of the process.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
