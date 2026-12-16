# Observability

steps exports traces, metrics and logs with [OpenTelemetry](https://opentelemetry.io), configured the standard way: the `OTEL_*` environment variables every collector and hosted backend documents. Nothing in a pipeline file and no flag turns it on, because where telemetry goes is the operator's decision, not the pipeline author's.

It is **off unless the environment names an exporter or an endpoint**, per signal. With neither set, nothing is installed and nothing is dialled.

It exports OTLP over HTTP (`http/protobuf`), which Honeycomb and every OpenTelemetry collector accept:

```sh
# Honeycomb (api.eu1.honeycomb.io for the EU region); traces land in the dataset named by the service, steps
OTEL_EXPORTER_OTLP_ENDPOINT=https://api.honeycomb.io \
OTEL_EXPORTER_OTLP_HEADERS=x-honeycomb-team=<your API key> \
OTEL_EXPORTER_OTLP_METRICS_HEADERS=x-honeycomb-team=<your API key>,x-honeycomb-dataset=steps-metrics \
steps web

# a local collector
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318 steps run pipeline.yml
```

| Variable | Effect |
|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Turns traces, metrics and logs on, exporting OTLP there |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` / `…_METRICS_ENDPOINT` / `…_LOGS_ENDPOINT` | Turns on just that signal |
| `OTEL_EXPORTER_OTLP_HEADERS` / `…_METRICS_HEADERS` | Headers sent with every export, such as Honeycomb's `x-honeycomb-team`; Honeycomb also needs `x-honeycomb-dataset` on metrics |
| `OTEL_TRACES_EXPORTER` / `OTEL_METRICS_EXPORTER` / `OTEL_LOGS_EXPORTER` | `otlp` turns the signal on (to `localhost:4318` with no endpoint); `none` keeps it off whatever else is set; anything else is refused |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf`, the default and the only one; `grpc` is refused rather than silently ignored |
| `OTEL_METRIC_EXPORT_INTERVAL` | Milliseconds between metric exports (default 60000) |
| `OTEL_SDK_DISABLED=true` | Off, whatever else is set |
| `OTEL_SERVICE_NAME` | Overrides the default service name, `steps` |
| `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=true` | Puts prompts, responses and tool arguments and results on agent spans; off by default, see below |
| `OTEL_SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT` | Truncates every span attribute to that many characters, captured content included — which can cut its JSON mid-message |

Everything else the OpenTelemetry SDK reads (headers, sampling, resource attributes, batching) applies as documented there.

A collector that cannot be reached never fails a run. It is logged as a `telemetry.error` warning naming the error, once per signal (`signal=traces`, `signal=metrics` or `signal=logs`, which can point at different collectors). While that signal keeps failing it is not logged again for 10 minutes, and the next warning counts the failures it held back (`suppressed`). A command shorter than that, which is most of them, warns once per signal; `steps web` is told again for as long as the collector stays down. An OpenTelemetry SDK error that is not a failed export is the same warning with `signal=otel`, so it is not mistaken for an unreachable collector.

## What is traced

- **Every run is a trace.** The job is the root span, `RUN <job>`, carrying the pipeline, revision and run id. Each step is a span under the container it ran in — the same tree the [web transcript](web.md) draws, except that the transcript folds a build under the `get` that started it, while the trace hangs the steps after that `get` beside it, with only the get's own hooks under it — named by kind and name (`task test`, `do`, `try notify`). That `get`'s span still ends when its build does. A step's span says how it ended (`cicd.pipeline.task.run.result`: `success`, `failure`, `error`, `cancellation` or `skip`); a failed step's span is marked as an error even when a `try:` tolerated it, and a skipped step's says why (`steps.skip.reason`, such as a cache hit or a false `when:`). A step that ended in an error carries `error.type` (below), and a step placed on a worker names it in `steps.worker`, as `tag (address)` — never the mapping's `?identity=` or `?hostkey=`.
- **Commands continue the trace.** While tracing, every command a step runs — a task's `run:`, a resource's check/get/put, a CLI agent — gets `TRACEPARENT` naming its step's span, locally, in a container and on a worker, so anything in it that speaks OpenTelemetry joins the same trace.
- **Every request `steps web` answers**, named by route, such as `PUT /api/pipelines/:pipeline` — including one the host check or [authentication](authentication.md) refuses.
- **The CLI's requests to a daemon** (`steps pipeline set` and the other verbs). The trace context travels with the request, so a set and the daemon's handling of it are one trace.
- **Agent steps, by the OpenTelemetry [GenAI conventions](https://github.com/open-telemetry/semantic-conventions-genai)**, in the shape Honeycomb's agent timeline reads. Each agent an agent step, a `fix:` or a delegation runs is an `invoke_agent <agent>` span carrying `gen_ai.agent.name`, its description, the requested model, the provider when the endpoint's host is one steps recognizes (`gen_ai.provider.name`; `anthropic` for a `@claude` source) and the tokens it spent; a delegation's span sits under the `execute_tool` call that made it. Each model call under it is a `chat <model>` span with the model the provider said answered (`gen_ai.response.model`), why it stopped (`gen_ai.response.finish_reasons`: `stop`, `tool_call`, `length`, `content_filter`) and the tokens it reported, cached reads included (`gen_ai.usage.cache_read.input_tokens`); each HTTP attempt it made, retries included, is a span under that. Each tool call is an `execute_tool <tool>` span, marked as an error when the tool returned one; the agent above it is not, since a model that reads the error and recovers has not failed. A `run_shell` call's span also names the first program its command runs, as `process.executable.name` (the conventions' attribute for a tool that executes commands): past leading `VAR=value` assignments and an `env` prefix, with its path dropped, so `FOO=1 /usr/bin/git push` reads `git`. A pipeline or a compound command reads as its first program (`cd` for `cd sub && make`), arguments are never recorded, and a command that opens with anything it cannot read for certain, such as `$CMD` or `$(which go)`, carries no name at all. A CLI agent's model calls happen inside the CLI, so its `invoke_agent` carries the tokens the CLI reported, cache reads (`gen_ai.usage.cache_read.input_tokens`) and cache writes (`gen_ai.usage.cache_creation.input_tokens`) apart since they are priced apart, the model id the CLI said answered (`gen_ai.response.model`, where the step asked by alias), and the run's cost in dollars as `steps.usage.cost_usd`, which the GenAI conventions have no name for yet; a tool it calls across the bridge is an `execute_tool` under it. The CLI is handed `TRACEPARENT` but none of the `OTEL_*` settings, so it exports no spans of its own beside these. A preflight probe's `chat` span names the agent it probed, with no `invoke_agent` above it. Every one of these spans carries `gen_ai.agent.name` and `gen_ai.conversation.id`, the run id, so every agent a run reaches reads as one conversation. A remote MCP server's request sits under the tool call that made it.
- **Prompts and responses are not exported unless `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=true`**; `run_shell`'s program name is the one piece of a tool's arguments exported without it. With it, each `chat` span carries what was sent (`gen_ai.input.messages`, `gen_ai.system_instructions`) and what came back (`gen_ai.output.messages`), and each `execute_tool` its arguments and result, as JSON in the conventions' message shape. Nothing redacts them: a secret a tool printed or a prompt quoted is exported as-is, so turn it on only where the backend may hold what the [web transcript](web.md) holds. Drop or truncate it in a collector when it is too much. The flag does not cover a failed span's status message — a tool's error, a provider's rejection — which a failure is unreadable without; drop `status.message` in a collector if those can carry what must not leave.
- **Docker engine calls and GCE calls**, from the clients steps already uses, which trace themselves once a provider is installed. A call a step makes sits under that step's span. A Docker call is named by its route with ids taken out (`POST /containers/{id}/wait`, `GET /images/{name}/json`), so a backend groups every container's calls under one name; the path it actually asked is on the span as `url.full`. Two calls are deliberately not spans: the version ping the client makes ahead of a first call, and the short wait that asks whether a new container died at birth, whose timeout is the healthy answer and would otherwise read as an error on every container. Removing a step's container and volumes happens after the step's own context has ended, and is still traced under the step (or the check) that started them.
- **Every resource check a poll makes is a trace of its own**, `CHECK <resource>`, carrying `steps.resource`, the pipeline it was polled for and, when the resource is placed on a worker, `steps.worker`, with the check's container and engine calls beneath it. A failed check's span is an error carrying the check's message and `error.type`. A check a run makes for itself sits under that run instead. With `steps web` this is one trace per polled resource per `--interval`, which is most of what an idle daemon sends.

`error.type` is one of a few values, so a backend can group by it: `worker_unreachable` (the worker's mapping is sound but it could not be reached: a refused dial, a dropped handshake, a docker daemon that did not answer), `worker_timeout` (the same, out of time — an overloaded machine), `worker_evicted` (the cloud reclaimed the machine under the step), `canceled` (the run or poll was stopped), `timeout` (the step's or check's own time ran out), `exit_nonzero` (the command ran and exited non-zero) and `_OTHER` for anything else, including a worker mapping that is invalid as written.

Log lines written under a traced request carry `trace_id` and `span_id`, so a line can be found from its trace and back.

## What is logged

With logs on, every line steps writes to its terminal is also exported as a log record: the message as the body, its attributes (`pipeline`, `run`, `job`, `step` and the rest) as attributes rather than text, and the trace and span it was written under, so a backend can join a record to its trace. `OTEL_LOGS_EXPORTER=none` keeps logs off while traces and metrics stay on.

Three things hold whatever the settings:

- **A record is what the terminal showed, scrubbed.** A secret the run resolved is redacted before the line is exported, exactly as it is before it is printed.
- **Nothing below `info` is exported**, even at `--log-level debug`. Debug prints rendered commands and their output, which is where a credential in a resource's `source:` ends up; it stays on the terminal that asked for it. A higher `--log-level` raises what is exported with what is shown.
- **The `telemetry.error` warning is never exported**, so a collector that is down is not queued a record about each record it missed.

## What is measured

| Metric | Kind | Attributes | What it answers |
|---|---|---|---|
| `cicd.pipeline.run.duration` | histogram, seconds | `steps.pipeline`, `cicd.pipeline.name` (the job), `cicd.pipeline.result` | How long runs take, and — its count — how many finished, by result |
| `cicd.pipeline.run.active` | up-down counter | `steps.pipeline`, `cicd.pipeline.name` | How many runs are executing now |
| `steps.step.duration` | histogram, seconds | `steps.pipeline`, `steps.step.kind`, `cicd.pipeline.task.run.result`, `steps.skip.reason` on a skip | Which kinds of step are slow, and how often the cache saves work: the share of steps whose result is `skip` with a cache reason |
| `steps.step.active` | up-down counter | `steps.pipeline`, `cicd.pipeline.name`, `cicd.pipeline.task.name` (the step), `steps.step.kind`, `steps.worker` (empty on this machine) | Which steps are running now, and where. A step's span is sent only when it ends, so a step that hangs is visible here and nowhere else until then |
| `steps.check.polls` | counter | `steps.check.new_version` | How many resource checks are made, and how few find anything |
| `steps.check.duration` | histogram, seconds | `steps.pipeline`, `steps.resource.type`, `steps.worker` when placed, `error.type` on failure | How long checks take, failed ones included: a worker slowing down shows here before checks start failing |
| `steps.queue.pending` | gauge | `steps.pipeline` | Builds `steps web` has queued and not yet started |
| `steps.worker.stalled` | gauge | `steps.worker` | 1 while a worker is stalled and sent no work, 0 in service ([infra.md](infra.md#when-a-machine-goes-away-and-what-is-recorded)) |
| `steps.worker.last_contact` | gauge, unix seconds | `steps.worker` | When a worker last answered: a session's handshake, or a ping while it is stalled |
| `gen_ai.client.token.usage` | histogram, tokens | `gen_ai.request.model`, `gen_ai.token.type` (`input`/`output`) | What agents spend, per model; recorded only when the provider reported usage |
| `gen_ai.client.operation.duration` | histogram, seconds | `gen_ai.request.model`, `gen_ai.provider.name`, `error.type` on failure | How long model calls take |
| `gen_ai.invoke_agent.duration` | histogram, seconds | `gen_ai.agent.name`, `error.type` on failure | How long each agent takes, end to end |
| `gen_ai.invoke_agent.inference_calls` / `…tool_calls` | histogram, calls | `gen_ai.agent.name` | How many model and tool calls an agent makes per invocation; a delegation's own calls count against the sub-agent, not its caller |
| `gen_ai.execute_tool.duration` | histogram, seconds | `gen_ai.tool.name`, `gen_ai.agent.name`, `error.type` when the tool answered an error | Which tools are slow, and which fail |

No metric carries a run id, a hash or a resource's name; a trace has them. Only `steps.step.active` carries a step's name, so a name templated per run (an `across:` cell's values) is one series per value. The daemon's HTTP requests and the docker client's calls are measured too, under OpenTelemetry's standard `http.server.*` and `http.client.*` names.

A run's span opens before validation, worker leases, image pulls and preflight, so a run any of them refuses is still a trace — an errored `RUN` span, with whatever the refusal called (a preflight's model probe, an image pull) underneath — and is counted in the run metrics. What a step says while it runs (a retry's `attempt 2/3`, a worker starting, an image being pulled) is an event on its span, always named `steps.note`: the words are in `steps.note.text`, the level in `steps.note.level`, and a fact a resource reported (a `title`, an `author`, a `url`) names itself in `steps.note.fact`. A failed span's status message is cut at about 1KB, since a failed command's error quotes its whole script; the [web transcript](web.md) keeps all of it.

`GET /healthz` answers `ok` to a platform's health check, without credentials, and is not traced.
