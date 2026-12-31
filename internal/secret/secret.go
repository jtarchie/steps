// Package secret resolves ((source:name)) references through the commands a deployment's config file names: ordered lookup paths, first found wins, "missing" moves on and any other failure stops (Concourse's atc/creds/secret_var_lookup.go).
package secret

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"go.yaml.in/yaml/v4"

	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/template"
)

// ErrNotFound is every lookup path answering "missing".
var ErrNotFound = errors.New("secret not found")

// defaultTimeout is longer than any other default in steps: `op read` can wait on a Touch ID prompt a person has to notice.
const defaultTimeout = 2 * time.Minute

const (
	maxValue  = 1 << 20
	maxStderr = 1 << 10
)

var sourceNamePattern = regexp.MustCompile(`^[a-z0-9_-]+$`)

// Config is the `secret:` section of a `steps web --config` file.
type Config struct {
	Source map[string]Source `yaml:"source"`
}

// Source is one named place secrets come from.
type Source struct {
	Command string        `yaml:"command"`
	Timeout time.Duration `yaml:"timeout"`
	Missing string        `yaml:"missing"`
	Lookup  []Path        `yaml:"lookup"`
}

// Path is one lookup path, tried only for the references its when: allows.
type Path struct {
	Path string `yaml:"path"`
	When string `yaml:"when"`
}

// Ref is one reference as the step that needs it sees it.
type Ref struct {
	Pipeline, Job, Resource, Source, Name string
}

func (r Ref) String() string { return "((" + r.Source + ":" + r.Name + "))" }

// Resolver holds the compiled sources.
type Resolver struct {
	sources map[string]*source
}

type source struct {
	command string
	timeout time.Duration
	missing *vm.Program
	lookup  []lookupPath
}

type lookupPath struct {
	template string
	when     *vm.Program
	// usesJob and usesResource say which author-chosen names this path is built from, so only those are held to the segment rule.
	usesJob, usesResource bool
}

// lookupEnv is all a when: rule sees; only pipeline is admin-gated (through set), the rest are the pipeline author's to choose.
type lookupEnv struct {
	Pipeline string `expr:"pipeline"`
	Job      string `expr:"job"`
	Resource string `expr:"resource"`
	Name     string `expr:"name"`
}

type missingEnv struct {
	ExitCode int    `expr:"exit_code"`
	Stderr   string `expr:"stderr"`
}

// Parse refuses unknown keys because a misspelled missing: would quietly become a fall-through to the wrong credential.
func Parse(raw []byte) (*Resolver, error) {
	var config Config

	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)

	err := decoder.Decode(&config)
	if err != nil {
		return nil, fmt.Errorf("secret: %w", err)
	}

	if len(config.Source) == 0 {
		return nil, errors.New("secret: names no source")
	}

	resolver := &Resolver{sources: map[string]*source{}}

	for name, spec := range config.Source {
		compiled, err := compile(spec)
		if err != nil {
			return nil, fmt.Errorf("secret: source %q: %w", name, err)
		}

		if !sourceNamePattern.MatchString(name) {
			return nil, fmt.Errorf("secret: source %q: a name is lower-case letters, digits, _ and -", name)
		}

		resolver.sources[name] = compiled
	}

	return resolver, nil
}

// Has reports whether a source of that name is configured.
func (r *Resolver) Has(name string) bool {
	_, ok := r.sources[name]

	return ok
}

func compile(spec Source) (*source, error) {
	err := checkShape(spec)
	if err != nil {
		return nil, err
	}

	compiled := &source{command: spec.Command, timeout: spec.Timeout}
	if compiled.timeout == 0 {
		compiled.timeout = defaultTimeout
	}

	if spec.Missing != "" {
		compiled.missing, err = expr.Compile(spec.Missing, expr.Env(missingEnv{}), expr.AsBool())
		if err != nil {
			return nil, fmt.Errorf("missing: %w", err)
		}
	}

	for i, path := range spec.Lookup {
		entry, err := compilePath(path)
		if err != nil {
			return nil, fmt.Errorf("lookup[%d].%w", i, err)
		}

		compiled.lookup = append(compiled.lookup, entry)
	}

	return compiled, nil
}

func checkShape(spec Source) error {
	if spec.Command == "" {
		return errors.New("command: is required")
	}

	if len(spec.Lookup) == 0 {
		return errors.New("lookup: needs at least one path")
	}

	// Without it, `op read` exiting 1 for an expired session reads as "missing" and the build falls through to the shared path with the wrong credential.
	if len(spec.Lookup) > 1 && spec.Missing == "" {
		return errors.New("missing: is required with more than one lookup path — without it a failed login would fall through to the next path")
	}

	if spec.Timeout < 0 {
		return fmt.Errorf("timeout: %s is negative", spec.Timeout)
	}

	// A path is built from names a pipeline author chooses (job names have no character rule), so a command where the shell reads it as syntax is an injection on the daemon.
	for _, hit := range template.UnquotedRefs(spec.Command, "path") {
		return fmt.Errorf("command: %s prints the path into the shell unquoted; write {{ .path | shellquote }}, or a job or resource name runs as shell on the daemon", hit)
	}

	for _, hit := range template.QuotedRefs(spec.Command, "path") {
		return fmt.Errorf("command: %s is not a bare word the shell reads once: it sits inside quotes of its own or a # comment, or the command uses a heredoc, backticks, $'…', eval or sh -c, where shellquote's quoting no longer holds (\"$(id)\" still runs); write {{ .path | shellquote }} as a bare word and keep those out of the command", hit)
	}

	// Backstop for spellings the scan cannot trace to .path, such as {{ index . "path" }}.
	rendered, err := template.Render(spec.Command, map[string]any{"path": unquotedSentinel})
	if err != nil {
		return fmt.Errorf("command: %w", err)
	}

	if strings.Contains(rendered, unquotedSentinel) {
		return errors.New("command: write {{ .path | shellquote }}; an unquoted path lets a job or resource name run as shell on the daemon")
	}

	return nil
}

const unquotedSentinel = "x'y"

func compilePath(path Path) (lookupPath, error) {
	_, err := template.Render(path.Path, pathData(Ref{}))
	if err != nil {
		return lookupPath{}, fmt.Errorf("path: %w", err)
	}

	entry := lookupPath{template: path.Path, usesJob: readsField(path.Path, "job"), usesResource: readsField(path.Path, "resource")}

	if path.When != "" {
		entry.when, err = expr.Compile(path.When, expr.Env(lookupEnv{}), expr.AsBool())
		if err != nil {
			return lookupPath{}, fmt.Errorf("when: %w", err)
		}
	}

	return entry, nil
}

// readsField renders the template with two different values for the field and calls it used if the output moves (or the render fails), so index, variables and any other spelling are caught where a substring match on ".job" was not.
func readsField(tmpl, field string) bool {
	render := func(value string) (string, error) {
		data := pathData(Ref{})
		data[field] = value

		return template.Render(tmpl, data)
	}

	one, err1 := render("a")
	two, err2 := render("bb")

	return err1 != nil || err2 != nil || one != two
}

var secretNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// sourceFor holds the reference name to the same rule config.ParseSecretRef applies, so this package is safe without its caller.
func (r *Resolver) sourceFor(ref Ref) (*source, error) {
	src, ok := r.sources[ref.Source]
	if !ok {
		return nil, fmt.Errorf("%s: no secret source %q is configured", ref, ref.Source)
	}

	for _, segment := range strings.Split(ref.Name, "/") {
		if segment == "." || segment == ".." || !secretNamePattern.MatchString(segment) {
			return nil, fmt.Errorf("%s: a secret name is letters, digits and _ . / -, with no empty, . or .. segment", ref)
		}
	}

	return src, nil
}

func pathData(ref Ref) map[string]any {
	return map[string]any{"pipeline": ref.Pipeline, "job": ref.Job, "resource": ref.Resource, "name": ref.Name}
}

// Lookup resolves one reference: the first lookup path its source finds wins, "missing" tries the next, anything else stops. The value never appears in an error.
func (r *Resolver) Lookup(ctx context.Context, ref Ref) (string, error) {
	value, _, err := r.resolve(ctx, ref)

	return value, err
}

// Locate is Lookup without the value: the location that answered, for `steps validate --live` to show a fall-through, or a lapsed login, before a job is half paid for.
func (r *Resolver) Locate(ctx context.Context, ref Ref) (string, error) {
	_, location, err := r.resolve(ctx, ref)

	return location, err
}

// resolve answers with the value and the location that held it; the first lookup path its source finds wins, "missing" tries the next, anything else stops.
func (r *Resolver) resolve(ctx context.Context, ref Ref) (string, string, error) {
	src, err := r.sourceFor(ref)
	if err != nil {
		return "", "", err
	}

	var tried []string

	for _, path := range src.lookup {
		applies, err := path.applies(ref)
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", ref, err)
		}

		if !applies {
			continue
		}

		err = path.safeFor(ref)
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", ref, err)
		}

		location, err := template.Render(path.template, pathData(ref))
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", ref, err)
		}

		value, found, err := src.fetch(ctx, location)
		if err != nil {
			return "", "", fmt.Errorf("%s at %s: %w", ref, location, err)
		}

		if found {
			return value, location, nil
		}

		tried = append(tried, location)
	}

	if len(tried) == 0 {
		return "", "", fmt.Errorf("%w: %s: no lookup path applies to pipeline %q", ErrNotFound, ref, ref.Pipeline)
	}

	return "", "", fmt.Errorf("%w: %s is not at %s", ErrNotFound, ref, strings.Join(tried, ", "))
}

// safeFor refuses a job or resource name that would climb out of, or across, a path segment: those names are the pipeline author's, unlike the pipeline's own, which set already holds to this rule.
func (p lookupPath) safeFor(ref Ref) error {
	for _, field := range []struct {
		used        bool
		kind, value string
	}{{p.usesJob, "job", ref.Job}, {p.usesResource, "resource", ref.Resource}} {
		if field.used && (field.value == "." || field.value == ".." || strings.ContainsAny(field.value, "/\\")) {
			return fmt.Errorf("%s name %q cannot be used in a lookup path: it would leave its own path segment", field.kind, field.value)
		}
	}

	return nil
}

func (p lookupPath) applies(ref Ref) (bool, error) {
	if p.when == nil {
		return true, nil
	}

	out, err := expr.Run(p.when, lookupEnv{Pipeline: ref.Pipeline, Job: ref.Job, Resource: ref.Resource, Name: ref.Name})
	if err != nil {
		return false, fmt.Errorf("when: %w", err)
	}

	applies, _ := out.(bool)

	return applies, nil
}

// fetch keeps the daemon's whole environment because `op` and `vault` need theirs, which the step runner's allowlist would strip; the deadline is per attempt because a fall-through runs the source once per path.
func (s *source) fetch(ctx context.Context, location string) (string, bool, error) {
	command, err := template.Render(s.command, map[string]any{"path": location})
	if err != nil {
		return "", false, err //nolint:wrapcheck // Render names the template
	}

	parent := ctx

	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	stdout := &capped{max: maxValue}
	stderr := &capped{max: maxStderr}

	cmd := exec.CommandContext(ctx, "sh", "-c", command) //nolint:gosec // the deployment's config file names this command; running it is the feature
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = 5 * time.Second

	// shell.Start puts a headless child in its own session and kills the whole group on cancel, so an abandoned prompt dies with the shell.
	release, err := shell.Start(ctx, cmd)
	if err != nil {
		return "", false, fmt.Errorf("start: %w", err)
	}

	defer release()

	// A clean exit wins over a deadline that lapsed while a leftover child's grip on stdout was waited out.
	err = shell.Wait(cmd)
	if err != nil {
		if parent.Err() != nil {
			return "", false, fmt.Errorf("stopped by the step: %w", parent.Err())
		}

		if ctx.Err() != nil {
			return "", false, fmt.Errorf("gave up after %s: %w", s.timeout, ctx.Err())
		}

		return s.failed(err, stderr.String())
	}

	if stdout.over {
		return "", false, fmt.Errorf("value is longer than %d bytes", maxValue)
	}

	// Exactly one newline: `op read` without --no-newline returns value\n, and a step prints the trimmed form.
	value := strings.TrimSuffix(stdout.String(), "\n")
	if value == "" {
		return "", false, errors.New("the source printed an empty value")
	}

	return value, true, nil
}

// failed classifies a non-zero exit by the source's missing: rule; only the exit code and stderr are reported, never stdout.
func (s *source) failed(err error, stderr string) (string, bool, error) {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return "", false, fmt.Errorf("run: %w", err)
	}

	code := exitErr.ExitCode()

	if s.missing != nil {
		out, runErr := expr.Run(s.missing, missingEnv{ExitCode: code, Stderr: stderr})
		if runErr != nil {
			return "", false, fmt.Errorf("missing: %w", runErr)
		}

		if missing, _ := out.(bool); missing {
			return "", false, nil
		}
	}

	return "", false, fmt.Errorf("exit %d: %s", code, strings.TrimSpace(stderr))
}

// capped keeps the first max bytes and drops the rest, so a runaway source cannot grow the daemon. The buffer is a NAMED field on purpose: embedding bytes.Buffer promotes its ReadFrom, os/exec copies output with io.Copy, and io.Copy prefers ReadFrom to Write, so the cap below was never reached.
type capped struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	room := c.max - c.buf.Len()
	if len(p) > room {
		c.over = true
		_, _ = c.buf.Write(p[:max(room, 0)])

		return len(p), nil
	}

	_, _ = c.buf.Write(p)

	return len(p), nil
}

func (c *capped) String() string { return c.buf.String() }

// Run memoizes one run's lookups, single-flight, so a step re-placed after a spot reclaim, or two steps asking for the same name, prompt once.
type Run struct {
	resolver *Resolver
	ttl      time.Duration
	// Span opens a trace span over a source's command, which can take a second (`op read`) or wait on a person; nil for none. A field because this package may not import the tracer.
	Span func(ctx context.Context, name string) (context.Context, func(err error))

	mu      sync.Mutex
	entries map[Ref]*runEntry
}

type runEntry struct {
	done  chan struct{}
	value string
	err   error
	at    time.Time
	// ownerCancelled is whether the caller that ran the lookup had its own context end, which says nothing about the secret.
	ownerCancelled bool
}

// ForRun starts a run's memo.
func (r *Resolver) ForRun() *Run {
	return &Run{resolver: r, entries: map[Ref]*runEntry{}}
}

// ForChecks is a memo whose answers expire: a poll has no run to scope one to, and without it a trigger: true resource prompts every interval (Concourse's --secret-cache-duration).
func (r *Resolver) ForChecks(ttl time.Duration) *Run {
	return &Run{resolver: r, ttl: ttl, entries: map[Ref]*runEntry{}}
}

func (run *Run) expired(entry *runEntry) bool {
	if run.ttl == 0 {
		return false
	}

	select {
	case <-entry.done:
		return time.Since(entry.at) > run.ttl
	default:
		return false
	}
}

// Lookup answers from the memo; a failure is not kept, so a declined prompt can be retried by the next attempt.
func (run *Run) Lookup(ctx context.Context, ref Ref) (string, error) {
	for {
		run.mu.Lock()

		entry, cached := run.entries[ref]
		if entry == nil || run.expired(entry) {
			entry = &runEntry{done: make(chan struct{})}
			run.entries[ref] = entry
			cached = false
		}

		run.mu.Unlock()

		if !cached {
			return run.lead(ctx, ref, entry)
		}

		select {
		case <-entry.done:
			// The owner's cancellation is no answer about the secret: a waiter whose own context is live asks again rather than fail with it.
			if entry.ownerCancelled && ctx.Err() == nil {
				continue
			}

			return entry.value, entry.err
		case <-ctx.Done():
			return "", fmt.Errorf("%s: %w", ref, ctx.Err())
		}
	}
}

func (run *Run) lead(ctx context.Context, ref Ref, entry *runEntry) (string, error) {
	lookupCtx, end := ctx, func(error) {}
	if run.Span != nil {
		lookupCtx, end = run.Span(ctx, "secret lookup")
	}

	entry.value, entry.err = run.resolver.Lookup(lookupCtx, ref)
	end(entry.err)

	entry.at = time.Now()
	entry.ownerCancelled = ctx.Err() != nil

	if entry.err != nil {
		run.mu.Lock()
		delete(run.entries, ref)
		run.mu.Unlock()
	}

	close(entry.done)

	return entry.value, entry.err
}
