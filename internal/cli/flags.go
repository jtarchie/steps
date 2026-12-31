package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/pipeline"
	"github.com/jtarchie/steps/internal/secret"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/postgres"
	"github.com/jtarchie/steps/internal/trigger"
	"github.com/jtarchie/steps/internal/workspace"
)

// StateFlags are the two flags every command that opens a state database
// carries: WHERE the database is, and WHAT this pipeline is called inside it.
//
// Embedded rather than repeated because they always travel together — a
// --db naming a shared file is exactly when --name starts to matter.
type StateFlags struct {
	DB   DB                `help:"state database: a sqlite file path, sqlite:// or postgres:// url (default: .steps/<pipeline>.db beside the YAML)" name:"db"   placeholder:"URL"`
	Name map[string]string `help:"name a pipeline inside the state db, e.g. --name infra=infra/pipeline.yml (repeatable)"                           name:"name"`
}

// ReadFlags is what a command that only READS a daemon's database needs: which database, and which pipeline in it.
//
// A NAME rather than a path, because a served pipeline no longer has a file
// here — `steps pipeline set` uploaded it, and the name is what the daemon,
// the /p/<slug> route and every row it wrote agree on. The database defaults
// to the daemon's own for the same reason: there is no YAML to derive one from.
type ReadFlags struct {
	DB       DB     `help:"state database: a sqlite file path, sqlite:// or postgres:// url (default: .steps/steps.db)" name:"db"       placeholder:"URL"`
	Pipeline string `help:"the pipeline's name in the state database"                                                   name:"pipeline" short:"p"`
}

// state is the database these flags name.
func (r ReadFlags) state() State { return DaemonStatePath(r.DB) }

// DB is the --db value: the state database as a bare sqlite path or as a url
// whose scheme picks the driver, the way --worker's ssh:// and aws:// pick a
// transport — sqlite:// or postgres:// (postgresql:// too). The switch is here
// in the CLI rather than in internal/store because the contract package
// cannot import its own drivers; db.go is where it is made.
//
// Checked while the flag is parsed, so an unknown scheme is a usage error
// before any command runs: opened as a file, `mysql://…` would have been a
// freshly created sqlite database of that name, and a job recorded into it.
//
// No refusal here repeats the value: a network url carries credentials, and a
// usage error lands in shell history and CI logs.
type DB string

// UnmarshalText is kong's parse hook for the flag.
func (d *DB) UnmarshalText(text []byte) error {
	raw := string(text)

	scheme, _, _ := strings.Cut(raw, ":")

	var err error
	if postgresScheme(scheme) {
		err = checkPostgresURL(raw)
	} else {
		err = checkSQLiteDB(raw)
	}

	if err != nil {
		return err
	}

	*d = DB(raw)

	return nil
}

// checkPostgresURL refuses a url that will not parse — by url.Parse's
// standard rather than pgx's, and without url.Parse's own error, which quotes
// the url.
func checkPostgresURL(raw string) error {
	if !strings.Contains(raw, "://") {
		// Otherwise a sqlite FILE of that name, created beside the YAML.
		return errors.New("postgres: needs //: write postgres://… (a unix socket is postgres:///<db>?host=/var/run/postgresql)")
	}

	_, err := url.Parse(raw)
	if err != nil {
		return errors.New("--db: the postgres url does not parse; check its syntax (not repeated here, as it may carry a password)")
	}

	return nil
}

// checkSQLiteDB refuses what is neither a sqlite file nor a url a driver
// opens.
func checkSQLiteDB(raw string) error {
	scheme, rest, isURL := strings.Cut(raw, "://")

	switch {
	case isURL && scheme != "sqlite":
		return fmt.Errorf("no driver for %s:// (a sqlite file path, sqlite://<path>, or postgres://…)", scheme)
	case isURL && rest == "":
		// Stripped to "", the bare scheme would read as the flag not given
		// and quietly open the per-pipeline default instead.
		return errors.New("sqlite:// names no file: write sqlite://<path>")
	case !isURL && strings.HasPrefix(raw, "sqlite:"):
		return errors.New("sqlite: needs //: write sqlite://<path>")
	case strings.HasPrefix(strings.TrimPrefix(raw, "sqlite://"), "file:"):
		// The driver opens a file: name as a URI while steps creates, hides and backs up a file of that literal name.
		return errors.New("--db does not take a file: URI: write the plain path, or sqlite://<path>")
	case strings.Contains(raw, "?"):
		// The sqlite driver splits its DSN at the first '?', so a query
		// string here swallows the pragmas steps sets after the file name
		// (busy_timeout first) with no error — and the read commands stat a
		// file of that whole name and report nothing recorded.
		return errors.New("--db takes a sqlite file path or sqlite://<path> with no query string, or a postgres:// url")
	}

	return nil
}

// location is the database a DB names — a sqlite file, or a postgres url
// as given — or "" for the default.
func (d *DB) location() State {
	if State(*d).postgres() {
		return State(*d)
	}

	path, _ := strings.CutPrefix(string(*d), "sqlite://")

	return State(path)
}

func postgresScheme(scheme string) bool { return scheme == "postgres" || scheme == "postgresql" }

// State is a resolved state database: a sqlite file path, or a postgres url.
//
// A type rather than a string so that printing one is safe by default: a url
// may carry a password, and String — what %s and %v call — never shows it.
// Opening one goes through db.go, which is the one place that reads the raw
// value.
type State string

// String is the state database as it may be printed.
func (s State) String() string {
	if s.postgres() {
		return postgres.Redact(string(s))
	}

	return string(s)
}

// LogValue is String for slog, whose JSON handler would otherwise write the raw string a State is.
func (s State) LogValue() slog.Value { return slog.StringValue(s.String()) }

func (s State) postgres() bool {
	scheme, _, isURL := strings.Cut(string(s), "://")

	return isURL && postgresScheme(scheme)
}

// VarFlags carry ((name)) substitutions into a pipeline load.
//
// Declared once and embedded rather than repeated, because five commands
// take them and a copy that drifts is a flag that silently means something
// else on one verb. Load is part of the embed for the same reason: a command
// that takes these flags and loads the pipeline some other way has declared
// an input it does not read, which is the shape of bug this consolidation
// exists to make impossible.
type VarFlags struct {
	Var      map[string]string `help:"set a pipeline var, e.g. --var repo_uri=https://..." name:"var"       short:"v"`
	VarsFile string            `help:"YAML file of pipeline vars"                          name:"vars-file"`
}

// Load reads the pipeline at path, under the identity name, with these vars
// applied.
//
// name is passed rather than derived from path because --name lives on
// StateFlags and this embed cannot see it: a caller resolves the identity once
// (resolvePipelineName) and hands the same string to the store and to here, so
// the two cannot disagree. Positional for the reason config.Load makes it so.
func (v VarFlags) Load(path string, name string, opts ...config.ParseOption) (*config.Config, error) {
	return loadWithVars(path, name, v.Var, v.VarsFile, opts...)
}

// ExecFlags shape how a command that RUNS steps executes them: which machines
// tags: resolve to, where cached outputs are mirrored, what a parked question
// is answered with, whether the workspace survives, and whether the pre-run
// health check happens at all.
//
// One embed rather than five, because they are one idea — what the operator
// asked for about this execution — and because Apply is then the single place
// that threads them, which no embedder can forget without failing to compile.
type ExecFlags struct {
	Worker        map[string]string `help:"map a step tag to a worker, e.g. --worker gpu=ssh://jt@box (repeatable)"                           name:"worker"`
	ArtifactStore string            `help:"mirror cached step outputs to a content-addressed store, e.g. --artifact-store s3://bucket/prefix" name:"artifact-store"`
	Answer        []string          `help:"answer an ask_user question in advance, e.g. --answer 'which bump=minor' (repeatable)"             name:"answer"`
	KeepWorkspace bool              `env:"STEPS_KEEP_WORKSPACE"                                                                               help:"leave the build workspace on disk instead of deleting it"`
	NoPreflight   bool              `help:"skip the pre-run health check of the models and MCP servers a job needs"                           name:"no-preflight"`
	// The machine's, never the pipeline's: a pipeline names no machine, so where trees live and what is kept between builds is the operator's to say (the workspace: block that held these is refused at load).
	WorkspaceRoot    string `env:"STEPS_WORKSPACE_ROOT"                                                                                                        help:"keep build trees, the step cache and task caches under this directory (steps run and steps web: workspace/ beside the state database; steps test: a temp directory removed at exit)" name:"workspace-root" placeholder:"DIR"`
	ResourceCacheMax int    `help:"how many fetched resource versions --workspace-root keeps for later builds, least recently used evicted first (default 50)" name:"resource-cache-max"`
	StoreMaxBytes    int64  `help:"how many bytes of cached trees --workspace-root keeps, least recently used evicted first (default 8 GiB)"                   name:"store-max-bytes"`
}

// workspace is the Settings a provider is built from, with root standing in for an unset --workspace-root (empty keeps the temp directory).
func (e ExecFlags) workspace(root string) *workspace.Settings {
	return &workspace.Settings{Root: cmp.Or(e.WorkspaceRoot, root), ResourceCacheMaxEntries: e.ResourceCacheMax, StoreMaxBytes: e.StoreMaxBytes}
}

// DeliverFlags is --deliver, apart from ExecFlags because only the local commands take it: a daemon receives deliveries at POST /p/<pipeline>/hooks/<resource>.
type DeliverFlags struct {
	Deliver map[string]string `help:"record a captured request as a delivery to a webhook resource, e.g. --deliver push=push.http (repeatable)" name:"deliver"`
}

// prepare is exec.Apply plus what needs the loaded pipeline and its store: the --deliver files, recorded before anything runs so the job resolves each as its resource's newest version.
func (d DeliverFlags) prepare(ctx context.Context, exec ExecFlags, cfg *config.Config, st store.Store) (context.Context, pipeline.Run, error) {
	ctx, opts, err := exec.Apply(ctx)
	if err != nil {
		return ctx, opts, err
	}

	return ctx, opts, d.deliver(ctx, cfg, st)
}

// deliver records each --deliver file.
func (d DeliverFlags) deliver(ctx context.Context, cfg *config.Config, st store.Store) error {
	for _, name := range slices.Sorted(maps.Keys(d.Deliver)) {
		raw, err := os.ReadFile(d.Deliver[name])
		if err != nil {
			return fmt.Errorf("--deliver %s: %w", name, err)
		}

		err = trigger.DeliverLocally(ctx, cfg, st, name, raw)
		if err != nil {
			return err //nolint:wrapcheck // DeliverLocally names the flag and the resource
		}
	}

	return nil
}

// Apply folds into the context the flags a poll reads as well as a run, and
// returns the rest as the Run every job this invocation starts begins from.
//
// Workers and answers are PARSED here rather than at first use, so a typo is
// reported with everything else wrong with the invocation instead of
// mid-plan, when some step happens to reach for it.
func (e ExecFlags) Apply(ctx context.Context) (context.Context, pipeline.Run, error) {
	if e.NoPreflight {
		ctx = pipeline.WithoutPreflight(ctx)
	}

	ctx, err := pipeline.WithWorkers(ctx, e.Worker)
	if err != nil {
		return nil, pipeline.Run{}, fmt.Errorf("%w", err)
	}

	ctx = pipeline.WithKeepWorkspace(ctx, e.KeepWorkspace)

	answers, err := pipeline.ParseAnswers(e.Answer)
	if err != nil {
		return nil, pipeline.Run{}, fmt.Errorf("could not read --answer: %w", err)
	}

	return ctx, pipeline.Run{Answers: answers}, nil
}

// HistoryFlags bound what a build leaves behind.
//
// Both limits belong on every command that records: a manual run writes the
// same nodes, events and transcripts a triggered one does. --version-history
// was once declared on `run` and threaded nowhere, which is why declaring and
// applying are the same embed now.
type HistoryFlags struct {
	VersionHistory int `help:"how many versions of each resource to remember (pipeline defaults.version_history wins)" name:"version-history"`
	RunHistory     int `help:"how many runs of each job to keep (pipeline defaults.run_history wins)"                  name:"run-history"`
	MaxRunHistory  int `help:"the most runs of any job to keep, whatever the pipeline asks; 0 for no ceiling"          name:"max-run-history"`
}

// Apply lets the flags stand in for limits the pipeline did not set. The
// pipeline wins where it spoke: it is the thing under version control. The
// one exception is --max-run-history, a ceiling rather than a default: a daemon
// holds pipelines other people upload, and Concourse's
// CONCOURSE_MAX_BUILD_LOGS_TO_RETAIN is the same knob for the same reason.
func (h HistoryFlags) Apply(cfg *config.Config) {
	applyHistoryFlags(cfg, h.VersionHistory, h.RunHistory)
	capRunHistory(cfg, h.MaxRunHistory)
}

// OperatorFlags are the daemon's say in what a pipeline leaves unset: defaults the pipeline's own value beats, after Concourse's CONCOURSE_DEFAULT_TASK_{CPU,MEMORY}_LIMIT and CONCOURSE_DEFAULT_{TASK,GET,PUT}_TIMEOUT, and a spend ceiling it cannot pass, since a default a pipeline can override in YAML caps nothing. The daemon's alone: whoever runs steps run owns the machine and the bill already.
type OperatorFlags struct {
	DefaultTaskCPU      int           `help:"cpu shares for a task or agent container whose container_limits names no cpu (the pipeline's wins)"        name:"default-task-cpu-limit"`
	DefaultTaskMemory   int64         `help:"memory in bytes for a task or agent container whose container_limits names none (the pipeline's wins)"     name:"default-task-memory-limit"`
	DefaultTaskPids     int64         `help:"process limit for a task or agent container whose container_limits names none, -1 for none (default 4096)" name:"default-task-pids-limit"`
	DefaultTaskTimeout  time.Duration `help:"timeout for a task step that names none, nor does its tasks: entry (default none)"                         name:"default-task-timeout"`
	DefaultGetTimeout   time.Duration `help:"timeout for a get step that names none (default none)"                                                     name:"default-get-timeout"`
	DefaultPutTimeout   time.Duration `help:"timeout for a put step that names none (default none)"                                                     name:"default-put-timeout"`
	DefaultAgentTimeout time.Duration `help:"timeout for an agent step that names none, nor does its agents: entry (default 30m)"                       name:"default-agent-timeout"`
	MaxAgentTokens      int           `help:"the most tokens one hosted agent invocation may spend, whatever its budget: asks; 0 for no ceiling"        name:"max-agent-tokens"`
	// DefaultModel and the type defaults are not Apply's: a pipeline that leans on either does not validate without it, so accept loads the file under them.
	DefaultModel        string        `help:"the model an agent takes when neither the pipeline nor $STEPS_MODEL names one"                                name:"default-model"`
	TypeDefaultsFile    string        `help:"a YAML file of source: defaults keyed by built-in resource type (the pipeline's own fields win)"              name:"base-resource-type-defaults" placeholder:"PATH" type:"existingfile"`
	DefaultApprovalWait time.Duration `help:"how long an approval: or ask: step that names no timeout waits for a person (default 24h)"                    name:"default-approval-timeout"`
	DefaultAskUserWait  time.Duration `help:"how long an agent's ask_user question waits for a person when its grant names no timeout (default 30m)"       name:"default-ask-user-wait"`
	MaxWebhookBody      int64         `help:"the most bytes one webhook delivery may hold, whatever its max_body: asks; 0 for no ceiling"                  name:"max-webhook-body"`
	MemoryEntries       int           `help:"how many entries each agent memory: scope keeps when defaults.memory_entries is unset (default 100)"          name:"memory-entries"`
	PreflightTimeout    time.Duration `help:"how long one model or MCP check before a run may take when defaults.preflight.timeout is unset (default 30s)" name:"preflight-timeout"`
	PreflightCache      time.Duration `help:"how long a passed check is trusted when defaults.preflight.cache is unset (default 5m, at most 15m)"          name:"preflight-cache-duration"`
	MaxAgentUSD         float64       `help:"the most dollars one cli agent invocation may spend, whatever its budget: asks; 0 for no ceiling"             name:"max-agent-usd"`
}

// A negative value would read as a limit and be none: docker takes a negative limit as no limit, and a negative duration expires at once.
func (o OperatorFlags) check() error {
	for _, flag := range []struct {
		name     string
		negative bool
	}{
		{"default-task-cpu-limit", o.DefaultTaskCPU < 0},
		{"default-task-memory-limit", o.DefaultTaskMemory < 0},
		{"default-task-pids-limit", o.DefaultTaskPids < -1},
		{"default-task-timeout", o.DefaultTaskTimeout < 0},
		{"default-get-timeout", o.DefaultGetTimeout < 0},
		{"default-put-timeout", o.DefaultPutTimeout < 0},
		{"default-agent-timeout", o.DefaultAgentTimeout < 0},
		{"max-agent-tokens", o.MaxAgentTokens < 0},
		{"max-agent-usd", o.MaxAgentUSD < 0},
		{"default-approval-timeout", o.DefaultApprovalWait < 0},
		{"default-ask-user-wait", o.DefaultAskUserWait < 0},
		{"max-webhook-body", o.MaxWebhookBody < 0},
		{"memory-entries", o.MemoryEntries < 0},
		{"preflight-timeout", o.PreflightTimeout < 0},
		{"preflight-cache-duration", o.PreflightCache < 0},
	} {
		if flag.negative {
			return fmt.Errorf("web: --%s must not be negative (0, or leaving it out, sets nothing)", flag.name)
		}
	}

	// The bound validatePreflight holds the pipeline's own cache: to, and for its reason.
	if o.PreflightCache > config.PinLifetime {
		return fmt.Errorf("web: --preflight-cache-duration %s is longer than the %s failover pin lifetime, which would keep an agent on a fallback past its own expiry", o.PreflightCache, config.PinLifetime)
	}

	return nil
}

// Apply writes the defaults where the pipeline is silent and the ceilings over whatever it says, after it was validated, so a restored pipeline takes them as a set one does.
func (o OperatorFlags) Apply(cfg *config.Config) {
	cfg.DefaultContainerLimits(config.ContainerLimits{CPU: o.DefaultTaskCPU, Memory: o.DefaultTaskMemory, Pids: o.DefaultTaskPids})
	cfg.DefaultStepTimeouts(o.DefaultTaskTimeout, o.DefaultGetTimeout, o.DefaultPutTimeout)
	cfg.DefaultAgentTimeout(o.DefaultAgentTimeout)
	cfg.CapAgentBudgets(o.MaxAgentTokens, o.MaxAgentUSD)
	cfg.DefaultApprovalTimeout(o.DefaultApprovalWait)
	cfg.DefaultAskUserWait(o.DefaultAskUserWait)
	cfg.CapWebhookBodies(o.MaxWebhookBody)
	cfg.DefaultMemoryEntriesTo(o.MemoryEntries)
	cfg.DefaultPreflight(o.PreflightTimeout, o.PreflightCache)
}

// parseOptions is what a pipeline is loaded under, for the settings its own rules are judged with.
func (o OperatorFlags) parseOptions() ([]config.ParseOption, error) {
	defaults, err := loadTypeDefaults(o.TypeDefaultsFile)
	if err != nil {
		return nil, err
	}

	return []config.ParseOption{config.WithDefaultModel(o.DefaultModel), config.WithTypeDefaults(defaults)}, nil
}

func loadTypeDefaults(path string) (config.TypeDefaults, error) {
	if path == "" {
		return nil, nil //nolint:nilnil // no file is no defaults
	}

	body, err := os.ReadFile(path) //nolint:gosec // the operator names this file; reading it is the point
	if err != nil {
		return nil, fmt.Errorf("--base-resource-type-defaults: %w", err)
	}

	var defaults config.TypeDefaults

	err = yaml.Unmarshal(body, &defaults)
	if err == nil {
		err = defaults.Validate()
	}

	if err != nil {
		return nil, fmt.Errorf("--base-resource-type-defaults %s: %w", path, err)
	}

	return defaults, nil
}

// DefaultDaemonState is where a daemon and the commands that read its
// database look when --db says nothing.
//
// A fixed name rather than one derived from a file, because there is no file:
// a daemon is handed pipelines by `steps pipeline set`, and the commands that
// read what it recorded are handed a NAME. See docs/web.md.
const DefaultDaemonState = ".steps/steps.db"

// daemonWorkspaceRoot is where a daemon keeps build trees when --workspace-root says nothing: beside its sqlite file, so one directory holds what the daemon keeps; a postgres daemon has no such directory and takes .steps/ in its working directory, where the default state would be. Always durable: a daemon is the long-lived process its step and task caches are for.
func daemonWorkspaceRoot(state State) string {
	if state.postgres() {
		return filepath.Join(filepath.Dir(DefaultDaemonState), "workspace")
	}

	return filepath.Join(filepath.Dir(string(state)), "workspace")
}

// placedWorkspaceRoot is daemonWorkspaceRoot for artifacts: placed, whose state is its database alone: a scratch directory a reboot may empty, the same one each start so a restart still finds and sweeps what a crash left.
func placedWorkspaceRoot(state State) string {
	name := string(state)

	if state.postgres() {
		// Without its password, which a hash in a shared directory would let anyone test guesses against.
		parsed, err := url.Parse(name)
		if err == nil {
			query := parsed.Query()
			query.Del("password")
			parsed.User, parsed.RawQuery = nil, query.Encode()
			name = parsed.String()
		}
	} else {
		name, _ = filepath.Abs(name)
	}

	sum := sha256.Sum256([]byte(name))

	return filepath.Join(os.TempDir(), "steps-placed-"+hex.EncodeToString(sum[:8]))
}

// claimRoot claims the scratch directory this daemon will build in, when it uses one.
func (w *WebCmd) claimRoot(state State) error {
	if w.Artifacts != pipeline.ArtifactsPlaced || w.WorkspaceRoot != "" {
		return nil
	}

	return claimScratch(placedWorkspaceRoot(state))
}

// claimScratch makes dir this user's alone. A predictable name in a shared temp directory is one another user can create first, so a directory that is not ours is refused.
func claimScratch(dir string) error {
	err := os.Mkdir(dir, 0o700)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("artifacts: placed keeps its scratch files in %s: %w; name another with --workspace-root", dir, err)
	}

	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	if !info.IsDir() || foreignOwner(info) || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("artifacts: placed keeps its scratch files in %s, which is not a directory only this user can open; remove it, or name another with --workspace-root", dir)
	}

	return nil
}

// workspaceSettings is where and how this daemon builds.
func (d *daemon) workspaceSettings() *workspace.Settings {
	root := daemonWorkspaceRoot(d.state)
	placed := d.artifacts == pipeline.ArtifactsPlaced

	if placed {
		root = placedWorkspaceRoot(d.state)
	}

	settings := d.exec.workspace(root)
	settings.Placed = placed

	return settings
}

// DaemonStatePath is the state database `steps web` and the read commands use.
func DaemonStatePath(db DB) State {
	if location := db.location(); location != "" {
		return location
	}

	return DefaultDaemonState
}

// StatePath returns the sqlite database path for pipeline's persisted job
// state: under .steps/ beside the pipeline YAML, named for the FILE — unless
// --db names one, which is how several pipelines come to share a file.
// A sqlite:// url and the bare path it wraps are one file.
//
// Per file BY DEFAULT, not per directory, and that default is load-bearing on
// its own. Two pipelines in one folder are two namespaces, and a `.steps/state.db`
// that merged them by accident of layout was a bug: one pipeline's version
// change could enqueue a job the other then claimed and ran. Sharing is now
// something an operator asks for, and the database keeps them apart when they
// do — every row is scoped to a pipelines row (see internal/store/schema.go).
//
// An older database is upgraded by the store's migrations; only one older than the oldest upgradable schema, or newer than this build, is refused.
func StatePath(pipeline string, db DB) State {
	if location := db.location(); location != "" {
		return location
	}

	return State(filepath.Join(filepath.Dir(pipeline), ".steps", filepath.Base(pipeline)+".db"))
}

// answerDB is the --db a parked step's printed command needs for a local run's state, and "" when that is the daemon default the read commands open anyway. Quoted for a shell, since the command is printed to be pasted.
func answerDB(pipelinePath string, db DB) string {
	state := StatePath(pipelinePath, db)
	if state.isDefaultDaemonState() {
		return ""
	}

	return shellArg(state.String()) // ponytail: as resolved, so a relative path reaches it only from where the run started; filepath.Abs it if answers come from elsewhere
}

// isDefaultDaemonState reports the database the read commands open with no
// --db. A url is never it, and never goes near filepath, which would fold
// postgres:// into postgres:/.
func (s State) isDefaultDaemonState() bool {
	return !s.postgres() && filepath.Clean(string(s)) == DefaultDaemonState
}

// PipelineName is a pipeline's identity inside a state database: the YAML's
// base name without its extension.
//
// The same string config.Slugify produces, and deliberately so
// — the UI's /p/<slug> route, the database's pipelines.name and the Config's
// own name are one identity, not three that have to be kept in agreement.
func PipelineName(pipeline string) string {
	return config.Slugify(pipeline)
}

// resolvePipelineName applies the --name overrides to one pipeline path.
//
// The map is keyed by NAME, matching how it is typed (--name infra=infra/ci.yml)
// and giving uniqueness for free: two paths cannot claim one name, because the
// second assignment would replace the first rather than collide silently.
// Nothing matching means the default — the base name — which is what makes the
// flag needed only when a shared --db has two pipeline.yml in it.
func resolvePipelineName(pipeline string, names map[string]string) string {
	want, err := filepath.Abs(pipeline)
	if err != nil {
		want = filepath.Clean(pipeline)
	}

	for name, path := range names {
		got, err := filepath.Abs(path)
		if err != nil {
			got = filepath.Clean(path)
		}

		if got == want {
			return name
		}
	}

	return PipelineName(pipeline)
}

// applyHistoryFlags writes the command-line retention limits into the config
// unless the pipeline set its own.
//
// Precedence is resolved here rather than at the point of use so there is one
// place it lives: the pipeline wins, because it is the thing that knows what its
// resources and its jobs do. See config.VersionHistoryLimit and
// config.RunHistoryLimit.
func applyHistoryFlags(cfg *config.Config, versions, runs int) {
	if versions <= 0 && runs <= 0 {
		return
	}

	if cfg.Defaults == nil {
		cfg.Defaults = &config.Defaults{}
	}

	if versions > 0 && cfg.Defaults.VersionHistory == nil {
		cfg.Defaults.VersionHistory = &versions
	}

	if runs > 0 && cfg.Defaults.RunHistory == nil {
		cfg.Defaults.RunHistory = &runs
	}
}

// capRunHistory lowers every run cap the config resolves to above ceiling, a 0
// that would keep everything included. ceiling <= 0 is no ceiling.
func capRunHistory(cfg *config.Config, ceiling int) {
	if ceiling <= 0 {
		return
	}

	if limit := cfg.RunHistoryLimit(); limit == 0 || limit > ceiling {
		if cfg.Defaults == nil {
			cfg.Defaults = &config.Defaults{}
		}

		cfg.Defaults.RunHistory = &ceiling
	}

	for i, job := range cfg.Jobs {
		policy := job.BuildLogRetention
		if policy == nil || policy.Builds == nil || (*policy.Builds != 0 && *policy.Builds <= ceiling) {
			continue
		}

		capped := *policy
		capped.Builds = &ceiling
		cfg.Jobs[i].BuildLogRetention = &capped
	}
}

// loadWithVars loads a pipeline with ((name)) substitution applied, from
// --var flags and an optional --vars-file.
//
// Flags win over the file: the file is the shared, checked-in set and the flag
// is the one-off override, which is the only ordering that makes overriding
// possible at all.
func loadWithVars(path string, name string, flags map[string]string, varsFile string, opts ...config.ParseOption) (*config.Config, error) {
	vars, structured, err := resolveVars(flags, varsFile)
	if err != nil {
		return nil, err
	}

	cfg, err := config.Load(path, name, vars, append(opts, config.WithStructuredVars(structured...))...)
	if err != nil {
		return nil, fmt.Errorf("could not load pipeline: %w", err)
	}

	return cfg, nil
}

// resolveVars gathers the ((name)) substitutions from --vars-file and --var, and the names a vars file gave as a YAML list or map (config.WithStructuredVars), each rendered as one line of JSON.
//
// Flags win over the file: the file is the shared, checked-in set and the flag
// is the one-off override, which is the only ordering that makes overriding
// possible at all. A flag is always text, so one that overrides a structured
// name makes it text again.
func resolveVars(flags map[string]string, varsFile string) (map[string]string, []string, error) {
	vars := map[string]string{}
	structured := map[string]bool{}

	if varsFile != "" {
		err := readVarsFile(varsFile, vars, structured)
		if err != nil {
			return nil, nil, err
		}
	}

	for name, value := range flags {
		vars[name] = value
		delete(structured, name)
	}

	return vars, slices.Sorted(maps.Keys(structured)), nil
}

// readVarsFile adds the file's vars to vars: a scalar as its text, as it always was, and a list or map as one line of JSON, named in structured. JSON is YAML flow, so the value lands as exactly the collection the file wrote, its strings quoted.
func readVarsFile(path string, vars map[string]string, structured map[string]bool) error {
	body, err := os.ReadFile(path) //nolint:gosec // the vars file is one the operator named
	if err != nil {
		return fmt.Errorf("could not read vars file %q: %w", path, err)
	}

	var fromFile map[string]yaml.Node

	err = yaml.Unmarshal(body, &fromFile)
	if err != nil {
		return fmt.Errorf("could not parse vars file %q: %w", path, err)
	}

	for name, node := range fromFile {
		if node.Kind != yaml.SequenceNode && node.Kind != yaml.MappingNode {
			var text string

			err = node.Decode(&text)
			if err != nil {
				return fmt.Errorf("could not parse vars file %q: %s: %w", path, name, err)
			}

			vars[name] = text

			continue
		}

		var value any

		err = node.Decode(&value)
		if err != nil {
			return fmt.Errorf("could not parse vars file %q: %s: %w", path, name, err)
		}

		flow, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("vars file %q: %s: a list or map value must be one JSON can hold (string keys): %w", path, name, err)
		}

		vars[name], structured[name] = string(flow), true
	}

	return nil
}

// SecretFlags give a local run the daemon's secret sources.
type SecretFlags struct {
	Config string `help:"the daemon's config file (steps web --config): its web.secret section resolves ((source:name)) references, every other key is the daemon's and ignored; never read from STEPS_CONFIG" name:"config" placeholder:"FILE" type:"path"`
}

// resolveSecrets is the file's resolver, or nil for a pipeline with no reference. A reference with no file, or naming a source the file lacks, is refused before anything is opened: a step run with the variable unset is worse than not running.
func (s SecretFlags) resolveSecrets(cfg *config.Config) (*secret.Resolver, error) {
	refs := cfg.SecretRefs()

	if s.Config == "" {
		if len(refs) > 0 {
			return nil, fmt.Errorf("%s: sources are defined in the daemon's config file; pass it with --config, or set this pipeline into a daemon with `steps pipeline set`", refs[0])
		}

		return nil, nil //nolint:nilnil // no file and no reference: nothing to resolve with
	}

	resolver, err := secretsFromConfigFile(s.Config)
	if err != nil {
		return nil, err
	}

	if resolver == nil && len(refs) > 0 {
		return nil, fmt.Errorf("%s: --config %s has no secret: section under web:, so there are no sources to resolve it with", refs[0], s.Config)
	}

	err = pipeline.CheckSecretSources(pipeline.WithSecrets(context.Background(), resolver), cfg)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	return resolver, nil
}
