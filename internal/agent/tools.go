package agent

// A step's tool set: turning its tools: grant into the declarations the model
// sees and the registry the conversation executes against.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/agent/tree"

	"google.golang.org/genai"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/template"
)

// toolEnv is the execution environment tool impls run against: the step's
// working directory on this machine (where a container's outputs come home),
// the runner shell-backed
// tools execute commands through, and spillDir — a per-step temp directory
// (created and cleaned up by prepareAgentStep/RunFix) that run_shell/custom
// tool output too large to return inline is streamed to instead of being
// dropped. A zero-value spillDir (test toolEnvs, MCP/read_file/subagent
// tools, which don't use it) falls back to the shell layer's older
// truncate-and-drop behavior — see shellToolResult.
type toolEnv struct {
	dir      string
	runner   shell.Runner
	spillDir string
	// spillShown is the name the model is given for spillDir when its tools run in a container: a path under the container's working directory, since the real one names this machine (steps#247). Empty when the two are the same place.
	spillShown string
	// lost records the first "the container could not be reached" a tool hit, so the loop can end the attempt rather than let the model keep calling into a machine that is gone.
	lost *tree.Lost
	// tree is where the file tools read and write. Nil means this process's own filesystem, which is every agent with no image:; a containerized one carries a tree reaching into its container, so its file tools and its run_shell are on one copy of the step directory instead of two.
	tree tree.Tree
	// ask is what the ask_user builtin needs from the run rather than from
	// its grant — where to record a question and who is asking. Zero for
	// every caller with no run to record against, which that tool reports as
	// data rather than pretending to park (see askEnv).
	ask askEnv
	// memory is the step's memory: scope, for remember and forget. Zero for
	// every conversation that is not a step declaring memory:.
	memory memoryEnv
	// transcript is the enclosing conversation's recorder, set by
	// runAgentConversation. It rides in the env because the env is what
	// already reaches every toolImpl — the sub-agent tool uses it to nest the
	// child conversation's transcript into the parent's. Nil outside a
	// conversation; the recorder's methods are nil-safe.
	transcript *transcriptRecorder
	// usage is the enclosing conversation's accumulator, set alongside
	// transcript and riding here for the same reason. The sub-agent tool
	// reads it to size the child's allowance out of what the parent has left,
	// and to charge the child's spend back against it. Nil outside a
	// conversation, which leaves a child on its own declared budget.
	usage *stepUsage
	// trajectory reports the tool calls the conversation has recorded so
	// far, set by whichever loop owns the record — runAgentConversation for
	// a hosted step, the bridge for a CLI child. Nil outside a conversation.
	// The verdict tool reads it to judge a nudge-enabled tool_calls:
	// contract before it accepts a decision.
	trajectory func() []recordedToolCall
	// script is how run_js calls the step's other tools, set by whichever loop owns the budgets and the record (see scriptTools). Zero outside a conversation.
	script scriptTools
	// turnCall is which of the model's calls in the running turn this env was handed to, so run_js can file what its script calls directly behind itself (see scriptTools). Zero outside the hosted turn loop.
	turnCall int
	// sight is whether read_file may answer with an image, decided by the
	// source the conversation talks to (see sightFor). The zero value — every
	// env a test builds by hand — describes an image instead.
	sight imageSight
}

// files is the tree the file tools work against, defaulting to this process's own filesystem so a zero-value env — every unit test that builds one by hand — behaves as it always did.
func (env toolEnv) files() tree.Tree {
	if env.tree == nil {
		return tree.Host{Dir: env.dir}
	}

	return env.tree
}

// readsSpill reports whether rel names something in the step's spill directory, which is the ONE path a containerized agent still reads from this machine.
//
// An oversized run_shell output is captured HERE even when the command ran elsewhere (shell.Capture stays on the orchestrator by design), written to a file under spillDir, and the model is handed a path to read back that hostSpill maps to it. The file is the orchestrator's own record of the conversation and was never part of the step's tree, so it exists on this machine and nowhere else — a read routed into the container would correctly find nothing.
//
// Deliberately the only exception, and deliberately read-only: write_file, edit_file, search_files and list_dir all stay in the container even for a path under spillDir, because anything the model can WRITE has to be somewhere run_shell can see it.
func (env toolEnv) readsSpill(rel string) bool {
	if env.spillDir == "" || !filepath.IsAbs(rel) {
		return false
	}

	spill := filepath.Clean(env.spillDir)
	clean := filepath.Clean(rel)

	return clean == spill || strings.HasPrefix(clean, spill+string(filepath.Separator))
}

// shownSpill is the name a model whose working directory is modelDir is given for the spill directory under hostDir, or "" when it works in hostDir itself.
func shownSpill(hostDir, modelDir string) string {
	if modelDir == "" || modelDir == hostDir {
		return ""
	}

	return path.Join(modelDir, tree.SpillDirName)
}

// showSpill rewrites this machine's spill path to the name the model knows it by, in anything about to be said to the model.
func (env toolEnv) showSpill(text string) string {
	if env.spillShown == "" || env.spillDir == "" {
		return text
	}

	return strings.ReplaceAll(text, filepath.Clean(env.spillDir), env.spillShown)
}

// hostSpill is the reverse, for a path the model hands back: one under the shown name, absolute or relative to the working directory it was told, becomes the file on this machine, and anything else is returned as given.
func (env toolEnv) hostSpill(rel string) string {
	if env.spillShown == "" || env.spillDir == "" {
		return rel
	}

	clean := path.Clean(rel)
	if !path.IsAbs(clean) {
		clean = path.Join(path.Dir(env.spillShown), clean)
	}

	if clean != env.spillShown && !strings.HasPrefix(clean, env.spillShown+"/") {
		return rel
	}

	return filepath.Join(env.spillDir, filepath.FromSlash(strings.TrimPrefix(clean, env.spillShown)))
}

// readTree is the tree a read_file call should use: the container's, except for the spill directory above.
func (env toolEnv) readTree(rel string) tree.Tree {
	if env.readsSpill(rel) {
		return tree.Host{Dir: env.dir}
	}

	return env.files()
}

// shown is response as the model is told it: this machine's spill directory under the name the model knows it by.
func (env toolEnv) shown(response map[string]any) map[string]any {
	if env.spillShown == "" {
		return response
	}

	shown, _ := scrubValues(response, env.showSpill).(map[string]any)

	return shown
}

// calls is the recorded trajectory so far, or nothing outside a conversation.
func (env toolEnv) calls() []recordedToolCall {
	if env.trajectory == nil {
		return nil
	}

	return env.trajectory()
}

// toolImpl executes one resolved tool against env, given the model's args.
// It returns the map sent back as the FunctionResponse — never a Go error;
// every failure (including a required: true tool's) is reported to the
// model as data ({"error": ...} or a nonzero "exit_code") so it can react on
// its next turn instead of the whole attempt being aborted and restarted.
// See runAgentConversation for how required: true is actually enforced —
// by tracking success and, if the model tries to stop early, forcing
// another call via forceRequiredTool — rather than by a tool ever failing
// the step directly.
type toolImpl func(ctx context.Context, args map[string]any, env toolEnv) map[string]any

// agentTools is everything a step's grant produced: the declarations sent to
// the model, the registry used to execute the calls it makes, the subset of
// names marked required: true, and any per-tool max_calls: budgets.
type agentTools struct {
	decls    *genai.Tool
	registry map[string]toolImpl
	// required names the tools a step must actually have called. A required
	// tool's failure does NOT abort the attempt — it comes back as ordinary
	// data, same as any other tool — but nothing otherwise stops the model
	// from finishing without ever having called it and still reporting
	// success. runAgentConversation forces an unsatisfied one via the next
	// turn's tool_choice (see forceRequiredTool) whenever the model tries to
	// stop early, and fails the step only if it still never succeeds by
	// max_turns.
	required map[string]bool
	// maxCalls holds each budgeted tool's max_calls: ceiling. A tool absent
	// from the map is unlimited. Enforced by the conversation loop's
	// per-attempt counter, before a call reaches its toolImpl.
	maxCalls map[string]int
	// readOnly names the tools whose consecutive calls in one turn may run concurrently.
	readOnly map[string]bool
}

// resolvedSpec is what one tools: entry produced. A spec yields several
// declarations only in the bare-MCP case (every tool the server offers); every
// other kind yields exactly one.
type resolvedSpec struct {
	decls  []*genai.FunctionDeclaration
	impls  map[string]toolImpl
	closer io.Closer
	// readOnly carries builtinTool.readOnly for the one declaration; add records it.
	readOnly bool
}

// buildAgentTools turns a step's resolved tools: list into the declarations
// sent to the model, the name -> toolImpl execution registry, and the
// connections (currently: MCP servers, one per granted server) that must be
// closed once the step ends. An empty specs enables the read-only default set
// (config.DefaultAgentToolSpecs).
//
// A duplicate tool name (built-in vs custom vs sub-agent vs MCP) is an error,
// so the model never sees an ambiguous function set — and, since resolving a
// later spec might still fail after an earlier MCP spec already opened a
// connection, every closer collected so far is closed before returning any
// error, so a failed step preparation never leaks a connection.
//
// image is the step's resolved image (empty for host execution), used only to
// adjust run_shell's description. cfg is needed to resolve any sub-agent or
// MCP tools; it may be nil only where the caller guarantees neither is
// present (e.g. RunFix, since a fix agent's grant may not include sub-agents
// — validateFixAgentSubAgents — though it may include MCP tools, so cfg must
// be non-nil whenever an MCP grant is possible).
func buildAgentTools(ctx context.Context, cfg *config.Config, specs []config.ToolSpec, image string) (agentTools, []io.Closer, error) {
	return buildToolSet(ctx, cfg, specs, image, hooksOf(ctx, cfg))
}

// buildToolSet is buildAgentTools with the hooks that wrap each call named, which an export's own calls go without: no step runs them.
func buildToolSet(ctx context.Context, cfg *config.Config, specs []config.ToolSpec, image string, hooks hookSet) (agentTools, []io.Closer, error) {
	if len(specs) == 0 {
		specs = config.DefaultAgentToolSpecs()
	}

	builtins := builtinAgentTools(image)

	tools := agentTools{
		registry: make(map[string]toolImpl, len(specs)),
		required: requiredToolNames(specs),
		maxCalls: maxCallsByName(specs),
		readOnly: map[string]bool{},
	}

	decls := make([]*genai.FunctionDeclaration, 0, len(specs))

	var closers []io.Closer

	for _, spec := range specs {
		resolved, err := resolveToolSpec(ctx, cfg, spec, builtins)
		if err == nil {
			// The closer is collected BEFORE anything else can fail. A
			// resolve that succeeded may already hold a live MCP connection
			// (or, for a sub-agent, its child's), and a later failure that
			// returned without collecting it would leak exactly what the
			// closeAll below exists to prevent.
			if resolved.closer != nil {
				closers = append(closers, resolved.closer)
			}

			err = resolved.bound(spec)
		}

		// Wrapped innermost first: timeout, then the hooks and the rules, then params — the outermost, so a rule or a hook reads an argument as the tool will receive it, defaults filled and limits already held.
		if err == nil {
			var judges []io.Closer

			judges, err = guarded(ctx, cfg, &resolved, spec, hooks)
			closers = append(closers, judges...)
		}

		if err == nil {
			err = resolved.limited(spec)
		}

		if err == nil {
			err = tools.add(resolved, &decls)
		}

		if err != nil {
			closeAll(closers)

			return agentTools{}, nil, err
		}
	}

	describeScriptTools(decls, tools.registry, specs)

	tools.decls = &genai.Tool{FunctionDeclarations: decls}

	return tools, closers, nil
}

// guarded wraps every impl in its hooks, then its rules. Either may run a command or a judge agent, which is no longer a read.
func guarded(ctx context.Context, cfg *config.Config, r *resolvedSpec, spec config.ToolSpec, hooks hookSet) ([]io.Closer, error) {
	if r.hooked(hooks, spec) || len(spec.Rules) > 0 {
		r.readOnly = false
	}

	return r.ruled(ctx, cfg, spec)
}

// requiredToolNames is the set of tool names in specs marked required: true.
func requiredToolNames(specs []config.ToolSpec) map[string]bool {
	required := make(map[string]bool, len(specs))

	for _, spec := range specs {
		if spec.Required {
			required[config.ToolSpecName(spec)] = true
		}
	}

	return required
}

// maxCallsByName is each spec's max_calls: budget, keyed by tool name. A tool
// absent from the result is unlimited.
func maxCallsByName(specs []config.ToolSpec) map[string]int {
	budgets := make(map[string]int, len(specs))

	for _, spec := range specs {
		if spec.MaxCalls > 0 {
			budgets[config.ToolSpecName(spec)] = spec.MaxCalls
		}
	}

	return budgets
}

// add registers one spec's declarations, rejecting a name already taken.
func (t agentTools) add(resolved resolvedSpec, decls *[]*genai.FunctionDeclaration) error {
	for _, decl := range resolved.decls {
		if _, exists := t.registry[decl.Name]; exists {
			return fmt.Errorf("duplicate tool name %q", decl.Name)
		}

		*decls = append(*decls, decl)
		t.registry[decl.Name] = resolved.impls[decl.Name]
		t.readOnly[decl.Name] = resolved.readOnly
	}

	return nil
}

// resolveToolSpec resolves one tools: entry — an MCP grant, a sub-agent, a
// builtin, or a custom shell tool.
func resolveToolSpec(ctx context.Context, cfg *config.Config, spec config.ToolSpec, builtins map[string]builtinTool) (resolvedSpec, error) {
	switch {
	case spec.MCP != "":
		decls, impls, closer, err := buildMCPTools(ctx, cfg, spec)

		return resolvedSpec{decls: decls, impls: impls, closer: closer}, err

	case spec.Agent != "":
		decl, impl, closer, err := buildSubAgentTool(ctx, cfg, spec)
		if err != nil {
			return resolvedSpec{}, err
		}

		return one(decl, impl, closer), nil

	case spec.Builtin != "":
		return resolveBuiltinSpec(ctx, cfg, spec, builtins)

	case spec.Name != "" && spec.Run != "":
		decl, impl := customToolDecl(spec)

		return one(decl, impl, nil), nil

	default:
		return resolvedSpec{}, errors.New("agent tool: custom tool requires both name and run")
	}
}

// resolveBuiltinSpec resolves a builtin grant from the catalogue. Two
// built-ins depend on the grant itself rather than only on the catalogue:
// web_fetch, whose allow: narrows what it may reach and whose declaration
// tells the model so, and ask_user, which is not in the catalogue at all
// because a question needs a responder, a default and a wait resolved before
// there is an impl to register.
func resolveBuiltinSpec(ctx context.Context, cfg *config.Config, spec config.ToolSpec, builtins map[string]builtinTool) (resolvedSpec, error) {
	if spec.Builtin == config.AskUserBuiltinName {
		decl, impl, closer, err := buildAskUserTool(ctx, cfg, spec)
		if err != nil {
			return resolvedSpec{}, err
		}

		return one(decl, impl, closer), nil
	}

	bt, ok := builtins[spec.Builtin]
	if !ok {
		return resolvedSpec{}, fmt.Errorf("unknown builtin tool %q", spec.Builtin)
	}

	if spec.Builtin == config.WebFetchBuiltinName && len(spec.Allow) > 0 {
		decl, impl := webFetchTool(spec.Allow)

		return one(decl, impl, nil), nil
	}

	resolved := one(bt.decl, bt.impl, nil)
	resolved.readOnly = bt.readOnly

	return resolved, nil
}

// one is the single-declaration resolvedSpec every kind but a bare MCP grant
// produces.
func one(decl *genai.FunctionDeclaration, impl toolImpl, closer io.Closer) resolvedSpec {
	return resolvedSpec{
		decls:  []*genai.FunctionDeclaration{decl},
		impls:  map[string]toolImpl{decl.Name: impl},
		closer: closer,
	}
}

// customToolDecl builds a shell-backed tool's declaration from its run:
// template — every {{ .args.NAME }} it references becomes a required string
// parameter, minus the ones spec.Args pins.
func customToolDecl(spec config.ToolSpec) (*genai.FunctionDeclaration, toolImpl) {
	params := config.InferToolParams(spec.Run)
	schemaParams := visibleParams(params, spec.Args)
	properties := make(map[string]*genai.Schema, len(schemaParams))

	for _, p := range schemaParams {
		properties[p] = &genai.Schema{Type: genai.TypeString}
	}

	decl := &genai.FunctionDeclaration{
		Name:        spec.Name,
		Description: spec.Description,
		Parameters:  &genai.Schema{Type: genai.TypeObject, Properties: properties, Required: schemaParams},
	}

	return decl, execCustomTool(spec, params)
}

// bound wraps every impl this spec produced in its timeout:, if it set one.
// It happens here — at build time, on the impl itself — rather than in the
// conversation loop, because the loop is not the only caller: a CLI-backed
// step's bridge (see clibridge.go) hands the child the SAME impls over MCP,
// and a deadline the delegated path silently dropped would be a fence that
// exists only on one of two backends.
func (r resolvedSpec) bound(spec config.ToolSpec) error {
	declared := declaredTimeout(spec)
	if declared == "" {
		return nil
	}

	// ask_user reads the same field and means something else by it: the
	// deadline IS the wait, and what a breach resolves to is that tool's own
	// contract (the declared default:, or an aborted step). It binds the
	// timeout itself at build time, so wrapping it here would run a second,
	// identical deadline whose only effect is to relabel the honest result
	// underneath it as an error.
	if spec.Builtin == config.AskUserBuiltinName {
		return nil
	}

	timeout, err := config.ParseTimeout(declared)
	if err != nil {
		return fmt.Errorf("agent tool %q: %w", config.ToolSpecName(spec), err)
	}

	// Refused rather than treated as "unbounded", matching
	// validateToolTimeoutShape: this path is reachable without LoadConfig
	// (RunFix, tests), and a deadline that silently did not bind is the
	// failure this check exists to prevent.
	if timeout <= 0 {
		return fmt.Errorf("agent tool %q: timeout must be a positive duration (omit it entirely for no per-call deadline)", config.ToolSpecName(spec))
	}

	for name, impl := range r.impls {
		r.impls[name] = withToolTimeout(name, timeout, impl)
	}

	return nil
}

// declaredTimeout is the per-call deadline spec asks for, or "" for none. run_js always has one: a script can spin without calling anything, so no other deadline would ever reach it.
func declaredTimeout(spec config.ToolSpec) string {
	if spec.Timeout == "" && spec.Builtin == config.RunJSBuiltinName {
		return runJSDefaultTimeout
	}

	return spec.Timeout
}

// withToolTimeout bounds one call of impl to d, telling the model why a call
// that ran out of time came back empty-handed — as ordinary tool-result data
// ({"error": ...}), since the tool contract is that no failure aborts an
// attempt.
//
// It EXPLAINS a failure rather than declaring one, which is the whole of why
// writing to the error key is safe here. Two readers act on that key —
// requiredCallSucceeded (a required: tool that failed has not been satisfied
// and will still be forced) and the CLI bridge's IsError — and a result that
// already reads as SUCCESS is left completely alone, so neither verdict is
// ever flipped by this wrapper. That matters most for the impls that take no
// context at all (read_file, list_dir, search_files, write_file, edit_file):
// they run to completion regardless of the deadline, and a write_file that
// wrote the whole file must not be relabeled a failure — nor re-forced, nor
// re-run by a model told its work was cancelled. Killing an impl mid-write
// to make the deadline literal would trade a slow tool for a half-written
// file.
//
// The impl's own diagnostic is kept in the message rather than replaced by
// it: for web_fetch that error names the URL that hung, for a sub-agent the
// child's failure, and a deadline is a less useful thing to know than what
// was being waited on.
//
// The distinction drawn on the way out is between THIS call's deadline and
// the enclosing step's: a parent that is itself done (its own timeout:, or
// SIGINT) is an abort, and dressing it up as the tool's own deadline would
// misreport why the run ended.
func withToolTimeout(name string, d time.Duration, impl toolImpl) toolImpl {
	return func(ctx context.Context, args map[string]any, env toolEnv) map[string]any {
		callCtx, cancel := context.WithTimeout(ctx, d)
		defer cancel()

		response := impl(callCtx, args, env)

		if !errors.Is(callCtx.Err(), context.DeadlineExceeded) || ctx.Err() != nil {
			return response
		}

		if requiredCallSucceeded(response) {
			return response
		}

		if response == nil {
			response = map[string]any{}
		}

		msg := fmt.Sprintf("%s: timed out after %s — its context was cancelled, so anything it returned may be partial", name, d)
		if previous, ok := response[resultErrorKey].(string); ok && previous != "" {
			msg += ": " + previous
		}

		response[resultErrorKey] = msg

		return response
	}
}

// closeAll closes every closer, ignoring individual errors — used only on
// an error path where step preparation is already failing and a close
// failure has nothing useful to add.
func closeAll(closers []io.Closer) {
	for _, c := range closers {
		_ = c.Close()
	}
}

// multiCloser closes every closer it holds, joining any errors — the single
// io.Closer a sub-agent tool returns for its (possibly several, if the
// child itself grants multiple MCP servers) own closers, so the parent's
// closers list stays flat (one entry per top-level spec) regardless of how
// many connections a given spec transitively opened.
type multiCloser []io.Closer

func (m multiCloser) Close() error {
	var errs []error

	for _, c := range m {
		err := c.Close()
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// visibleParams returns params minus any key pinned by spec.Args: a pinned
// key is excluded from the schema shown to the model entirely (not merely
// optional), since the model can neither see nor override it — see
// mergePinnedArgs. Template rendering still needs the full params list
// (passed separately to execCustomTool), since a pinned value is always
// present at execution regardless of what the model supplied.
func visibleParams(params []string, pinned map[string]string) []string {
	if len(pinned) == 0 {
		return params
	}

	visible := make([]string, 0, len(params))

	for _, p := range params {
		if _, isPinned := pinned[p]; !isPinned {
			visible = append(visible, p)
		}
	}

	return visible
}

// execCustomTool renders spec.Run against the model's args (with spec.Args
// pinned values merged over them — see mergePinnedArgs) and shells it out.
// Model-supplied arg values are interpolated into the sh -c string, so a
// custom tool is a capability-curation convenience, not a hard sandbox — the
// same trust boundary as run_shell itself. A run: template should pipe each
// model-supplied value through the shellquote function (see
// internal/template) so shell metacharacters in the value are passed through
// literally rather than interpreted.
//
// A required: true tool is not special-cased here: its nonzero exit is
// reported as ordinary data, so the model can see what went wrong and recover
// on its next turn. A max_calls: budget is enforced one layer up, in the
// conversation loop, before this impl is ever invoked.
func execCustomTool(spec config.ToolSpec, params []string) toolImpl {
	return func(ctx context.Context, args map[string]any, env toolEnv) map[string]any {
		merged := mergePinnedArgs(args, spec.Args)

		missing := missingArgs(merged, params)
		if len(missing) > 0 {
			msg := fmt.Sprintf("%s: missing required argument(s): %s", spec.Name, quoteJoin(missing))

			if expected := visibleParams(params, spec.Args); len(expected) > 0 {
				msg += fmt.Sprintf(" (expected: %s)", quoteJoin(expected))
			}

			return errorResult(msg)
		}

		rendered, err := template.Render(spec.Run, map[string]any{"args": merged})
		if err != nil {
			return errorResult(err.Error())
		}

		return shellToolResult(ctx, rendered, env, outputLimit(spec.MaxOutputBytes))
	}
}

// mergePinnedArgs returns a copy of args with spec's pinned values merged
// OVER any model-supplied value at the same key — pinned always wins, and
// (per visibleParams) the model never even sees a pinned key in its schema,
// so this only ever overrides a value the model couldn't have legitimately
// supplied. A nil/empty pinned map returns args unchanged (no copy). Generic
// over the pinned value so an MCP grant can pin the typed values pinMCPArgs
// converted.
func mergePinnedArgs[V any](args map[string]any, pinned map[string]V) map[string]any {
	if len(pinned) == 0 {
		return args
	}

	merged := make(map[string]any, len(args)+len(pinned))

	for k, v := range args {
		merged[k] = v
	}

	for k, v := range pinned {
		merged[k] = v
	}

	return merged
}

// missingArgs returns the subset of params for which args holds no non-empty
// string value, in params order — so a custom tool reports every missing
// argument in one message instead of the model discovering them one failed
// render at a time.
func missingArgs(args map[string]any, params []string) []string {
	missing := make([]string, 0, len(params))

	for _, p := range params {
		if stringArg(args, p) == "" {
			missing = append(missing, p)
		}
	}

	return missing
}

// quoteJoin renders names as a comma-separated list of quoted names, e.g.
// `"a", "b"`.
func quoteJoin(names []string) string {
	quoted := make([]string, 0, len(names))

	for _, n := range names {
		quoted = append(quoted, fmt.Sprintf("%q", n))
	}

	return strings.Join(quoted, ", ")
}

func executeAgentTool(ctx context.Context, call *genai.FunctionCall, env toolEnv, registry map[string]toolImpl) map[string]any {
	impl, ok := registry[call.Name]
	if !ok {
		return errorResult(fmt.Sprintf("unknown tool %q", call.Name))
	}

	// Nothing is in flight before a call, so a worker that dropped between calls is waited for, briefly, since the model is mid-turn (steps#369).
	return impl(shell.WaitForWorker(ctx, toolCallWorkerWait), call.Args, env)
}

// toolCallWorkerWait bounds a tool call's wait for its worker: long enough for a tunnel to come back, short against a step's whole timeout:.
const toolCallWorkerWait = 2 * time.Minute

// UnquotedToolRefs reports each action in a custom tool's run: that prints a
// .args value without shellquote — the model-authored half of a tool reaching
// sh -c as syntax.
func UnquotedToolRefs(run string) []string {
	return template.UnquotedRefs(run, "args")
}
