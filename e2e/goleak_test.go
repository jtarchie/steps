package e2e

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/outcome"
	"github.com/jtarchie/steps/internal/testdocker"
	"go.uber.org/goleak"
)

// TestMain enforces that no goroutines leak from the root package's e2e
// tests, which drive the full CLI stack: workspaces, agent conversations,
// resource fetches, and (opt-in) Docker backends. A leak here usually
// means a spawned process, watcher, or HTTP client wasn't shut down before
// the test returned.
//
// streamableServerConn.Read is ignored: it's the go-sdk's server-side
// streamable-HTTP read loop, which does not exit when a client sends the
// session-termination DELETE (verified in isolation, both with and without
// the client's standalone SSE stream — go-sdk@v1.7.0; still seen at v1.8.0, no fix in a later
// release as of this writing). Not steps' leak to fix.
//
// regexp2's runClock is ignored for the reason internal/web's TestMain sets
// out in full: chroma's lexers match with regexp2, whose match-timeout support
// runs a shared background clock that exits on its own about a second after
// the last match, with no handle to close it sooner. It reaches this package
// through the /p/:pipeline/config/:sha page, which highlights a recorded
// configuration. Re-verified against regexp2 v2.13.1: runClock still loops only
// while current <= clockEnd and clears running on the way out (fastclock.go).
func TestMain(m *testing.M) {
	// Before any setup: a re-executed helper that reached m.Run would rerun the suite and fork-bomb the machine.
	if served, err := cli.SandboxHelperMain(os.Args); served {
		fmt.Fprintf(os.Stderr, "e2e: sandbox helper: %v\n", err)
		os.Exit(outcome.ExitCode(err))
	}

	if os.Getenv(noReentryEnv) != "" {
		fmt.Fprintf(os.Stderr, "e2e: this test binary was re-executed as %q, not as the sandbox helper; refusing to rerun the suite\n", os.Args[1:])
		os.Exit(97)
	}

	// Process-wide rather than a t.Setenv per test, because t.Setenv is what
	// forbids t.Parallel — and the doc corpus pays for that ~400 times over,
	// serially, for four variables every one of them sets to the same dummy
	// string. Nothing here reads a real credential: the fake provider ignores
	// the key and asserts only that one was sent, so the value carries no
	// information and no test wants a different one. A test that does want a
	// different value still calls t.Setenv and stays serial, which is the
	// same bargain it made before.
	for key, value := range map[string]string{
		// One docker+ cache namespace per test process: other packages and other checkouts share the daemon.
		"STEPS_TEST_CACHE_NAMESPACE": strconv.Itoa(os.Getpid()) + "-",
		"STEPS_TEST_AGENT_API_KEY":   "test-key",
		// The fake Slack takes any token; a test about WHICH variable is read sets one of its own with another value.
		"SLACK_BOT_TOKEN":    "xoxb-fake",
		"OPENROUTER_API_KEY": "test-key-not-used-for-any-call",
		"OPENCODE_API_KEY":   "test-key-not-used-for-any-call",
		"ANTHROPIC_API_KEY":  "test-key-not-used-for-any-call",
		// The fake GitHub answers to exactly this token, so a doc example and an
		// e2e test reach it without a t.Setenv each.
		"GH_TOKEN": fakeGitHubToken,
		// The fake Linear answers to exactly this key, for the same reason.
		"LINEAR_API_KEY": fakeLinearKey,
		// The MinIO an s3 test starts answers to exactly this login.
		"STEPS_TEST_S3_KEY":    minioKey,
		"STEPS_TEST_S3_SECRET": minioSecret,
	} {
		err := os.Setenv(key, value)
		if err != nil {
			panic(err)
		}
	}

	options := []goleak.Option{
		goleak.IgnoreTopFunction("github.com/modelcontextprotocol/go-sdk/mcp.(*streamableServerConn).Read"),
		goleak.IgnoreAnyFunction("github.com/dlclark/regexp2/v2.runClock"),
	}

	// The cloud SDKs' pooled keep-alive connections, and only when the
	// real-AWS or real-GCP tests are the ones running, or the artifact bench's
	// S3 client is — see internal/venue/ssmdial for the full note. Every other
	// run keeps the strict check.
	if os.Getenv("STEPS_TEST_AWS_INSTANCE") != "" || os.Getenv("STEPS_TEST_GCP_INSTANCE") != "" || os.Getenv("STEPS_BENCH_ARTIFACTS") != "" || os.Getenv("STEPS_TEST_FLY_ORG") != "" {
		options = append(options,
			goleak.IgnoreAnyFunction("net/http/internal/http2.(*clientConnReadLoop).run"),
			goleak.IgnoreTopFunction("net/http.(*persistConn).readLoop"),
			goleak.IgnoreTopFunction("net/http.(*persistConn).writeLoop"),
			goleak.IgnoreAnyFunction("internal/poll.runtime_pollWait"))
	}

	// The test postgres, if a test started one. goleak.Cleanup
	// replaces the exit, so it exits.
	options = append(options, goleak.Cleanup(func(code int) {
		stopPostgresE2E()
		os.Exit(code)
	}))

	goleak.VerifyTestMain(testdocker.Sweeping(m, os.Stderr), options...)
}
