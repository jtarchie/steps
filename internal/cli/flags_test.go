package cli

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/kong"

	"github.com/jtarchie/steps/internal/config"
)

// helpOf is what `steps <command> --help` prints.
func helpOf(t *testing.T, command string) string {
	t.Helper()

	var out bytes.Buffer

	parser, err := kong.New(&CLI{}, kong.Name("steps"), kong.Vars{"version": "test"}, kong.Writers(&out, &out), kong.Exit(func(int) {}))
	if err != nil {
		t.Fatalf("kong.New: %v", err)
	}

	_, _ = parser.Parse([]string{command, "--help"})

	return out.String()
}

// TestOnlyTheLocalCommandsOfferDeliver: web refused --deliver while its help listed it, inherited from the flags run and test share with it.
func TestOnlyTheLocalCommandsOfferDeliver(t *testing.T) {
	t.Parallel()

	for _, command := range []string{"run", "test"} {
		if !strings.Contains(helpOf(t, command), "--deliver") {
			t.Errorf("steps %s --help does not offer --deliver", command)
		}
	}

	if help := helpOf(t, "web"); strings.Contains(help, "--deliver") {
		t.Errorf("steps web --help offers --deliver, which a daemon has no use for:\n%s", help)
	}
}

// TestReadOnlyHelpNamesWhatItWithholds: it once named a resume control no page has and left out four that it withholds.
func TestReadOnlyHelpNamesWhatItWithholds(t *testing.T) {
	t.Parallel()

	help := strings.Join(strings.Fields(helpOf(t, "web")), " ")

	for _, want := range []string{"trigger", "retry", "approve", "answer", "release", "pause", "abort", "mcp connect and test", "mcp_exports"} {
		if !strings.Contains(help, want) {
			t.Errorf("--read-only help does not name %q:\n%s", want, help)
		}
	}

	if strings.Contains(help, "resume") {
		t.Errorf("--read-only help names a resume control the web UI does not have:\n%s", help)
	}
}

func TestDBAcceptsWhatADriverCanOpen(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"state.db",
		"sqlite://state.db",
		"postgres://ci@db.internal/steps",
		"postgresql://ci@db.internal:5433/steps?sslmode=verify-full&search_path=ci",
		// A unix socket names no host in the authority, and libpq reads it from the query.
		"postgres:///steps?host=/var/run/postgresql",
	} {
		var db DB

		err := db.UnmarshalText([]byte(raw))
		if err != nil {
			t.Errorf("UnmarshalText(%q) = %v, want it accepted", raw, err)
		}
	}
}

func TestDBRefusesWhatWouldOpenTheWrongThing(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"mysql://u:hunter22@h/db":      "no driver for mysql://",
		"postgres:steps":               "postgres: needs //",
		"postgresql:steps":             "postgres: needs //",
		"sqlite:state.db":              "sqlite: needs //",
		"sqlite://":                    "names no file",
		"state.db?_busy_timeout=1":     "no query string",
		"file:/srv/state.db":           "does not take a file: URI",
		"file:state.db?mode=ro":        "does not take a file: URI",
		"sqlite://file:state.db":       "does not take a file: URI",
		"postgres://u:hunter22@h:x/db": "does not parse",
	} {
		var db DB

		err := db.UnmarshalText([]byte(raw))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("UnmarshalText(%q) = %v, want a refusal saying %q", raw, err, want)

			continue
		}

		if strings.Contains(err.Error(), "hunter22") {
			t.Errorf("refusing %q printed its password: %v", raw, err)
		}
	}
}

// A State is printed in the daemon's banner, its errors and every hint; String is what %s calls, so it is the redaction.
func TestStatePrintsWithoutItsPassword(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{ //nolint:gosec // G101: fixture passwords, the thing being redacted
		"postgres://ci:hunter22@db/steps":                          "postgres://ci@db/steps",
		"postgres://ci@db/steps?password=hunter22&sslmode=require": "postgres://ci@db/steps?sslmode=require",
		"postgres://ci@db/steps?sslpassword=hunter22":              "postgres://ci@db/steps",
		".steps/app.yml.db":                                        ".steps/app.yml.db",
	} {
		if got := State(raw).String(); got != want {
			t.Errorf("State(%q).String() = %q, want %q", raw, got, want)
		}
	}
}

// A handler that renders by kind rather than by Stringer — JSON marshals a string-kinded value as its bytes — must not be what decides whether a password is logged.
func TestStateLogsWithoutItsPassword(t *testing.T) {
	t.Parallel()

	var out strings.Builder

	slog.New(slog.NewJSONHandler(&out, nil)).Info("opened", "db", State("postgres://ci:hunter22@db/steps"))

	if strings.Contains(out.String(), "hunter22") || !strings.Contains(out.String(), `"db":"postgres://ci@db/steps"`) {
		t.Errorf("logged %s", out.String())
	}
}

func TestShellArgQuotesOnlyWhatAShellWouldSplit(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]string{
		".steps/app.yml.db":       ".steps/app.yml.db",
		"postgres://ci@db/steps":  "postgres://ci@db/steps",
		"postgres://db/s?a=1&b=2": "'postgres://db/s?a=1&b=2'",
		"it's here.db":            `'it'\''s here.db'`,
		"":                        "''",
	} {
		if got := shellArg(value); got != want {
			t.Errorf("shellArg(%q) = %s, want %s", value, got, want)
		}
	}
}

// TestVersionFallsBackToTheModuleVersion: `go install …@v0.1.0` stamps no ldflags, and printed "dev" while the go command had recorded which version it built.
func TestVersionFallsBackToTheModuleVersion(t *testing.T) {
	t.Parallel()

	installed := func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Main: debug.Module{Version: "v0.1.0"}}, true
	}

	if got := moduleVersion("dev", installed); got != "v0.1.0" {
		t.Errorf("unstamped go install build = %q, want the module version", got)
	}

	if got := moduleVersion("v0.2.0", installed); got != "v0.2.0" {
		t.Errorf("stamped build = %q, want the stamp to win", got)
	}

	devel := func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, true
	}

	if got := moduleVersion("dev", devel); got != "dev" {
		t.Errorf("go run build = %q, want dev", got)
	}

	if got := moduleVersion("dev", func() (*debug.BuildInfo, bool) { return nil, false }); got != "dev" {
		t.Errorf("no build info = %q, want dev", got)
	}
}

// A shared temp directory is anyone's to write, so the scratch root placed defaults to is refused when it is not this user's alone.
func TestClaimScratchRefusesADirectoryOthersCanOpen(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ours, open, link := filepath.Join(dir, "ours"), filepath.Join(dir, "open"), filepath.Join(dir, "link")

	err := errors.Join(claimScratch(ours), claimScratch(ours))
	if err != nil {
		t.Errorf("our own directory was refused: %v", err)
	}

	err = errors.Join(os.Mkdir(open, 0o700), os.Chmod(open, 0o777), os.Symlink(ours, link)) //nolint:gosec // the mode under test
	if err != nil {
		t.Fatal(err)
	}

	if claimScratch(open) == nil || claimScratch(link) == nil {
		t.Error("a directory others can open, or a link to one, was accepted")
	}
}

// A daemon always keeps its trees: beside its sqlite file, or for a postgres one where the default state would be; never a temp directory removed at exit, which would keep no cache at all.
func TestADaemonsWorkspaceRootIsDurableByDefault(t *testing.T) {
	t.Parallel()

	for state, want := range map[State]string{
		"/var/lib/steps/state.db":        "/var/lib/steps/workspace",
		State(DefaultDaemonState):        ".steps/workspace",
		"postgres://steps@db.invalid/ci": ".steps/workspace",
	} {
		if got := daemonWorkspaceRoot(state); got != want {
			t.Errorf("daemonWorkspaceRoot(%s) = %q, want %q", state, got, want)
		}
	}

	if got := (ExecFlags{WorkspaceRoot: "/srv/trees"}).workspace(daemonWorkspaceRoot("/var/lib/steps/state.db")).Root; got != "/srv/trees" {
		t.Errorf("--workspace-root /srv/trees gave root %q, want the flag to win over the default", got)
	}
}

// Every value differs, so a flag handed to the wrong default shows.
func TestOperatorFlagsReachThePipeline(t *testing.T) {
	t.Parallel()

	var cfg config.Config

	OperatorFlags{MemoryEntries: 7, PreflightTimeout: 9 * time.Second, PreflightCache: 11 * time.Minute, MaxWebhookBody: 13}.Apply(&cfg)

	settings := cfg.PreflightSettings()
	if cfg.MemoryEntriesLimit() != 7 || settings.ProbeTimeout() != 9*time.Second || settings.CacheWindow() != 11*time.Minute || cfg.WebhookBodyCeiling() != 13 {
		t.Errorf("entries %d, preflight %s/%s, body %d; want 7, 9s/11m0s, 13", cfg.MemoryEntriesLimit(), settings.ProbeTimeout(), settings.CacheWindow(), cfg.WebhookBodyCeiling())
	}
}
