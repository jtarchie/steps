package testdocker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/jtarchie/steps/internal/dockerapi"
)

// A killed test run skips its exit sweep, so the next takes what it left: only what a dead process recorded here, since a dead daemon's volumes look the same and are its cache.
func TestSweepDeadTakesOnlyWhatADeadTestProcessRecorded(t *testing.T) {
	client := dial(t)
	ctx := context.WithoutCancel(t.Context())
	dir := t.TempDir()

	deadPID := func() int {
		cmd := exec.CommandContext(t.Context(), "true")

		err := cmd.Run()
		if err != nil {
			t.Fatal(err)
		}

		return cmd.Process.Pid
	}

	recorded, unrecorded := deadPID(), deadPID()

	left := func(pid int) string {
		volume, err := client.CreateVolume(ctx, "steps-test-dead-"+suffix(t), scopeOf(pid), nil)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = client.RemoveVolume(ctx, volume.Name) })

		return volume.Name
	}

	litter, daemons, mine := left(recorded), left(unrecorded), left(os.Getpid())

	forget := enter(dir)

	err := os.WriteFile(filepath.Join(dir, strconv.Itoa(recorded)), []byte(daemonName()), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = sweepDead(ctx, client, dir)
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.InspectVolume(ctx, litter)
	if !dockerapi.IsNotFound(err) {
		t.Errorf("a killed test run's volume is still there: %v", err)
	}

	for _, name := range []string{daemons, mine} {
		_, err = client.InspectVolume(ctx, name)
		if err != nil {
			t.Errorf("the sweep took a volume that was not a killed test run's: %v", err)
		}
	}

	forget()

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("records left after both were settled: %v (%v)", entries, err)
	}
}
