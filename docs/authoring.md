# Writing a pipeline: start here

The page to read first when writing a steps pipeline, whether you are a person or a coding agent. It covers the least you need to write one that works, the loop that proves it works, and which page to read next for anything else. `steps docs <page>` prints any page named below, `steps docs` the full index.

## The loop

```bash
steps validate pipeline.yml   # does the file load, and can this machine run it?
steps test pipeline.yml       # run every job and check its assert: blocks
```

Repeat both until both pass. `validate` is fast and costs nothing; `test` runs everything, agent steps included.

**Reading a `validate` error.** A load error says where the problem is, and stops at the first one, so fix it and run again:

```
steps: error: could not load pipeline: could not parse pipeline YAML "pipeline.yml": yaml: construct errors: line 5: field rn not found in type config.Step
steps: error: job "hello" step 0 (task "greet"): input "missing" is not a resource fetched or an output produced earlier in the plan
```

The first is a misspelled key (`rn:` for `run:`). The second is a step reading an artifact nothing before it produced. Once the file loads, `validate` checks the machine and reports every problem at once: an unset `api_key_env:`, an unknown model, an MCP command missing from `PATH`. `steps validate --syntax-only` checks the file alone, without the keys.

**Reading a `test` failure.** Each job prints `PASS <job>` or `FAIL <job>`, and the summary names the assert that failed and the step it failed on:

```
steps: error: test: 1 job(s) failed:
  hello: job "hello": assert.outcome: succeeded, but the plan failed: step 0 (task "greet"): task "greet": task "greet": assert.stdout: output does not contain "bye"
```

Read it from the right: the innermost clause (`assert.stdout`) is the cause, everything before it is where. A test with no `assert:` passes whenever the job does, so it proves little; give every job one.

## One pipeline with every piece

```yaml test=authoring-review
resource_types:
  - name: notes                    # a stand-in; for a repository, type: git is built in
    config:
      check: |
        printf '[{"ref": "v1"}]'
      in: |
        echo 'Widgets load from widgets.json on boot.' > NOTES.txt

resources:
  - name: repo
    type: notes
    source: {}

agents:
  - name: reviewer
    source: {model: openrouter/qwen/qwen3.7-flash, api_key_env: OPENROUTER_API_KEY}
    tools: [read_file, write_file]   # the grant is the boundary: no edit_file, no shell
    system: You review notes. Be terse.

jobs:
  - name: review
    plan:
      - get: repo                  # fetches the newest version into repo/
      - task: count
        inputs: [repo]             # a step sees only the artifacts it names
        outputs: [stats]           # and keeps only the ones it declares
        run: wc -l < repo/NOTES.txt > stats/lines.txt
        assert:
          files: [stats/lines.txt]
      - agent: reviewer
        inputs: [repo, stats]
        outputs: [report]
        verdicts:
          - approve: publish       # the model's choice picks the next step
          - reject: escalate
        messages:
          - Read repo/NOTES.txt and write a one-line summary to report/summary.md.
        assert:
          verdict: approve
          files: [report/summary.md]   # it must have written it, not just said so
      - task: escalate
        run: echo paging a human
      - task: publish
        inputs: [report]
        run: cat report/summary.md
        assert:
          stdout: widgets.json
    assert:
      execution: [repo, count, reviewer, publish]   # escalate did not run
      outcome: succeeded
```

What the pieces do:

- **`get:`** fetches a resource's version into a directory named after it. A resource's type is a `check`/`in`/`out` command set; `git`, `cron`, `webhook` and the GitHub and Slack types are built in, so a real repository is `type: git` with `source: {uri: ..., branch: main}` and no `resource_types:` entry.
- **`task:`** runs `run:` in a shell, on the host or, with `image:`, in a container.
- **`inputs:`/`outputs:`** are the only way data moves between steps. An undeclared directory is invisible to the next step, and an undeclared output is thrown away.
- **`agent:`** is a model with the tools its `agents:` entry grants. `messages:` is the task, `verdicts:` routes the plan on its decision.
- **`assert:`** on a step checks what it printed (`stdout`), its exit `code`, the files it wrote (`files`), and an agent's `verdict` or `tool_calls`. On a job, `execution` lists the steps that must have run, in order, and `outcome` says whether the job should succeed or fail. Use both on every job: `execution` alone clears a failure whose steps ran in the expected order.

Steps are cached by content: a rerun skips a get or task whose version, command and inputs are unchanged. Which agent steps the cache can answer is in [workspace.md](workspace.md#step-output-cache-volatile). `steps plan pipeline.yml` shows what a run would execute and what it would skip.

## Where to read next

| You need | Read |
|---|---|
| Built-in resource types, writing your own, `trigger:`, `version:` | [resources.md](resources.md) |
| An HTTP API as a resource without shell | [expr.md](expr.md) |
| A run started by a webhook | [webhooks.md](webhooks.md) |
| Model providers, tools, sub-agents, budgets, `fix:` | [agents.md](agents.md) |
| `when:`, hooks, `do:`/`in_parallel:`/`across:`, `approval:`, every `assert:` field | [control-flow.md](control-flow.md#assert-self-verification--steps-test) |
| Retries and time limits | [attempts-timeout.md](attempts-timeout.md) |
| Artifacts, the cache, `caches:`, `--resume` | [workspace.md](workspace.md) |
| Containers, remote workers, job scheduling (`passed:`, `serial:`) | [infra.md](infra.md) |
| `((vars))` and `{{ }}` templating | [templating.md](templating.md) |
| Credentials | [secrets.md](secrets.md) |
| MCP servers as tools | [mcp.md](mcp.md) |
| A larger worked pipeline | [complete.md](complete.md) |
| Formatting the file | [fmt.md](fmt.md) |
| Running it on a schedule or a trigger: the daemon | [web.md](web.md) |
