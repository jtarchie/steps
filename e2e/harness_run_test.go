package e2e

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/pipeline"
)

// dockerSlots is how many docker-backed tests run at once. They wait on the daemon rather than on this machine, so a few overlap for free (measured alone: 87s one at a time, 42s three at a time, the same VM CPU either way); without a bound, ten at once beside another checkout's suite saturate the one docker VM every test process shares.
var dockerSlots = make(chan struct{}, 3) //nolint:gochecknoglobals // a semaphore the package's docker tests share by design

// dockerSlot holds one of dockerSlots until the test ends. Called straight after t.Parallel().
func dockerSlot(t *testing.T) {
	t.Helper()

	dockerSlots <- struct{}{}

	t.Cleanup(func() { <-dockerSlots })
}

// captures is each test's own stdout while it is inside captureStdout, by test name. A map rather than a swapped os.Stdout so that a test capturing its output can run beside another: the process's stream is one, and stepsRun hands each invocation the buffer of the test that made it.
var captures sync.Map //nolint:gochecknoglobals // the registry stepsRun reads; keyed per test, so it is shared by nobody

// stderrCaptures is captures for stderr; see captureStderr.
var stderrCaptures sync.Map //nolint:gochecknoglobals // as captures

// captureStdout returns what the invocations fn makes through stepsRun print to stdout.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	buffer := &lockedBuffer{}

	previous, nested := captures.Swap(t.Name(), buffer)
	fn()

	if nested {
		captures.Store(t.Name(), previous)
	} else {
		captures.Delete(t.Name())
	}

	return buffer.String()
}

// stepsRun is one steps invocation, in process: cli.Run writing to the calling test's capture when it is inside captureStdout (its own, or the test it is a subtest of), and to the process's streams otherwise.
func stepsRun(t *testing.T, args []string) error {
	t.Helper()

	return cli.RunContext(withFakeClaude(askNoRegistry(context.Background()), t), streamsFor(t), args) //nolint:wrapcheck // the test asserts on the command's own error
}

// noRegistry answers no image lookup, so an image: tag takes the fallback (the daemon's own copy, or its pull by tag) and the suite asks no registry of its own; a test about lookups installs its own resolver.
type noRegistry struct{}

func (noRegistry) ImageDigest(context.Context, string) (string, error) {
	return "", errors.New("the test suite asks no registry")
}

func askNoRegistry(ctx context.Context) context.Context {
	return pipeline.WithImageResolver(ctx, noRegistry{})
}

// streamsFor is where an invocation t makes writes: t's capture while one is open, the process's streams otherwise.
func streamsFor(t *testing.T) cli.Streams {
	t.Helper()

	streams := cli.Streams{Out: os.Stdout, Err: os.Stderr}

	if out, ok := captureOf(&captures, t.Name()); ok {
		streams.Out = out
	}

	if errOut, ok := captureOf(&stderrCaptures, t.Name()); ok {
		streams.Err = errOut
	}

	return streams
}

// captureOf is the capture open for the test called name, or for the nearest test it is a subtest of.
func captureOf(registry *sync.Map, name string) (io.Writer, bool) {
	buffer, ok := nearest(registry, name)
	writer, isWriter := buffer.(io.Writer)

	return writer, ok && isWriter
}

// nearest is what registry holds for the test called name, or for the nearest test it is a subtest of.
func nearest(registry *sync.Map, name string) (any, bool) {
	for {
		if value, ok := registry.Load(name); ok {
			return value, true
		}

		cut := strings.LastIndex(name, "/")
		if cut < 0 {
			return nil, false
		}

		name = name[:cut]
	}
}
