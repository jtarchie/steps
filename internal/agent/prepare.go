package agent

// Everything an agent step needs resolved and materialized before a single
// token is spent: the invocation (after failover), the workspace, the prompt,
// the tool set, and the spill directory its oversized tool output lands in.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/agent/llmclient"

	"github.com/jtarchie/steps/internal/agent/tree"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/workspace"
)

// resolvedAgent is what resolveWithFailover answers: the agent's invocation as CONFIGURED and as it will RUN, with the definition and fallback position the mid-run cascade continues from.
type resolvedAgent struct {
	// ri is the invocation as it will RUN, after any preflight failover.
	ri config.ResolvedInvocation
	// primary is the invocation as CONFIGURED, before failover. The step hashes against this one, so which source served a run is availability, not content: a fallback firing cannot invalidate a cache entry.
	primary config.ResolvedInvocation
	// fallbackIndex is ri's position in the agent's fallback: list, or -1 when ri is still the primary (preflight picked nothing). It is where runPreparedWithFailover's mid-run cascade (failover.go) starts looking for the NEXT candidate, continuing the same ordered list preflight already walked rather than re-trying a source preflight just proved dead.
	fallbackIndex int
	// runOnly marks a source chosen for this run alone (selectForRun); serving on it must not become a lasting pin.
	runOnly bool
	// agent is the resolved agent definition, carried so the cascade reads the fallback: list resolveWithFailover already resolved rather than looking it up again. Never nil when resolveWithFailover returns no error.
	agent *config.Agent
}

// preparedAgentStep is an agent step resolved and materialized: everything
// needed to run the conversation. PreparedStep carries it across to
// internal/pipeline, which keys and records the step around the conversation.
type preparedAgentStep struct {
	// step is the resolved step: identical to the step it was prepared from,
	// except a run-time message_files: {artifact, path} (see FileRef.Deferred)
	// has been read and folded into Prompt (with PromptFile cleared) by the
	// time this is returned. The step must be keyed on THIS copy, not the
	// caller's, so merkle.AgentContentMap sees the loaded prompt text rather than
	// the file reference.
	step config.Step
	// resolvedAgent carries the invocation as configured and as it will run, the agent definition, and the fallback position; see resolvedAgent.
	resolvedAgent
	// pin scopes this step's source pin to the pipeline that declared the
	// agent as well as to the agent itself (see pinScope). Carried on the
	// prepared step because the mid-run cascade pins and releases, and by
	// then the Config it would otherwise ask is several calls behind.
	pin   pinScope
	space workspace.StepSpace
	conv  agentConversation
	llm   model.LLM
	// closers holds everything opened for this step that must be released
	// before its directory goes away: the MCP connections buildAgentTools
	// opened, and the shell runner (whose container, under image:, fetches
	// its outputs back into that very directory).
	closers  []io.Closer
	workdir  string // the container path the step's tree is mounted at when it has an image; see shell.RunnerSpec.Workdir
	spillDir string // run_shell/custom tool output spill dir — see toolEnv.spillDir; "" if it couldn't be created
	// dir is the step's working directory on THIS machine, kept so openTree can ask the container where its own copy is.
	dir string
	// runner is the same one conv.env holds, kept because openTree probes through it before the conversation starts.
	runner shell.Runner
	// lost is the conversation's record of an unreachable tree, shared with the tree openTree builds.
	lost *tree.Lost
	// detachCaches files the step's caches: back, after its runner lets go of the directory and before the directory goes.
	detachCaches func()
}

// openTree settles where this step's file tools reach and what the model is told its working directory is.
//
// Deliberately NOT done in prepareAgentStep, and the reason is the step cache: probing runs a real command in the step's container, so for a placed agent it dials the worker and uploads the tree. internal/pipeline decides a cache hit AFTER preparing, so probing there made every reuse of a containerized agent pay for a container it was about to throw away — and a placed one pay for a session and a tree transfer.
//
// Called from runPreparedWithFailover, which is the one place a prepared conversation starts, so no caller can forget it. It answers a SETTLED copy rather than mutating in place, because that is the copy the conversation below actually runs from.
func (p preparedAgentStep) openTree(ctx context.Context) (preparedAgentStep, error) {
	files, modelDir, err := tree.ForStep(ctx, p.runner, p.ri.Image, p.dir, p.ri.ToolSpecs, p.lost)
	if err != nil {
		return p, fmt.Errorf("agent %q: %w", p.ri.AgentName, err)
	}

	// An image: agent granted nothing that reaches its container starts none, and is still not told a path on this machine: it is told the one its container would have.
	if p.ri.Image != "" && modelDir == p.dir && p.workdir != "" {
		modelDir = p.workdir
	}

	p.conv.env.tree = files
	p.conv.env.spillShown = shownSpill(p.dir, modelDir)
	p.conv.system = buildSystemMessage(p.ri.Persona, modelDir, agentTimeout(p.ri.Timeout))

	return p, nil
}

// containerSpec is the one place a resolved invocation, task or export becomes a RunnerSpec's isolation fields, so a field added to the shape cannot be missed at one of the four call sites; callers set the placement fields (Subdir, Caches, Fetch, Keep) on the result.
func containerSpec(image, cwd string, env []string, iso config.Isolation) shell.RunnerSpec {
	return shell.RunnerSpec{Image: image, Cwd: cwd, Env: env, User: iso.User, Network: iso.Network, ExtraHosts: iso.ExtraHosts, Sandbox: iso.Sandbox,
		Privileged: iso.Privileged, CPUShares: iso.Limits.CPUShares(), MemoryBytes: iso.Limits.MemoryBytes(), PidsLimit: iso.Limits.PidsLimit()}
}

// close releases everything prepareAgentStep opened for this step: any tool
// connections (MCP) and the shell runner, then its workspace space, then its
// spill dir (removed, not just closed — it may hold files a large
// run_shell/custom tool output spilled to; see toolEnv.spillDir). Ignores
// errors — this is always deferred right after a successful
// prepareAgentStep, with the step's real outcome already determined by the
// time it runs.
//
// The closers go first, before the space: both a containerized runner and a
// stdio MCP server hold the step's directory (as where outputs come home, as
// a working directory), and tearing the directory out from under either is a worse
// failure than the ordinary case this runs in.
func (p preparedAgentStep) close(stepLabel string) {
	closeAll(p.closers)

	if p.detachCaches != nil {
		p.detachCaches()
	}

	// Under --keep-workspace the step's directory survives for a postmortem,
	// and the spilled tool outputs are exactly what the kept transcript's
	// pointer messages name — deleting them would keep the scene and throw
	// away the evidence. A spill dir that would have ridden into an artifact
	// is already gone by now (removeSpillDirIfCaptured, before Capture).
	kept := workspace.Kept(p.space)

	workspace.CloseSpace(p.space, stepLabel)

	if !kept {
		p.removeSpillDir()
	}
}

// removeSpillDir deletes the step's tool-output spill directory.
func (p preparedAgentStep) removeSpillDir() {
	if p.spillDir != "" {
		_ = os.RemoveAll(p.spillDir)
	}
}

// removeSpillDirIfCaptured deletes the spill directory when — and only when —
// leaving it would put scratch tool output inside a captured artifact.
//
// The spill dir has to live inside the agent's working directory: read_file is
// confined there, and reading spilled output back is the entire point of
// spilling rather than truncating. Usually that is the step directory's own
// root, which Capture never copies. But dir: may point INSIDE a declared
// output (`dir: built`, `outputs: [built]`), and then the spill dir sits in
// the very tree that is about to be captured — so it goes, before Capture, on
// the success path.
//
// Everywhere else it survives until close, which honors --keep-workspace: a
// kept failed step is being kept for a postmortem, and the spilled files are
// exactly what its transcript's pointer messages name.
func (p preparedAgentStep) removeSpillDirIfCaptured() {
	if p.spillDir == "" || !p.spillDirWouldBeCaptured() {
		return
	}

	p.removeSpillDir()
}

// spillDirWouldBeCaptured reports whether the spill directory lies inside one
// of the step's declared output directories.
func (p preparedAgentStep) spillDirWouldBeCaptured() bool {
	for _, out := range p.step.Outputs {
		outDir := filepath.Join(p.space.Dir(), out)

		rel, err := filepath.Rel(outDir, p.spillDir)
		if err != nil {
			continue
		}

		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}

	return false
}

// prepareAgentStep resolves step's agent, materializes its (isolated or
// shared) working directory, and builds the tools/LLM client it'll run
// with. On error, any workspace.StepSpace already created is closed before
// returning so the caller never has to.
func prepareAgentStep(ctx context.Context, cfg *config.Config, step config.Step, bw workspace.BuildWorkspace, newRunner RunnerFactory) (preparedAgentStep, error) {
	resolved, err := resolveWithFailover(ctx, cfg, step)
	if err != nil {
		return preparedAgentStep{}, err
	}

	ri := resolved.ri

	meta := shell.MetadataFrom(ctx)

	space, remote, err := agentSpace(ctx, bw, step, ri, meta)
	if err != nil {
		return preparedAgentStep{}, fmt.Errorf("workspace: %w", err)
	}

	// Before anything reads the directory (prompt files, context_paths:, a stdio MCP server's cwd), as Concourse mounts a cache before the task starts.
	caches := workspace.TaskCacheKeys(meta.PipelineName, meta.JobName, step.Agent, ri.Caches)
	ttls := workspace.TaskCacheTTLs(meta.PipelineName, meta.JobName, step.Agent, ri.Caches)
	detachCaches := attachAgentCaches(ctx, bw, step, ri.Image, space.Dir(), caches, ttls)
	label := step.Agent
	abandon := func() {
		detachCaches()
		workspace.CloseSpace(space, label)
	}

	dir, err := resolveAgentDir(space.Dir(), step.Dir)
	if err != nil {
		abandon()

		return preparedAgentStep{}, err
	}

	step, err = prepareStepPrompt(space.Dir(), step)
	if err != nil {
		abandon()

		return preparedAgentStep{}, err
	}

	// A stdio MCP server with a relative cwd: is pointed at this step's own
	// working directory, so a language server can index the same
	// materialized input the agent's file tools read. Resolved here, where
	// dir is finally known, rather than at load time.
	tools, closers, err := buildAgentTools(ctx, config.WithResolvedMCPCwd(cfg, dir), ri.ToolSpecs, ri.Image)
	if err != nil {
		abandon()

		return preparedAgentStep{}, err
	}

	// Checked against the SPACE, not against dir: assert.files: paths are
	// relative to what the step captures, which dir: does not move. dir goes
	// along only so a nudge can say so when the two differ.
	expect := newStepExpectation(step.Assert, space.Dir(), dir)

	applyQuestionBudget(tools, ri)

	verdictTool, err := injectVerdictTool(step.VerdictNames(), step.NoteRequired, tools, expect)
	if err != nil {
		abandon()
		closeAll(closers)

		return preparedAgentStep{}, fmt.Errorf("agent %q: %w", step.Agent, err)
	}

	// Cwd is the whole step directory and Subdir is where the model works, even though dir: is the only thing that makes them differ. The step's outputs: are named relative to the SPACE, so a placed agent that sent only its subdirectory would fetch them from a path that does not exist and come home with nothing.
	spec := containerSpec(ri.Image, space.Dir(), ri.Env, ri.Isolation())
	spec.Subdir, spec.Caches, spec.CacheTTLs, spec.Fetch, spec.Keep = step.Dir, caches, ttls, step.Outputs, workspace.Kept(space)
	spec.Workdir = shell.BuildDir(step.Agent)
	spec.InputDigests, _ = space.(shell.InputDigests)
	spec.RemoteInputs = remote

	runner, err := newRunner.build(ctx, spec)
	if err != nil {
		abandon()
		closeAll(closers)

		return preparedAgentStep{}, fmt.Errorf("agent %q: %w", step.Agent, err)
	}

	runner = runner.WithLabel(step.Agent)

	// Joins closers immediately, so every error path below tears the step's
	// container down through the same closeAll the success path uses.
	closers = append(closers, runner)

	apiKey, err := apiKeyFor(ctx, ri)
	if err != nil {
		abandon()
		closeAll(closers)

		return preparedAgentStep{}, fmt.Errorf("%w", err)
	}

	lost := &tree.Lost{}

	contextBlocks, err := prepareContextBlocks(ctx, filepath.Join(heldBeside(space.Dir()), step.Dir), dir, ri, tools.decls)
	if err != nil {
		abandon()
		closeAll(closers)

		return preparedAgentStep{}, fmt.Errorf("agent %q: %w", step.Agent, err)
	}

	spillDir := newToolOutputSpillDir(ctx, dir, step.Agent)

	conv := agentConversation{
		// Named for THIS machine, and replaced by openTree with the container's own spelling for an agent whose tools run in one. Set here so a step that never opens a tree still carries a system message.
		system:        buildSystemMessage(ri.Persona, dir, agentTimeout(ri.Timeout)),
		messages:      step.Messages,
		contextBlocks: contextBlocks,
		upstream:      upstreamBlocks(ctx, step),
		env: toolEnv{dir: dir, runner: runner, lost: lost, spillDir: spillDir, ask: askEnv{
			// The step's own name, not the agent's: an across: cell parks a
			// question under the identity a reader can find in the plan.
			agentName: step.DisplayName(),
			prompt:    terminalPrompter(),
			state:     &askState{},
		}, sight: sightFor(ri)},
		tools: tools,
		params: llmclient.GenParams{
			Temperature: ri.Temperature,
			TopP:        ri.TopP,
			MaxTokens:   ri.MaxTokens,
			Reasoning:   ri.ReasoningEffort,
		},
		maxTurns:             ri.MaxTurns,
		toolChoiceStringOnly: ri.StringOnlyToolChoice,
		verdictTool:          verdictTool,
		expect:               expect,
		compactAfterTokens:   ri.CompactAfterTokens,
		usage:                &stepUsage{name: ri.AgentName, budget: ri.BudgetTokens, delegateFraction: cfg.DelegateBudgetFraction(ri.AgentName)},
	}

	return preparedAgentStep{
		detachCaches: detachCaches,
		dir:          dir, runner: runner, lost: lost,
		step: step, resolvedAgent: resolved,
		pin:   agentPinScope(cfg, ri.AgentName),
		space: space, conv: conv, llm: invocationLLM(ri, apiKey),
		closers: closers, spillDir: spillDir, workdir: path.Join(spec.Workdir, step.Dir),
	}, nil
}

// agentSpace is the step's directory, at a stable path when its tools run on this machine, as a host task's is; a step whose tools run in a container leaves each input a worker holds on its holder unless this process reads it (inputsReadHere), and reports those. The mapping is nil except for a cell of a collecting matrix, where each output is captured under the cell's own coordinates — see config.CollectedOutputMapping.
func agentSpace(ctx context.Context, bw workspace.BuildWorkspace, step config.Step, ri config.ResolvedInvocation, meta shell.BuildMetadata) (workspace.StepSpace, map[string]shell.RemoteInput, error) {
	outputMapping := config.CollectedOutputMapping(step.Outputs, nil, step.OutputSubdir)

	if len(step.Tags) == 0 && ri.Image == "" {
		key := workspace.StableWorkKey(meta.PipelineName, meta.JobName, step.Agent)
		space, err := bw.HostTaskSpace(ctx, key, step.Agent, step.InputNames(), step.Outputs, nil, outputMapping)

		return space, nil, err //nolint:wrapcheck // the caller names the workspace
	}

	// A CLI process always runs here, in this copy of the tree, and loads whatever it finds there; which files that is the CLI decides, so every input comes home.
	if ri.CLI != "" {
		space, err := bw.TaskSpace(ctx, step.Agent, step.InputNames(), step.Outputs, nil, outputMapping)

		return space, nil, err //nolint:wrapcheck // the caller names the workspace
	}

	here, files := readWhereHeld(ctx, bw, step, ri)

	space, held, err := bw.PlacedTaskSpace(ctx, step.Agent, step.InputNames(), step.Outputs, nil, outputMapping, false, here)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // the caller names the workspace
	}

	err = writeHeldFiles(heldBeside(space.Dir()), files)
	if err != nil {
		workspace.CloseSpace(space, step.Agent)

		return nil, nil, err
	}

	var remote map[string]shell.RemoteInput

	for name, artifact := range held {
		if remote == nil {
			remote = map[string]shell.RemoteInput{}
		}

		remote[name] = shell.RemoteInput{Digest: artifact.Digest, Holder: artifact.Holder}
	}

	return space, remote, nil
}

// maxHeldFileBytes caps one file read from the worker holding its tree (steps#412); a larger one brings the tree home, where its reader's own limit applies.
const maxHeldFileBytes = 16 << 20

// filesReadHere are the files this process reads as the step prepares, as paths in the step's directory: each context_paths: file and each run-time message_files: file.
func filesReadHere(step config.Step, ri config.ResolvedInvocation) []string {
	var files []string

	for _, p := range ri.ContextPaths {
		files = append(files, path.Join(step.Dir, p))
	}

	for _, ref := range step.MessageFiles {
		if ref.Deferred() {
			files = append(files, path.Join(ref.Artifact, ref.Path))
		}
	}

	return files
}

// readWhereHeld reads each file this process needs from the worker holding its input, and reports the inputs that must still come home whole: the one dir: works in, and any whose file its holder could not hand over (a link, a missing or oversized file), so the reader here answers for it as it always has.
func readWhereHeld(ctx context.Context, bw workspace.BuildWorkspace, step config.Step, ri config.ResolvedInvocation) ([]string, map[string][]byte) {
	var here []string

	if name := topInput(step.Dir); name != "" {
		here = append(here, name)
	}

	files := map[string][]byte{}

	for _, file := range filesReadHere(step, ri) {
		input := topInput(file)
		if input == "" || slices.Contains(here, input) {
			continue
		}

		body, held, err := bw.ReadHeld(ctx, input, strings.TrimPrefix(path.Clean(file), input+"/"), maxHeldFileBytes)
		if !held || err != nil {
			here = append(here, input)

			continue
		}

		files[path.Clean(file)] = body
	}

	// A file read before a later one sent its input home is in that copy already.
	maps.DeleteFunc(files, func(file string, _ []byte) bool { return slices.Contains(here, topInput(file)) })

	return here, files
}

// heldBeside is where the files read from a holder are kept for the step in spaceDir: beside it and laid out like it, never in it, where the venue would take a directory holding one file for the input its worker mounts.
func heldBeside(spaceDir string) string { return spaceDir + ".held" }

// readFrom is the root a reader here opens rel under: the files read from a holder when rel is one of them, else the step's own directory.
func readFrom(spaceDir, rel string) string {
	held := heldBeside(spaceDir)
	_, err := os.Lstat(filepath.Join(held, rel))
	if err == nil {
		return held
	}

	return spaceDir
}

// writeHeldFiles lays each file read from a holder out under dir as the step's directory would have it.
func writeHeldFiles(dir string, files map[string][]byte) error {
	for file, body := range files {
		dst := filepath.Join(dir, filepath.FromSlash(file))

		err := os.MkdirAll(filepath.Dir(dst), 0o750)
		if err == nil {
			err = os.WriteFile(dst, body, 0o600)
		}

		if err != nil {
			return fmt.Errorf("placing %s, read from its worker: %w", file, err)
		}
	}

	return nil
}

// topInput is the first element of rel, the step directory entry it lies under, or "" for a path naming no entry.
func topInput(rel string) string {
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return ""
	}

	first, _, _ := strings.Cut(clean, "/")

	return first
}

// attachAgentCaches puts the step's caches: in its directory, unless the step is placed or has an image: its worker (the implicit local: one for an untagged image) holds them, and one attached here would be packed into the tree sent over. resolveTags stamped the effective placement onto step.Tags at load.
func attachAgentCaches(ctx context.Context, bw workspace.BuildWorkspace, step config.Step, image, dir string, caches map[string]string, ttls map[string]time.Duration) func() {
	if len(step.Tags) > 0 || image != "" {
		return func() {}
	}

	return bw.AttachCaches(ctx, dir, caches, ttls)
}

// applyQuestionBudget binds max_questions: to the ask_user grant, if the step
// has one.
//
// It rides the max_calls: machinery rather than adding a counter of its own,
// which is what makes the (N+1)th ask come back as ordinary tool-result data
// naming the exhausted budget — never an aborted attempt — with no new
// enforcement code. The dial keeps its own name because what is being spent is
// a person's attention rather than a tool call, and 0 means no cap, per the
// convention every other dial follows.
func applyQuestionBudget(tools agentTools, ri config.ResolvedInvocation) {
	if ri.MaxQuestions <= 0 {
		return
	}

	if _, granted := tools.registry[config.AskUserBuiltinName]; !granted {
		return
	}

	tools.maxCalls[config.AskUserBuiltinName] = ri.MaxQuestions
}

// invocationLLM builds the client an invocation talks to, or nil for a CLI
// source: the subprocess talks to the model itself, and everything a step
// assembled reaches it through the bridge instead of through a request (see
// cli.go).
func invocationLLM(ri config.ResolvedInvocation, apiKey string) model.LLM {
	if ri.CLI != "" {
		return nil
	}

	return llmclient.New(ri, apiKey)
}

// resolveWithFailover resolves a step's agent twice over: as CONFIGURED, which
// is what the step hashes against, and as it will actually RUN, which is the
// same thing unless preflight failed the primary model over to a fallback.
//
// Keeping them apart is what lets an outage change where requests go without
// invalidating a single cache entry — which source served a run is
// availability, not content. Everything but the source is identical between
// the two: an outage changes where requests go, never what the agent is.
//
// fallbackIndex is effective's position in agent.Fallback, or -1 when
// effective is still the primary — runPreparedWithFailover's mid-run cascade
// (failover.go) needs it to know where in the ordered list to continue from,
// rather than re-trying a candidate preflight already proved dead. It comes
// from the selection itself rather than from searching the list for a
// matching source: duplicate sources make that search report the wrong entry
// (see sourceSelection).
//
// agent is the resolved agent definition, returned so the cascade does not
// have to look it up a second time. It is non-nil whenever err is nil: the
// lookup happens before anything that could fail for another reason, so
// there is no partial state where a step has an invocation but no fallback
// list.
func resolveWithFailover(ctx context.Context, cfg *config.Config, step config.Step) (resolvedAgent, error) {
	// Looked up FIRST, and unconditionally: the mid-run cascade needs the
	// fallback list even on a run that starts on the primary, which is the
	// common case.
	//
	// Before the primary, because ResolveAgentInvocation performs this very
	// lookup itself. Doing it afterwards meant a failure here was impossible
	// — the same exact-name scan had just succeeded — so the branch handling
	// it was unreachable, and the `agent == nil` state it seemed to produce
	// was carried through preparedAgentStep and guarded against in three
	// places downstream that could never fire.
	agent, err := cfg.FindAgent(step.Agent)
	if err != nil {
		return resolvedAgent{fallbackIndex: -1}, fmt.Errorf("agent %q: %w", step.Agent, err)
	}

	primary, err := cfg.ResolveAgentInvocation(step)
	if err != nil {
		return resolvedAgent{primary: primary, fallbackIndex: -1}, fmt.Errorf("agent %q: %w", step.Agent, err)
	}

	scope := agentPinScope(cfg, primary.AgentName)

	selection, runOnly := runSelection(ctx, scope)
	if !runOnly {
		var ok bool

		// Judged against the run's start, not the wall clock: every step of one
		// job must see the same source (see WithRunBoundary).
		selection, ok = selectedSourceAt(ctx, scope, runInstant(ctx))
		if !ok {
			return resolvedAgent{ri: primary, primary: primary, agent: agent, fallbackIndex: -1}, nil
		}
	}

	effective, err := primary.WithSource(selection.source, agent)
	if err != nil {
		return resolvedAgent{ri: primary, primary: primary, agent: agent, fallbackIndex: -1}, fmt.Errorf("agent %q: %w", step.Agent, err)
	}

	return resolvedAgent{ri: effective, primary: primary, agent: agent, fallbackIndex: selection.index, runOnly: runOnly}, nil
}

// prepareStepPrompt resolves a run-time message_files: {artifact, path} (see
// resolveDeferredMessages) out of the materialized workspace, when the step
// declares one. Extracted from prepareAgentStep (its branches would
// otherwise push the preparation flow over the complexity budget); behavior
// is unchanged.
func prepareStepPrompt(spaceDir string, step config.Step) (config.Step, error) {
	if len(step.MessageFiles) == 0 {
		return step, nil
	}

	resolved, err := resolveDeferredMessages(spaceDir, step)
	if err != nil {
		return config.Step{}, err
	}

	step.Messages = resolved
	step.MessageFiles = nil

	return step, nil
}

// resolveDeferredMessages reads step's run-time message_files: {artifact, path}
// (see config.FileRef.Deferred) out of the step's own materialized working
// directory. Unlike a load-time include (resolved once, at LoadConfig, before
// merkle.PlanChains ever runs), this file lives inside an artifact a get step
// fetched, which does not exist until the step's own build workspace has
// materialized it — spaceDir is that build's step space root, where a
// declared input "repo" lands at spaceDir/repo (see workspace.StepSpace),
// independent of step.Dir (the agent's working directory, which may be a
// subdirectory of an input).
//
// The artifact's contents are untrusted — a fetched repo is whatever a PR
// author put there — so the path is confined and symlink-checked by
// tree.ResolvePath, the same guard read_file/list_dir use against a
// model-supplied path.
func resolveDeferredMessages(spaceDir string, step config.Step) ([]string, error) {
	messages := make([]string, 0, len(step.MessageFiles))

	for _, ref := range step.MessageFiles {
		rel := filepath.Join(ref.Artifact, ref.Path)

		resolved, err := tree.ResolvePath(readFrom(spaceDir, rel), rel)
		if err != nil {
			return nil, fmt.Errorf("agent %q: message_files {artifact: %q, path: %q}: %w",
				step.Agent, ref.Artifact, ref.Path, err)
		}

		data, err := os.ReadFile(resolved) //nolint:gosec // resolved and confined by tree.ResolvePath against spaceDir, the step's own materialized working directory
		if err != nil {
			return nil, fmt.Errorf("agent %q: message_files {artifact: %q, path: %q}: %w",
				step.Agent, ref.Artifact, ref.Path, err)
		}

		if strings.TrimSpace(string(data)) == "" {
			return nil, fmt.Errorf("agent %q: message_files {artifact: %q, path: %q} is empty",
				step.Agent, ref.Artifact, ref.Path)
		}

		messages = append(messages, string(data))
	}

	return messages, nil
}

// newToolOutputSpillDir creates a fresh subdirectory of dir — the step's
// working directory — that a run_shell/custom tool's oversized output can be
// spilled to for this one step (see toolEnv.spillDir), removed by
// preparedAgentStep.close when the step ends.
//
// It must live inside dir, rather than a top-level os.MkdirTemp: read_file
// and list_dir are confined to dir (tree.ResolvePath), so a spill directory
// outside it would be reachable only via run_shell (the one tool with no
// path confinement of its own) — defeating the point of spilling large
// output to a file the model can then read back in slices.
//
// Creation failure degrades to "" rather than failing the step — spilling is
// a usability improvement over the shell layer's older truncate-and-drop
// behavior, not something a step should abort over (e.g. a read-only
// workspace would otherwise turn an unrelated pipeline failure into an agent
// step failure).
func newToolOutputSpillDir(ctx context.Context, dir, stepLabel string) string {
	spillDir := filepath.Join(dir, tree.SpillDirName)

	// Through the workspace, not by path: a link planted at the name, by a fetched repo or an earlier step, is adopted only if it stays inside.
	root, err := os.OpenRoot(dir)
	if err == nil {
		err = root.MkdirAll(tree.SpillDirName, 0o750)
		_ = root.Close()
	}

	if err != nil {
		slog.WarnContext(ctx, "agent.spill_dir", "agent", stepLabel, "error", err)

		return ""
	}

	return spillDir
}

// prepareStepTree is openTree and the context blocks in one, for the fix path, which has no cache lookup to get in front of: a repair agent only runs because a task just failed, so there is no reuse for an early probe to waste.
//
// The context blocks are read from THIS machine either way: context_paths: is operator-authored configuration resolved at preparation time, against the tree the workspace has just materialized and before any of it has been sent anywhere.
func prepareStepTree(ctx context.Context, runner shell.Runner, ri config.ResolvedInvocation, dir string, decls *genai.Tool, lost *tree.Lost) (tree.Tree, string, []contextBlock, error) {
	files, modelDir, err := tree.ForStep(ctx, runner, ri.Image, dir, ri.ToolSpecs, lost)
	if err != nil {
		return nil, "", nil, fmt.Errorf("%w", err)
	}

	blocks, err := prepareContextBlocks(ctx, "", dir, ri, decls)
	if err != nil {
		return nil, "", nil, err
	}

	return files, modelDir, blocks, nil
}

// prepareContextBlocks loads context_paths files and validates that read_file
// is declared when context paths are present. Extracted from prepareAgentStep
// to keep its cyclomatic complexity under the linter budget.
func prepareContextBlocks(ctx context.Context, held, dir string, ri config.ResolvedInvocation, decls *genai.Tool) ([]contextBlock, error) {
	blocks, err := loadContextBlocksPreferring(ctx, held, dir, ri.ContextPaths, ri.MaxContextBytes, sightFor(ri))
	if err != nil {
		return nil, err
	}

	if len(blocks) > 0 && !hasReadFileDecl(decls) {
		return nil, errors.New("context_paths requires read_file in the tool grant")
	}

	return blocks, nil
}

// hasReadFileDecl reports whether decls declares the read_file tool.
func hasReadFileDecl(decls *genai.Tool) bool {
	for _, decl := range decls.FunctionDeclarations {
		if decl.Name == config.ReadFileBuiltinName {
			return true
		}
	}

	return false
}
