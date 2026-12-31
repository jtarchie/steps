// Package web serves the pipeline UI: a read-and-operate view of what the runner has done and is doing, over the same sqlite store the CLI writes.
//
// It is a second front end on the existing model, never a second model. Every page answers a question the store already holds the answer to: what jobs exist and how they depend on each other, what a run did step by step, why a step was skipped, what an agent actually said. What it lets a reader DO (trigger, rerun, abort, pause and release a job or pipeline, decide an approval, answer a question, plus the /api group for the CLI) goes through the same scheduler and store rows `steps run` and `steps approvals approve` use. Nothing here is a parallel execution path.
//
// Bound to loopback the server asks for nothing: it is the local runner's own UI, in the same trust domain as the terminal that started it. A deployment that is NOT that turns on HTTP Basic or browser sessions (local users, GitHub or Google sign-in, roles, OAuth for the MCP exports; see auth.go and docs/authentication.md), and the activity log records who did what.
package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/expr-lang/expr/vm"
	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/mcpread"
	"github.com/jtarchie/steps/internal/scheduler"
	"github.com/jtarchie/steps/internal/store"
)

// historyLimit bounds every history query. The UI is for looking at what
// happened recently; an operator wanting the whole table has sqlite.
const historyLimit = 200

// defaultRunEventLimit is one read's batch of a run's events; the page and the diff page through a longer run (foldRun).
//
// A Server field (runEventLimit) so a test can shrink it on its own server. The branch worth
// proving is that the STREAM does not inherit the page's bound — a flush past
// it once found no touched step and wrote nothing, freezing a live transcript
// — and that branch is reached by exceeding the bound, whatever it is. At
// 5,000 the only test that covers it had to write 5,013 events one
// transaction at a time, which cost more wall clock than the rest of the
// package put together and made the test the first thing to time out when the
// machine was busy.
const defaultRunEventLimit = 5000

// readHeaderTimeout bounds how long a client may take to send its headers.
// A page request and a webhook body are both small; a sender that dribbles
// them is holding a connection, not making a request.
const readHeaderTimeout = 5 * time.Second

// idleTimeout is how long a kept-alive connection may sit between requests.
const idleTimeout = 2 * time.Minute

// maxUploadSize bounds a `steps pipeline set`. It is the only unauthenticated write this server takes, and what it holds is buffered whole and then written into TEXT columns retention cannot reap while they are the current revision — every other free-text column here already declares a cap.
const maxUploadSize int64 = 8 << 20

// maxBodySize bounds every other request body: net/http's form parsing would otherwise buffer 10MB per anonymous POST. /api keeps maxUploadSize and a webhook delivery is bounded by webhook.Receiver.ReadBody (its MaxBody, else webhook.DefaultMaxBody).
const maxBodySize int64 = 1 << 20

func hasOwnBodyLimit(c *echo.Context) bool {
	return strings.HasPrefix(c.Request().URL.Path, "/api/") || strings.HasSuffix(c.Path(), "/hooks/:resource")
}

// shutdownGrace is how long a cancelled daemon waits for the requests it is already answering.
const shutdownGrace = 5 * time.Second

// Pipeline is one held pipeline as this server sees it: the scheduler's handle (name, store, bus, served configuration) plus what only the HTTP surface needs.
type Pipeline struct {
	*scheduler.Pipeline
	// path names a file on the SENDER's machine, recorded for a reader who finds a configuration nobody remembers sending, and never opened here. Behind an atomic because a later set moves it while handlers read it.
	path atomic.Pointer[string]
	// access is the configuration's access: rules, compiled for the configuration they came from: see roles.go.
	access atomic.Pointer[compiledAccess]
	// unfenced is what the daemon's fence: policy listed for the configuration being served; empty under fence: off.
	unfenced atomic.Pointer[[]string]
	// Hooks answers POST /p/<slug>/hooks/<resource>, a delivery to a webhook resource. Built by the caller (trigger.HookHandler): this package serves the surface and does not own the queue — internal/scheduler drains it, reached only through Runner. Nil only in a test.
	Hooks func(w http.ResponseWriter, r *http.Request, resource string)
	// CheckNow asks the pipeline's poller to check a resource between ticks, reporting false when it holds as many requests as it will. Built by the caller (trigger.Requests), for the reason Hooks is; nil where nothing polls, which offers no check.
	CheckNow func(resource string) bool
	// CheckFrom is CheckNow from a version, for steps resources check --from (trigger.Requests.CheckFrom).
	CheckFrom func(resource string, from map[string]any) bool
	// Stalled names the stalled worker a resource's check is placed on, and since when; nil where nothing polls.
	Stalled func(resource string) (worker string, since time.Time, stalled bool)
	// Chain is a copied one-off's chain as its daemon decided it (#345); nil for every other pipeline, and for a copy a restart served again, whose chain queues no more.
	Chain func() []OneOffJob
}

// NewPipeline builds a served pipeline around the configuration it starts
// with. A literal would leave the embedded handle nil.
func NewPipeline(slug, path string, cfg *config.Config, st store.Store, bus *events.Bus) *Pipeline {
	pipeline := &Pipeline{Pipeline: scheduler.NewPipeline(slug, cfg, st, bus)}
	pipeline.path.Store(&path)

	return pipeline
}

// Path is where the served configuration was set from.
func (p *Pipeline) Path() string {
	path := p.path.Load()
	if path == nil {
		return ""
	}

	return *path
}

// SetPath records where a set that just landed was sent from.
func (p *Pipeline) SetPath(path string) { p.path.Store(&path) }

// SetUnfenced records what the fence policy listed for the configuration just applied.
func (p *Pipeline) SetUnfenced(lines []string) {
	p.unfenced.Store(&lines)
}

// Unfenced is each command the fence policy listed, for the pipeline's page.
func (p *Pipeline) Unfenced() []string {
	lines := p.unfenced.Load()
	if lines == nil {
		return nil
	}

	return *lines
}

// Server serves whatever has been set into it. The registry is behind a lock rather than fixed at construction because a handler, the drain and the poll loop all read it while another request writes it.
type Server struct {
	mu        sync.RWMutex
	pipelines []*Pipeline
	// stepBlocks caches revisionBlocks, by pipeline slug and configuration hash.
	stepBlocks sync.Map
	bySlug     map[string]*Pipeline
	// broken are pipelines the database holds and a restart could not serve, by name: shown rather than dropped, because a daemon that looks healthy while missing one is the failure refusing to start used to prevent.
	broken map[string]BrokenPipeline
	echo   *echo.Echo
	// runner enqueues and executes jobs. nil disables every mutation a
	// BROWSER can reach, which is what a read-only deployment gets.
	//
	// The webhook route is deliberately not among them: it carries the
	// sender's own signature rather than riding this server's (absent)
	// authentication, and a read-only build box that could not be notified is
	// most of what a read-only build box is for. A pipeline that wants no such
	// endpoint declares no type: webhook resource, and the route 404s.
	runner Runner
	// capacity is nil when nothing told this server about --max-runs, which reads as no limit.
	capacity Capacity
	// renderer is held rather than only handed to echo because the live
	// stream renders one step with the SAME templates the page renders, which
	// is what keeps a row drawn live and a row drawn on reload identical.
	renderer *renderer
	// nil in a read-only server and in a test that only reads pages, where the API refuses rather than pretending to be unimplemented.
	manager Manager
	// nil is open access, which is what the loopback default is: see auth.go.
	auth *basicAuth
	// activity is where the activity log is read and how much of it is kept: see activity.go.
	activity activityLog
	// sessions is where signed-in browsers are kept, nil where browsers use the Basic prompt: see sessions.go.
	sessions store.Accounts
	// providers are the ways to sign in with somebody else's account, and pending the trips to them not yet back: see providers.go.
	providers []SignInProvider
	pending   pendingSignIns
	// roles are who may do what, the zero value letting anyone signed in do anything: see roles.go.
	roles Roles
	// external is the address the daemon is reached on, which every OAuth URL it publishes is built from; auths are consents and codes in flight: see oauthserver.go.
	external string
	auths    pendingAuth
	// exporter builds exports and exports holds the built ones: see exports.go.
	exporter Exporter
	exports  exportCache
	// registrations is each source's recent client registrations: see allowRegistration.
	registrations registrationLog
	// reader serves the read-only MCP tools at /mcp, and mcpAccess is --mcp-access, nil for anyone with the viewer role: see readmcp.go.
	reader    http.Handler
	mcpAccess *vm.Program
	// readCap is how much of one step's output a read takes, zero for maxReadOutput; a field so a test can lower it without touching every other test's.
	readCap int
	// readsSeen coalesces repeated reads in the activity log: see Record.
	readsSeen recentReads
	// nil answers any Host: see hosts.go. hostsImplied is a list nobody named, which a webhook delivery is exempt from.
	allowedHosts map[string]bool
	hostsImplied bool
	// version is what the footer prints, so a bug report can name the build.
	version string
	// cronNext turns a cron resource into its next slot for the overview's Next column; nil names the resource instead.
	cronNext CronNext
	// tracing is the outermost middleware when set, so a request any later one refuses is still traced. Nil in page tests, which keep talking to a bare echo.
	tracing echo.MiddlewareFunc
	// pseudo lets the test-only pseudo-locale be asked for; production never sets it.
	pseudo bool
	// writeTimeout bounds one live-stream frame's write; see send. A field so a test can lower it on its own server.
	writeTimeout time.Duration
	// runEventLimit, liveBatch, liveIdleTimeout and liveRecheckInterval are their default consts' values; fields so a test can lower them on its own server.
	runEventLimit       int
	liveBatch           int
	liveIdleTimeout     time.Duration
	liveRecheckInterval time.Duration
	// bodyFolds gates the step-body route's whole-run folds; a field so a test can build one with other bounds.
	bodyFolds *bodyFolds
}

// WithVersion is the build version the footer prints; "dev" when unset, the
// same default steps --version has.
func WithVersion(version string) Option {
	return func(s *Server) { s.version = version }
}

// WithCapacity is where the follow page reads --max-runs from. A separate option rather than part of Runner because a read-only server has no Runner and still drains under the same limit.
func WithCapacity(capacity Capacity) Option {
	return func(s *Server) { s.capacity = capacity }
}

// WithTracing installs m ahead of every other middleware; it is how internal/cli traces requests without this package importing a telemetry SDK.
func WithTracing(m echo.MiddlewareFunc) Option {
	return func(s *Server) { s.tracing = m }
}

// CronNext is when a cron resource next makes its jobs due; the zero time for never.
type CronNext func(res config.Resource, now time.Time) (time.Time, error)

// WithCronNext is how internal/cli hands over the cron reader, which lives in internal/resource where this package may not reach.
func WithCronNext(next CronNext) Option {
	return func(s *Server) { s.cronNext = next }
}

// Capacity is the daemon-wide run limit (0 when unlimited) and how many builds hold it.
type Capacity interface {
	RunCapacity() (limit, active int)
}

// Manager applies what a `steps pipeline` verb asks for. An interface for the reason Runner is one: this package serves the surface and chooses neither a store driver nor a workspace provider.
type Manager interface {
	// Set applies a configuration under name, creating the pipeline if this
	// daemon does not hold one. req.ExpectSHA is the revision the sender
	// diffed against: empty means "I did not look", and a mismatch is refused
	// rather than applied over whatever arrived in between.
	Set(ctx context.Context, name string, req SetRequest) (SetResult, error)
	Destroy(ctx context.Context, name string) error
	Rename(ctx context.Context, from, to string) error
	// OneOff serves a configuration under a pipeline it names itself and queues one job of it, keeping the pipeline until it falls out of the last finished one-offs: `steps run --target`.
	OneOff(ctx context.Context, req OneOffRequest) (OneOffResult, error)
	// SetWorkerFloor replaces how many machines the exclusive pool a --worker tag maps to keeps launched, until the daemon restarts: `steps workers floor`.
	SetWorkerFloor(ctx context.Context, tag string, floor int) error
}

// OneOffRequest is a set with no name and no compare-and-set, since the pipeline is new by construction, plus the job to run.
type OneOffRequest struct {
	Source   string            `json:"source"`
	Includes map[string][]byte `json:"includes,omitempty"`
	From     string            `json:"from,omitempty"`
	Job      string            `json:"job"`
	// Pipeline, in place of Source, copies the configuration a pipeline this daemon serves holds (#345): `steps runs trigger --source`.
	Pipeline string `json:"pipeline,omitempty"`
	// Jobs is the chain a copy runs, each once the named jobs its passed: reaches have passed in it; a job not named never runs.
	Jobs []string `json:"jobs,omitempty"`
	// Sources replaces source: fields of the copy's resources, resource to field to value.
	Sources map[string]map[string]string `json:"sources,omitempty"`
	Pin     map[string]string            `json:"pin,omitempty"`
	Force   bool                         `json:"force,omitempty"`
	// Inputs names the gets the request carries a folder for, so a refusal of one comes before any upload is read.
	Inputs []string `json:"inputs,omitempty"`
	// Uploads streams those folders. Never JSON: no request may name a path on the daemon's machine.
	Uploads Uploads `json:"-"`
}

// Uploads is the folders a one-off carries, in the order they were sent.
type Uploads interface {
	// Next is the next folder as a zstd-compressed tar under the get it replaces, io.EOF after the last.
	Next() (get string, archive io.Reader, err error)
}

// OneOffResult names the pipeline the daemon chose, which is where the run is read from.
type OneOffResult struct {
	Pipeline string `json:"pipeline"`
	Job      string `json:"job"`
	Queued   int64  `json:"queued,omitempty"`
	// Jobs is a copy's chain in the order it can run.
	Jobs []OneOffJob `json:"jobs,omitempty"`
}

// OneOffJob is one job of a copy's chain: the queue row of one queued at once, and the jobs it waits on for the rest.
type OneOffJob struct {
	Name   string   `json:"name"`
	Queued int64    `json:"queued,omitempty"`
	After  []string `json:"after,omitempty"`
	// Status is the daemon's decision about the job, as GET /api/pipelines/<copy>/chain answers it: ChainWaiting, ChainQueued or ChainNotRun.
	Status string `json:"status,omitempty"`
	// Blocked names the upstream that settled without passing, for a job that will not run.
	Blocked string `json:"blocked,omitempty"`
}

// A copied one-off's job is waiting on its upstreams, queued, or given up on.
const (
	ChainWaiting = scheduler.ChainWaiting
	ChainQueued  = scheduler.ChainQueued
	ChainNotRun  = scheduler.ChainNotRun
)

// RunJSON is a run as the API answers it. Keys keep the Go field spellings the untagged store row went out under, so a CLI and a daemon of different versions still read each other.
type RunJSON struct {
	ID          string    `json:"ID"`
	JobName     string    `json:"JobName"`
	Status      string    `json:"Status"`
	StartedAt   time.Time `json:"StartedAt"`
	FinishedAt  time.Time `json:"FinishedAt"`
	ParentRunID string    `json:"ParentRunID"`
	ConfigSHA   string    `json:"ConfigSHA"`
	RerunOf     string    `json:"RerunOf"`
	CreatedBy   string    `json:"CreatedBy"`
}

// RunEventJSON is one recorded run event as the API answers it, keyed as RunJSON is.
type RunEventJSON struct {
	Seq          int64     `json:"Seq"`
	RunID        string    `json:"RunID"`
	Type         string    `json:"Type"`
	StepIndex    int       `json:"StepIndex"`
	StepName     string    `json:"StepName"`
	StepKind     string    `json:"StepKind"`
	StepID       int64     `json:"StepID"`
	ParentStepID int64     `json:"ParentStepID"`
	Status       string    `json:"Status"`
	Hash         string    `json:"Hash"`
	Text         string    `json:"Text"`
	Name         string    `json:"Name"`
	Detail       string    `json:"Detail"`
	DurationMS   int64     `json:"DurationMS"`
	Worker       string    `json:"Worker"`
	At           time.Time `json:"At"`
}

// SetRequest is one upload: the substituted YAML, the files it includes, and the revision the sender believed it was replacing.
type SetRequest struct {
	Source string `json:"source"`
	// A daemon has no sibling filesystem, so an include that does not travel here cannot be resolved at all (see config.Bundle); bytes rather than strings because encoding/json replaces each invalid UTF-8 byte of a string with U+FFFD, which ran a Latin-1 run_file: as bytes nobody sent.
	Includes map[string][]byte `json:"includes,omitempty"`
	// ExpectSHA is the compare-and-set. Empty means the sender did not look, which a script may legitimately do.
	ExpectSHA string `json:"expect_sha,omitempty"`
	// ExpectAbsent is the compare-and-set for a sender that found no pipeline by this name: an empty ExpectSHA cannot say it, since empty already means "did not look".
	ExpectAbsent bool `json:"expect_absent,omitempty"`
	// From is the SENDER's path, recorded for a reader wondering where a served configuration came from, and never opened here.
	From string `json:"from,omitempty"`
	// Pause is written with the revision, before the pipeline is started: a pause sent after the set is a second request, and the first poll — and whatever it triggers — can land between the two.
	Pause bool `json:"pause,omitempty"`
}

// SetResult is what the daemon did, so the terminal that asked can say so.
type SetResult struct {
	SHA string `json:"sha"`
	// Created, replaced and unchanged are three outcomes a person reads differently, so the answer says which.
	Created   bool `json:"created"`
	Unchanged bool `json:"unchanged"`
	// Repaired is a set that served a pipeline a restart had left broken.
	Repaired bool `json:"repaired,omitempty"`
	// Unfenced lists each command the daemon's fence: policy found running unfenced, one line per place.
	Unfenced []string `json:"unfenced,omitempty"`
	// BringsHome lists each step the daemon's artifacts: policy found copying a worker's files to its machine.
	BringsHome []string `json:"brings_home,omitempty"`
}

// ErrRevisionMoved is a compare-and-set the daemon refused: the configuration moved between the sender's diff and its set.
var ErrRevisionMoved = errors.New("the pipeline's configuration changed since it was read")

// ErrNoSuchPipeline is a verb naming a pipeline this daemon does not hold.
var ErrNoSuchPipeline = errors.New("no such pipeline")

// Runner is what the web layer needs in order to act rather than only
// report: enqueue a job for execution, and report what is currently running.
// Implemented by scheduler.LocalRunner, which internal/cli installs; an interface so the
// HTTP layer can be tested without starting real jobs.
type Runner interface {
	// Enqueue queues a person's trigger of a job, answering the queue row's id: the one it merged into when the job already had one waiting.
	Enqueue(ctx context.Context, pipeline *scheduler.Pipeline, jobName, reason string, force bool) (int64, error)
	// EnqueueRerun queues a retry of a recorded run.
	EnqueueRerun(ctx context.Context, pipeline *scheduler.Pipeline, jobName, reason, runID string) error
	// EnqueueResume queues a person's resume of a failed run, which continues that run from the step that failed; scheduler.ErrNotResumable when ResumePoint would not offer one.
	EnqueueResume(ctx context.Context, pipeline *scheduler.Pipeline, jobName, reason, runID string) error
	// ResumePoint is where a resume of a run would pick up, ok false when it would gain nothing or be refused.
	ResumePoint(ctx context.Context, pipeline *scheduler.Pipeline, runID string) (scheduler.ResumeAt, bool)
	// EnqueuePinned queues a person's trigger of a job pinned to the version fields named.
	EnqueuePinned(ctx context.Context, pipeline *scheduler.Pipeline, jobName, reason string, pin map[string]string) (int64, error)
	// Abort cancels a run this process is executing, and reports false when it is not running here.
	Abort(pipeline *scheduler.Pipeline, runID string) bool
	// AbortQueued drops a job's queued run before it starts, and reports false when nothing was queued.
	AbortQueued(ctx context.Context, pipeline *scheduler.Pipeline, jobName string) (bool, error)
	// AbortQueuedRow drops one of the job's queued rows by id, and reports false when that row is not pending.
	AbortQueuedRow(ctx context.Context, pipeline *scheduler.Pipeline, jobName string, id int64) (bool, error)
}

// New builds a server over whatever pipelines it is handed, which may be none: a daemon is configured by `steps pipeline set` and by nothing else, so empty is the ordinary starting state rather than an error.
func New(pipelines []*Pipeline, runner Runner, opts ...Option) (*Server, error) {
	srv := &Server{bySlug: map[string]*Pipeline{}, broken: map[string]BrokenPipeline{}, runner: runner, writeTimeout: liveWriteTimeout,
		runEventLimit: defaultRunEventLimit, liveBatch: defaultLiveBatch, liveIdleTimeout: defaultLiveIdleTimeout, liveRecheckInterval: defaultLiveRecheckInterval,
		bodyFolds: newBodyFolds(defaultBodyFoldSlots),
	}

	// Before routes(), which is where the middleware table is fixed.
	for _, opt := range opts {
		opt(srv)
	}

	// With nobody signing in there is nobody for --mcp-access to decide about, and a rule admitting nobody would read as protection on a daemon that has none.
	if srv.mcpAccess != nil && srv.auth == nil {
		return nil, errors.New("web: --mcp-access decides who may connect an agent, and nobody can sign in: add --local-user or a sign-in provider")
	}

	if len(srv.providers) > 0 {
		err := srv.roles.AllowsProviders()
		if err != nil {
			return nil, fmt.Errorf("web: %w", err)
		}
	}

	for _, pipeline := range pipelines {
		err := srv.Add(pipeline)
		if err != nil {
			return nil, err
		}
	}

	err := srv.routes()
	if err != nil {
		return nil, fmt.Errorf("web: %w", err)
	}

	return srv, nil
}

// SetManager is separate from New because the manager needs the server it registers into.
func (s *Server) SetManager(manager Manager) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.manager = manager
}

// Under the lock its sibling registry fields already take: an interface value read while another goroutine writes it is a torn method table, not a stale pointer.
func (s *Server) held() Manager {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.manager
}

// routes wires the handler table and the middleware every route shares.
func (s *Server) routes() error {
	e := echo.New()

	renderer, err := newRenderer(s.version)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}

	renderer.resolve = s.localeFor
	renderer.picked = s.languagePicked
	s.renderer = renderer
	e.Renderer = renderer
	e.HTTPErrorHandler = s.handleError

	if s.tracing != nil {
		e.Use(s.tracing)
	}

	e.Use(refuseFraming)
	e.Use(middleware.Recover())
	e.Use(middleware.BodyLimitWithConfig(middleware.BodyLimitConfig{LimitBytes: maxBodySize, Skipper: hasOwnBodyLimit}))

	// Before auth, so a rebinding page is refused before it is asked for a password it could phish.
	if s.allowedHosts != nil {
		e.Use(s.refuseOtherHosts)
	}
	e.Use(middleware.GzipWithConfig(middleware.GzipConfig{
		// A gzip writer holds bytes until a block fills, which is the one thing a live stream must not do; matched by route because htmx's sse extension adds text/event-stream to the Accept of every request.
		Skipper:   func(c *echo.Context) bool { return c.Path() == eventsRoute },
		MinLength: 1024,
	}))

	// Above the origin check, so an unauthenticated cross-origin request is told the one thing it can act on.
	if s.auth != nil {
		e.Use(s.authenticate)
		e.Use(s.authorize)
	}

	// With no authentication there is no session for a cross-site request to ride, but a page on another origin can still aim a form at localhost — and this is the check that costs nothing and closes it.
	e.Use(sameOriginMutations)

	// After auth, so an entry names who; around every route, so a mutating one cannot go unrecorded by being added without remembering to.
	e.Use(s.recordActivity)

	e.GET("/", s.handleIndex)
	e.GET(wallPath, s.handleWall)
	e.GET("/static/app.css", assetHandler("static/app.css", "text/css; charset=utf-8"))
	// The htmx route serves the vendored copy of htmx (4.0.0), which drives every
	// live region in the UI. Vendored and embedded rather than pulled from a CDN:
	// this server is expected to run where there is no route to one, and a
	// refresh that silently stops working there is worse than no refresh at all.
	//
	// The version is pinned by a test, because 4.x is not a drop-in for 2.x and
	// the differences are silent: the events renamed to `htmx:after:swap`,
	// `hx-sync` defaults to `queue first`, and the trigger grammar became HCON —
	// which is what turned `every 2.5s` into a 2-millisecond poll.
	e.GET("/static/htmx.min.js", assetHandler("static/htmx.min.js", "text/javascript; charset=utf-8"))
	e.GET("/static/hx-sse.min.js", assetHandler("static/hx-sse.min.js", "text/javascript; charset=utf-8"))
	e.GET("/static/app.js", assetHandler("static/app.js", "text/javascript; charset=utf-8"))
	// The wall's dot-matrix face (Doto, SIL OFL 1.1, static/doto-OFL.txt), vendored for the same reason as htmx: a TV's daemon may have no route to a font CDN.
	e.GET("/static/doto-900.woff2", assetHandler("static/doto-900.woff2", "font/woff2"))
	e.GET("/mark", s.handleMark)
	e.GET("/docs", s.handleDocsIndex)
	e.GET("/docs/:page", s.handleDocs)
	e.GET("/activity", s.handleActivity)
	e.POST(pauseAllPath, s.handlePauseAll)
	e.POST(unpauseAllPath, s.handleUnpauseAll)
	e.GET(langPath, s.handleSetLanguage)

	if s.sessions != nil {
		e.GET(loginPath, s.handleLoginPage)
		e.POST(loginPath, s.handleLogin)
		e.POST(logoutPath, s.handleLogout)
		e.GET(signInStartPath, s.handleSignInStart)
		e.GET(signInCallbackPath, s.handleSignInCallback)

		// Agents connecting to exports: metadata, registration and tokens answer the agent itself; authorize is a signed-in person's page.
		e.GET(authServerMetadataPath, s.handleAuthServerMetadata)
		e.GET(resourceMetadataPath, s.handleResourceMetadata)
		e.POST(registerPath, s.handleRegister)
		e.GET(authorizePath, s.handleAuthorize)
		e.POST(authorizePath, s.handleConsent)
		e.POST(tokenPath, s.handleToken)
		e.GET(connectionsPath, s.handleConnections)
		e.POST(revokePath, s.handleRevoke)
		e.POST(displaysPath, s.handleAddDisplay)
		// The methods MCP's streamable HTTP transport uses: POST a message, GET a stream, DELETE a session.
		e.POST(exportPath, s.handleExport)
		e.GET(exportPath, s.handleExport)
		e.DELETE(exportPath, s.handleExport)
		e.GET(readResourceMetaPath, s.handleReadResourceMetadata)
	}

	// Wherever the pages are readable: with no sign-in as the pages are, with sessions behind a read token. A server with accounts and no sessions — which only a test builds — has no way to issue that token, so it offers none rather than one guarded by a password an agent would have to hold.
	if s.auth == nil || s.sessions != nil {
		s.reader = mcpread.Handler(s.version)
		e.POST(readPath, s.handleRead)
		e.GET(readPath, s.handleRead)
		e.DELETE(readPath, s.handleRead)
	}

	group := e.Group("/p/:pipeline", s.resolvePipeline)
	group.GET("", s.handleJobs)
	group.GET("/jobs/:job", s.handleJobRedirect)
	group.GET("/jobs/:job/detail", s.handleJobDetail)
	group.GET("/runs", s.handleRunHistory)
	group.GET("/runs/:run", s.handleRun)
	group.GET("/mark", s.handleMark)
	group.GET(strings.TrimPrefix(runMarkRoute, "/p/:pipeline"), s.handleRunMark)
	group.GET(strings.TrimPrefix(eventsRoute, "/p/:pipeline"), s.handleRunEvents)
	group.GET(strings.TrimPrefix(turnRoute, "/p/:pipeline"), s.handleTurn)
	group.GET(strings.TrimPrefix(stepBodyRoute, "/p/:pipeline"), s.handleStepBody)
	group.GET(strings.TrimPrefix(keptOutputRoute, "/p/:pipeline"), s.handleKeptOutput)
	group.GET("/nodes/:hash", s.handleNode)
	group.GET("/config/:sha", s.handleConfig)
	group.GET("/approvals", s.handleApprovals)
	group.GET("/questions", s.handleQuestions)
	group.GET("/mcp", s.handleMCP)
	group.GET("/mcp/exports/:export", s.handleExportPage)
	group.GET("/resources", s.handleResources)
	group.GET("/resources/:resource", s.handleResource)
	group.GET("/search", s.handleSearch)
	group.GET("/jobs/:job/follow", s.handleFollow)
	group.GET("/jobs/:job/latest-run", s.handleLatestRun)

	group.POST("/jobs/:job/trigger", s.handleTrigger)
	group.POST("/runs/:run/rerun", s.handleRerun)
	group.POST("/runs/:run/resume", s.handleResume)
	group.POST("/approvals/:id", s.handleDecideApproval)
	group.POST("/questions/:id", s.handleAnswerQuestion)
	group.POST("/jobs/:job/release", s.handleRelease)
	group.POST("/jobs/:job/pause", s.handleJobPause)
	group.POST("/jobs/:job/unpause", s.handleJobUnpause)
	group.POST("/resources/:resource/check", s.handleCheck)
	// The pipeline-level breaker, reachable from a browser at last: /api holds the same two verbs and refuses a page by design, so the UI could say a pipeline was paused and not offer to release it. See docs/web.md.
	group.POST("/pause", s.handlePause)
	group.POST("/unpause", s.handleUnpause)
	group.POST("/runs/:run/abort", s.handleAbortRun)
	group.POST("/jobs/:job/queued/abort", s.handleAbortQueued)
	group.POST("/jobs/:job/queued/:id/abort", s.handleAbortQueuedRow)
	// Browser-reachable on purpose, and the one place this UI starts something outside itself. /api refuses anything browser-shaped, so until now a browser could not begin a login at all; what bounds it is that the pipeline already declares the server (adding one takes `steps pipeline set`, which is remote-shell-grade) and that sameOriginMutations refuses a cross-site POST. See docs/authentication.md.
	group.POST("/mcp/:server/connect", s.handleMCPConnect)
	group.POST("/mcp/:server/test", s.handleMCPTest)

	// Not a UI route: a webhook delivery. It authenticates with the sender's
	// signature, which is why it is exempt from the same-origin check every
	// browser mutation gets — a sender is cross-origin by definition.
	group.POST("/hooks/:resource", s.handleHook)

	// Outside the /p/ group because a set may CREATE the pipeline it names, and that middleware resolves one that exists.
	// Outside the group's body limit: an upload is bounded by the daemon, as it unpacks, and the request beside it by handleAPIOneOff.
	e.POST(oneOffPath, s.handleAPIOneOff, refuseBrowsers)

	// resolvePipeline is per route, not a /pipelines/:pipeline group: a group's middleware registers catch-all routes, and GET/PUT of the pipeline itself must answer a name nobody set.
	api := e.Group("/api", refuseBrowsers, middleware.BodyLimit(maxUploadSize))
	api.GET("/pipelines", s.handleAPIList)
	api.GET("/pipelines/:pipeline", s.handleAPIGet)
	api.GET("/pipelines/:pipeline/runs", s.handleAPIRuns, s.resolvePipeline)
	api.GET("/pipelines/:pipeline/runs/:run", s.handleAPIRun, s.resolvePipeline)
	api.GET("/pipelines/:pipeline/runs/:run/events", s.handleAPIRunEvents, s.resolvePipeline)
	api.GET("/pipelines/:pipeline/queued/:id", s.handleAPIQueued, s.resolvePipeline)
	api.GET("/pipelines/:pipeline/chain", s.handleAPIChain, s.resolvePipeline)
	api.GET("/pipelines/:pipeline/resources", s.handleAPIResources, s.resolvePipeline)
	api.PUT("/pipelines/:pipeline", s.handleAPISet)
	api.DELETE("/pipelines/:pipeline", s.handleAPIDestroy)
	api.POST("/pipelines/:pipeline/pause", s.handleAPIPause)
	api.POST("/pipelines/:pipeline/unpause", s.handleAPIUnpause)
	api.POST("/pipelines/:pipeline/rename", s.handleAPIRename)
	api.POST("/pipelines/:pipeline/jobs/:job/trigger", s.handleAPITrigger, s.controlsFirst, s.resolvePipeline)
	// No controlsFirst, as the pipeline's own two verbs have none: --read-only withholds the browser's controls, and a job paused before a read-only restart must still be unpausable from a terminal.
	api.POST("/pipelines/:pipeline/jobs/:job/pause", s.handleAPIJobPause, s.resolvePipeline)
	api.POST("/pipelines/:pipeline/jobs/:job/unpause", s.handleAPIJobUnpause, s.resolvePipeline)
	api.POST("/pipelines/:pipeline/resources/:resource/check", s.handleAPICheck, s.resolvePipeline)
	api.POST("/pipelines/:pipeline/runs/:run/rerun", s.handleAPIRerun, s.controlsFirst, s.resolvePipeline)
	api.POST("/pipelines/:pipeline/runs/:run/resume", s.handleAPIResume, s.controlsFirst, s.resolvePipeline)
	api.POST("/pipelines/:pipeline/runs/:run/abort", s.handleAPIAbortRun, s.resolvePipeline)
	api.POST("/pipelines/:pipeline/jobs/:job/queued/abort", s.handleAPIAbortQueued, s.resolvePipeline)
	api.POST("/pipelines/:pipeline/mcp/:server/login", s.handleAPIStartLogin)
	api.GET("/pipelines/:pipeline/mcp/:server/login", s.handleAPILoginStatus)
	api.POST(workerFloorPath, s.handleAPIWorkerFloor)

	// Top level rather than under /api, whose refuseBrowsers turns away exactly what this is: a browser, sent here by an authorization server.
	e.GET(MCPCallbackPath, s.handleMCPCallback)

	e.GET(HealthPath, func(c *echo.Context) error { return c.String(http.StatusOK, "ok") })

	s.echo = e

	return nil
}

// Handler exposes the router, for tests and for embedding.
func (s *Server) Handler() http.Handler { return s.echo }

// Start serves until ctx is canceled, then shuts down gracefully.
func (s *Server) Start(ctx context.Context, addr string) error {
	//nolint:wrapcheck // start and shutdown errors are reported verbatim by the caller
	return startConfig(addr).Start(ctx, s.echo)
}

// startConfig is the server this daemon runs, separate from Start so a test can read the timeouts back off it.
//
// echo builds the http.Server itself and no longer exposes it as a field, so BeforeServeFunc is the only reach into it.
func startConfig(addr string) echo.StartConfig {
	return echo.StartConfig{
		Address:         addr,
		HideBanner:      true,
		HidePort:        true,
		GracefulTimeout: shutdownGrace,
		BeforeServeFunc: func(server *http.Server) error {
			// A sender that stalls mid-request must not hold a connection open indefinitely, and this is the address a tunnel forwards webhook deliveries to.
			server.ReadHeaderTimeout = readHeaderTimeout

			// Explicitly NOT echo's own 30s default, which bounds the whole request: net/http starts a background read on a bodyless GET whose handler is still running, and that read hitting the deadline cancels the REQUEST CONTEXT (connReader.handleReadErrorLocked) — every live stream would drop and reconnect every 30 seconds, with the reader's fold lost each time.
			server.ReadTimeout = 0

			// Set because unset falls back to ReadTimeout's 0, forever; it runs only between requests, so no live stream meets it.
			server.IdleTimeout = idleTimeout

			return nil
		},
	}
}

// answeredBare answers the routes whose error must not be a page.
func (s *Server) answeredBare(c *echo.Context, status int, message string) bool {
	switch {
	// A mark's carrier declines an error swap, so the body is never read;
	// empty keeps a page from being rendered for nobody.
	case isMarkRoute(c.Path()):
		_ = c.NoContent(status)
	// A result's body is swapped into its box, and htmx swaps an error too:
	// a whole page there would nest the nav and its scripts in a <pre>.
	case c.Path() == turnRoute:
		_ = c.HTML(status, template.HTMLEscapeString(message))
	// A step body replaces its placeholder, for the same reason. A refusal is final and swaps in as a line; a failure may pass, so it swaps in a stub that asks again on a click and never on sight, which a visible stub failing every time would do forever.
	case c.Path() == stepBodyRoute && status < http.StatusInternalServerError:
		_ = c.HTML(status, template.HTMLEscapeString(message))
	case c.Path() == stepBodyRoute:
		loc := s.renderer.localeOf(c)
		_ = c.HTML(status, `<div class="steplazy">`+template.HTMLEscapeString(loc.text("step.loadfailed"))+
			` <button type="button" class="btn" hx-get="`+template.HTMLEscapeString(c.Request().URL.EscapedPath())+
			`" hx-trigger="click" hx-target="closest .steplazy" hx-swap="outerHTML">`+template.HTMLEscapeString(loc.text("step.retry"))+`</button></div>`)
	// A link that opens plain text answers in text, so an output reaped with its run reads as a sentence rather than a page.
	case c.Path() == keptOutputRoute:
		_ = c.String(status, message)
	default:
		return false
	}

	return true
}

// handleError renders a failure as a page rather than echo's JSON default —
// this server only ever talks to a browser.
func (s *Server) handleError(c *echo.Context, err error) {
	if response, _ := echo.UnwrapResponse(c.Response()); response != nil && response.Committed {
		return
	}

	status := http.StatusInternalServerError
	message := "internal error"

	var httpErr *echo.HTTPError
	if errors.As(err, &httpErr) {
		status = httpErr.Code
		message = httpErr.Message
	} else if code := echo.StatusCode(err); code != 0 {
		// echo's own status sentinels carry a code and nothing else — an oversized `steps pipeline set` returns ErrStatusRequestEntityTooLarge, which errors.As does not see, and a 413 reported as 500 tells the terminal the daemon broke rather than that its upload was too big.
		status = code
	}

	// What a failing layer said is SQL and paths; the log keeps it and the viewer gets the fact.
	if status >= http.StatusInternalServerError {
		slog.ErrorContext(c.Request().Context(), "web.request_failed", "method", c.Request().Method, "path", c.Request().URL.Path, "status", status, "error", err)
	}

	// The API answers a terminal, not a browser, and a page of HTML where a
	// refusal was expected is a `steps pipeline set` that cannot say why it
	// was refused — which is the one thing this transport exists to do.
	if strings.HasPrefix(c.Path(), "/api/") {
		_ = c.JSON(status, map[string]string{"message": message})

		return
	}

	if s.answeredBare(c, status, message) {
		return
	}

	// globalNav, not nav: most errors fire where no pipeline resolved (a bad
	// slug, a stray 404), and bare nav leaves Current empty — every tab then
	// links /p//…, which 404s straight back into this handler.
	nav := s.unscopedNav(c)

	renderErr := c.Render(status, "error", map[string]any{
		"Nav":     nav,
		"Status":  status,
		"Message": message,
	})
	if renderErr != nil {
		_ = c.String(status, message)
	}
}
