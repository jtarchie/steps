# Documentation

Read the page for what you're doing. Nothing here needs to be read in order. Writing a pipeline, or handing that to a coding agent: [authoring.md](authoring.md) first. New to steps: the [quick start](../README.md) (install, a task, a `get:`, an agent step), then [resources.md](resources.md), [agents.md](agents.md), and [web.md](web.md) for the daemon and its UI.

**Every YAML example in these docs is a complete pipeline, extracted and executed by the test suite** (`e2e/docs_test.go`), except the `steps web --config` files in [web.md](web.md#configuration-file), which the test suite loads through the daemon's own flag parser instead. An example that needs docker, the network, a CLI, or real credentials says which one; everything else runs exactly as shown, and a doc example that stops working fails the build. Read them via `steps docs` in a terminal, `/docs` in the [web UI](web.md), or the files themselves.

**The `assert:` blocks you see in them are load-bearing, not decoration.** Every executed example verifies its own behavior — which steps ran in what order, what a command printed, what a model decided, what a step wrote — so the examples are regression tests for the features they document, and the claims in the prose beside them are checked rather than asserted by an author. A separate mutation suite proves those assertions can actually fail: it rewrites each one to something the pipeline does not satisfy and requires the build to go red. See [`assert:`](control-flow.md#assert-self-verification--steps-test).

## Writing pipelines

| Page | What it covers | Length |
|---|---|---|
| [authoring.md](authoring.md) | Start here: one pipeline with a get, a task, an agent and `assert:`, the `steps validate`/`steps test` loop and how to read its errors, and which page to read next | short |
| [resources.md](resources.md) | Resources and resource types: the built-ins `git`, `cron`, the GitHub and Slack ones, the `check`/`in`/`out` contract, `version:`, `trigger:` | short |
| [webhooks.md](webhooks.md) | `type: webhook`: deliveries as versions, the provider table, `filter:`/`id:`/`version:`, custom schemes, tunnels, `--deliver` | medium |
| [expr.md](expr.md) | Expression resource types: `expr:`, the batched `http()`, `env()`/`file()`, when to use it instead of shell | medium |
| [control-flow.md](control-flow.md) | `when:` guards, hooks, `to:`/`verdicts:` routing, `do:`/`in_parallel:`/`race:`/`across:`, `assert:`, approvals | long |
| [agents.md](agents.md) | Agent steps: tools, prompts, verdicts, sub-agents, budgets, failover, CLI agents, ensembles | long |
| [attempts-timeout.md](attempts-timeout.md) | `attempts:` and `timeout:`, and how they interact | short |
| [workspace.md](workspace.md) | `inputs:`/`outputs:`, per-step isolation (always on), read-modify-write artifacts, the resource and step caches (`volatile:`), task caches (`caches:`), `--resume` | short |
| [infra.md](infra.md) | Containers (`image:`, `network:`, `user:`, `env:`, limits), remote workers (`tags:`), the artifact store, build metadata, and job scheduling: `trigger:`, `passed:`, `serial:`, `max_in_flight:`, `interruptible:`, the circuit breaker, `run_history:` | long |
| [templating.md](templating.md) | `{{ }}` in resource commands and custom tools, `shellquote`, `((var))`, `load_var:` and `((.:name))` | short |
| [mcp.md](mcp.md) | MCP servers as tool sources and as resource-type backends | medium |
| [complete.md](complete.md) | A full pipeline putting the pieces together | short |
| [fmt.md](fmt.md) | `steps fmt`: the one standard layout for pipeline files, `--check`/`--diff`, and why it can never change what a pipeline does | short |

## Reference

| Page | What it covers |
|---|---|
| [web.md](web.md) | The daemon: `steps pipeline set`, the browser UI, run transcripts, the dependency graph, live runs, triggering, and one state database for every pipeline it holds |
| [observability.md](observability.md) | OpenTelemetry traces and metrics from the `OTEL_*` environment: what turns them on, what is traced, what is measured |
| [secrets.md](secrets.md) | Credentials by reference: `secrets:` maps, `((source:name))`, the daemon's secret sources and lookup paths, and where a value can and cannot go |
| [authentication.md](authentication.md) | Accounts on `steps web` (Basic, local users, GitHub/Google sign-in), roles and a pipeline's `access:`, the exempt routes, and how the CLI carries credentials |
| [agents-internals.md](agents-internals.md) | How agent steps work underneath: transport, tool-call repair, compaction, caching |
| [deployment.md](deployment.md) | Running steps for a team on AWS: one small web machine, a pool of spot workers launched per build, pull requests built and marked on GitHub, where a cold start's time goes, and the arithmetic for the bill |
| [aws-workers.md](aws-workers.md) | Standing up an `aws://` worker by hand with the AWS CLI: IAM, security group, launch template, instance, bucket — and running a pipeline on it |
| [gcp-workers.md](gcp-workers.md) | Standing up a `gcp://` worker by hand with gcloud: the IAP firewall rule, instance template, instance — and running a pipeline on it |
| [do-workers.md](do-workers.md) | A `do://` worker: the droplet defaults, how its host key is trusted, the token and firewall to set up — and running a pipeline on it |
| [fly-workers.md](fly-workers.md) | A `fly://` worker: a Fly Machine running Docker, reached through a tunnel the API token opens, with nothing else to set up — and running a pipeline on it |
| [conformance.md](conformance.md) | Which Concourse behaviors steps matches, which it doesn't, and which are verified |

## Commands

```
steps run <pipeline>        run one job (--resume <id> continues a failed one,
                            --rerun <id> runs it again against its own versions,
                            --replay <id> --from <step> re-runs one step of one)
                            --worker <tag>=<url> places tags: steps on a machine
                            --progress tty|plain|auto draws it live or as lines
                            --config <daemon file> resolves its secret references
steps test <pipeline>       run every job and check assert: directives
steps validate <pipeline>   check the file, and that this machine can run it
                            (--config <daemon file> lists what its fence: warn would)
steps fmt <file|dir|->      rewrite pipelines into the standard layout
                            (--check fails on an unformatted one, --diff shows it)
steps plan <pipeline>       show what a run would execute vs skip
steps validate --live       also probe the models and MCP servers themselves
                            (--job <name> narrows it to one job; --config <daemon file>
                            resolves every secret reference as the daemon would)

steps web                   the daemon: serve the UI, hold the pipelines set
                            into it, poll trigger: true resources, run jobs
steps pipeline set -c f.yml upload a pipeline into a daemon — the only way a
                            served pipeline changes (list|get|pause|unpause|
                            rename|destroy for the rest; --target names one)

steps runs -p <name>        what ran, newest first, each row naming the
                            configuration it executed (steps|queue|cost|where
                            for the other four views; runs steps says why,
                            runs steps <run> what a --resume of it skips)
steps runs                  with no -p: every pipeline in the state file
steps runs follow -p <name> [run]
                            watch a run to its end (live on a terminal;
                            Ctrl-C detaches, never aborts)
steps runs trigger -p <name> <job>
                            queue a run on a daemon (--pin field=value
                            for one version; -w follows the run it
                            queued and exits as it did; runs retry <run> re-queues
                            a past run against the versions it built;
                            runs resume <run> continues a failed one from
                            the step that failed)
steps runs abort -p <name> <run>
                            stop a run on a daemon (--queued <job> drops
                            a queued one instead)
steps jobs -p <name>        list jobs the circuit breaker is holding, and
                            jobs a person paused
                            (steps jobs release <job> -p <name> clears one;
                            steps jobs pause|unpause <job> -p <name> stops
                            and restarts one job on a daemon)
steps resources -p <name>   list a daemon's resources: state, newest version
                            and the image each type runs from
steps resources check <resource> -p <name>
                            ask a daemon to check one resource now, whether
                            or not anything polls it (--from key=value
                            files the versions from an older one on, so
                            a pin can reach them)
steps approvals -p <name>   list approval: steps waiting for a decision
                            (steps approvals approve|reject <id> -p <name>)
steps questions -p <name>   list ask_user questions waiting for an answer
                            (steps questions answer <id> <answer> -p <name>)
steps memory -p <name>      list what agent steps remember, by scope
                            (--scope <s> for its entries; steps memory rm
                            --scope <s> <id>...|--all -p <name> deletes)
steps clear-task-cache <pipeline> -j <job> -s <step>
                            empty a step's caches: here and on its workers
                            (-c <path> for one; --worker as steps run takes it)
steps mcp list|tools|login  inspect or authorize mcp_servers: entries
                            (login <server> -c f.yml authorizes this machine;
                            -p <name> --target <url> authorizes a daemon)
steps docs [page]           read these docs in the terminal
```

The read commands default to a daemon's `.steps/steps.db`. A local `steps run` or `steps test` keeps its state beside the YAML instead, so reaching it takes `--db` — which a parked `approval:` or question prints for you: `steps approvals approve 1 -p pipeline --db .steps/pipeline.yml.db`.

**How a run looks while it runs.** On a terminal, `steps run` and `steps test` draw a live view: a region at the bottom shows each running step with its clock, the last lines it printed and an agent's tool calls, and each step that finishes leaves one line above it in your scrollback. A failed run ends with the failed step's full output under the summary. Anywhere else — a pipe, a file, CI (`CI` set), `TERM=dumb`, or an agent calling `steps` — it prints one plain line per event instead, which `--progress plain` forces and `--progress tty` overrides. Both are drawn from the same events the [web transcript](web.md) is, so the notes a run prints (a worker started, an image pulled, a try: tolerated) are on its run page too. `steps runs follow -p <name> [run]` attaches the same view to a run another process is executing — a daemon's, or a `steps run` in another terminal — by reading what it records: it replays from the start, shows a running step's output as the step records it, and exits as the run did (an errored run reads as failed, since only failed is recorded). Nothing to follow is an error, never an empty success. With no run named it takes the newest run that has *started*: a build still in `steps runs queue` has no run yet, so following right after a trigger can attach to the previous one — name the run once `steps runs` lists it.

Two of these answer most "why is it doing that?" questions: `steps plan` explains what the cache would skip, and `steps runs steps` shows what previous runs actually did.

A third answers "did the pipeline change?" — `steps runs` carries a `CONFIG` column, the hash of the configuration each run was started from. Two runs of one file agree; an edit between them does not, and a run whose rows disagree with the last green one is a run that executed something else. The hash covers everything the configuration is made of: the pipeline file after `((var))` substitution — so one file under two `--vars-file`s is two configurations — and every file it includes, so editing a `run_file:` script is editing the pipeline. A run started by something that loaded no file at all shows `-`.

`steps validate` answers a fourth: *will this run at all?* It checks the file — syntax, references, field placement — and then the things the file depends on that live outside it:

- every model name resolves to a known provider (a typo like `opencoder/` for `opencode/` is a load error, not a failed run)
- every `api_key_env:` the pipeline names is actually set, unless `source.secrets:` holds it ([secrets.md](secrets.md))
- every variable an expr-backed resource the plan uses reads by literal name (`env("LINEAR_API_KEY")`) is actually set: a computed name is a runtime answer and is not checked, and a type's `env:` list alone requires nothing, since it only allows
- every stdio `mcp_servers:` command is actually on `PATH`

It reports all of them at once, because finding them one run at a time is the problem:

```
$ steps validate pipeline.yml
steps: error: pipeline.yml cannot run here:
  agent "coder"  $OPENROUTER_API_KEY is not set (source.api_key_env)
  mcp "gopls"    command "gopls" not found on PATH
```

`steps validate --live` answers the run-time version of the same question: not "is this pipeline runnable" but "is it runnable *right now*". It sends a minimal request to every model the pipeline reaches and starts every MCP server it grants; `--job <name>` narrows that to one job.

**`steps run` does this automatically, before any step executes.** Without it, a plan like `plan -> code -> check -> review -> publish` discovers a dead model half an hour in, with everything before it paid for and thrown away. With it, the run fails in seconds, saying explicitly that nothing ran. It is a run all the same — errored, with no steps, the reason in its head — so under `steps web` the job turns red, the job's `on_error` fires, and Retry on that run builds the versions it was refused with. Those versions count as used, so a daemon does not start the job on them again by itself:

```
$ steps run pipeline.yml --job self-build
steps: error: job "self-build": preflight failed, no steps were run:
  agent "coder": model "deepseek-v4-flash": no response within 30s
    (other models on this endpoint responded — the model itself looks unavailable, not the endpoint or the key)
```

A provider that refuses the probe is quoted, not just its status: OpenRouter answers an exhausted key with a bare `403 Forbidden`, and its body is what says `Key limit exceeded`. Only the probe's refusal is quoted, because only the probe's request is known to hold nothing private (it says `hi`); a step's own refusal keeps to the status.

Tuning, all optional:

```yaml fragment
defaults:
  preflight:
    disabled: false   # true skips it entirely
    timeout: 30s      # per check
    cache: 5m         # a target verified this recently is trusted

agents:
- name: coder
  preflight: false    # opt one agent out — e.g. a local model slow to WAKE
```

The cache is what makes this usable under `steps web`: without it every poll interval would pay for a probe request against every model. `--no-preflight` skips it for one invocation. **What it does not do:** preflight catches "broken before we start", not "breaks halfway through" — failing over mid-run is [`fallback:`](agents.md#failover-fallback)'s territory.

Add `--syntax-only` to `steps validate` to check the file alone — the right flag for a pre-commit hook or a CI lint that should not need the pipeline's production credentials on hand.

Add `--require-image` to make `steps validate` fail when anything in the pipeline would run a command on a host rather than in a container, and name each place: a task without `image:`, an agent without `image:` whose tools reach files or a shell (the default file tools included, and those of any agent it hands work to: a sub-agent, a rule's judge, an `ask_user` responder, an `ensemble:` judge), a resource whose type runs `check`/`in`/`out` on the host (the built-in `git` type does, unless a `resource_types:` entry named `git` gives it an `image:`), a `github-prs` or `github-comments` resource with `checkout: git` and no such image, and an `mcp_servers:` entry with a `command:` and no `image:`. A `sandbox:` fences a host command and it is still reported. What runs inside steps itself, an `expr:`, `cron`, `webhook` or other `github-*` resource, needs no image. `--allow-host=check,deploy` accepts the tasks, agents, resources or MCP servers it names, and refuses a name that matches nothing, so a typo cannot read as an exception granted. It is a flag rather than a pipeline key so the file being checked cannot exempt itself.

## Editor support

[`steps.schema.json`](../steps.schema.json) is a JSON Schema for the pipeline format. Point your editor at it with a modeline on the first line of a pipeline:

```yaml fragment
# yaml-language-server: $schema=./steps.schema.json
```

That gives completion and inline errors while you type. `steps validate` remains the authority — it checks rules a schema can't express, like whether a `to:` target exists in the same segment — but the schema catches misspelled keys at the keystroke rather than the run.

## Re-running one step: `--replay`

An agent step makes its chain unskippable, and unskippable propagates forward — so editing the *last* agent step's prompt re-runs every step before it, at full price, except those the [step cache](workspace.md#step-output-cache-volatile) can answer (a durable `--workspace-root`, declared `outputs:`, and none of the exclusions it lists, such as `verdicts:` or hooks). That is the single most expensive thing about authoring an agent pipeline.

```bash
steps run pipeline.yml --replay r-8f2a1c --from synthesizer
```

That forks the recorded run and executes from `synthesizer` onward. It does **not** consult the merkle cache: state comes from the source run's workspace (the artifacts earlier steps produced are already on disk), its recorded `run_context`, and its step record.

- **It forks, never mutates.** The source run stays exactly as it was, so the thing you are comparing against still exists — two prompt variants become two runs you can read side by side. `steps runs cost` prices both.
- **`--from` names a step**, matched against the *current* plan. The pipeline has almost certainly changed since the source run; that is why you are replaying.
- **A source run that never reached `--from` is refused**, naming the step it never completed, or saying its route went past `--from`.
- **The steps before `--from` are skipped as the source walked them.** Each restored step routes on the outcome it recorded, so a `to:` jump is taken again and a step it jumped past stays unvisited; a loop restores only the passes before `--from` was first reached, so replaying from inside one starts at that step's first pass.
- **`--from` may sit after a `get:`.** A run is one build, so a replay from inside it binds every get to the version the source run was created with, as `--resume` does, never to what the check reports now. A get whose build already completed a step before `--from` keeps the artifact in the forked tree; one directly before `--from` fetches that same version again. A version the resource's history has since pruned refuses the replay, naming it.
- **`--from` is a step of the plan itself.** A step inside an `in_parallel:`, `do:` or `across:` has no position of its own, and naming one is refused, saying which plan step it runs inside.
- **A `load_var:` before `--from` runs again**, as on a resume: its value lives only in the run that captured it. **A step at or after `--from` reading `context: { from: ... }` a step the replay would skip is refused**, naming both: that decision is held only by the run that made it. Replay from the sender instead.
- **It needs the source workspace.** A failed run keeps its tree; a green run's is removed, so replaying one needs it run with `--keep-workspace`. A reaped tree is a clear error, not a silent full re-run.

**When the fix belongs to an earlier step, replay; when it belongs to the step that failed, resume.** `--resume` skips every step the run finished, so an edit to one of those never runs. `--replay <run> --from <earlier step>` runs that step under the edit and everything after it, skips everything before it, and leaves the failed run as it was to compare against.
