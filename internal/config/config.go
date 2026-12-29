// Package config parses and resolves a Concourse-style pipeline YAML file
// (resource_types/resources/jobs) and the config-merge logic (task and
// agent-invocation resolution) that both plan-time hashing and run-time
// execution share.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"
)

// Config is the top-level shape of a Concourse-style pipeline YAML file.
type Config struct {
	ResourceTypes []ResourceType `yaml:"resource_types"`
	Resources     []Resource     `yaml:"resources"`
	Agents        []Agent        `yaml:"agents"`
	MCPServers    []MCPServer    `yaml:"mcp_servers,omitempty"`
	// MCPExports are bundles of this pipeline's tools other people's agents may connect to through the daemon. See MCPExport.
	MCPExports []MCPExport `yaml:"mcp_exports,omitempty"`
	// Rules are named checks on a call to a shared or granted tool. See Rule.
	Rules []Rule `yaml:"rules,omitempty"`
	// ToolHooks are commands run around every agent tool call in this pipeline. See ToolHooks.
	ToolHooks *ToolHooks `yaml:"tool_hooks,omitempty"`
	Tasks     []Task     `yaml:"tasks"`
	Jobs      []Job      `yaml:"jobs"`
	// Defaults supplies pipeline-wide fallbacks and bounds: the model an
	// agent uses when it names none, preflight tuning, the delegation budget,
	// and the version/run/memory caps. See Defaults.
	Defaults *Defaults `yaml:"defaults,omitempty"`
	// Assert, at the top level, names the ordered set of job names that
	// `steps test` must have run (see Assert). It's a self-verification
	// meta-check, never hashed.
	Assert *Assert `yaml:"assert,omitempty"`
	// Access narrows who may see and operate this pipeline on a daemon people
	// sign in to. See Access.
	Access *Access `yaml:"access,omitempty"`
	// Name is WHICH pipeline this is, stamped by the loader, never YAML, never hashed (identity, not content). It is the SAME STRING store pipelines.name and the web /p/<slug> route use, supplied rather than derived from a path because a path is a second identity that disagrees with the published one (--name moved the store and the route but not the pin). A Config built in a test has an empty Name and shares one scope with every other such Config.
	Name string `yaml:"-"`
	// Revision is WHICH configuration this is, stamped by the loader, never YAML, never hashed into a node: folding it into step content would re-run every step of an edited file, which is the merkle cache's call. Computed AFTER ((var)) substitution, so one file under two --vars-files is two configurations. A Config built in a test has an empty Revision and records none (store.Store.RecordRevision).
	Revision Revision `yaml:"-"`

	// defaultTag is the daemon's default-tag (WithDefaultTag): the lowest rung of visitPlacements, below the job's tags:. Never hashed, as no tag is.
	defaultTag string
	// defaultModel is the daemon's default-model (WithDefaultModel): the last model applyDefaults falls back to.
	defaultModel string
	// typeDefaults is the daemon's base-resource-type-defaults (WithTypeDefaults), by native type name.
	typeDefaults TypeDefaults
	// unjudged is WithRulesLeftToTheDaemon.
	unjudged bool
	// askUserWait is the daemon's default-ask-user-wait (DefaultAskUserWait). Never hashed, as no wait is.
	askUserWait time.Duration
	// webhookMaxBody is the daemon's max-webhook-body (CapWebhookBodies): beside the resource, not in its source:, which would start its version history over.
	webhookMaxBody int64
	// structuredVars names the vars a vars file gave as a YAML list or map (WithStructuredVars), read by Load before the parse: each lands as that structure where its ((name)) is a whole plain value.
	structuredVars map[string]bool

	// images keeps the answers every build asks of the whole pipeline (UsesImages, Images), each a walk of every job; nil on a Config no loader made, which walks per call. Sound because nothing edits a Config's steps or entries once the loader returns it.
	images *imageAnswers

	// imageResources are the hidden registry-image resources desugarTagImages made of the plan's image: tags.
	imageResources []Resource
}

// ParseOption is something the machine loading a pipeline decides about it, which the file cannot say for itself.
type ParseOption func(*Config)

// WithDefaultTag places every step and resource that would otherwise run on this machine as if it named tag; see visitPlacements.
func WithDefaultTag(tag string) ParseOption {
	return func(c *Config) { c.defaultTag = tag }
}

// WithDefaultModel gives an agent the daemon's model where the pipeline and $STEPS_MODEL name none.
func WithDefaultModel(model string) ParseOption {
	return func(c *Config) { c.defaultModel = model }
}

// WithRulesLeftToTheDaemon stops a load once the file decodes and its includes are read: all an upload needs, since only the daemon has the defaults that may complete the pipeline. What comes back is a Revision to send and the jobs as written, not a Config to run.
func WithRulesLeftToTheDaemon() ParseOption {
	return func(c *Config) { c.unjudged = true }
}

// WithTypeDefaults lays the daemon's defaults under the source: of every resource of the types they name.
func WithTypeDefaults(defaults TypeDefaults) ParseOption {
	return func(c *Config) { c.typeDefaults = defaults }
}

// WithStructuredVars names the vars whose value a vars file wrote as a YAML list or map, already rendered as one line of JSON: each lands as that list or map where its ((name)) is a whole plain value, which the text check (landAsText) would refuse. Structure the operator wrote as structure is meant; a string that reads as structure is the accident the check is for.
func WithStructuredVars(names ...string) ParseOption {
	return func(c *Config) {
		if c.structuredVars == nil {
			c.structuredVars = map[string]bool{}
		}

		for _, name := range names {
			c.structuredVars[name] = true
		}
	}
}

// LoadConfig reads and parses a pipeline YAML file at path, under the
// identity its file name implies.
//
// The convenience form. A caller that resolves identities of its own — main,
// which applies the --name overrides — calls Load and says which one, so the
// Config cannot end up under a name nothing else uses.
func LoadConfig(path string) (*Config, error) {
	return Load(path, Slugify(path), nil)
}

// Load is the on-disk form of Parse: substitution happens BEFORE the parse so a var may appear anywhere a value does, and a substituted value is ORDINARY CONFIG, hashed and stored — vars are parameters, never secrets.
func Load(path string, name string, vars map[string]string, opts ...ParseOption) (*Config, error) {
	// The options say which vars are structured, and substitution comes before the Config they set exists.
	var probe Config
	for _, opt := range opts {
		opt(&probe)
	}

	source, err := readSource(path, vars, probe.structuredVars)
	if err != nil {
		return nil, err
	}

	return parseSource(source, name, path, DirFS(filepath.Dir(path)), opts...)
}

// Parse builds a Config from already-substituted source with its includes read through fsys, which is what a daemon does with a `steps pipeline set` upload it has no directory for.
func Parse(source []byte, name string, fsys Files, opts ...ParseOption) (*Config, error) {
	return parseSource(source, name, name, fsys, opts...)
}

// parseSource takes the identity separately from the label because a daemon's errors cite the name it was given and a local load cites the path that was typed.
func parseSource(source []byte, name string, label string, fsys Files, opts ...ParseOption) (*Config, error) {
	return parseQuietly(source, name, label, fsys, true, opts...)
}

// parseQuietly is parseSource with the load announcement optional: `steps fmt` loads every file twice to prove it changed nothing, which is not a load an operator reads about.
func parseQuietly(source []byte, name string, label string, fsys Files, logged bool, opts ...ParseOption) (*Config, error) {
	slog.Debug("config.load", "pipeline", label)

	var cfg Config

	doc := parseNode(source)

	err := errors.Join(refuseWorkspaceBlock(doc), collidingKeys(doc))
	if err != nil {
		return nil, fmt.Errorf("pipeline YAML %q: %w", label, err)
	}

	// The re-encode path rewrites doc's in_parallel: lists in place; the walks after it read only job, plan-entry and top-level entry nodes, which it never touches.
	expanded, remap := expandInParallelShorthand(source, doc)

	err = strictUnmarshal(expanded, &cfg)
	if err != nil {
		return nil, fmt.Errorf("could not parse pipeline YAML %q: %w", label, remap(err))
	}

	for _, opt := range opts {
		opt(&cfg)
	}

	cfg.stampLines(doc)

	err = cfg.validateUniqueNames(doc)
	if err != nil {
		return nil, fmt.Errorf("pipeline YAML %q: %w", label, err)
	}

	if logged {
		slog.Info("config.loaded",
			"pipeline", label,
			"resource_types", len(cfg.ResourceTypes),
			"resources", len(cfg.Resources),
			"jobs", len(cfg.Jobs),
		)
	}

	includes, err := cfg.resolveFileIncludes(fsys)
	if err != nil {
		return nil, fmt.Errorf("pipeline YAML %q: %w", label, err)
	}

	revision := Revision{Source: string(source)}.withIncludes(includes)
	if cfg.unjudged {
		cfg.Name, cfg.Revision = name, revision

		return &cfg, nil
	}

	cfg.registerBuiltinAgents()
	cfg.registerBuiltinTasks()
	cfg.registerBuiltinResourceTypes()
	cfg.applyTypeDefaults()

	// After built-in registration, so a bare @builtin/<name> reference picks up the default model without an agents: entry.
	cfg.applyDefaults()

	err = cfg.resolveSubAgentDescriptions()
	if err != nil {
		return nil, fmt.Errorf("pipeline YAML %q: %w", label, err)
	}

	// Desugar before validate() so the across: it writes is checked like a hand-written matrix; joined so a desugar mistake does not hide validate()'s own findings.
	err = errors.Join(cfg.desugarParallelism(), cfg.desugarConcourseTypes(), cfg.validate())
	if err != nil {
		return nil, fmt.Errorf("pipeline YAML %q: %w", label, err)
	}

	cfg.resolveTags()
	// After resolveTags, so a step's own placement says whether its image runs here.
	cfg.desugarTagImages()
	cfg.fenceBlocks()
	cfg.fenceGuards()

	cfg.Name = name
	// The revision covers the includes, not just the YAML: a run_file: decides what a step executes, so a hash over the file alone said "unchanged" for the edit that changed everything.
	cfg.Revision = revision
	cfg.images = &imageAnswers{images: sync.OnceValue(cfg.localImages), uses: sync.OnceValue(cfg.usesImages)}

	return &cfg, nil
}

// validate checks schema-level invariants that the YAML decoder can't express
// on its own — in particular everything around inputs:/outputs:,
// so a misconfigured pipeline fails at load time rather than mid-build.
//
// Every check runs and their errors are joined, rather than returning at the
// first one: a pipeline with four mistakes should take one run to find them
// all, not four. Each check still stops at its own first error, which keeps
// the walkers simple and the output short.
func (c *Config) validate() error {
	checks := []func() error{
		c.validateStepKinds,
		c.validateImageResourceNames,
		c.validateAccess,
		c.validateMCPExports,
		c.validateRules,
		c.validateToolHooks,
		c.validateStepReferences,
		c.validateTaskInputsAll,
		c.validateStepFieldPlacement,
		c.validateTrySteps,
		c.validateArtifactDecls,
		c.validateResourceTypes,
		c.validateStepResource,
		c.validateArtifactMappings,
		c.validateImageRules,
		c.validateEnvRules,
		c.validateSecrets,
		c.validateTaskParams,
		c.validateUserRules,
		c.validateNetworkRules,
		c.validateExtraHostsRules,
		c.validateTagRules,
		c.validateLimitsRules,
		c.validateSandbox,
		c.validateTimeouts,
		c.validateAgentCompaction,
		c.validateAgentModels,
		c.validateAgentProviders,
		c.validateCLIAgents,
		c.validateHooks,
		c.validateAgentGraph,
		c.validateSharedTrees,
		c.validateToolCallGuards,
		c.validateAskUserResponders,
		c.validateStepGuards,
		c.validateStepContextPaths,
		c.validateMaxContextBytes,
		c.validateAgentDials,
		c.validateAttempts,
		c.validateContextSteps,
		c.validateContextFrom,
		c.validateMemory,
		c.validateVolatileSteps,
		c.validateCaches,
		c.validateTestReports,
		c.validateStepTransitions,
		c.validateAsserts,
		c.validateDelegateBudgets,
		c.validateBudgets,
		c.validatePreflight,
		c.validateInParallel,
		c.validateDo,
		c.validateRace,
		c.validateEnsemble,
		c.validateAcross,
		c.validatePassed,
		c.validateVersionEvery,
		c.validateGetPlacement,
		c.validateGetsAfterPuts,
		c.validateSerial,
		c.validateVars,
		c.validateWebhookResources,
		c.validateCronResources,
		c.validateGitHubResources,
		c.validateLinearResources,
		c.validateRegistryImageResources,
		c.validateS3Resources,
		c.validateSlackResources,
		c.validateNativeGets,
		c.validateGitResources,
		c.validateGitPuts,
		c.validateApprovals,
		c.validateAsks,
		c.validateAgentEndpoints,
		c.validateMCPServers,
		c.validateMCPToolGrants,
		c.validateResourceTypeConfig,
	}

	errs := make([]error, 0, len(checks))

	for _, check := range checks {
		err := check()
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}
