package testdocker

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/jtarchie/steps/internal/dockerapi"
)

// ledger is one file per test process using a daemon, named by its pid and removed once its exit sweep took everything: one whose process is dead was killed or timed out, which skips that sweep. A record of our own, because a dead daemon's volumes carry the same labels and are its cache and its failed runs' files.
func ledger() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err //nolint:wrapcheck // names the variable it wants
	}

	return filepath.Join(cache, "steps-test-docker"), nil
}

// enter records this process, and returns what forgets it.
func enter(dir string) func() {
	record := filepath.Join(dir, strconv.Itoa(os.Getpid()))

	// Best effort: without the record a killed run leaves what it always did.
	_ = os.MkdirAll(dir, 0o750)
	_ = os.WriteFile(record, []byte(daemonName()), 0o600)

	return func() { _ = os.Remove(record) }
}

// daemonName is the remote host first: its tunnel's socket is a new path every run.
func daemonName() string {
	return cmp.Or(os.Getenv(remoteDaemonEnv), os.Getenv("DOCKER_HOST"))
}

// ponytail: a record whose sweep failed stays for the next run. A pid the system gave a `steps web` that also died since, before any test ran, would lose that daemon's cache; the window is one test run to the next.
func sweepDead(ctx context.Context, client *dockerapi.Client, dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err //nolint:wrapcheck // names the directory
	}

	var errs []error

	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || alive(pid) {
			continue
		}

		record := filepath.Join(dir, entry.Name())

		host, err := os.ReadFile(record) //nolint:gosec // our own directory
		if err != nil || string(host) != daemonName() {
			continue
		}

		_, err = sweep(ctx, client, scopeOf(pid))
		if err != nil {
			errs = append(errs, err)

			continue
		}

		_ = os.Remove(record)
	}

	return errors.Join(errs...)
}

// alive counts a process it may not signal as living.
func alive(pid int) bool {
	err := syscall.Kill(pid, 0)

	return err == nil || errors.Is(err, syscall.EPERM)
}
