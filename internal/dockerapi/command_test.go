package dockerapi

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// A command that exits without reading its stdin still answered: the input nobody read is not a failure to start it, and its exit code survives.
func TestStartWithInputKeepsTheExitCodeOfACommandThatNeverReads(t *testing.T) {
	t.Parallel()

	docker := requireDaemon(t)

	id, err := docker.CreateContainer(t.Context(), ContainerSpec{Image: testImage, Cmd: []string{"sh", "-c", "exit 3"}, OpenStdin: true})
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}

	t.Cleanup(func() { _ = docker.RemoveContainer(context.WithoutCancel(t.Context()), id) })

	err = docker.StartWithInput(t.Context(), id, bytes.NewReader(make([]byte, 1<<20)))
	if err != nil {
		t.Fatalf("StartWithInput: %v", err)
	}

	code, err := docker.Wait(t.Context(), id)
	if err != nil || code != 3 {
		t.Errorf("Wait = %d, %v; want 3", code, err)
	}
}

// Input a command never reads must not hold its caller past a cancel: the feed ends when the context does.
func TestFeedInputEndsWithTheContext(t *testing.T) {
	t.Parallel()

	local, remote := net.Pipe()
	t.Cleanup(func() { _ = remote.Close() })

	ctx, cancel := context.WithCancel(t.Context())

	done := feedInput(ctx, &client.HijackedResponse{Conn: local, Reader: bufio.NewReader(local)}, strings.NewReader("never read"))

	cancel()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the feed outlived its cancelled context")
	}
}

// Everything is delivered, then the stream ends, which is how the command learns there is no more.
func TestFeedInputDeliversThenEnds(t *testing.T) {
	t.Parallel()

	local, remote := net.Pipe()
	t.Cleanup(func() { _ = remote.Close() })

	done := feedInput(t.Context(), &client.HijackedResponse{Conn: local, Reader: bufio.NewReader(local)}, strings.NewReader("hello"))

	var got bytes.Buffer

	_, _ = got.ReadFrom(remote)

	<-done

	if got.String() != "hello" {
		t.Errorf("read %q, want hello", got.String())
	}
}
