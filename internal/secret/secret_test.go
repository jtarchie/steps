package secret

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeOp behaves like `op read`: exit 1 for both a missing item and an expired session, told apart only by stderr.
func fakeOp(t *testing.T, items map[string]string) string {
	t.Helper()

	dir := t.TempDir()

	for path, value := range items {
		file := filepath.Join(dir, filepath.FromSlash(path))

		err := os.MkdirAll(filepath.Dir(file), 0o700)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(file, []byte(value), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

func resolverFor(t *testing.T, body string) *Resolver {
	t.Helper()

	resolver, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	return resolver
}

const opScript = `; if [ -f "$p" ]; then cat "$p"; elif [ -f "$(dirname "$p")/EXPIRED" ]; then echo "session expired" >&2; exit 1; else echo "isn't an item" >&2; exit 1; fi`

func opSource(dir, lookup string) string {
	return `
source:
  ci:
    command: p={{ printf "%s/%s" "` + dir + `" .path | shellquote }}` + opScript + `
    missing: exit_code == 1 && stderr contains "isn't an item"
    lookup:
` + lookup
}

func TestLookupFirstFoundWins(t *testing.T) {
	t.Parallel()

	dir := fakeOp(t, map[string]string{
		"deploy/gh_token":  "deploy-token\n",
		"shared/gh_token":  "shared-token",
		"shared/npm_token": "shared-npm",
	})

	resolver := resolverFor(t, opSource(dir, `
    - path: "{{ .pipeline }}/{{ .name }}"
    - path: release/{{ .name }}
      when: pipeline in ["deploy", "release"]
    - path: shared/{{ .name }}
`))

	for _, tc := range []struct {
		pipeline, name, want string
	}{
		{"deploy", "gh_token", "deploy-token"},
		{"docs", "gh_token", "shared-token"},
		{"deploy", "npm_token", "shared-npm"},
	} {
		value, err := resolver.Lookup(t.Context(), Ref{Pipeline: tc.pipeline, Source: "ci", Name: tc.name})
		if err != nil {
			t.Fatalf("%s/%s: %v", tc.pipeline, tc.name, err)
		}

		if value != tc.want {
			t.Errorf("%s/%s = %q, want %q", tc.pipeline, tc.name, value, tc.want)
		}
	}
}

// The reason missing: is required: an expired login must stop the build, not fall through to the shared credential.
func TestLookupStopsOnAFailureThatIsNotMissing(t *testing.T) {
	t.Parallel()

	dir := fakeOp(t, map[string]string{"deploy/EXPIRED": "", "shared/gh_token": "shared-token"})

	resolver := resolverFor(t, opSource(dir, `
    - path: deploy/{{ .name }}
    - path: shared/{{ .name }}
`))

	value, err := resolver.Lookup(t.Context(), Ref{Pipeline: "deploy", Source: "ci", Name: "gh_token"})
	if err == nil || !strings.Contains(err.Error(), "session expired") {
		t.Fatalf("Lookup = %q, %v; want the expired session reported", value, err)
	}
}

func TestLookupNotFoundNamesWhereItLooked(t *testing.T) {
	t.Parallel()

	resolver := resolverFor(t, opSource(fakeOp(t, nil), `
    - path: deploy/{{ .name }}
    - path: shared/{{ .name }}
      when: pipeline == "nobody"
`))

	_, err := resolver.Lookup(t.Context(), Ref{Pipeline: "deploy", Source: "ci", Name: "gh_token"})
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "deploy/gh_token") || strings.Contains(err.Error(), "shared/") {
		t.Fatalf("Lookup = %v; want ErrNotFound naming only the path tried", err)
	}
}

func TestLookupRefusesAnEmptyValueAndNeverPrintsStdout(t *testing.T) {
	t.Parallel()

	resolver := resolverFor(t, `
source:
  ci:
    command: printf ''
    lookup: [{path: x}]
  loud:
    command: echo the-value-itself; exit 3
    lookup: [{path: x}]
`)

	_, err := resolver.Lookup(t.Context(), Ref{Source: "ci", Name: "a"})
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("an empty value = %v, want refused", err)
	}

	_, err = resolver.Lookup(t.Context(), Ref{Source: "loud", Name: "a"})
	if err == nil || strings.Contains(err.Error(), "the-value-itself") {
		t.Errorf("a failed source = %v, want an error without its stdout", err)
	}
}

// A source that leaves a child holding stdout exited 0 all the same: os/exec's ErrWaitDelay is not a failed lookup, nor is the timeout lapsing while that child is waited out.
func TestLookupIgnoresABackgroundChildHoldingStdout(t *testing.T) {
	t.Parallel()

	pidFile := filepath.Join(t.TempDir(), "pid")

	resolver := resolverFor(t, `
source:
  ci:
    command: echo the-value; sleep 30 & echo $! > `+pidFile+`
    timeout: 1s
    lookup: [{path: x}]
`)

	t.Cleanup(func() {
		b, _ := os.ReadFile(pidFile) //nolint:gosec // a path this test made

		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			return
		}

		proc, err := os.FindProcess(pid)
		if err == nil {
			_ = proc.Kill()
		}
	})

	value, err := resolver.Lookup(t.Context(), Ref{Source: "ci", Name: "a"})
	if err != nil || value != "the-value" {
		t.Fatalf("Lookup = %q, %v; want the-value", value, err)
	}
}

func TestLookupGivesUpAtTheTimeout(t *testing.T) {
	t.Parallel()

	resolver := resolverFor(t, `
source:
  ci:
    command: sleep 30
    timeout: 200ms
    lookup: [{path: x}]
`)

	start := time.Now()

	_, err := resolver.Lookup(t.Context(), Ref{Source: "ci", Name: "a"})
	if err == nil || !strings.Contains(err.Error(), "gave up after 200ms") {
		t.Fatalf("Lookup = %v, want a timeout", err)
	}

	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("Lookup took %s; the source was not killed at its deadline", elapsed)
	}
}

func TestParseRefusals(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, body, want string }{
		{"unknown key", "source: {ci: {command: x, lookup: [{path: x}], mising: y}}", "mising"},
		{"no missing with two paths", "source: {ci: {command: x, lookup: [{path: a}, {path: b}]}}", "missing: is required"},
		{"no lookup", "source: {ci: {command: x}}", "lookup:"},
		{"no command", "source: {ci: {lookup: [{path: a}]}}", "command:"},
		{"bad when", "source: {ci: {command: x, lookup: [{path: a, when: 'env(\"HOME\")'}]}}", "when"},
		{"bad path field", "source: {ci: {command: x, lookup: [{path: '{{ .pipline }}'}]}}", "lookup[0].path"},
		{"bad source name", "source: {CI: {command: x, lookup: [{path: a}]}}", "lower-case"},
		{"no sources", "source: {}", "names no source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// A poll's cache answers within its window and asks again after it, so a rotated credential reaches the poller within one window.
func TestForChecksExpiresItsAnswers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	counter := filepath.Join(dir, "count")

	resolver := resolverFor(t, `
source:
  ci:
    command: echo x >> `+counter+`; echo value
    lookup: [{path: x}]
`)

	asks := func() int {
		body, _ := os.ReadFile(counter) //nolint:gosec // the test's own file

		return strings.Count(string(body), "x")
	}

	cache := resolver.ForChecks(100 * time.Millisecond)
	ref := Ref{Pipeline: "p", Source: "ci", Name: "a"}

	for range 3 {
		_, err := cache.Lookup(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
	}

	if asks() != 1 {
		t.Fatalf("the source ran %d times inside one window, want 1", asks())
	}

	time.Sleep(300 * time.Millisecond)

	_, _ = cache.Lookup(t.Context(), ref)

	if asks() != 2 {
		t.Errorf("the source ran %d times after the window, want 2", asks())
	}
}

// A lookup path is built from names a pipeline author chooses; one that climbs out of its segment would reach another pipeline's secrets.
func TestLookupRefusesANameThatLeavesItsSegment(t *testing.T) {
	t.Parallel()

	resolver := resolverFor(t, opSource(fakeOp(t, map[string]string{"prod/x": "prod"}), `
    - path: "{{ .pipeline }}/{{ .job }}/{{ .name }}"
`))

	for _, job := range []string{"..", "../../prod", `a\b`} {
		_, err := resolver.Lookup(t.Context(), Ref{Pipeline: "dev", Job: job, Source: "ci", Name: "x"})
		if err == nil || !strings.Contains(err.Error(), "cannot be used in a lookup path") {
			t.Errorf("job %q: Lookup = %v, want refused", job, err)
		}
	}

	// A path that does not use the job is not held to it: a job named with a slash still resolves.
	plain := resolverFor(t, opSource(fakeOp(t, map[string]string{"dev/x": "dev"}), `
    - path: "{{ .pipeline }}/{{ .name }}"
`))

	value, err := plain.Lookup(t.Context(), Ref{Pipeline: "dev", Job: "a/b", Source: "ci", Name: "x"})
	if err != nil || value != "dev" {
		t.Errorf("Lookup with a path not using the job = %q, %v", value, err)
	}
}

func TestParseRefusesAnUnquotedPath(t *testing.T) {
	t.Parallel()

	_, err := Parse([]byte("source: {ci: {command: 'op read {{ .path }}', lookup: [{path: a}]}}"))
	if err == nil || !strings.Contains(err.Error(), "shellquote") {
		t.Fatalf("Parse = %v, want the unquoted path refused", err)
	}

	_, err = Parse([]byte("source: {ci: {command: 'op read {{ .path | shellquote }}', lookup: [{path: a}]}}"))
	if err != nil {
		t.Errorf("Parse of a quoted path = %v", err)
	}
}

// The x'y sentinel alone passed the first two (shellquote inside "…" still lets $(…) run; a filter after .path changes the sentinel), and the template scan alone misses the third.
func TestParseRefusesAPathTheShellReadsAsSyntax(t *testing.T) {
	t.Parallel()

	for _, command := range []string{
		`op read "{{ .path | shellquote }}"`,
		`op read {{ .path | upper }}`,
		`op read {{ index . "path" }}`,
	} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()

			_, err := Parse(fmt.Appendf(nil, "source: {ci: {command: %q, lookup: [{path: a}]}}", command))
			if err == nil || !strings.Contains(err.Error(), "{{ .path | shellquote }}") {
				t.Fatalf("Parse = %v, want it refused naming {{ .path | shellquote }}", err)
			}
		})
	}
}

// Job names have no character rule, so a job named as a command substitution must reach the source as one literal word.
func TestLookupNeverRunsAJobNameAsShell(t *testing.T) {
	t.Parallel()

	pwned := filepath.Join(t.TempDir(), "pwned")
	job := `$(touch "$PWNED")`

	resolver := resolverFor(t, fmt.Sprintf(`
source:
  ci:
    command: PWNED=%s; printf '%%s\n' {{ .path | shellquote }}
    lookup: [{path: '{{ .job }}'}]
`, pwned))

	value, err := resolver.Lookup(t.Context(), Ref{Pipeline: "p", Job: job, Source: "ci", Name: "x"})
	if err != nil || value != job {
		t.Fatalf("Lookup = %q, %v; want the job name back verbatim", value, err)
	}

	_, err = os.Stat(pwned)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the job name ran as shell: stat %s = %v", pwned, err)
	}
}

// Two steps wait on one lookup; the one that started it hits its own deadline, and the other, whose context is fine, must still get the value.
func TestRunWaiterSurvivesTheOwnersCancellation(t *testing.T) {
	t.Parallel()

	resolver := resolverFor(t, `
source:
  ci:
    command: sleep 0.4; echo value
    lookup: [{path: x}]
`)

	run := resolver.ForRun()
	ref := Ref{Pipeline: "p", Source: "ci", Name: "a"}

	ownerCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	owner := make(chan error, 1)

	go func() {
		_, err := run.Lookup(ownerCtx, ref)
		owner <- err
	}()

	time.Sleep(30 * time.Millisecond)

	value, err := run.Lookup(t.Context(), ref)
	if err != nil || value != "value" {
		t.Errorf("waiter = %q, %v; want the value despite the owner's deadline", value, err)
	}

	err = <-owner
	if err == nil {
		t.Error("the owner's own lookup succeeded past its deadline")
	}
}

// A value is cut off at maxValue so a runaway source cannot grow the daemon: exactly maxValue bytes is a value, one more is refused (and the refusal names the limit, never the value).
func TestLookupCapsTheValueAtExactlyMaxValue(t *testing.T) {
	t.Parallel()

	resolver := resolverFor(t, fmt.Sprintf(`
source:
  fits:
    command: yes a | tr -d '\n' | head -c %d
    lookup: [{path: x}]
  over:
    command: yes a | tr -d '\n' | head -c %d
    lookup: [{path: x}]
`, maxValue, maxValue+1))

	value, err := resolver.Lookup(t.Context(), Ref{Source: "fits", Name: "a"})
	if err != nil || len(value) != maxValue {
		t.Errorf("a value of exactly %d bytes = %d bytes, %v; want it accepted whole", maxValue, len(value), err)
	}

	_, err = resolver.Lookup(t.Context(), Ref{Source: "over", Name: "a"})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("longer than %d bytes", maxValue)) {
		t.Errorf("a value of %d bytes = %v, want it refused naming the limit", maxValue+1, err)
	}
}

// A failing source's stderr reaches the error, but only its first maxStderr bytes.
func TestLookupBoundsTheStderrAFailureCarries(t *testing.T) {
	t.Parallel()

	resolver := resolverFor(t, fmt.Sprintf(`
source:
  chatty:
    command: yes b | tr -d '\n' | head -c %d >&2; exit 3
    lookup: [{path: x}]
`, maxStderr*4))

	_, err := resolver.Lookup(t.Context(), Ref{Source: "chatty", Name: "a"})
	if err == nil || !strings.Contains(err.Error(), "bbbb") {
		t.Fatalf("a failing source = %v, want its stderr in the error", err)
	}

	if strings.Count(err.Error(), "b") > maxStderr {
		t.Errorf("the error carries %d bytes of stderr, want at most %d", strings.Count(err.Error(), "b"), maxStderr)
	}
}

// Locate is what validate --live reports: the path that answered, so a fall-through to the shared folder is visible before a job runs with it.
func TestLocateNamesThePathThatAnswered(t *testing.T) {
	t.Parallel()

	dir := fakeOp(t, map[string]string{
		"deploy/gh_token": "deploy-token",
		"shared/gh_token": "shared-token",
	})

	resolver := resolverFor(t, opSource(dir, `
    - path: "{{ .pipeline }}/{{ .name }}"
    - path: shared/{{ .name }}
`))

	for _, tc := range []struct {
		pipeline, want string
	}{
		{"deploy", "deploy/gh_token"},
		{"docs", "shared/gh_token"},
	} {
		location, err := resolver.Locate(t.Context(), Ref{Pipeline: tc.pipeline, Source: "ci", Name: "gh_token"})
		if err != nil {
			t.Fatalf("%s: %v", tc.pipeline, err)
		}

		if location != tc.want {
			t.Errorf("%s located at %q, want %q", tc.pipeline, location, tc.want)
		}

		if strings.Contains(location, "token\n") || strings.HasSuffix(location, "-token") {
			t.Errorf("%s: Locate returned a value, not a location: %q", tc.pipeline, location)
		}
	}

	_, err := resolver.Locate(t.Context(), Ref{Pipeline: "docs", Source: "ci", Name: "absent"})
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "shared/absent") {
		t.Fatalf("Locate of an absent name = %v, want ErrNotFound naming the paths tried", err)
	}
}
