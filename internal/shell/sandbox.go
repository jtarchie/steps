package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jtarchie/steps/internal/redact"
)

// sandboxPolicy is what a fenced host command may touch. Paths are symlink-resolved, because an OS sandbox matches the real path: a rule naming /var never matches a write to /private/var.
type sandboxPolicy struct {
	writable []string
	denyRead []string
	network  bool
}

// sandboxer is the seam an OS sandbox fills. sandbox_darwin.go is seatbelt (sandbox-exec); every other OS refuses rather than running the command unfenced.
type sandboxer interface {
	command(policy sandboxPolicy, argv []string) ([]string, error)
}

// SandboxHelper is the hidden steps subcommand a linux fence re-executes steps as: Landlock restricts the process that asks, so steps cannot fence a child without becoming that child first.
const SandboxHelper = "__sandbox"

// sandboxHelper is set once at process start by a binary that handles SandboxHelper (cli.SandboxHelperMain), never by a test toggling it.
var sandboxHelper atomic.Bool //nolint:gochecknoglobals // a fact about the running binary, fixed before anything runs

var errNoSandboxHelper = errors.New("sandbox: this binary has not registered as the sandbox helper (cli.SandboxHelperMain), and re-executing one that does not handle " + SandboxHelper + " runs it again from the top: a test binary reruns its whole suite, and that one spawns more")

// RegisterSandboxHelper says this binary handles SandboxHelper as its first argument, so a linux fence may re-execute it. Once, at process start; there is no undo.
func RegisterSandboxHelper() { sandboxHelper.Store(true) }

// helperArgv is how a linux fence starts the helper: this binary, only if it registered as one.
func helperArgv(registered bool) ([]string, error) {
	if !registered {
		return nil, errNoSandboxHelper
	}

	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("sandbox: cannot name the steps binary to re-execute: %w", err)
	}

	return []string{self, SandboxHelper}, nil
}

// credentialPaths are the home-relative paths a fenced command may not read. Reads are otherwise open: a host command needs its toolchain wherever the operator installed it, and enumerating that is what makes deny-default reads unusable.
var credentialPaths = []string{ //nolint:gochecknoglobals // static, read-only list
	".ssh", ".aws", ".config/gh", ".config/gcloud", ".kube", ".gnupg", ".netrc", ".docker", "Library/Keychains",
	".git-credentials", ".config/git/credentials", ".npmrc", ".pypirc", ".cargo/credentials", ".cargo/credentials.toml",
	".azure", ".terraform.d", ".config/op", ".pgpass", ".pg_service.conf", privateDir,
	// flyctl's login only: ~/.fly/bin is where its installer puts the binary.
	".fly/config.yml", ".config/doctl", "Library/Application Support/doctl",
	// The agent CLIs' file logins, which steps hands HOME to the CLI child to find, and claude's transcripts, which hold what every other step's agent read. Not all of ~/.claude: a fenced command may be there for its settings and skills, and the CLI child is never fenced.
	".claude/.credentials.json", ".claude.json", ".claude/projects", ".codex/auth.json",
}

// credentialEnv are the variables that move one of those files, each with what under its value to deny: "" is the value itself. A tool, the daemon's own docker and AWS clients among them, reads the moved file, so the fixed list alone would hide an empty place.
var credentialEnv = map[string][]string{ //nolint:gochecknoglobals // static, read-only table
	"AWS_SHARED_CREDENTIALS_FILE":    {""},
	"AWS_CONFIG_FILE":                {""},
	"AWS_WEB_IDENTITY_TOKEN_FILE":    {""},
	"GOOGLE_APPLICATION_CREDENTIALS": {""},
	"CLOUDSDK_CONFIG":                {""},
	"AZURE_CONFIG_DIR":               {""},
	"DOCKER_CONFIG":                  {""},
	"KUBECONFIG":                     {""}, // a list, as PATH is
	"GH_CONFIG_DIR":                  {""},
	"GNUPGHOME":                      {""},
	"NETRC":                          {""},
	"NPM_CONFIG_USERCONFIG":          {""},
	"PGPASSFILE":                     {""},
	"PGSERVICEFILE":                  {""},
	"CARGO_HOME":                     {"credentials", "credentials.toml"},
	"CLAUDE_CONFIG_DIR":              {".credentials.json", ".claude.json", "projects"},
	"CODEX_HOME":                     {"auth.json"},
	"XDG_CONFIG_HOME":                {"gh", "git/credentials", "op", "doctl"},
}

// privateDir is home-relative, not under the temp dir: home is already walked child by child for the paths above, where hiding one entry of the shared temp dir would make Landlock stop reading whatever appears there after the command starts.
const privateDir = ".config/steps/private"

// PrivateDir is where steps keeps a secret that a host child of its own must read from a file. Every host fence denies reading it, which mode 0600 does not: a fenced command runs as the same user.
func PrivateDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("private dir: %w", err)
	}

	dir := filepath.Join(home, privateDir)

	err = os.MkdirAll(dir, 0o700)
	if err != nil {
		return "", fmt.Errorf("private dir: %w", err)
	}

	return dir, nil
}

// stateFile is the sqlite state database this process holds. A fence denies reading it because on macOS a fenced command can read this process's environment (sysctl kern.procargs2), STEPS_ENCRYPTION_KEY included, and the database is what that key unseals. One per process, as the vault over it is, so the last call wins.
var stateFile atomic.Pointer[string] //nolint:gochecknoglobals // one state database per process

// HideState puts a sqlite state database, and the -wal and -shm files beside it, on the deny-read list of every fence built after.
func HideState(path string) error {
	// Abs now: the fence is built later, and seatbelt matches absolute paths only.
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("sandbox: resolve the state database %q: %w", path, err)
	}

	stateFile.Store(&abs)

	return nil
}

// hostFence is one sandboxed HostRunner: its policy and the private TMPDIR it owns, which Close removes.
type hostFence struct {
	box    sandboxer
	policy sandboxPolicy
	tmp    string
	probed sync.Once
	// unusable is the probe's answer, kept so every later command of the step fails the same way.
	unusable error
}

// newHostFence fences commands that may write only under cwd and a fresh private TMPDIR. The shared temp dir is not writable: it is where every other step's workspace lives.
func newHostFence(box sandboxer, cwd string, network bool) (*hostFence, error) {
	tmp, err := os.MkdirTemp("", "steps-sandbox-")
	if err != nil {
		return nil, fmt.Errorf("sandbox: private TMPDIR: %w", err)
	}

	fence := &hostFence{box: box, tmp: tmp, policy: sandboxPolicy{network: network}}

	err = fence.build(cwd)
	if err != nil {
		return nil, errors.Join(err, fence.close())
	}

	return fence, nil
}

func (f *hostFence) build(cwd string) error {
	for _, dir := range []string{f.tmp, cwd} {
		if dir == "" {
			continue // a resource check runs with no tree
		}

		// Abs first: seatbelt matches absolute paths only, so a relative cwd (a daemon's default .steps/workspace) is a rule that never matches.
		abs, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("sandbox: resolve %q: %w", dir, err)
		}

		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return fmt.Errorf("sandbox: resolve %q: %w", dir, err)
		}

		f.policy.writable = append(f.policy.writable, resolved)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("sandbox: cannot name the credential paths to deny: %w", err)
	}

	f.policy.denyRead = denyReadPaths(home)

	return nil
}

// hiddenFiles are the credential files this process was told of by a flag or a worker's URL, by absolute path.
var hiddenFiles sync.Map //nolint:gochecknoglobals // what one process was started with

// HideFile puts a file this process authenticates with on the deny-read list of every fence built after.
func HideFile(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("sandbox: resolve %q: %w", path, err)
	}

	hiddenFiles.Store(abs, struct{}{})

	return nil
}

// movedCredentials are the paths credentialEnv names in this process's environment. One that is home or above it is left out: denying that denies every toolchain under it.
func movedCredentials(home string) []string {
	var out []string

	for name, under := range credentialEnv {
		for _, value := range filepath.SplitList(os.Getenv(name)) {
			if value == "" {
				continue
			}

			value, err := filepath.Abs(value)
			if err != nil {
				continue
			}

			for _, rel := range under {
				path := filepath.Join(value, rel)

				inside, err := filepath.Rel(path, home)
				if err == nil && filepath.IsLocal(inside) {
					continue
				}

				out = append(out, path)
			}
		}
	}

	return out
}

// stateBackups are the copies an upgrade left beside a state database, <db>.v<n>.bak, and one it was still writing. Listed rather than globbed: a path holding [ or * is a pattern to Glob.
func stateBackups(db string) []string {
	dir, base := filepath.Split(db)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil // no directory yet, so no backup in it
	}

	var out []string

	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, base+".v") && (strings.HasSuffix(name, ".bak") || strings.HasSuffix(name, ".bak.tmp")) {
			out = append(out, dir+name)
		}
	}

	return out
}

// denyReadPaths names each credential path both as spelled and as resolved, so a dotfile manager symlinking ~/.ssh elsewhere does not slip it past a rule matching the real path.
func denyReadPaths(home string) []string {
	paths := movedCredentials(home)

	for _, rel := range credentialPaths {
		paths = append(paths, filepath.Join(home, rel))
	}

	// steps' own MCP logins from before they were sealed into the database; one not used since is still there in the clear.
	config, err := os.UserConfigDir()
	if err == nil {
		paths = append(paths, filepath.Join(config, "steps", "mcp"))
	}

	hiddenFiles.Range(func(path, _ any) bool {
		paths = append(paths, path.(string)) //nolint:forcetypeassert // HideFile stores nothing else

		return true
	})

	var out []string

	for _, path := range paths {
		out = append(out, path)

		// realPath, not EvalSymlinks: the private dir may not exist until an agent step first needs it, and seatbelt still has to match it under a symlinked home then.
		resolved := realPath(path)
		if resolved != path {
			out = append(out, resolved)
		}
	}

	db := stateFile.Load()
	if db == nil {
		return out
	}

	// The sidecars are named off the resolved database too: sqlite keeps them beside the file a symlinked database points at.
	for _, path := range slices.Compact([]string{*db, realPath(*db)}) {
		out = append(out, path, path+"-wal", path+"-shm")
		out = append(out, stateBackups(path)...)
	}

	return out
}

// ready probes the fence before the step's first command, so a sandbox that cannot apply (an unsupported OS, or steps itself inside a sandbox that forbids nesting) is an infrastructure error rather than every command exiting nonzero, which would read as the step saying no. At the first command rather than in NewRunner, which has no context, and so a cache hit never pays for it.
func (f *hostFence) ready(ctx context.Context) error {
	f.probed.Do(func() { f.unusable = f.probe(ctx) })

	return f.unusable
}

func (f *hostFence) probe(ctx context.Context) error {
	argv, err := f.box.command(f.policy, []string{"sh", "-c", ":"})
	if err != nil {
		return err
	}

	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput() //nolint:gosec // argv is the fixed sandbox wrapper around a no-op
	if err != nil {
		// %v, never %w: an *exec.ExitError in the chain makes IsExitError call this the step saying no.
		return fmt.Errorf("sandbox: cannot apply the host sandbox here: %v: %s", err, out) //nolint:errorlint // see above
	}

	return nil
}

// startedShim runs first inside the fence: it writes one byte to fd 3 and closes it, then becomes argv, which must start with a command, never a dash: bash's exec takes a leading -c as its own option. A sandbox that fails to apply exits with a status of its own (the linux helper's 2, sandbox-exec's 65 or 71) that a command may also choose, so only the byte says the command ran (#376). A positive byte rather than an error written on failure: a helper that dies before writing anything reads as broken too.
func startedShim(argv []string) []string {
	return append([]string{"sh", "-c", `printf . >&3 && exec 3>&- "$@"`, "sh"}, argv...)
}

// wrap probes the fence once, then puts argv inside it behind startedShim, env on the private TMPDIR, and opens the pipe the shim reports on.
func (f *hostFence) wrap(ctx context.Context, argv, env []string) ([]string, []string, *startSignal, error) {
	err := f.ready(ctx)
	if err != nil {
		return nil, nil, nil, err
	}

	argv, err = f.box.command(f.policy, startedShim(argv))
	if err != nil {
		return nil, nil, nil, err
	}

	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("sandbox: start signal: %w", err)
	}

	return argv, f.env(env), &startSignal{r: r, w: w}, nil
}

// startSignal is the pipe the shim reports on, and the start of what the fence printed. Nil for an unfenced command, which has no shim.
type startSignal struct {
	r, w *os.File
	// said keeps the head of stderr, where a fence that never started the command put its reason, so a run: that was never captured still names it.
	said headWriter
	// beforeRead stalls the read in tests: a loaded machine can, and the answer must not change.
	beforeRead func()
}

// sent reports whether the shim wrote its byte, and closes the pipe. Asked after Wait, so the byte is in the pipe already or never coming.
func (s *startSignal) sent() bool {
	_ = s.w.Close()
	defer func() { _ = s.r.Close() }()

	if s.beforeRead != nil {
		s.beforeRead()
	}

	return readyByte(s.r)
}

// files is what the command inherits from fd 3 on: the write end.
func (s *startSignal) files() []*os.File {
	if s == nil {
		return nil
	}

	return []*os.File{s.w}
}

// stderr is w, and for a fenced command the head of it too.
func (s *startSignal) stderr(w io.Writer) io.Writer {
	if s == nil {
		return w
	}

	return io.MultiWriter(w, &s.said)
}

// check is an infrastructure error when the fence ended without the shim reporting, and closes the pipe either way.
func (s *startSignal) check(ctx context.Context, cmd Command, runErr error) error {
	if s == nil {
		return nil
	}

	if s.sent() || !processStarted(runErr) {
		return nil
	}

	// "exit status 2" or "signal: killed" as text; runErr stays out of the chain, since an *exec.ExitError there makes IsExitError call it the step saying no.
	how := "exit status 0"

	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		how = exitErr.String()
	}

	err := fmt.Errorf("sandbox: the fence ended (%s) without starting command %q", how, redact.Command(cmd.Script))
	if said := strings.TrimSpace(redact.Command(redact.SecretsFrom(ctx).String(s.said.String()))); said != "" {
		err = fmt.Errorf("%w: %s", err, said)
	}

	return wrapIfCanceled(ctx, err)
}

// headWriterMax bounds what a fence's reason may take: it is a line or two, and a command that did start may print without end.
const headWriterMax = 4096

// headWriter keeps the first headWriterMax bytes written to it and accepts the rest unkept.
type headWriter struct{ buf bytes.Buffer }

func (h *headWriter) Write(p []byte) (int, error) {
	if room := headWriterMax - h.buf.Len(); room > 0 {
		h.buf.Write(p[:min(len(p), room)])
	}

	return len(p), nil
}

func (h *headWriter) String() string { return h.buf.String() }

// env points every temp-dir variable at the private TMPDIR. os/exec keeps the last duplicate, so appending overrides the allowlisted ones.
func (f *hostFence) env(base []string) []string {
	return append(base, "TMPDIR="+f.tmp, "TMP="+f.tmp, "TEMP="+f.tmp)
}

func (f *hostFence) close() error {
	err := os.RemoveAll(f.tmp)
	if err != nil {
		return fmt.Errorf("sandbox: remove private TMPDIR: %w", err)
	}

	return nil
}
