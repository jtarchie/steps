package agent

import (
	"os"
	"testing"

	"github.com/jtarchie/steps/internal/testdocker"
	"go.uber.org/goleak"
)

// TestMain enforces that no goroutines leak from agent tests. clibridge
// streams a CLI subprocess's stdout/stderr on background goroutines; tests
// driving it must let the process exit and those goroutines drain before
// the test returns.
//
// streamableServerConn.Read is ignored: it's the go-sdk's server-side
// streamable-HTTP read loop, which does not exit when a client sends the
// session-termination DELETE (verified in isolation, both with and without
// the client's standalone SSE stream — go-sdk@v1.7.0; still seen at v1.8.0, no fix in a later
// release as of this writing). Not steps' leak to fix.
//
// regexp2's runClock is ignored for the reason internal/web's TestMain gives: it is bounded, exiting once the last match timeout (runJSMatchTimeout) has passed.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(testdocker.Sweeping(m, os.Stderr), goleak.IgnoreTopFunction("github.com/modelcontextprotocol/go-sdk/mcp.(*streamableServerConn).Read"), goleak.IgnoreAnyFunction("github.com/dlclark/regexp2/v2.runClock"))
}
