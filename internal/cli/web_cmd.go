package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/pipeline"
	"github.com/jtarchie/steps/internal/scheduler"
	"github.com/jtarchie/steps/internal/secret"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/telemetry"
	"github.com/jtarchie/steps/internal/trigger"
	"github.com/jtarchie/steps/internal/web"
)

// WebCmd is the daemon: it serves the pipeline UI, holds whatever pipelines
// have been set into it, polls their trigger: true resources, and runs the
// jobs both of those enqueue.
//
// It takes no pipeline arguments, and that is the whole shape of it: a
// pipeline arrives by `steps pipeline set` and by nothing else, so vars are
// per-set rather than process-wide, a pipeline's identity is a name somebody
// chose rather than a filename, and a change happens when somebody asks for
// it rather than when a file moves. Nothing here watches a file.
//
// It binds loopback by default and authentication is opt-in (basic auth, local users, sign-in providers), because by default there is
// nothing to authenticate against — this is the local runner's own front end,
// in the same trust domain as the shell that started it. `steps pipeline set`
// makes that sharper than it was: a pipeline is arbitrary commands, so the
// set endpoint is a remote shell. --listen exists for the person who has
// decided that is what they want, not as a default.
type WebCmd struct {
	ExecFlags     `embed:""`
	HistoryFlags  `embed:""`
	OperatorFlags `embed:""`
	// Its own --db rather than StateFlags, whose --name binds nothing here: a name is chosen by `steps pipeline set -p`, and a flag that parses and threads nowhere reads as configured.
	DB            DB                `help:"state database: a sqlite file path, sqlite:// or postgres:// url (default: .steps/steps.db)"                             name:"db"                                                                                                      placeholder:"URL"`
	Listen        string            `default:"127.0.0.1:8088"                                                                                                       help:"address to serve on"`
	Interval      time.Duration     `default:"30s"                                                                                                                  help:"how often to check trigger: true resources"`
	SecretCache   time.Duration     `default:"1m"                                                                                                                   help:"how long a secret looked up for a poll or a webhook delivery is reused before its source is asked again" name:"secret-cache-duration"`
	MaxConcurrent int               `default:"1"                                                                                                                    help:"maximum number of queued jobs running at once, per pipeline"`
	MaxRuns       int               `default:"0"                                                                                                                    help:"maximum number of runs at once across every pipeline (0 is no limit)"`
	Pin           map[string]string `help:"pin a version field, e.g. number=87 (repeatable)"                                                                        name:"pin"`
	Force         bool              `help:"ignore the step cache and re-run every step, even if unchanged (version: every still takes only versions not yet built)"`
	// A statement about the BROWSER's surface only; `steps pipeline set` is the deployment path and is deliberately not withheld — see docs/web.md.
	ReadOnly bool `help:"serve the pages without their controls (trigger, retry, approve/reject, answer, release, pause, abort, mcp connect and test) and serve no mcp_exports" name:"read-only"`
	// Both or neither, refused below: half a pair is a daemon somebody believes is protected. The password flag is accepted, but the env var is the one to use: a password on a command line is in every ps listing and every shell history, and a config file refuses it.
	BasicAuthUsername string   `env:"STEPS_BASIC_AUTH_USERNAME"                                                                                                                                                         help:"require this HTTP Basic username on every route but POST /p/<pipeline>/hooks/<resource>" name:"basic-auth-username"`
	BasicAuthPassword string   `env:"STEPS_BASIC_AUTH_PASSWORD"                                                                                                                                                         help:"the password that goes with it"                                                          name:"basic-auth-password"`
	LocalUser         []string `help:"a local account as name:bcrypt-hash, the line htpasswd -nbB writes (repeatable)"                                                                                                  name:"local-user"                                                                              placeholder:"NAME:HASH"`
	ActivityHistory   int      `default:"10000"                                                                                                                                                                         help:"how many entries the activity log keeps, across every pipeline (0 is no limit)"          name:"activity-history"`
	OneOffHistory     int      `default:"10"                                                                                                                                                                            help:"how many finished steps run --target one-offs stay served (0 is no limit)"               name:"one-off-history"`
	OneOffInputMax    int64    `default:"1073741824"                                                                                                                                                                    help:"how many bytes a steps run --target --input may send, unpacked (0 is no limit)"          name:"one-off-input-max-bytes"`
	Role              []string `help:"who may do what, as role=rule: viewer, operator or admin, and an expression over Provider, UserID, ID, Email, Organizations and Groups (repeatable; with any, admin is required)" name:"role"                                                                                    placeholder:"ROLE=RULE"         sep:"none"`
	MCPAccess         string   `help:"who may connect an agent to read this daemon at /mcp, as a rule in --role's language (default: anyone with the viewer role)"                                                      name:"mcp-access"                                                                              placeholder:"RULE"`
	GitHubClientID    string   `help:"sign people in with GitHub: the OAuth app's client id"                                                                                                                            name:"github-client-id"                                                                        placeholder:"ID"`
	GitHubSecretEnv   string   `default:"STEPS_GITHUB_CLIENT_SECRET"                                                                                                                                                    help:"the environment variable holding that app's client secret"                               name:"github-client-secret-env" placeholder:"NAME"`
	GoogleClientID    string   `help:"sign people in with Google: the OAuth client id"                                                                                                                                  name:"google-client-id"                                                                        placeholder:"ID"`
	GoogleSecretEnv   string   `default:"STEPS_GOOGLE_CLIENT_SECRET"                                                                                                                                                    help:"the environment variable holding that client's secret"                                   name:"google-client-secret-env" placeholder:"NAME"`
	LocalUsersFile    string   `help:"an htpasswd file of local accounts, bcrypt hashes only"                                                                                                                           name:"local-users-file"                                                                        placeholder:"PATH"              type:"existingfile"`
	// Implied on a loopback listen (hostOptions); elsewhere opt-in, because a reverse proxy forwards the client's Host, so only the operator knows this daemon's names; see docs/web.md#security.
	AllowedHost []string `env:"STEPS_ALLOWED_HOSTS" help:"refuse any request whose Host is not this name (repeatable; loopback names are always allowed, and on a loopback --listen so is --external-url's)" name:"allowed-host" placeholder:"NAME"`
	// No env: binding: a STEPS_*-shaped name invites confusion with the variable this one sets.
	ExternalURL string `help:"the URL steps publish to every step as STEPS_URL (default http://<listen>)" name:"external-url"`
	// Not an enum tag: a mistyped word is refused naming all three (checkFence).
	Fence string `default:"off" help:"what to do about a pipeline that runs a command unfenced (no image:, sandbox: where this machine has one, or privileged: true): off; warn to accept it and list each one on set and on its page; or enforce to refuse it, with no exceptions" name:"fence" placeholder:"POLICY"`
	// Not an enum tag, as fence is not (checkArtifacts).
	Artifacts string `default:"any" help:"whether a worker's files may be copied to this machine: any; warn to accept a pipeline that would and list each step on set; or placed to refuse it, and to fail a step that would do it in a run" name:"artifacts" placeholder:"POLICY"`
	// The daemon's alone: a pipeline cannot loosen it, and the same file still runs untagged under `steps run`.
	DefaultTag string `help:"the tag every step and resource that names none runs under, so nothing runs on this machine unless it cannot be placed (steps that run no command, in-process resource types); a pipeline that cannot comply is refused at set. Must be mapped by --worker" name:"default-tag" placeholder:"TAG"`
	// sep:"none" because a command holds commas. The daemon's alone: a pipeline cannot turn them off, and `steps run` does not read them.
	ToolHookPre     []string      `help:"a command run on this machine before every agent tool call in every pipeline, given the call as JSON on stdin; a nonzero exit refuses it (repeatable)"         name:"tool-hook-pre"                                                                                            placeholder:"CMD"        sep:"none"`
	ToolHookPost    []string      `help:"a command run on this machine after every agent tool call in every pipeline, given the call and its result as JSON on stdin; a failure is logged (repeatable)" name:"tool-hook-post"                                                                                           placeholder:"CMD"        sep:"none"`
	ToolHookTimeout time.Duration `default:"30s"                                                                                                                                                        help:"how long one --tool-hook-pre or --tool-hook-post run may take; a pre hook that runs out refuses the call" name:"tool-hook-timeout"`
	// The daemon's alone: `steps run` has nothing to probe a stalled worker back with, so a step there is refused at once.
	WorkerWait time.Duration `default:"30m" help:"how long a step waits for a stalled worker (one that failed to answer 3 times running) before it errors" name:"worker-wait"`
	// Web's alone, not global: `pipeline set` and `mcp login` already own --config, and only the daemon has settings that cannot be flags (configfile.go).
	Config string `env:"STEPS_CONFIG" help:"a YAML file of these flags, under a web: key (a flag on the command line wins; see docs/web.md)" name:"config" placeholder:"PATH"`

	// secrets is the config file's secret: section, set by BeforeResolve; nil when none is configured.
	secrets *secret.Resolver

	// published is the external URL Run resolved, which every OAuth address the daemon publishes is built from.
	published string

	// parse is what Run resolved the operator's model and type defaults to, for the daemon to load every pipeline under.
	parse []config.ParseOption
}

// needsSignIn refuses what a daemon nobody signs in to cannot keep: it answers every request as admin, and every step is handed STEPS_URL.
func (w *WebCmd) needsSignIn() error {
	// Any step could set a pipeline named after another and print its secrets.
	if w.secrets != nil {
		return errors.New("web: a secret source is configured and nobody can sign in, so any step could set a pipeline that reads another's secrets: add --local-user, --basic-auth-username or a sign-in provider")
	}

	// A sandbox: true step keeps loopback, so code the fence calls contained could set a pipeline of its own.
	if w.Fence == fenceEnforce {
		return errors.New("web: fence: enforce is set and nobody can sign in, so any step could set a pipeline the fence never judged it under: add --local-user, --basic-auth-username or a sign-in provider")
	}

	return nil
}

// checkDefaultTag refuses a default no --worker maps here rather than as every set's refusal.
func checkDefaultTag(tag string, workers map[string]string) error {
	if tag == "" {
		return nil
	}

	if strings.TrimSpace(tag) != tag || strings.Contains(tag, ",") {
		return fmt.Errorf("--default-tag %q is not a tag; name one worker's tag", tag)
	}

	if _, ok := workers[tag]; !ok {
		return fmt.Errorf("--default-tag %s names no worker; map it with --worker %s=<url>", tag, tag)
	}

	return nil
}

// externalURL is the STEPS_URL a daemon publishes: the flag, validated, or http://<listen>. Empty means unset — a wildcard listen address is no address a link could use.
func externalURL(listen, flag string) (string, error) {
	if flag != "" {
		return validExternalURL(flag)
	}

	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("web: --listen %q: %w", listen, err)
	}

	addr, err := netip.ParseAddr(host)
	if host == "" || (err == nil && addr.IsUnspecified()) {
		return "", nil
	}

	return "http://" + listen, nil
}

func validExternalURL(flag string) (string, error) {
	u, err := url.Parse(flag)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("web: --external-url %q must be an absolute http or https URL", flag)
	}

	// Userinfo would put credentials in every step's environment, every agent's env and every placed worker.
	if u.User != nil || strings.ContainsAny(flag, "?#") {
		return "", fmt.Errorf("web: --external-url %q must not carry credentials, a query or a fragment", flag)
	}

	return strings.TrimRight(flag, "/"), nil
}

// authOptions is the server's auth setting, and the refusal when only half of one was given.
func (w *WebCmd) authOptions() ([]web.Option, error) {
	if (w.BasicAuthUsername == "") != (w.BasicAuthPassword == "") {
		return nil, errors.New("web: --basic-auth-username and --basic-auth-password are both or neither — half a pair serves open access to a daemon somebody believes is protected")
	}

	var opts []web.Option

	if w.BasicAuthUsername != "" {
		opts = append(opts, web.WithBasicAuth(w.BasicAuthUsername, w.BasicAuthPassword))
	}

	users, err := w.localUsers()
	if err != nil {
		return nil, err
	}

	if len(users) > 0 {
		opts = append(opts, web.WithLocalUsers(users))
	}

	return opts, nil
}

// signedInOptions is what a daemon people sign in to adds: where their sessions are kept and, unless it is read-only, the exports served under their names. A browser on an open daemon has nothing to sign in as, so none of it applies there.
func (w *WebCmd) signedInOptions(opts []web.Option, state State, local *scheduler.LocalRunner) ([]web.Option, func(), error) {
	if len(opts) == 0 {
		return opts, func() {}, nil
	}

	accounts, err := openAccounts(state)
	if err != nil {
		return nil, nil, fmt.Errorf("web: %w", err)
	}

	opts = append(opts, web.WithSessions(accounts))

	// Not on a read-only daemon, since calling a tool is acting.
	if !w.ReadOnly {
		opts = append(opts, web.WithExporter(local))
	}

	return opts, func() { _ = accounts.Close() }, nil
}

// accessOptions adds the sign-in providers and the roles to the accounts authOptions read: what lets people in, then what they may do once in.
func (w *WebCmd) accessOptions(opts []web.Option, published string) ([]web.Option, error) {
	providers, err := w.signInProviders(published)
	if err != nil {
		return nil, err
	}

	opts = append(opts, providers...)

	roles, err := web.CompileRoles(w.Role)
	if err != nil {
		return nil, fmt.Errorf("web: %w", err)
	}

	// Before anything is opened: a provider with rules too loose for it is refused here, where the operator reads the reason, rather than by the server after a database was touched.
	if len(providers) > 0 {
		err = roles.AllowsProviders()
		if err != nil {
			return nil, fmt.Errorf("web: %w", err)
		}
	}

	if len(opts) == 0 {
		err = w.needsSignIn()
		if err != nil {
			return nil, err
		}
	}

	opts, err = w.mcpAccessOption(opts)
	if err != nil {
		return nil, err
	}

	if len(w.Role) == 0 {
		return opts, nil
	}

	if len(opts) == 0 {
		return nil, errors.New("web: --role decides what signed-in people may do, and nobody can sign in: add --local-user or a sign-in provider")
	}

	return append(opts, web.WithRoles(roles)), nil
}

// mcpAccessOption compiles --mcp-access, refusing it where nobody signs in: there it would decide nothing, and read as protection.
func (w *WebCmd) mcpAccessOption(opts []web.Option) ([]web.Option, error) {
	program, err := web.CompileMCPAccess(w.MCPAccess)
	if err != nil {
		return nil, fmt.Errorf("web: %w", err)
	}

	if program == nil {
		return opts, nil
	}

	if len(opts) == 0 {
		return nil, errors.New("web: --mcp-access decides who may connect an agent, and nobody can sign in: add --local-user or a sign-in provider")
	}

	return append(opts, web.WithMCPAccess(program)), nil
}

// signInProviders is the GitHub and Google sign-in a client id asks for. Each needs its secret, read from the environment so it is never on a command line, and the URL a provider sends the browser back to.
func (w *WebCmd) signInProviders(published string) ([]web.Option, error) {
	var providers []web.SignInProvider

	for _, want := range []struct {
		flag, id, secretEnv string
		make                func(id, secret, base string) web.SignInProvider
	}{
		{"--github-client-id", w.GitHubClientID, w.GitHubSecretEnv, func(id, secret, base string) web.SignInProvider { return web.GitHubSignIn(id, secret, base, nil) }},
		{"--google-client-id", w.GoogleClientID, w.GoogleSecretEnv, func(id, secret, base string) web.SignInProvider { return web.GoogleSignIn(id, secret, base, nil) }},
	} {
		if want.id == "" {
			continue
		}

		secret := os.Getenv(want.secretEnv)
		if secret == "" {
			return nil, fmt.Errorf("web: %s needs its client secret in $%s, which is unset", want.flag, want.secretEnv)
		}

		if published == "" {
			return nil, fmt.Errorf("web: %s needs --external-url, the address a provider sends the browser back to", want.flag)
		}

		providers = append(providers, want.make(want.id, secret, published))
	}

	if len(providers) == 0 {
		return nil, nil
	}

	return []web.Option{web.WithSignInProviders(providers...)}, nil
}

// localUsers is every account --local-user and --local-users-file name; a name given twice is refused, since which password won would be an accident of order.
func (w *WebCmd) localUsers() ([]web.LocalUser, error) {
	users := make([]web.LocalUser, 0, len(w.LocalUser))

	for _, entry := range w.LocalUser {
		user, err := web.ParseLocalUser(entry)
		if err != nil {
			return nil, fmt.Errorf("web: --local-user: %w", err)
		}

		users = append(users, user)
	}

	if w.LocalUsersFile != "" {
		err := shell.HideFile(w.LocalUsersFile)
		if err != nil {
			return nil, err //nolint:wrapcheck // it names the file
		}

		file, err := os.Open(w.LocalUsersFile)
		if err != nil {
			return nil, fmt.Errorf("web: --local-users-file: %w", err)
		}

		defer func() { _ = file.Close() }()

		fromFile, err := web.ParseLocalUsers(file)
		if err != nil {
			return nil, fmt.Errorf("web: --local-users-file %s: %w", w.LocalUsersFile, err)
		}

		users = append(users, fromFile...)
	}

	seen := map[string]bool{w.BasicAuthUsername: w.BasicAuthUsername != ""}

	for _, user := range users {
		if seen[user.Name] {
			return nil, fmt.Errorf("web: local user %q is given twice", user.Name)
		}

		seen[user.Name] = true
	}

	return users, nil
}

// allowedHosts refuses a value that is not a bare name: a URL would never equal a Host header, so every remote request would be refused and nothing would say why.
func (w *WebCmd) allowedHosts() error {
	for _, host := range w.AllowedHost {
		if host == "" || strings.ContainsAny(host, "/@?#") {
			return fmt.Errorf("web: --allowed-host %q must be a host name, optionally with a port, not a URL", host)
		}
	}

	return nil
}

// hostOptions is which Host names the daemon answers. A loopback listen has no name a browser reaches it by but a loopback one and the --external-url it is published at, so it refuses the rest with no list given — DNS rebinding. Any other listen leaves the list to the operator, because a reverse proxy forwards the client's name.
func (w *WebCmd) hostOptions() []web.Option {
	opts := []web.Option{web.WithAllowedHosts(w.AllowedHost)}

	if loopbackOnly(w.Listen) {
		var published []string

		parsed, err := url.Parse(w.published)
		if err == nil && parsed.Hostname() != "" {
			published = append(published, parsed.Hostname())
		}

		opts = append(opts, web.WithLoopbackHosts(published...))
	}

	return opts
}

// checkDurations refuses a duration flag no daemon could work with.
func (w *WebCmd) checkDurations() error {
	// Rejected rather than shrugged at: a server that quietly served forever
	// without ever polling would be the exact confusion this command's
	// polling default exists to remove.
	if w.Interval <= 0 {
		return fmt.Errorf("web: --interval must be positive, got %s", w.Interval)
	}

	// Zero would read as a memo that never expires, which is a run's, not a poll's.
	if w.SecretCache <= 0 {
		return fmt.Errorf("web: --secret-cache-duration must be positive, got %s", w.SecretCache)
	}

	if w.ToolHookTimeout <= 0 {
		return fmt.Errorf("web: --tool-hook-timeout must be positive, got %s", w.ToolHookTimeout)
	}

	return nil
}

// Run serves until canceled, holding whatever the state database says was set.
func (w *WebCmd) Run(streams Streams) error {
	err := w.checkDurations()
	if err != nil {
		return err
	}

	err = w.check()
	if err != nil {
		return err
	}

	err = errors.Join(checkFence(w.Fence), checkArtifacts(w.Artifacts, w.ArtifactStore), checkDefaultTag(w.DefaultTag, w.Worker))
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	w.parse, err = w.parseOptions()
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	// Before anything is opened or bound, so a half-configured credential pair costs nothing.
	opts, err := w.authOptions()
	if err != nil {
		return err
	}

	err = w.allowedHosts()
	if err != nil {
		return err
	}

	published, err := externalURL(w.Listen, w.ExternalURL)
	if err != nil {
		return err
	}

	opts, err = w.accessOptions(opts, published)
	if err != nil {
		return err
	}

	// Kept beside opts rather than in it: opts says whether anybody signs in, which the address does not.
	w.published = published

	ctx, cancel := streams.cancellable()
	defer cancel()

	// A daemon's runs are read in the browser, from their record: its terminal is log lines, so a step's bytes, a note's fallback and a prompt reach nobody here.
	ctx = events.WithOutput(ctx, events.Output{Headless: true})

	// A daemon is often a background group on the terminal that launched it, where a stray tty read or write would stop it whole; ignored, those get EIO instead.
	shell.IgnoreTerminalStops()

	ctx = pipeline.WithSecrets(ctx, w.secrets)
	ctx = pipeline.WithOperatorToolHooks(ctx, pipeline.OperatorToolHooks{Pre: w.ToolHookPre, Post: w.ToolHookPost, Timeout: w.ToolHookTimeout})

	ctx, base, err := w.ExecFlags.Apply(ctx)
	if err != nil {
		return err
	}

	return w.serve(ctx, opts, w.runBase(ctx, base, published))
}

// serve runs the UI, the set endpoint, and a poller and drainer per served
// pipeline, until the process is stopped.
//
// One process fills and drains every queue, because there is one daemon: a
// front end that drains a queue nothing fills is a runner that looks alive
// and notices nothing, and a second `steps web` on the same state database is
// the deployment mistake the one-process-per-file rule already names.
func (w *WebCmd) serve(ctx context.Context, opts []web.Option, base pipeline.Run) error {
	local := scheduler.NewLocalRunner(nil, base, w.MaxConcurrent)
	local.StopWith(ctx)
	local.LimitRuns(w.MaxRuns)

	var runner web.Runner
	if !w.ReadOnly {
		runner = local
	}

	state := DaemonStatePath(w.DB)

	_, err := useLogins(state, false)

	err = errors.Join(err, w.claimRoot(state))
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	readLog := func() (store.Reader, error) { return openStateReader(state) } //nolint:contextcheck // opening a store takes none

	opts, closeAccounts, err := w.signedInOptions(opts, state, local) //nolint:contextcheck // opening a store takes none
	if err != nil {
		return err
	}

	defer closeAccounts()

	server, err := web.New(nil, runner, append(append(opts, w.hostOptions()...), web.WithVersion(version()), web.WithCronNext(trigger.NextFire), web.WithCapacity(local), web.WithTracing(telemetry.Middleware(web.HealthPath)), web.WithActivityLog(readLog, w.ActivityHistory), web.WithExternalURL(w.published))...)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	defer func() { _ = server.Close() }()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Before the daemon, which starts drains: a worker parks only when this watch exists to wake it. Deferred before the daemon's Close, so it stops after the drains it wakes are gone.
	defer watchQueues(ctx, local, state)()

	held := newDaemon(pipeline.WithArtifacts(pipeline.WithWorkerWait(ctx, w.WorkerWait), w.Artifacts), server, local, state, w.ExecFlags, w.HistoryFlags, w.Interval)
	held.secretCache = w.SecretCache
	held.fence = fencePolicy{mode: w.Fence}
	held.artifacts = w.Artifacts
	held.defaultTag = w.DefaultTag
	held.operator = w.OperatorFlags
	held.parse = w.parse
	held.oneOffHistory = w.OneOffHistory
	held.oneOffInputMax = w.OneOffInputMax
	defer held.Close()

	// Deferred after Close, so it stops first: a collection must never read a store Close has shut.
	defer telemetry.ObserveQueue(held.pending)()
	defer telemetry.ObserveProcess()()
	defer telemetry.ObserveWorkers(func() []telemetry.WorkerState { return workerStates(held.base) })()

	// NOT withheld by --read-only, which has always been a statement about
	// the BROWSER's surface: `steps pipeline set` is the deployment path, and
	// a box that could never be configured is not a deployment. It is also
	// arbitrary command execution, which is why this binds loopback — see
	// docs/web.md.
	server.SetManager(held)

	err = held.load(ctx)
	if err != nil {
		return err
	}

	slog.InfoContext(ctx, "web.serving", "url", "http://"+w.Listen, "state", state)

	// A pipeline is arbitrary commands and a set is the endpoint that installs them, so an address anybody can reach with no credentials is worth saying out loud once.
	if len(opts) == 0 {
		level, risk := slog.LevelWarn, "anyone who can reach it can set a pipeline, which is arbitrary command execution"
		if loopbackOnly(w.Listen) {
			// Said, not warned: on a machine with one account it is nothing to act on, and it is the default.
			level, risk = slog.LevelInfo, "every account on this machine can set a pipeline, which is arbitrary command execution as you"
		}

		slog.Log(ctx, level, "web.no_auth", "listen", w.Listen,
			"risk", risk,
			"fix", "set --local-user (or --basic-auth-username and --basic-auth-password), and --allowed-host to refuse names that are not this daemon's (DNS rebinding)")
	}

	if len(server.Served()) == 0 {
		slog.InfoContext(ctx, "web.no_pipelines", "hint", "steps pipeline set -c pipeline.yml")
	}

	err = server.Start(ctx, w.Listen)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	return nil
}

// runBase is what every run this daemon starts shares. Every one goes through the one LocalRunner, so browser-, webhook- and trigger-started runs all see STEPS_URL.
func (w *WebCmd) runBase(ctx context.Context, base pipeline.Run, published string) pipeline.Run {
	if published == "" {
		slog.WarnContext(ctx, "web.steps_url_unset", "listen", w.Listen, "reason", "a wildcard address", "fix", "set --external-url")
	}

	base.Pinned, base.Force, base.ExternalURL = w.Pin, w.Force, published

	return base
}

// loopbackOnly answers whether this listen address can only be reached from this machine. An unparseable or name-based address answers false: the warning is the safe side of a guess.
func loopbackOnly(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}

	// The empty host of ":8088" is every interface, which net.ParseIP reads as nothing at all.
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return strings.EqualFold(host, "localhost")
	}

	return addr.IsLoopback()
}

// watchQueues runs the runner's one question for every pipeline's queue until the returned stop, which waits for it.
func watchQueues(ctx context.Context, local *scheduler.LocalRunner, state State) (stop func()) {
	var queues store.Reader

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	watch := local.WatchQueues(ctx, func(ctx context.Context) ([]string, error) {
		if queues == nil {
			// A daemon nobody has set a pipeline on has no database yet, and so no queue to ask.
			opened, err := openStateReader(state) //nolint:contextcheck // opening a store takes none
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, store.ErrNoState) {
				return nil, nil
			}

			if err != nil {
				return nil, err
			}

			queues = opened
		}

		return queues.PendingPipelines(ctx)
	})

	go func() {
		defer close(done)

		watch()
	}()

	return func() {
		cancel()
		<-done

		if queues != nil {
			_ = queues.Close()
		}
	}
}

// workerStates is the daemon registry's worker health in telemetry's terms.
func workerStates(ctx context.Context) []telemetry.WorkerState {
	health := pipeline.WorkerHealth(ctx)
	states := make([]telemetry.WorkerState, 0, len(health))

	for _, h := range health {
		states = append(states, telemetry.WorkerState{Tag: h.Tag, Stalled: h.Stalled, Contact: h.Contact})
	}

	return states
}
