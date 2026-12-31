package agent

// A pipeline's MCP export (config.MCPExport) served as an MCP server: the
// same tool implementations an agent step runs, built from the same ToolSpec
// grants, so a pin, a timeout or a replacement description means exactly
// what it means to a model. What is different is who calls: an agent
// somewhere else, with no step and no conversation around the call. So a
// custom command gets what a step would have lent it — a directory, a runner —
// made for that one call and gone after it, and config refuses built-ins,
// which have no workspace to work in.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/template"
)

// ExportHooks are what the server that mounts an export decides about each call.
type ExportHooks struct {
	// Before may refuse a call — a rate limit — and the refusal reaches the caller as the tool's error result.
	Before func(ctx context.Context, tool string) error
	// After is told every call that ran: the tool, the NAMES of the arguments it was sent (never their values, which can hold anything a caller pasted), whether it succeeded, and, when a rule refused it, that rule's name.
	After func(ctx context.Context, tool string, argNames []string, ok bool, rule string)
	// Runner builds an image: call's runner; nil is shell.NewRunner.
	Runner RunnerFactory
}

// ExportServer is one export, built and connected to its upstreams.
type ExportServer struct {
	// Handler serves the MCP streamable HTTP protocol, statelessly: every request is answered from the tools alone.
	Handler http.Handler
	// Tools are the names a caller sees, in the order they are offered.
	Tools []string

	closers   []io.Closer
	closeOnce sync.Once
}

// NewExportServer builds an export's tools under cfg and serves them. ctx bounds the upstream connections, which live until Close.
func NewExportServer(ctx context.Context, cfg *config.Config, export config.MCPExport, hooks ExportHooks) (*ExportServer, error) {
	err := CheckExportedCommands(export)
	if err != nil {
		return nil, fmt.Errorf("export %q: %w", export.Name, err)
	}

	tools, closers, err := buildToolSet(ctx, cfg, withExportRules(export), "", hookSet{})
	if err != nil {
		return nil, fmt.Errorf("export %q: %w", export.Name, err)
	}

	calls := newCallSpace(cfg, export, hooks.Runner)
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: cfg.Name + "/" + export.Name, Version: "v1"}, nil)
	served := &ExportServer{closers: closers}

	for _, decl := range tools.decls.FunctionDeclarations {
		if decl == nil {
			continue
		}

		impl, ok := tools.registry[decl.Name]
		if !ok {
			continue
		}

		server.AddTool(&sdkmcp.Tool{Name: decl.Name, Description: decl.Description, InputSchema: declInputSchema(decl)}, exportHandler(decl.Name, impl, calls, hooks))
		served.Tools = append(served.Tools, decl.Name)
	}

	served.Handler = sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server }, &sdkmcp.StreamableHTTPOptions{Stateless: true})

	return served, nil
}

// Close ends the upstream connections.
func (e *ExportServer) Close() error {
	e.closeOnce.Do(func() { closeAll(e.closers) })

	return nil
}

// withExportRules is the export's tools with the export's own rules ahead of each tool's, so one mechanism holds both and a rule sees the call in the same order wherever it was attached.
func withExportRules(export config.MCPExport) []config.ToolSpec {
	specs := make([]config.ToolSpec, len(export.Tools))

	for i, spec := range export.Tools {
		spec.Rules = append(slices.Clone(export.Rules), spec.Rules...)
		specs[i] = spec
	}

	return specs
}

// CheckExportedCommands refuses an export whose command would put a caller's value into the shell as syntax. The caller is not the pipeline's author, so a value that reaches sh -c bare is a command the caller chose.
func CheckExportedCommands(export config.MCPExport) error {
	for _, spec := range export.Tools {
		if spec.Run == "" {
			continue
		}

		for _, hit := range UnquotedToolRefs(spec.Run) {
			return fmt.Errorf("tool %q: %s prints a caller's value into the shell unquoted; pipe it through shellquote", spec.Name, hit)
		}

		for _, hit := range template.QuotedRefs(spec.Run, "args") {
			return fmt.Errorf("tool %q: %s is not a bare word the shell reads once: it sits inside quotes of its own or a # comment, or the command uses a heredoc, backticks, $'…', eval or sh -c, where shellquote's quoting no longer holds (\"$(id)\" still runs); write it as a bare word and keep those out of the command", spec.Name, hit)
		}
	}

	return nil
}

type callKind int

const (
	// remoteCall needs nothing of this machine: an MCP grant is answered upstream.
	remoteCall callKind = iota
	// commandCall runs a command in a directory of its own, on the host or in the export's container.
	commandCall
	// agentCall is a sub-agent's conversation, which works in a directory of its own and builds its own runner.
	agentCall
)

func callKinds(specs []config.ToolSpec) map[string]callKind {
	kinds := make(map[string]callKind, len(specs))

	for _, spec := range specs {
		switch {
		case spec.Agent != "":
			kinds[spec.Agent] = agentCall
		case spec.MCP == "" && spec.Run != "":
			kinds[spec.Name] = commandCall
		}
	}

	return kinds
}

func callEnv(specs []config.ToolSpec) map[string][]string {
	env := map[string][]string{}

	for _, spec := range specs {
		if len(spec.Env) > 0 {
			env[spec.Name] = spec.Env
		}
	}

	return env
}

func callOptions(specs []config.ToolSpec) map[string][]string {
	options := map[string][]string{}

	for _, spec := range specs {
		if spec.Run != "" {
			options[spec.Name] = template.OptionArgs(spec.Run, "args")
		}
	}

	return options
}

// refuseOption refuses a caller's value the command would take as an option rather than the operand its author wrote: git log's --output= writes a file wherever the caller likes. shellquote cannot tell the two apart.
func (c callSpace) refuseOption(tool string, args map[string]any) error {
	for _, name := range slices.Sorted(maps.Keys(args)) {
		reached := slices.Contains(c.options[tool], name) || slices.Contains(c.options[tool], "")
		if reached && strings.HasPrefix(fmt.Sprint(args[name]), "-") {
			return fmt.Errorf("%s: %q may not begin with -, which the command would read as an option", tool, name)
		}
	}

	return nil
}

// callSpace makes what one call works in: nothing for an upstream call, a directory removed afterwards for the rest, and for a command or an image: agent the runner that places it. Nothing lives past the call, so two callers never share a file.
type callSpace struct {
	export config.MCPExport
	kinds  map[string]callKind
	// env is each command's env: — what its runner passes through, and what is masked in what it returns.
	env map[string][]string
	// options is each command's args a value beginning with - would reach as one of the command's own options.
	options map[string][]string
	runner  RunnerFactory
	// agents are the exported image: agents' containers: with no parent runner to share, the child would build its own through shell.NewRunner, which refuses a tree (#246).
	agents map[string]shell.RunnerSpec
}

func newCallSpace(cfg *config.Config, export config.MCPExport, runner RunnerFactory) callSpace {
	agents := map[string]shell.RunnerSpec{}

	for _, spec := range export.Tools {
		if spec.Agent == "" {
			continue
		}

		ri, err := cfg.ResolveAgentInvocation(config.Step{Agent: spec.Agent})
		if err == nil && ri.Image != "" {
			agents[spec.Agent] = containerSpec(ri.Image, "", ri.Env, ri.Isolation())
		}
	}

	return callSpace{export: export, kinds: callKinds(export.Tools), env: callEnv(export.Tools), options: callOptions(export.Tools), runner: runner, agents: agents}
}

// secrets are the values of tool's env: as they are now, the ones its result must not carry.
func (c callSpace) secrets(tool string) []string {
	var values []string

	for _, name := range c.env[tool] {
		if value := os.Getenv(name); value != "" {
			values = append(values, value)
		}
	}

	return values
}

func (c callSpace) open(ctx context.Context, tool string) (toolEnv, func(), error) {
	kind := c.kinds[tool]
	if kind == remoteCall {
		return toolEnv{}, func() {}, nil
	}

	dir, err := os.MkdirTemp("", "steps-export-call-")
	if err != nil {
		return toolEnv{}, nil, fmt.Errorf("%s: %w", tool, err)
	}

	remove := func() { _ = os.RemoveAll(dir) }

	spec := containerSpec(c.export.Image, dir, c.env[tool], c.export.Isolation())

	if kind == agentCall {
		agent, ok := c.agents[tool]
		if !ok {
			return toolEnv{dir: dir}, remove, nil
		}

		spec = agent
		spec.Cwd = dir
	}

	runner, err := c.runner.build(ctx, spec)
	if err != nil {
		remove()

		return toolEnv{}, nil, fmt.Errorf("%s: %w", tool, err)
	}

	runner = runner.WithLabel(c.export.Name + "/" + tool)

	return toolEnv{dir: dir, runner: runner}, func() {
		shell.CloseRunner(runner, tool)
		remove()
	}, nil
}

func exportHandler(name string, impl toolImpl, calls callSpace, hooks ExportHooks) sdkmcp.ToolHandler {
	return func(ctx context.Context, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		args := map[string]any{}
		if len(req.Params.Arguments) > 0 {
			err := json.Unmarshal(req.Params.Arguments, &args)
			if err != nil {
				return nil, fmt.Errorf("tool %q: arguments are not a JSON object: %w", name, err)
			}
		}

		if hooks.Before != nil {
			err := hooks.Before(ctx, name)
			if err != nil {
				return exportError(err), nil
			}
		}

		names := slices.Sorted(maps.Keys(args))

		env, done, err := toolEnv{}, func() {}, calls.refuseOption(name, args)
		if err == nil {
			env, done, err = calls.open(ctx, name)
		}

		if err != nil {
			// A call that could not even start is still a call: the caller was told no, and the log and the page should say so.
			if hooks.After != nil {
				hooks.After(ctx, name, names, false, "")
			}

			return exportError(err), nil
		}

		defer done()

		result, _ := maskValues(impl(ctx, args, env), calls.secrets(name)).(map[string]any)
		ok := requiredCallSucceeded(result)

		if hooks.After != nil {
			rule, _ := result[RuleKey].(string)
			hooks.After(ctx, name, names, ok, rule)
		}

		payload, err := json.Marshal(result)
		if err != nil {
			return nil, fmt.Errorf("tool %q: encoding result: %w", name, err)
		}

		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: string(payload)}}, IsError: !ok}, nil
	}
}

// secretMask stands in for an env: value in what a caller receives.
const secretMask = "***"

// maskValues replaces every occurrence of a secret in v's strings, before v is encoded: in the encoded JSON a value holding a quote or a < is escaped, and an exact match there would miss it. Exact text only: a value the command transformed (base64 in a Basic auth header, URL-encoded) passes.
func maskValues(v any, secrets []string) any {
	if len(secrets) == 0 {
		return v
	}

	return scrubValues(v, func(text string) string {
		for _, secret := range secrets {
			text = strings.ReplaceAll(text, secret, secretMask)
		}

		return text
	})
}

// scrubValues applies scrub to every string in v, before v is encoded, for the reason maskValues gives.
func scrubValues(v any, scrub func(string) string) any {
	switch typed := v.(type) {
	case string:
		return scrub(typed)
	case map[string]any:
		masked := make(map[string]any, len(typed))
		for key, value := range typed {
			masked[key] = scrubValues(value, scrub)
		}

		return masked
	case []any:
		masked := make([]any, len(typed))
		for i, value := range typed {
			masked[i] = scrubValues(value, scrub)
		}

		return masked
	default:
		return v
	}
}

func exportError(err error) *sdkmcp.CallToolResult {
	payload, marshalErr := json.Marshal(map[string]string{"error": err.Error()})
	if marshalErr != nil {
		payload = []byte(`{"error":"refused"}`)
	}

	return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: string(payload)}}, IsError: true}
}

// ErrRateLimited is a call past an export's rate:.
var ErrRateLimited = errors.New("rate limit reached for this export; try again shortly")
