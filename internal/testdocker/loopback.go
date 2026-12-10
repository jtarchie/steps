package testdocker

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/dockerapi"
)

// loopbackImage is the image the forwarder runs: busybox nc, which every test here already pulls.
const loopbackImage = "alpine:3"

// Loopback is a container whose own 127.0.0.1:port forwards to this machine's 127.0.0.1:port, for a container that joins it with network: container:<id> to reach a server this process opened at the same URL this process uses. For a URL a check holds to loopback (a token travels with it), which host-gateway's address is not. Skips where the daemon cannot reach this machine's loopback, as a daemon on Linux binding host-gateway to its bridge cannot; a VM's (colima, Docker Desktop) can. Removed when the test ends.
func Loopback(t testing.TB, port int) string {
	t.Helper()

	client := dial(t)
	listen := strconv.Itoa(port)

	id, err := client.CreateContainer(t.Context(), dockerapi.ContainerSpec{
		Image:      loopbackImage,
		Name:       "steps-test-loopback-" + suffix(t),
		Cmd:        []string{"nc", "-lk", "-p", listen, "-e", "nc", "host.test", listen},
		ExtraHosts: []string{"host.test:host-gateway"},
	})
	if err != nil {
		t.Fatalf("creating the loopback forwarder: %v", err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		_ = client.RemoveContainer(ctx, id)
	})

	err = client.StartContainer(t.Context(), id)
	if err != nil {
		t.Fatalf("starting the loopback forwarder: %v", err)
	}

	// Any HTTP status line means the request crossed; busybox wget prints one even for the 4xx it exits nonzero on.
	_, _, stderr, err := client.RunOnce(t.Context(), dockerapi.ContainerSpec{
		Image:   loopbackImage,
		Name:    "steps-test-loopback-probe-" + suffix(t),
		Cmd:     []string{"wget", "-S", "-q", "-O", "/dev/null", "-T", "5", "http://127.0.0.1:" + listen + "/"},
		Network: "container:" + id,
	})
	if err != nil {
		t.Fatalf("probing the loopback forwarder: %v", err)
	}

	if !strings.Contains(stderr, "HTTP/") {
		// Not skipOrFail: the daemon ran this probe, so the tier is running; what is missing is a route a remote daemon (STEPS_TEST_DOCKER_SSH) structurally never has, and failing there would make the gate unpassable.
		t.Skipf("this daemon's containers cannot reach this machine's loopback: %s", strings.TrimSpace(stderr))
	}

	return id
}
