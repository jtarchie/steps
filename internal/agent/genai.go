package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/jtarchie/steps/internal/agent/llmclient"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/usage"
)

// cliProviders is gen_ai.provider.name for a CLI source, whose endpoint the CLI picks.
var cliProviders = map[string]string{"claude": "anthropic"} //nolint:gochecknoglobals // static, read-only lookup table

// invocation is one invoke_agent span: a step's agent, a fix agent, or a delegation, emitted by whatever called it.
type invocation struct {
	span    trace.Span
	counts  *llmclient.Invocation
	started time.Time
}

// startInvocation scopes ctx to an agent invocation whose conversation is the run, so every agent a job reaches reads as one timeline.
func startInvocation(ctx context.Context, ri config.ResolvedInvocation) (context.Context, *invocation) {
	counts := &llmclient.Invocation{Agent: ri.AgentName, Conversation: events.RunID(ctx)}

	attrs := append([]attribute.KeyValue{
		attribute.String("gen_ai.operation.name", "invoke_agent"),
		attribute.String("gen_ai.request.model", ri.ModelName),
	}, counts.Attributes()...)

	if ri.Description != "" {
		attrs = append(attrs, attribute.String("gen_ai.agent.description", ri.Description))
	}

	provider := llmclient.ProviderName(ri.BaseURL)
	if ri.CLI != "" {
		provider = cliProviders[ri.CLI]
	}

	if provider != "" {
		attrs = append(attrs, attribute.String("gen_ai.provider.name", provider))
	}

	ctx, span := otel.Tracer(llmclient.TelemetryScope).Start(ctx, "invoke_agent "+ri.AgentName, trace.WithAttributes(attrs...))

	return llmclient.WithInvocation(ctx, counts), &invocation{span: span, counts: counts, started: time.Now()}
}

// end closes the span with the invocation's own spend.
func (i *invocation) end(ctx context.Context, spent usage.Step, err error) {
	i.span.SetAttributes(spendAttributes(spent)...)

	// The GenAI conventions name no cost attribute yet (semantic-conventions-genai#443 proposes gen_ai.usage.cost.*).
	if spent.CostUSD > 0 {
		i.span.SetAttributes(attribute.Float64("steps.usage.cost_usd", spent.CostUSD))
	}

	attrs := []attribute.KeyValue{attribute.String("gen_ai.agent.name", i.counts.Agent)}

	if err != nil {
		i.span.SetStatus(codes.Error, err.Error())
		i.span.SetAttributes(attribute.String("error.type", "_OTHER"))
		attrs = append(attrs, attribute.String("error.type", "_OTHER"))
	}

	meter := otel.Meter(llmclient.TelemetryScope)
	inference, tools := i.counts.Counts()

	duration, merr := meter.Float64Histogram("gen_ai.invoke_agent.duration", metric.WithUnit("s"),
		metric.WithDescription("How long an agent invocation took"),
		metric.WithExplicitBucketBoundaries(0.1, 0.2, 0.4, 0.8, 1.6, 3.2, 6.4, 12.8, 25.6, 51.2, 102.4, 204.8, 409.6))
	if merr == nil {
		duration.Record(ctx, time.Since(i.started).Seconds(), metric.WithAttributes(attrs...))
	}

	recordCalls(ctx, meter, "gen_ai.invoke_agent.inference_calls", "{inference_call}", "Model calls an agent invocation made itself", inference, attrs[:1])
	recordCalls(ctx, meter, "gen_ai.invoke_agent.tool_calls", "{tool_call}", "Tool calls an agent invocation made itself", tools, attrs[:1])

	i.span.End()
}

// spendAttributes is the tokens and answering model an invoke_agent and a CLI's chat span both carry.
func spendAttributes(spent usage.Step) []attribute.KeyValue {
	var attrs []attribute.KeyValue

	if spent.Total > 0 {
		attrs = append(attrs,
			attribute.Int64("gen_ai.usage.input_tokens", int64(spent.Prompt)),
			attribute.Int64("gen_ai.usage.output_tokens", int64(spent.Completion)),
			attribute.Int64("gen_ai.usage.cache_read.input_tokens", int64(spent.Cached-spent.CacheWrite)),
			attribute.Int64("gen_ai.usage.cache_creation.input_tokens", int64(spent.CacheWrite)))
	}

	if model := cmp.Or(spent.ModelServed, spent.CLIModel); model != "" {
		attrs = append(attrs, attribute.String("gen_ai.response.model", model))
	}

	return attrs
}

// startCLIChat opens the one chat span a CLI agent's run gets: its model calls happen inside the CLI, out of sight, and Honeycomb prices only chat spans. The returned context is deliberately dropped so bridged execute_tool spans stay siblings under invoke_agent.
func startCLIChat(ctx context.Context, ri config.ResolvedInvocation) trace.Span {
	attrs := append([]attribute.KeyValue{
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.request.model", ri.ModelName),
	}, llmclient.InvocationFrom(ctx).Attributes()...)

	if provider := cliProviders[ri.CLI]; provider != "" {
		attrs = append(attrs, attribute.String("gen_ai.provider.name", provider))
	}

	_, span := otel.Tracer(llmclient.TelemetryScope).Start(ctx, "chat "+ri.ModelName, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))

	return span
}

func recordCalls(ctx context.Context, meter metric.Meter, name, unit, description string, n int64, attrs []attribute.KeyValue) {
	calls, err := meter.Int64Histogram(name, metric.WithUnit(unit), metric.WithDescription(description),
		metric.WithExplicitBucketBoundaries(1, 2, 4, 8, 16, 32, 64, 128))
	if err == nil {
		calls.Record(ctx, n, metric.WithAttributes(attrs...))
	}
}

// toolSpan is one execute_tool span, for a tool the hosted loop dispatched or a CLI child called across the bridge.
type toolSpan struct {
	span      trace.Span
	name      string
	agent     []attribute.KeyValue
	agentName string
	started   time.Time
	capture   bool
}

func startToolSpan(ctx context.Context, name, id string, args map[string]any) (context.Context, *toolSpan) {
	inv := llmclient.InvocationFrom(ctx)
	inv.CountTool()

	ts := &toolSpan{name: name, agent: inv.Attributes(), started: time.Now(), capture: llmclient.CaptureContent()}
	if inv != nil {
		ts.agentName = inv.Agent
	}

	attrs := append([]attribute.KeyValue{
		attribute.String("gen_ai.operation.name", "execute_tool"),
		attribute.String("gen_ai.tool.name", name),
		attribute.String("gen_ai.tool.type", "function"),
	}, ts.agent...)

	if id != "" {
		attrs = append(attrs, attribute.String("gen_ai.tool.call.id", id))
	}

	if ts.capture {
		attrs = append(attrs, attribute.String("gen_ai.tool.call.arguments", marshalSpanContent(args)))
	}

	if command, ok := args["command"].(string); ok && name == "run_shell" {
		if program := shellProgram(command); program != "" {
			attrs = append(attrs, attribute.String("process.executable.name", program))
		}
	}

	ctx, ts.span = otel.Tracer(llmclient.TelemetryScope).Start(ctx, "execute_tool "+name, trace.WithAttributes(attrs...))

	return ctx, ts
}

// end marks a tool that answered {"error": ...} as failed — the tool contract's only failure — and leaves the invoke_agent above it alone, since a model that reads the error and recovers has not failed.
func (ts *toolSpan) end(ctx context.Context, response map[string]any) {
	attrs := []attribute.KeyValue{attribute.String("gen_ai.tool.name", ts.name)}
	if ts.agentName != "" {
		attrs = append(attrs, attribute.String("gen_ai.agent.name", ts.agentName))
	}

	if failure, ok := response[resultErrorKey]; ok && failure != nil {
		ts.span.SetStatus(codes.Error, fmt.Sprint(failure))
		ts.span.SetAttributes(attribute.String("error.type", "_OTHER"))
		attrs = append(attrs, attribute.String("error.type", "_OTHER"))
	} else if ts.capture {
		ts.span.SetAttributes(attribute.String("gen_ai.tool.call.result", marshalSpanContent(response)))
	}

	duration, err := otel.Meter(llmclient.TelemetryScope).Float64Histogram("gen_ai.execute_tool.duration", metric.WithUnit("s"),
		metric.WithDescription("How long a tool call took"),
		metric.WithExplicitBucketBoundaries(0.01, 0.02, 0.04, 0.08, 0.16, 0.32, 0.64, 1.28, 2.56, 5.12, 10.24, 20.48, 40.96, 81.92))
	if err == nil {
		duration.Record(ctx, time.Since(ts.started).Seconds(), metric.WithAttributes(attrs...))
	}

	ts.span.End()
}

func marshalSpanContent(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}

	return string(raw)
}

// maxCdSkips bounds how many leading `cd <dir> &&` hops shellProgram reads past: it runs inline as every tool span starts, so a command of thousands of chained cds must not cost a pass each. Past the cap the command reads `cd`, which is still true and still safe.
const maxCdSkips = 8

// shellProgram is the first program a shell command runs, past leading VAR=value assignments and an env prefix, as a basename: the one piece of a command that is low-cardinality and carries no secret. A leading `cd <dir>` followed by `&&`, `;` or a newline is read past (up to maxCdSkips of them), so `cd sub && make` reads make; its directory is never the answer, and a cd followed by anything else reads cd. It answers "" for anything it cannot read with certainty (an expansion, an env flag taking an argument, an unclosed quote) rather than risk exporting part of a value.
func shellProgram(command string) string {
	rest := strings.TrimLeft(command, " \t\n({!")
	afterEnv := false
	skips := 0

	for {
		word, next, ok := shellWord(rest)
		if !ok || word == "" {
			return ""
		}

		rest = next

		prefix, unreadable := prefixWord(word, afterEnv)
		if unreadable {
			return ""
		}

		if prefix {
			afterEnv = afterEnv || !isAssignment(word)

			continue
		}

		after, outcome := skipCd(word, rest, skips)
		if outcome == cdUnreadable {
			return ""
		}

		if outcome == cdSkipped {
			// A cd with nothing after its separator (`cd sub;`, a trailing newline) ran alone: it reads cd.
			if strings.TrimLeft(after, " \t\r\n") == "" {
				return "cd"
			}

			rest = strings.TrimLeft(after, " \t\n({!")
			afterEnv = false
			skips++

			continue
		}

		program := path.Base(word)
		if !isProgramName(program) {
			return ""
		}

		return program
	}
}

// cdOutcome is what afterCd made of the text after a cd: read past it, keep cd as the program, or give up on the command.
type cdOutcome int

const (
	cdKept cdOutcome = iota
	cdSkipped
	cdUnreadable
)

// skipCd decides whether word, the program shellProgram has reached, is a cd to read past: only a bare cd, and only while fewer than maxCdSkips have been. Every other word is kept.
func skipCd(word, rest string, skips int) (next string, outcome cdOutcome) {
	if word != "cd" || skips >= maxCdSkips {
		return "", cdKept
	}

	return afterCd(rest)
}

// afterCd reads what follows a cd word: at most one directory word, then a separator (&&, ; or a newline) checked on the raw text, so a quoted or escaped '&&' is an argument and never a separator. On cdSkipped, next is the text after the separator. Anything else keeps cd, except an unclosed quote or a `&&&`, which no shell reads, and so make the command unreadable.
func afterCd(rest string) (next string, outcome cdOutcome) {
	if next, outcome := cdSeparator(rest); outcome != cdKept {
		return next, outcome
	}

	word, rest, ok := shellWord(rest)
	if !ok {
		return "", cdUnreadable
	}

	if word == "" {
		return "", cdKept
	}

	return cdSeparator(rest)
}

// cdSeparator says whether raw text, past spaces and tabs, opens with a separator that ends a cd: && but not &&&, ; but not ;; (a case terminator), or a newline.
func cdSeparator(raw string) (next string, outcome cdOutcome) {
	raw = strings.TrimLeft(raw, " \t")

	switch {
	case strings.HasPrefix(raw, "&&&"):
		return "", cdUnreadable
	case strings.HasPrefix(raw, "&&"):
		return raw[2:], cdSkipped
	case strings.HasPrefix(raw, ";;"):
		return "", cdKept
	case strings.HasPrefix(raw, ";"), strings.HasPrefix(raw, "\n"):
		return raw[1:], cdSkipped
	default:
		return "", cdKept
	}
}

// prefixWord says whether word comes before the program (an assignment, env itself, or one of env's argumentless flags), and whether it is an env flag that may take an argument this cannot tell from the program.
func prefixWord(word string, afterEnv bool) (prefix, unreadable bool) {
	switch {
	case isAssignment(word):
		return true, false
	case !afterEnv:
		return path.Base(word) == "env", false
	case word == "-i" || word == "-" || word == "--ignore-environment":
		return true, false
	default:
		return false, strings.HasPrefix(word, "-")
	}
}

// shellWord reads one word off the front of s, unquoting single and double quotes and backslash escapes; a shell operator ends it, so a word that starts with one comes back empty.
func shellWord(s string) (word, rest string, ok bool) {
	s = strings.TrimLeft(s, " \t")

	var out strings.Builder

	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case ' ', '\t', '\n', ';', '&', '|', '(', ')', '<', '>':
			return out.String(), s[i:], true
		case '\'', '"':
			end := strings.IndexByte(s[i+1:], c)
			if end < 0 {
				return "", "", false
			}

			out.WriteString(s[i+1 : i+1+end])
			i += end + 1
		case '\\':
			if i+1 < len(s) {
				i++
				out.WriteByte(s[i])
			}
		default:
			out.WriteByte(c)
		}
	}

	return out.String(), "", true
}

func isAssignment(word string) bool {
	name, _, found := strings.Cut(word, "=")
	if !found || name == "" || (name[0] >= '0' && name[0] <= '9') {
		return false
	}

	return strings.TrimLeft(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

func isProgramName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 64 {
		return false
	}

	return strings.TrimLeft(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._+-") == ""
}
