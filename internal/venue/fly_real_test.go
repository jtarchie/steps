package venue

import (
	"context"
	"net/http"
	"os"
	"strings"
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

// TestFlyRealRunsInASharedApp is the ?app= path against Fly itself, opt-in: STEPS_TEST_FLY_APP names an app that exists and FLY_API_TOKEN may be a deploy token for it alone. It holds the app to being empty afterwards, since nothing else would delete what a release missed.
func TestFlyRealRunsInASharedApp(t *testing.T) {
	app := os.Getenv("STEPS_TEST_FLY_APP")
	if app == "" || os.Getenv("FLY_API_TOKEN") == "" {
		t.Skip("no shared Fly app — export STEPS_TEST_FLY_APP and a deploy token for it as FLY_API_TOKEN")
	}

	leases, resolved := resolveFly(t, "fly://launch/?app="+app+"&size=performance-2x&disk=10&region="+cmpOr(os.Getenv("STEPS_TEST_FLY_REGION"), flyDefaultRegion))
	released := false

	t.Cleanup(func() {
		if !released {
			_ = leases.ReleaseAll(context.Background())
		}
	})

	if got := runOnFly(t, resolved, "cat data/seed.txt > out/report.txt"); got != "seed\n" {
		t.Fatalf("the step wrote %q", got)
	}

	released = true

	err := leases.ReleaseAll(context.Background())
	if err != nil {
		t.Fatalf("ReleaseAll left Machine %s behind in %s: %v", resolved.Instance, app, err)
	}

	assertFlyAppEmpty(t, resolved, app)
}

// TestFlyRealSweepGivesBackWhatACrashLeft leaves a launched Machine and a volume with no Machine in a shared app, as a daemon killed mid-job does, and holds a restart's sweep to deleting both and nothing of anyone else's. Opt-in as TestFlyRealRunsInASharedApp.
func TestFlyRealSweepGivesBackWhatACrashLeft(t *testing.T) {
	app := os.Getenv("STEPS_TEST_FLY_APP")
	if app == "" || os.Getenv("FLY_API_TOKEN") == "" {
		t.Skip("no shared Fly app — export STEPS_TEST_FLY_APP and a deploy token for it as FLY_API_TOKEN")
	}

	mapping := "fly://launch/?app=" + app + "&size=performance-2x&disk=10&region=" + cmpOr(os.Getenv("STEPS_TEST_FLY_REGION"), flyDefaultRegion)
	leases, resolved := resolveFly(t, mapping)
	swept := false

	t.Cleanup(func() {
		if !swept {
			_ = leases.ReleaseAll(context.Background())
		}
	})

	worker := mustParse(t, mapping)

	api, err := flyFor(worker)
	if err != nil {
		t.Fatal(err)
	}

	orphan, theirs := mustFlyVolume(t, api, worker, "ownerid"), mustFlyVolume(t, api, worker, "someone")

	t.Cleanup(func() { _ = api.deleteMachine(app, "", theirs)(context.Background()) })

	err = sweepFly(context.Background(), "ownerid", worker, []Worker{worker})
	if err != nil {
		t.Fatalf("sweepFly: %v", err)
	}

	swept = true

	assertFlySwept(t, api, app, theirs, orphan)

	machine, err := api.machine(context.Background(), app, resolved.Instance)
	if err == nil && !strings.Contains(machine.State, "destroy") {
		t.Errorf("Machine %s is still %s after the sweep", resolved.Instance, machine.State)
	}
}

func mustFlyVolume(t *testing.T, api *flyClient, worker Worker, owner string) string {
	t.Helper()

	id, err := api.createVolume(context.Background(), worker.App, flyVolumeName(owner), worker.Region, 1, flyGuestFor(worker.Size))
	if err != nil {
		t.Fatal(err)
	}

	return id
}

func assertFlySwept(t *testing.T, api *flyClient, app, theirs, orphan string) {
	t.Helper()

	volumes, err := api.volumes(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}

	for _, volume := range volumes {
		going := strings.Contains(volume.State, "destroy")

		switch {
		case volume.ID == theirs && going:
			t.Errorf("the sweep deleted volume %s, which is named for another daemon", theirs)
		case volume.ID != theirs && !going:
			t.Errorf("volume %s (%s) is still %s after the sweep; the orphan was %s", volume.ID, volume.Name, volume.State, orphan)
		}
	}
}

// TestFlyRealStartsAParkedMachineTwice is fly://stopped/ against Fly itself, opt-in: STEPS_TEST_FLY_PARKED names a stopped Machine in STEPS_TEST_FLY_APP, made with the commands docs/fly-workers.md gives. Two jobs, so the second meets the first one's stop and a new ssh host key; then a start with no release, which a restart's sweep has to park.
func TestFlyRealStartsAParkedMachineTwice(t *testing.T) {
	app, id := os.Getenv("STEPS_TEST_FLY_APP"), os.Getenv("STEPS_TEST_FLY_PARKED")
	if app == "" || id == "" || os.Getenv("FLY_API_TOKEN") == "" {
		t.Skip("no parked Fly Machine — export STEPS_TEST_FLY_PARKED and STEPS_TEST_FLY_APP, and a deploy token for the app as FLY_API_TOKEN")
	}

	mapping := "fly://stopped/" + id + "?app=" + app
	worker := mustParse(t, mapping)

	api, err := flyFor(worker)
	if err != nil {
		t.Fatal(err)
	}

	for _, word := range []string{"first", "second"} {
		leases, resolved := resolveFly(t, mapping)

		if got := runOnFly(t, resolved, "echo "+word+" > out/report.txt"); got != word+"\n" {
			t.Fatalf("the %s job wrote %q", word, got)
		}

		err := leases.ReleaseAll(context.Background())
		if err != nil {
			t.Fatalf("ReleaseAll after the %s job: %v", word, err)
		}

		assertFlyParked(t, api, app, id)
	}

	resolveFly(t, mapping)

	err = sweepFly(context.Background(), "ownerid", worker, []Worker{worker})
	if err != nil {
		t.Fatalf("sweepFly: %v", err)
	}

	assertFlyParked(t, api, app, id)
}

// assertFlyParked holds a Machine to being on its way down or down, and to carrying no stamp.
func assertFlyParked(t *testing.T, api *flyClient, app, id string) {
	t.Helper()

	machine, err := api.machine(context.Background(), app, id)
	if err != nil {
		t.Fatal(err)
	}

	if machine.State != "stopping" && machine.State != "stopped" {
		t.Errorf("Machine %s is %s, want it stopped", id, machine.State)
	}

	if value := flyStampOf(*machine); value != "" {
		t.Errorf("Machine %s still carries the stamp %s", id, value)
	}
}

func assertFlyAppEmpty(t *testing.T, resolved Worker, app string) {
	t.Helper()

	api, err := flyFor(resolved)
	if err != nil {
		t.Fatal(err)
	}

	var machines []flyMachineInfo

	err = api.call(context.Background(), http.MethodGet, "/v1/apps/"+app+"/machines", nil, &machines)
	if err != nil {
		t.Fatal(err)
	}

	volumes, err := api.volumes(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}

	for _, machine := range machines {
		if !strings.Contains(machine.State, "destroy") {
			t.Errorf("Machine %s is still %s", machine.ID, machine.State)
		}
	}

	for _, volume := range volumes {
		if !strings.Contains(volume.State, "destroy") {
			t.Errorf("volume %s (%s) is still %s", volume.ID, volume.Name, volume.State)
		}
	}
}

func cmpOr(value, fallback string) string {
	if value != "" {
		return value
	}

	return fallback
}
