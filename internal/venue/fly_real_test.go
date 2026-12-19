package venue

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/venue/flydial"
)

// TestFlyRealSurvivesALostTunnel runs against Fly itself, opt-in: STEPS_TEST_FLY_ORG names the organization and FLY_API_TOKEN can create apps in it. It creates one performance-2x Machine and deletes it. No fake speaks the gateway's WireGuard, Fly's ssh server or its certificate authority, so this is the only test of the three together.
func TestFlyRealSurvivesALostTunnel(t *testing.T) {
	org := os.Getenv("STEPS_TEST_FLY_ORG")
	if org == "" || os.Getenv("FLY_API_TOKEN") == "" {
		t.Skip("no Fly fixture — export STEPS_TEST_FLY_ORG and an organization token as FLY_API_TOKEN")
	}

	leases, resolved := resolveFly(t, "fly://launch/?org="+org+"&size=performance-2x&disk=10&region="+cmpOr(os.Getenv("STEPS_TEST_FLY_REGION"), flyDefaultRegion))

	t.Cleanup(func() {
		err := leases.ReleaseAll(context.Background())
		if err != nil {
			t.Errorf("ReleaseAll left app %s behind: %v", resolved.Instance, err)
		}
	})

	if got := runOnFly(t, resolved, "cat data/seed.txt > out/report.txt"); got != "seed\n" {
		t.Fatalf("first step wrote %q", got)
	}

	value, _ := flyMachines.Load(resolved.Instance)
	machine := value.(*flyMachine) //nolint:forcetypeassert // this map holds one type

	machine.mu.Lock()
	first := machine.tunnel

	if dialed, ok := first.(*flydial.Tunnel); ok {
		t.Logf("gateway session granted for %s", time.Until(dialed.ExpiresAt()).Round(time.Second))
	}

	_ = first.Close()
	machine.mu.Unlock()

	if got := runOnFly(t, resolved, "echo second > out/report.txt"); got != "second\n" {
		t.Fatalf("step after the tunnel was lost wrote %q", got)
	}

	machine.mu.Lock()
	defer machine.mu.Unlock()

	if machine.tunnel == first {
		t.Error("the second step went through the tunnel that was closed")
	}
}

func cmpOr(value, fallback string) string {
	if value != "" {
		return value
	}

	return fallback
}
