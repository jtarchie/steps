// Package testpostgres runs a real Postgres for tests from embedded-postgres' downloaded binaries, so the Postgres-backed tests need no docker daemon.
package testpostgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	_ "github.com/jackc/pgx/v5/stdlib" // the driver canary dials with
)

// ErrUnavailable means this machine cannot run the test server — its binaries could not be had (the first run on a machine downloads them), cannot be trusted (canary), or cannot be started by this user (root: initdb refuses uid 0) — which a caller treats as a skip. Anything else Start returns is a failure.
var ErrUnavailable = errors.New("the test postgres is unavailable on this machine")

// RequireEnv names the variable that, set to 1, turns ErrUnavailable from a skip into a failure, for a run that must not pass by not testing Postgres.
const RequireEnv = "STEPS_REQUIRE_POSTGRES"

// unavailableMarkerEnv names the file `task` asks a process whose Postgres tests skip to write, so the commit stamp says the tier never ran (tools/stamp), as internal/testdocker does for docker.
const unavailableMarkerEnv = "STEPS_POSTGRES_UNAVAILABLE_MARKER"

// errMiscomputes is the canary's one answer that means this build of Postgres, not the code under test, is wrong; any other canary error is from a server that started and should have answered.
var errMiscomputes = errors.New("this build of postgres miscomputes")

// Fast trades durability for speed, for tests whose database dies with the run. A measurement leaves it out: Postgres' own defaults are what an operator gets.
var Fast = map[string]string{
	"max_connections":    "500",
	"fsync":              "off",
	"synchronous_commit": "off",
	"full_page_writes":   "off",
}

// Server is a running Postgres reachable on loopback only, with a password nothing else knows.
type Server struct {
	// Host is "127.0.0.1:port".
	Host     string
	Password string

	db   *embeddedpostgres.EmbeddedPostgres
	root string
}

// URL is the superuser's URL on the "postgres" database, password included.
func (s *Server) URL() string {
	return (&url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword("postgres", s.Password),
		Host:     s.Host,
		Path:     "/postgres",
		RawQuery: "sslmode=disable",
	}).String()
}

// workRoot holds one directory per test process, named by pid so a later run can tell a dead process's server from a live one's.
func workRoot() string { return filepath.Join(os.TempDir(), "steps-testpg") }

// terminate is a seam so a test can see which pids a sweep would signal without signalling any.
var terminate = func(pid int) { _ = syscall.Kill(pid, syscall.SIGTERM) }

// startDB is a seam so a test can simulate a failed fetch or a taken port without depending on the machine's binaries.
var startDB = func(db *embeddedpostgres.EmbeddedPostgres) error { return db.Start() }

// geteuid is a seam so the root refusal is testable by a user who is not root, outside startDB, which every other test replaces.
var geteuid = os.Geteuid

// canary is a seam so a test can stand in for a server that miscomputes. The linux-arm64 alpine build of 17.5 (gcc 6.3, musl) sums two bigints of 200 as 400<<64, so every SUM or AVG over a BIGINT column is wrong there and the tests that fail are not the ones at fault.
var canary = func(ctx context.Context, url string) error {
	db, err := sql.Open("pgx", url)
	if err != nil {
		return fmt.Errorf("opening the test postgres: %w", err)
	}

	defer func() { _ = db.Close() }()

	var sum string

	err = db.QueryRowContext(ctx, `SELECT SUM(x)::text FROM (VALUES (200::bigint), (200::bigint)) v(x)`).Scan(&sum)
	if err != nil {
		return fmt.Errorf("asking the test postgres to add: %w", err)
	}

	if sum != "400" {
		return fmt.Errorf("%w: it sums the bigints 200 and 200 as %s", errMiscomputes, sum)
	}

	return nil
}

// unavailable is a skip for a caller, and a failure for a run that set RequireEnv. A skip leaves the marker, so a stamp never vouches for a Postgres tier that did not run without saying so.
func unavailable(err error) error {
	if os.Getenv(RequireEnv) == "1" {
		return fmt.Errorf("%s=1 but the test postgres is unavailable: %w", RequireEnv, err)
	}

	if path := os.Getenv(unavailableMarkerEnv); path != "" {
		_ = os.WriteFile(path, []byte(err.Error()+"\n"), 0o600) //nolint:gosec // a path the Taskfile names for the test process it starts; best-effort, like testdocker's
	}

	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// binariesDir is where every test process runs postgres from, extracted once rather than into each process's own root: the extraction is in-process xz, which -race slowed to 52s per package. Not a pid, so sweep leaves it alone.
func binariesDir() string { return filepath.Join(workRoot(), "bin-"+string(embeddedpostgres.V17)) }

// binariesReady marks binariesDir wholly extracted; pg_ctl alone could be the first file of an extraction a killed process never finished.
const binariesReady = ".extracted"

// claimBinaries returns binariesDir and the call that ends the claim. Marked, nothing is held. Unmarked, the caller holds an exclusive lock over a directory emptied of any half-extraction for the library to extract into, and done(true) marks it once pg_ctl is there, so no later process waits.
func claimBinaries() (string, func(ok bool), error) {
	dir := binariesDir()
	marker := filepath.Join(dir, binariesReady)
	nothing := func(bool) {}

	_, err := os.Stat(marker)
	if err == nil {
		return dir, nothing, nil
	}

	err = os.MkdirAll(workRoot(), 0o700)
	if err != nil {
		return "", nil, fmt.Errorf("making the test postgres work directory: %w", err)
	}

	lock, err := os.OpenFile(dir+".lock", os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a path under this fixture's own work directory
	if err != nil {
		return "", nil, fmt.Errorf("opening the binaries lock: %w", err)
	}

	err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
	if err != nil {
		_ = lock.Close()

		return "", nil, fmt.Errorf("locking the binaries: %w", err)
	}

	release := func() { _ = lock.Close() }

	_, err = os.Stat(marker)
	if err == nil {
		release()

		return dir, nothing, nil
	}

	err = os.RemoveAll(dir)
	if err != nil {
		release()

		return "", nil, fmt.Errorf("clearing a half-extracted binaries directory: %w", err)
	}

	return dir, func(ok bool) {
		defer release()

		_, err := os.Stat(filepath.Join(dir, "bin", "pg_ctl"))
		if ok && err == nil {
			_ = os.WriteFile(marker, nil, 0o600)
		}
	}, nil
}

// startAttempts bounds the retry for a port that was free when probed and taken before Postgres bound it.
const startAttempts = 3

// Start sweeps first because a run killed outright never reached its own Stop. With STEPS_REQUIRE_POSTGRES=1 unobtainable binaries are a failure rather than an ErrUnavailable skip.
func Start(settings map[string]string) (*Server, error) {
	// initdb exits "cannot be run as root" and no configuration changes that, so it is unavailable rather than a failure.
	if geteuid() == 0 {
		return nil, unavailable(errors.New("initdb cannot be run as root, so no test postgres can start here"))
	}

	sweep()

	var err error

	for range startAttempts {
		var server *Server

		server, err = startOnce(settings)
		if err == nil {
			return server, nil
		}

		if !strings.Contains(strings.ToLower(err.Error()), "address already in use") {
			return nil, err
		}
	}

	return nil, err
}

func startOnce(settings map[string]string) (*Server, error) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("finding a port for the test postgres: %w", err)
	}

	host := listener.Addr().String()
	_ = listener.Close()
	_, portText, _ := net.SplitHostPort(host)

	port, err := strconv.ParseUint(portText, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("port %q: %w", portText, err)
	}

	binaries, extracted, err := claimBinaries()
	if err != nil {
		return nil, err
	}

	root := filepath.Join(workRoot(), strconv.Itoa(os.Getpid()))
	password := rand.Text()
	db := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V17).
		Port(uint32(port)).
		Password(password).
		RuntimePath(filepath.Join(root, "run")).
		BinariesPath(binaries).
		DataPath(filepath.Join(root, "data")).
		StartParameters(settings).
		StartTimeout(3 * time.Minute).
		Logger(io.Discard))

	err = startDB(db)
	extracted(err == nil)

	// embedded-postgres fetches its binaries with http.DefaultClient on a cold cache, and the kept-alive HTTP/2 connection is a goroutine a caller's goleak check then finds.
	http.DefaultClient.CloseIdleConnections()

	if err != nil {
		_ = os.RemoveAll(root)

		if strings.Contains(err.Error(), "unable to connect to") || strings.Contains(err.Error(), "error fetching postgres") {
			return nil, unavailable(err)
		}

		return nil, fmt.Errorf("starting the test postgres: %w", err)
	}

	server := &Server{Host: host, Password: password, db: db, root: root}

	err = canary(context.Background(), server.URL())
	if err != nil {
		server.Stop()

		if errors.Is(err, errMiscomputes) {
			return nil, unavailable(err)
		}

		return nil, fmt.Errorf("the test postgres started and then could not answer: %w", err)
	}

	return server, nil
}

// Stop is nil-safe so a deferred Stop works after a start that was skipped.
func (s *Server) Stop() {
	if s == nil {
		return
	}

	_ = s.db.Stop()
	_ = os.RemoveAll(s.root)
}

// sweep stops servers whose test process is gone: a run killed outright never reached its own Stop. A live pid's server is another test process's, running now, and is left alone.
func sweep() {
	entries, err := os.ReadDir(workRoot())
	if err != nil {
		return
	}

	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || alive(pid) {
			continue
		}

		dir := filepath.Join(workRoot(), entry.Name())
		stopPostmaster(filepath.Join(dir, "data", "postmaster.pid"))
		_ = os.RemoveAll(dir)
	}
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)

	return err == nil || errors.Is(err, syscall.EPERM)
}

// stopPostmaster signals the server a dead run left, but only a process that is still a postgres: its pid may since belong to something else.
func stopPostmaster(pidFile string) {
	body, err := os.ReadFile(pidFile) //nolint:gosec // a path under this fixture's own work directory
	if err != nil {
		return
	}

	first, _, _ := strings.Cut(string(body), "\n")

	pid, err := strconv.Atoi(strings.TrimSpace(first))
	if err != nil || pid <= 1 {
		return
	}

	name, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output() //nolint:gosec,noctx // pid parsed above; a one-shot probe
	if err != nil || !strings.HasSuffix(strings.TrimSpace(string(name)), "postgres") {
		return
	}

	terminate(pid)
}
