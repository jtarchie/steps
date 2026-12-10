package markup

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain enforces that no goroutines leak from markup tests. One third-party exception, bounded rather than leaked: chroma's lexers match with regexp2, whose match-timeout support runs a shared background clock that exits on its own about a second after the last match (fastclock.go, regexp2 v2.13.1) and has no handle to close it sooner. Re-check when regexp2 moves past v2.13.1.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m,
		goleak.IgnoreAnyFunction("github.com/dlclark/regexp2/v2.runClock"),
	)
}
