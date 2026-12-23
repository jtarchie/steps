package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
)

// A stand-in for the `claude` binary, so the CLI-agent path can be exercised
// end to end without a real coding-agent CLI (or a real model, or a network).
//
// It is a shell script the test's own invocations run in place of claude (see withFakeClaude), following internal/shell's writeFakeDocker.
// The one thing to know about writing scripts for it: the driver hands the
// subprocess shell.HostEnv(), an allowlist that carries no FAKE_* variables —
// so a fixture cannot be passed in through the environment the way
// writeFakeDocker passes one. Everything the script needs is baked into its
// text as an absolute path instead.

// fakeCLI is a fake coding-agent CLI, plus the files it
// records what it was asked to do into.
type fakeCLI struct {
	// dir holds one argv-<pid> and one prompt-<pid> file per invocation.
	// Per-invocation rather than one shared log, because concurrent cells
	// (across: with max_in_flight:) run several children at once and two
	// appends to the same file can interleave mid-line.
	dir string
}

// writeFakeClaude installs a fake `claude` for t's invocations whose body is the given
// shell script. The body writes the CLI's stream-json transcript to stdout;
// argv and stdin capture are already handled around it.
func writeFakeClaude(t *testing.T, body string) fakeCLI {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}

	dir := t.TempDir()
	records := t.TempDir()
	claude := fakeCLI{dir: records}

	// Arguments separated by "|", newlines flattened: a plain "$*" would not
	// do, since --append-system-prompt carries the multi-line operating note
	// and would otherwise span lines.
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s|' "$@" | tr '\n' ' ' > %[1]q/argv-$$
cat > %[1]q/prompt-$$
%[2]s
`, records, body)

	path := filepath.Join(dir, "claude")

	err := os.WriteFile(path, []byte(script), 0o700) //nolint:gosec // a test stub must be executable
	if err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	fakeClaudes.Store(t.Name(), path)
	t.Cleanup(func() { fakeClaudes.Delete(t.Name()) })

	return claude
}

// fakeClaudes is each test's fake claude by test name, as captures is each test's stdout: a context value rather than an edited PATH, so a test with a fake runs beside the rest.
var fakeClaudes sync.Map //nolint:gochecknoglobals // keyed per test, so it is shared by nobody

// withFakeClaude is ctx running t's fake claude (its own, or the test it is a subtest of) wherever the pipeline names claude.
func withFakeClaude(ctx context.Context, t *testing.T) context.Context {
	t.Helper()

	path, ok := nearest(&fakeClaudes, t.Name())
	if !ok {
		return ctx
	}

	binary, _ := path.(string)

	return config.WithCLIBinary(ctx, "claude", binary)
}

// records returns the contents of every file matching prefix, one per
// invocation, in the order they were written so a sequential test reads them
// in a stable order. Concurrent invocations have no meaningful order, so tests
// over those must assert on the SET rather than on positions.
//
// By write time, not by name: a record is named for its pid, and pids are not ordered — a busy machine wraps them, and "argv-100123" sorts before "argv-99247".
func (c fakeCLI) records(t *testing.T, prefix string) []string {
	t.Helper()

	paths, err := filepath.Glob(filepath.Join(c.dir, prefix+"-*"))
	if err != nil {
		t.Fatalf("globbing %s records: %v", prefix, err)
	}

	written := make(map[string]time.Time, len(paths))

	for _, path := range paths {
		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Fatalf("stat %s: %v", path, statErr)
		}

		written[path] = info.ModTime()
	}

	sort.SliceStable(paths, func(i, j int) bool { return written[paths[i]].Before(written[paths[j]]) })

	out := make([]string, 0, len(paths))
	for _, path := range paths {
		out = append(out, readFileString(t, path))
	}

	return out
}

// argv returns the argument vector of the nth (1-indexed) invocation.
func (c fakeCLI) argv(t *testing.T, n int) string {
	t.Helper()

	argvs := c.records(t, "argv")
	if n > len(argvs) {
		t.Fatalf("the fake claude ran %d times, wanted invocation %d", len(argvs), n)
	}

	return argvs[n-1]
}

// prompt returns the stdin of the nth (1-indexed) invocation.
func (c fakeCLI) prompt(t *testing.T, n int) string {
	t.Helper()

	prompts := c.records(t, "prompt")
	if n > len(prompts) {
		t.Fatalf("the fake claude ran %d times, wanted invocation %d", len(prompts), n)
	}

	return prompts[n-1]
}

// invocations reports how many times the fake CLI ran.
func (c fakeCLI) invocations(t *testing.T) int {
	t.Helper()

	return len(c.records(t, "argv"))
}

// cliInitEvent is the system/init event a well-behaved CLI reports at the
// start of its stream, carrying exactly the tools it will use — the
// attestation surface (see internal/agent/cliattest.go). tools are the exact
// strings the init event should report, i.e. already in the CLI's own
// namespace (mcp__steps__read_file, not read_file), since that is what a real
// `--tools "" --allowedTools mcp__steps__...` session reports.
//
// Since issue #100, every fake script that reaches a result event a step's
// attestation is enabled for must emit this first, or the step fails with
// "the cli finished without ever reporting a system/init event".
func cliInitEvent(tools ...string) string {
	quoted := make([]string, len(tools))
	for i, tool := range tools {
		quoted[i] = fmt.Sprintf("%q", tool)
	}

	return fmt.Sprintf(`{"type":"system","subtype":"init","tools":[%s]}`, strings.Join(quoted, ","))
}

// cliResultEvent is the terminal event of a CLI transcript, as a shell-safe
// single line.
func cliResultEvent(text string, turns int) string {
	return fmt.Sprintf(
		`{"type":"result","subtype":"success","result":%q,"num_turns":%d,"is_error":false,"usage":{"input_tokens":100,"output_tokens":20}}`,
		text, turns)
}

// cliToolUseEvent is an assistant turn calling one tool.
func cliToolUseEvent(id, name, argsJSON string) string {
	return fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":%q,"name":%q,"input":%s}]}}`, id, name, argsJSON)
}

// cliForkStartedEvent is what the CLI prints when a typed slash command
// (`/code-review`) runs as a forked subagent: no tool_use_id, because no tool
// call started it, and nothing the fork does reaches stdout after it. Printed
// BEFORE init, which is where the real CLI puts it.
func cliForkStartedEvent(id, description, prompt string) string {
	return fmt.Sprintf(
		`{"type":"system","subtype":"task_started","task_id":%q,"description":%q,"prompt":%q,"is_backgrounded":false,"skip_transcript":true}`,
		id, description, prompt)
}

// cliForkFinishedEvent closes the fork cliForkStartedEvent opened.
func cliForkFinishedEvent(id, summary string) string {
	return fmt.Sprintf(`{"type":"system","subtype":"task_notification","task_id":%q,"status":"completed","summary":%q,"skip_transcript":true}`,
		id, summary)
}

// callBridgeScript is shell that calls one tool on the steps MCP bridge,
// reading the bridge's URL and bearer token out of the --mcp-config file the
// driver generated. It is how a fake CLI reaches a tool the parent process
// serves — the same round trip the real CLI makes, minus its own model.
//
// Stateless bridge, so this is a single POST: no initialize handshake, no
// session header to carry. The Authorization header is not optional — the
// bridge rejects an unauthenticated caller, which is what stops any other
// local process from running this step's tools.
func callBridgeScript(tool, argsJSON string) string {
	return captureBridgeScript("/dev/null", tool, argsJSON)
}

// captureBridgeScript is callBridgeScript with the tool's ANSWER kept, written
// to dest. A test that only needs the side effect uses callBridgeScript; one
// asserting on what the parent's own implementation returned — where it ran,
// what it read — needs the response body, and the fake CLI has nowhere else to
// put it (the driver hands it shell.HostEnv(), so nothing can be passed back
// out through the environment).
func captureBridgeScript(dest, tool, argsJSON string) string {
	return fmt.Sprintf(`
config=$(echo "$*" | tr ' ' '\n' | grep -A0 'steps-cli-mcp' | head -1)
url=$(sed 's/.*"url":"\([^"]*\)".*/\1/' "$config")
token=$(sed 's/.*"Authorization":"Bearer \([^"]*\)".*/\1/' "$config")
curl -sS -X POST "$url" \
  -H "Authorization: Bearer $token" \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}' > %[3]q
`, tool, argsJSON, dest)
}

// cliErrorResultEvent is the terminal event of a run the CLI itself judged a
// failure. The real binary EXITS NONZERO when it emits one (verified: a
// max-turns stop exits 1), so the fake does too — a fake that exited 0 here
// would let a regression test pass on behavior the real CLI does not have.
func cliErrorResultEvent(subtype, message string) string {
	return fmt.Sprintf(
		`{"type":"result","subtype":%q,"result":"","num_turns":8,"is_error":true,"errors":[%q]}`,
		subtype, message)
}

// cliProviderErrorResultEvent is the terminal event of a run where the CLI's
// own loop ended on its own terms (subtype "success") despite is_error being
// set — a usage limit, with no errors[] entry, the limit sentence carried
// only in result. The raw event that produced issue #125 was never captured;
// this shape is the only one that reproduces `agent "x": success`. The fake
// exits 1, like the real CLI's other is_error results — the driver ignores
// the exit status once a result has arrived, so either value takes the same
// path. Callers embedding message in a single-quoted `echo` (writeFakeClaude
// scripts do) must keep it free of apostrophes, which would terminate the
// shell string early.
func cliProviderErrorResultEvent(message string) string {
	return fmt.Sprintf(
		`{"type":"result","subtype":"success","is_error":true,"result":%q,"num_turns":27,`+
			`"total_cost_usd":0.5,"usage":{"input_tokens":100,"output_tokens":20}}`,
		message)
}
