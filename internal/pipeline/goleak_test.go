package pipeline

import (
	"os"
	"strconv"
	"testing"

	"github.com/jtarchie/steps/internal/testdocker"
	"go.uber.org/goleak"
)

// TestMain runs goleak because across, ensemble and parallel fan work out on goroutines.
func TestMain(m *testing.M) {
	// A registry bypassed by mistake acquires through the real EC2 client, and that must fail here rather than reach whatever account the shell has. Process-wide rather than a t.Setenv per test, because t.Setenv forbids t.Parallel.
	err := os.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	if err != nil {
		panic(err)
	}

	// Its own docker+ cache namespace: un-namespaced, a test's cache entries are a live `steps web`'s on the same daemon, and the exit sweep would take them from under it.
	err = os.Setenv("STEPS_TEST_CACHE_NAMESPACE", strconv.Itoa(os.Getpid())+"-")
	if err != nil {
		panic(err)
	}

	// An image: tag is checked in its registry when a run starts (#403); a proxy nothing answers makes every such check take the fallback at once, so the suite asks no registry beyond this machine (loopback is never proxied).
	for _, proxy := range []string{"HTTPS_PROXY", "HTTP_PROXY"} {
		err = os.Setenv(proxy, "http://127.0.0.1:1")
		if err != nil {
			panic(err)
		}
	}

	goleak.VerifyTestMain(testdocker.Sweeping(m, os.Stderr))
}
