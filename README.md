# steps

**Pipelines where an agent is just another step.**

steps runs Concourse-style YAML pipelines — `get`, `task`, `put` — from one Go binary, and adds `agent`: an LLM with tool calls, sub-agents, and MCP servers, sitting in the plan beside everything else. Every step is content-addressed and cached in SQLite, checked by `assert:`, and shown in a run transcript with what it cost.

Status: v0.1.0, the first tagged release. macOS and Linux, amd64 and arm64. The pipeline format may still change between releases. A state database written by v0.1.0 or later is upgraded in place by the next `steps run` or `steps web` (SQLite keeps a backup copy beside the file).

![A run transcript: an across block of six concurrent reviewer agents folded under a rail, each with its timing, hash and system prompt](docs/images/transcript.png)

## Why

- **An agent is a step.** Same `inputs:`/`outputs:` as a task, same cache, same transcript. What it can touch is the tool grant: no `edit_file` means it reviews and cannot change code.
- **A model proposes, a deterministic step disposes.** `verdicts:` route the plan on the model's decision; `assert:` checks it wrote what it claimed; `approval:` parks the run for a person. An agent that reports success while writing nothing is caught by the pipeline, not by you.
- **Every step is cached, replayable, priced.** An unchanged commit re-runs nothing. `steps plan` says what would run before it costs anything. `--replay --from` re-runs one expensive step. The transcript shows spend against its ceiling.

## Install

Homebrew (macOS). The cask lives in this repo's `Casks/`, so the repo is the tap:

```bash
brew tap jtarchie/steps https://github.com/jtarchie/steps
brew trust --cask jtarchie/steps/steps
brew install --cask steps
```

The middle line is for a Homebrew new enough to have `brew trust`: it refuses a cask from a tap it has not been told to trust ("Refusing to load cask ... from untrusted tap"). An older Homebrew has no such command, so leave the line out there.

Release archives: `steps_<version>_<os>_<arch>.tar.gz` for `darwin`/`linux` x `amd64`/`arm64`, plus `checksums.txt`, on the [releases page](https://github.com/jtarchie/steps/releases). The macOS binary is unsigned; the cask strips the quarantine attribute, a hand-extracted one needs `xattr -d com.apple.quarantine steps`.

```bash
curl -fsSL https://github.com/jtarchie/steps/releases/download/v0.1.0/steps_0.1.0_linux_amd64.tar.gz | tar -xz steps
```

From source, Go 1.27+:

```bash
go install github.com/jtarchie/steps@latest   # steps --version prints the module version it installed
```

Runtime needs: `git` for the built-in `git` resource, Docker only for steps that name an `image:`, and an API key (or a local model server) only for `agent` steps. Everything else runs on the host shell.

Or paste this into your coding agent (Claude Code, Codex, Cursor). The docs are inside the binary, so the agent reads the version it installed:

```text
Install steps from https://github.com/jtarchie/steps/releases (one binary; on macOS, `brew tap jtarchie/steps https://github.com/jtarchie/steps` then `brew install --cask steps`).
Run `steps docs authoring` and read it first, then only the other pages it points you to; every YAML example in them is tested.
Write the pipeline I describe next. Run `steps validate` on it, then `steps test`, and fix what they report until both pass.
```

## Sixty seconds

Three files. Each is the previous one plus one idea, and each runs as written.

**1 · A task.**

```yaml
# hello.yml
jobs:
- name: hello
  plan:
  - task: greet
    run: echo "hello from steps"
```

```bash
steps run hello.yml
```

**2 · A resource.** `git` is built in, so there is no `resource_types:` block to write.

```yaml
# build.yml
resources:
- name: repo
  type: git
  source: { uri: https://github.com/jtarchie/steps.git, branch: main }

jobs:
- name: build
  plan:
  - get: repo
  - task: compile
    inputs: [repo]          # a step sees only the artifacts it declares
    run: cd repo && go build ./...
```

Run it twice. The second run fetches nothing and compiles nothing: the commit, the command and the declared inputs hash the same, so every step is replayed from cache.

![Terminal: the first run fetches and compiles; the identical second run prints skip for both steps](docs/images/run-twice.png)

**3 · An agent, gated by things a model cannot talk its way past.**

```yaml
# review.yml
resources:
- name: repo
  type: git
  source: { uri: https://github.com/jtarchie/steps.git, branch: main }

agents:
- name: reviewer
  source: { model: openrouter/qwen/qwen3.7-flash, api_key_env: OPENROUTER_API_KEY }
  system: You review changes. Be terse.
  tools: [read_file, search_files, write_file]   # no edit_file: it reviews, it cannot change code

jobs:
- name: review
  plan:
  - get: repo
  - agent: reviewer
    inputs: [repo]
    outputs: [report]
    messages:
      - Read repo/ and write a one-paragraph risk summary to report/summary.md.
    verdicts:
      - approve: publish            # the decision picks the next step
      - reject: escalate
    assert:
      files: [report/summary.md]    # ...and it must have actually written it
  - task: escalate
    run: echo paging a human
  - task: publish
    inputs: [report]
    run: cat report/summary.md
```

```bash
OPENROUTER_API_KEY=... steps run review.yml
```

Swap the model for yours: any OpenAI-compatible endpoint, a provider prefix (`openai/`, `anthropic/`, `gemini/`, `mistral/`, `deepseek/`, `xai/`, …), a gateway (`vercel/`, `requesty/`, `helicone/`), a local server that needs no key (`lmstudio/your-model`), or a CLI you already have (`"@claude/sonnet"`). `steps validate review.yml` tells you before a run whether the key is set and the model resolves.

## See it run

`steps web` is the daemon: it serves the browser UI, holds the pipelines you upload into it, polls every `trigger: true` resource, and runs what they enqueue.

```bash
steps web                                  # http://127.0.0.1:8088
steps pipeline set -c review.yml           # upload a pipeline into it
```

![The jobs page in graph view: unit and lint feed build, build feeds release, every node green](docs/images/jobs-graph.png)

The run page is the transcript at the top of this file: every step in plan order, blocks folded under a rail, a cached step dimmed and labeled, an agent step expanded into its conversation with every tool call and result, and a spend panel that shows each step's cost against the ceiling it ran under. A run still in flight streams to the page as it happens. See [`docs/web.md`](docs/web.md).

## Real pipelines

| Pipeline | What it does |
|---|---|
| [`examples/pr-review.yml`](examples/pr-review.yml) | Adaptive PR review: a planner decides which review dimensions a change needs, one reviewer per dimension runs concurrently, a falsifier challenges every finding, a gatekeeper decides what blocks, a synthesizer writes the review, and a human approves before it posts. `PR_REPO=owner/name steps run examples/pr-review.yml --job review` |
| [`examples/factory.yml`](examples/factory.yml) | A software factory over one repository: an issue labeled `epic` becomes proposed issues, one a person relabels `self-build` becomes a draft pull request through a planner, an implementer and a reviewer, and a comment starting `/factory` on that pull request becomes a commit on its branch. Merging is the only approval. |
| [`examples/release.yml`](examples/release.yml) | How steps releases itself, and the only thing that does: a new `v*` tag on GitHub → the full validation suite as the gate, beside an agent writing the release notes → goreleaser as a `put` → download the published archive and check it reports the tag. Pushing the tag is the decision; there is no approval step. |
| [`examples/app-audit.yml`](examples/app-audit.yml) | A security audit of a running application: build it from source, boot it in a container with no network, then agents hunt with live probes and source reading, a second agent spot-checks what was called clean, a fresh verifier tries to disprove every claim, and code (not a model) keeps the coverage ledger and decides when the hunt stops. Target and machine come from a vars file: [`examples/app-audit.vars.yml`](examples/app-audit.vars.yml). |

Every YAML example in [`docs/`](docs/README.md) is also a complete pipeline the test suite extracts and executes, so it runs as shown.

## Commands

| Command | What it does |
|---|---|
| `steps run <pipeline>` | Run one job once (`--job` when there is more than one). `--resume <id>` continues a failed run; `--replay <id> --from <step>` re-runs one step of one. |
| `steps validate <pipeline>` | Check the file, and that this machine can run it: model names, `api_key_env:`, MCP binaries. `--live` probes the models too, and with `--config <daemon file>` resolves every secret reference. |
| `steps plan <pipeline>` | Show which steps a run would execute and which are cached. |
| `steps test <pipeline>` | Run every job and check the `assert:` directives. |
| `steps runs -p <name>` | What past runs recorded (`steps`, `queue`, `cost`, `where` for the other views). |
| `steps web` | The daemon: browser UI, trigger polling, the run queue ([docs](docs/web.md)). |
| `steps pipeline set -c <pipeline>` | Upload a pipeline to a daemon — the only way a served pipeline changes (`list`, `get`, `pause`, `unpause`, `rename`, `destroy` for the rest). |
| `steps approvals` / `steps questions` | Answer an `approval:` or an `ask_user` question a run is parked on. |
| `steps mcp list\|tools\|login` | List, inspect, or authorize `mcp_servers:` entries. |
| `steps docs [page]` | Read the docs in the terminal. |

Exit codes: `0` success, `1` a step failed, `2` the pipeline could not be run (config or infrastructure), `130` interrupted.

## Learn more

- [`docs/`](docs/README.md) — the reference, one page per feature. Start with [resources](docs/resources.md), then [control flow](docs/control-flow.md) or [agents](docs/agents.md).
- [`steps.schema.json`](steps.schema.json) — JSON Schema for the pipeline format. Put `# yaml-language-server: $schema=./steps.schema.json` on the first line of a pipeline for completion and inline errors in your editor.
- [`CLAUDE.md`](CLAUDE.md) — architecture, build constraints, and contribution notes for anyone (human or agent) changing this codebase.
- [`GOVERNANCE.md`](GOVERNANCE.md) — who decides: JT Archie is the project's benevolent dictator for life.

## Build from source

```bash
go build -v     # Go 1.27+
task            # the whole validation sequence: fmt, lint, test (-race), build, vuln
```

Tests against real AWS, GCP and DigitalOcean machines are opt-in. [hack/README.md](hack/README.md) has the commands to set up credentials and bring the fixtures up and down.

## License

[PolyForm Noncommercial 1.0.0](LICENSE): free for personal use, noncommercial organizations and open source projects. Companies using steps commercially, including internally, need a commercial license. [COMMERCIAL.md](COMMERCIAL.md) has the details and the open source grant. Everything published before this change, including releases through v0.4.0, stays MIT ([LICENSE-MIT](LICENSE-MIT)). steps is source-available, not OSI open source. Contributions need [CLA.md](CLA.md).
