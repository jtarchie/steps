# Agent Steps

How an `agent` step in a pipeline actually runs, and the features around custom tools: required tools, call budgets/pinned args, sub-agent delegation, and reusable tasks.

## The execution flow

An agent step runs a tool-calling conversation loop:

1. Parse the agent's config: model/endpoint, system prompt, granted tools, `max_turns` (default 30 for a hosted agent and **none at all for a CLI one**, `0` for no cap; a step may override it with its own `max_turns:` so one long-horizon step can buy more turns without every step of the same agent paying for them). Same for `timeout:` and `attempts:`, which an `agents:` entry may also carry — see [attempts-timeout.md](attempts-timeout.md).
2. Build a system message combining the agent's persona with working-directory context (any `context_paths:` files are delivered as synthetic `read_file` tool results — see below), plus a one-line disclosure of the step's resolved wall-clock deadline when one applies — see the timeout note under step 4.
3. Loop, up to `max_turns`:
   - Send the conversation + tool definitions to the model.
   - If the model requests tools, execute them (`read_file`, `list_dir`, `search_files`, `run_shell`, `write_file`, `edit_file`, `web_fetch`, `run_js`, or a custom/sub-agent tool).
   - When one turn carries several calls, a run of consecutive `read_file`/`list_dir`/`search_files` calls (up to four at a time) executes concurrently; any other call waits for everything before it and holds back everything after it. Results go back in the order the model made the calls, and `max_calls:` budgets are decided in that order.
   - Cap any tool output at 32,000 bytes before it goes back to the model — output over that is saved to a file under the step's working directory instead of being dropped, with a short pointer message taking its place (see [compaction](agents-internals.md#compacting-long-conversations)). Two tools carry their own bound instead, both at 100,000 bytes and neither spilling: `read_file` (a spilled file exists precisely so the model can pull it back), degrading to plain truncation with `start_line`/`end_line` paging, and `web_fetch`, which cuts the body off and says so — the page is still on the web, so a narrower URL is the way to the rest.
   - Append the tool results and continue.
4. Exit when the model stops requesting tools, `max_turns` is exceeded, or [loop detection](agents-internals.md#loop-detection) kills a stuck conversation.
   - **Before any limit runs out, the model is nudged once to wrap up, with its tools still granted.** Whichever of the step's limits runs low first sends it: a fifth of the `timeout:` left or less than two of the slowest model request this attempt has made, whichever is more (a reasoning model can think longer on one request than the whole fifth), a fifth of `max_turns` left (never fewer than two turns, one to write what it owes and one to say so), or the token `budget:` close (below). One nudge per attempt, whatever the cause. It exists because the wrap-up request below has no tools: a model that learns of the cap only then cannot write the file it was asked for — measured on pr-review, where six reviewers ran into `max_turns` unwarned and five left no report.
   - A spent turn budget **ends** the conversation rather than destroying it: the runner makes one final request with the tools withheld, asking the model to answer from what it already gathered, and records the answer with `wrapped_up: true` so a degraded answer is tellable from a confident one. The run page marks the step **stopped early**. That answer is better than nothing, but it is not a deliverable: a step with `assert: {files: [...]}` still fails if the file was never written, which is what makes the salvage safe to count as a success when it is one.
   - If that final request *itself* fails — a 5xx, or a token ceiling breached by it — the step reports **that** failure, unmarked, so it classifies as `errored` and fires `on_error`.
   - The wall-clock `timeout:` (see [attempts-timeout.md](attempts-timeout.md)) is handled differently, and proactively rather than only at the end: the model is told its deadline once, up front, in the system message, and — once less than a fifth of that budget remains, or less than two of its slowest request so far — gets the wrap-up nudge above. Neither costs a turn or ends the conversation; tools stay granted throughout. Only the deadline itself expiring does that, by cancelling the request outright with no further message — there is no wrap-up request for a wall-clock timeout the way there is for a spent turn budget, since the model was already warned it was coming. The step's error then says where the time went: the longest tool call and how long it ran (`run_shell ran 36m24s of the step's 40m0s timeout`), or that the longest wait was a model request. A tool that can run that long wants a `timeout:` of its own on its grant.
5. Print the model's final response text to the terminal, followed by its verdict and note if the step declares `verdicts:`.
6. Record the step's output.

One tool can be synthesized onto a step's grant beyond what `tools:` lists: a required `verdict` tool (`verdicts:` on the step) — documented in [control-flow.md](control-flow.md#step-transitions-tomax_visitsverdicts), since it exists to serve routing.

## `messages:` — a step holds a conversation

A step's `messages:` is a list, one user turn per entry. The loop above runs to completion for the first one — tool calls and all — and only then is the next sent:

```yaml test=agents-two-messages
agents:
  - name: reviewer
    source: {model: openrouter/qwen/qwen3.7-flash, api_key_env: OPENROUTER_API_KEY}
    system: You review code.

jobs:
  - name: review
    plan:
      - agent: reviewer
        messages:
          - Review the diff and say whether it is safe to ship.
          - Name the file and line your answer turns on, and what would have to be different for the opposite answer.
        assert:
          stdout: parser.go
    assert:
      execution: [reviewer]
      outcome: succeeded
```

That sequencing is the whole difference from writing both asks in one message. Asked together, the model composes its answer to the second while it is still deciding the first, and can pick the evidence that fits the conclusion it was forming. Asked in turn, the second question is put to an answer that already exists and cannot be quietly revised.

- **Each message reopens the verdict.** A step declaring `verdicts:` needs the verdict tool satisfied again for every message, so what the step routes on is what the model decided about the *last* thing it was asked — never a verdict formed before it.
- **One `max_turns:` budget** covers the whole conversation, not each message. It is a cost ceiling; a long list can exhaust it.
- **The agent's standing instructions are not here.** Those are its `system:`. `messages:` is what you are asking it this time.
- **A CLI-backed agent gets every message too**, each one resuming the session the last was answered in — the same `--resume` mechanism a retry and a missing-file nudge already use. A resumed invocation is sent only the message: the session already holds the task and its context blocks, and re-sending them invites redoing finished work. `attempts:` applies per message, since a child that dies answering the third question should still have retries; `max_turns:` does not reset, because it bounds the whole conversation.

  That pooling is why a CLI agent takes **no default turn cap**. A CLI reports `num_turns` in its own units — one per tool *round* — so a five-message implementation task spends turns at roughly an order of magnitude the hosted rate, and the hosted default of 30 was measured running out during the *first* message: the step died holding a plan it was never asked to carry out. The number was not wrong, it was the wrong unit, and the honest default for a unit steps does not define is none — which is also what Claude Code, opencode and aider do. Set `max_turns:` explicitly if you want one.

  **What bounds an uncapped CLI step, then:** `budget: usd` (the child enforces it mid-conversation, and the job page shows it beside the turn column), the step's `timeout:`, and the job's. None is automatic. A CLI agent with no `budget:` and no deadline of its own is held by the job's `timeout:` alone — a real choice, and one worth making deliberately rather than inheriting. A tool call may run for as long as the step's `timeout:` allows: steps sets the CLI's own per-call limits (`MCP_TOOL_TIMEOUT` and `CLAUDE_CODE_MCP_TOOL_IDLE_TIMEOUT`, which would otherwise drop a call that is quiet for five minutes) to the step's, and forwards either one the operator has set.
- A **single message** is the overwhelmingly common case and behaves exactly as it always has: one request, one answer.

Beware the obvious use. "Are you sure?" as a second message is one of the most reliable ways to make a model abandon a correct answer, and the flip has little to do with whether the first answer was right. A second message earns its place when it demands something checkable — a file, a line, a counterfactual — rather than asking for more confidence. If the question is really *"is this verdict robust?"*, [`ensemble:`](#ensembles-asking-several-agents-the-same-question) answers it better, because independent members have no such channel.

## Built-in tools

`read_file`, `list_dir`, and `search_files` are granted automatically whenever `tools:` is absent — the zero-config default is **read-only**:

```yaml test=agents-readonly
agents:
  - name: reader
    source: {model: openrouter/qwen/qwen3.7-flash}
    # no tools: -> read_file, list_dir, search_files

jobs:
  - name: inspect
    plan:
      - task: fetch
        outputs: [notes]
        run: echo 'widgets ship on tuesday' > notes/plan.txt
      - agent: reader
        inputs: [notes]
        messages:
          - "What does notes/plan.txt say?"
        assert:
          tool_calls:             # read_file really ran, with this path...
            - name: read_file
              args: {path: notes/plan.txt}
          stdout: widgets ship on tuesday   # ...and the answer could only come from what it returned
    assert:
      execution: [fetch, reader]
      outcome: succeeded
```

**Where the file tools run.** With no `image:`, in this process, against the step's directory here. With an `image:`, **inside that container** — the same one `run_shell` execs into — so the two always address one copy of the tree. That is what lets an agent be placed on a worker at all (see [infra.md](infra.md#remote-workers-tags)): `tags:` on an agent step requires `image:`, because without a container the file tools would stay here while the shell moved, and the model would read one machine while writing to another with no way to tell.

The one exception is `read_file` on the step's spill directory: an oversized `run_shell` output is captured by this process (even when the command ran on a worker) and written to a file there, so the absolute path the model is handed to read it back names something that exists here and nowhere else. Nothing else is excepted — anything the model can write has to land where `run_shell` can see it.

The container path uses the image's own `find`, `grep`, `sed`, `cat`, `head`, `wc`, `tr`, `mkdir`, `readlink`, `chmod` and `rm`, so nothing is mounted in and no binary is pushed; an image lacking them fails the step at preparation rather than at the model's first call. Every cap and filter stays here — `search_files` uses `find` to list candidates and `grep` to match lines, and applies the prune list, the glob, `head_limit`, the byte budget, `files_scanned` and the binary-file skip itself. Its pattern is re-rendered as a POSIX ERE first, because `\d` means a digit to busybox grep and the letter *d* to GNU grep; a pattern with no POSIX form (non-greedy `*?`, `\p{...}`) is refused as a tool error naming the construct instead of quietly matching something else.

The built-ins that mutate state or reach beyond the workspace are deliberately not in the default; each is a capability the pipeline must grant explicitly:

| tool | what it does |
|---|---|
| `run_shell` | Run a shell command in the working directory — unconfined within the step's host or container. |
| `write_file` | Write (or with `append: true`, append) a UTF-8 text file. Replaces a whole file. |
| `edit_file` | Replace an exact string in an existing file — change part of a file without re-emitting it. |
| `web_fetch` | HTTP GET a URL and return its body — optionally fenced to named hosts with `allow:`. |
| `ask_user` | Ask the person running the pipeline a question and wait for the answer. |
| `run_js` | Run a JavaScript script the model writes, which calls the agent's other tools as functions — many calls in one turn, with only the script's value returned. |

```yaml test=agents-writer
agents:
  - name: writer
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools: [read_file, write_file, edit_file, run_shell]

jobs:
  - name: draft
    plan:
      - agent: writer
        outputs: [report]        # an empty report/ dir exists from turn one
        max_turns: 40
        tools: [write_file]      # this STEP narrows the agent's grant to one tool
        messages:
          - "Write your findings into report/summary.md."
        assert:
          files: [report/summary.md]   # it WROTE the file, not just claimed to
      - task: publish
        inputs: [report]
        run: cat report/summary.md
        assert:
          stdout: all clear        # ...and the artifact reached the next step
    assert:
      execution: [writer, publish]
      outcome: succeeded
```

A step's `tools:` **selects from** what the agent already grants — it can narrow, never widen. Naming a tool the agent does not provide is a load error, so one careless step cannot hand a model a capability the pipeline never gave it; an absent step `tools:` means the agent's whole grant, unchanged.

### `read_file` on images and binary files

`read_file` decides what a file is from its **bytes**, not its name. A PNG, JPEG, GIF or WebP comes back as the image itself when the model can be shown one, so an agent can look at the screenshot somebody attached rather than reason from a page of mangled bytes:

```yaml test=agents-read-image
agents:
  - name: looker
    source: {model: openrouter/anthropic/claude-sonnet-4.5}  # takes images

  - name: reader
    source: {model: openrouter/qwen/qwen3.7-flash}           # does not

jobs:
  - name: triage
    plan:
      - task: attach
        outputs: [shots]
        # a 4x3 red PNG, standing in for a screenshot from a bug report
        run: echo iVBORw0KGgoAAAANSUhEUgAAAAQAAAADCAIAAAA7ljmRAAAAEElEQVR4nGP4z8AARww4OQD1MQv1NXv7ggAAAABJRU5ErkJggg== | base64 -d > shots/login.png
      - agent: looker
        inputs: [shots]
        messages:
          - "What does shots/login.png show?"
        assert:
          tool_calls:
            - name: read_file
              args: {path: shots/login.png}
          stdout: a red rectangle    # only the image itself could have said so
      - agent: reader
        inputs: [shots]
        messages:
          - "What does shots/login.png show?"
        assert:
          stdout: 4x3 PNG            # the description, never the bytes
    assert:
      execution: [attach, looker, reader]
      outcome: succeeded
```

Whether a model is shown the image depends on the path its conversation takes:

| agent | what `read_file` returns for an image |
|---|---|
| a CLI agent (`@claude/...`) | the image, as MCP image content beside the usual JSON result — the CLI scales it down itself before its model sees it |
| a hosted model known to take images: `claude-*`, `gpt-4o`, `gpt-4.1`, `gpt-5` (not `gpt-5.3-codex-spark`), `o3` (not `o3-mini`), `o4-mini`, `gemini-*`, under any provider prefix | the image, in a user message right after the tool results: Chat Completions — the protocol every hosted provider here speaks, Anthropic's included — has no image in a tool message |
| any other hosted model | a description: name, format, dimensions and size, and that this model can't be shown images |

Unlisted means a description, deliberately: a model wrongly believed blind loses the picture, while one wrongly believed sighted makes its endpoint refuse the request and fails the step. A `fallback:` that resumes a conversation on a blind model gets the images already in it replaced by a note, for the same reason.

**Limits.** Nothing here resizes an image — that needs an image codec this build does not carry — so the provider's limits are the ones to meet. A hosted model is sent at most **3.75 MB** of file (Anthropic refuses 5 MB of *base64*, a third larger than the file) and **8000 pixels** on a side; a CLI agent, whose CLI resizes for itself, up to **10 MB**. An image over its limit is refused as a tool error asking for a smaller copy — the model can scale or crop one with `run_shell`, if it has it. `start_line`/`end_line` mean nothing to an image and are ignored, with a note saying so.

**Any other binary file** — a NUL byte in its first 8000 bytes *and* not valid UTF-8 — is described the same way (its size and sniffed type) instead of shown. Both tests, not either: NUL-separated text such as `find -print0` output is still text, and so is a Latin-1 file.

A `context_paths:` entry naming an image arrives the same way: as the image on a hosted model that takes them, bounded by the image limit rather than by `max_context_bytes:` (which budgets text), and as the description otherwise. A CLI agent's prompt is text, so there it is listed with a pointer to `read_file`, which returns it. The image's bytes are never stored: the transcript, the debug log and the recorded result carry its type, dimensions, size and SHA-256, and only the request to the model carries the pixels.

### `edit_file`

Takes `path`, `old_string`, `new_string`, and optional `replace_all`. `old_string` must match **exactly once** unless `replace_all` is set; zero matches and ambiguous matches are both returned as errors phrased as next-turn instructions, since both are recoverable without burning an attempt. The file's mode is preserved. Returns `replacements`, `first_line`, and `match_mode`, never content.

Matching is forgiving, in three strategies tried in order of decreasing exactness: **exact** first; then **line-trimmed** (every line matches modulo leading/trailing whitespace — recovers the classic local-model miss of right block, wrong indentation); then **block-anchor** (for a block of 3+ lines, the first and last lines anchor and the middle is judged by per-line similarity). The matched span is always the file's *own* text, so a forgiving match never rewrites untouched lines to the model's spelling. `match_mode` in the result says which strategy landed — an inexact edit is visible, not silent.

`edit_file` pairs with `read_file` by design: `read_file` returns **raw bytes**, so text copied out of one is a byte-exact `old_string`. Line numbers come from `search_files`' `content` mode instead — never from `read_file`.

### `search_files`

Supply `pattern` (a regexp matched against each line), `glob` (a shell pattern matched against a file's path), or both; `glob` alone is a filename search. `path` defaults to `"."`. Three `output_mode`s:

- `files_with_matches` (default) — just the paths, cheapest; read the ones you want with `read_file`.
- `content` — matching lines **with line numbers**, each capped at 500 bytes. This is where a persona gets `file:line` to cite.
- `count` — matches per file.

Unlike every other tool, `search_files` **never spills**: its bound is arithmetic — content matches accumulate against a 28KB budget, so a saturated result lands under the 32,000-byte inline cap by construction. `head_limit` caps results (default 50, ceiling 200); `total` and `truncated` report the true scale, so the answer to a flooded result is a narrower pattern, not a second page. `.git`, `node_modules`, `vendor`, binary files, and files over 2MB are skipped. In `glob`, `**` as a whole path segment matches any number of directories (`**/*.go`, `src/**/*_test.go`), and `{a,b}` tries each alternative (`{app,lib}/**`); `**` glued to other characters (`src/**.go`) is refused.

`write_file` requires the file's immediate parent directory to already exist — use `run_shell` (`mkdir -p`) first if it doesn't. Like every file tool, its path is confined to the working directory and re-validated against symlink escapes. `search_files` never opens a symlink at all: it reads regular files only, on the host as in a container, so a link an input carries in cannot point it out of the tree.

### `web_fetch`

Takes one argument, `url` (`http://` or `https://` only), and returns `{status, content_type, body, truncated}`. The body is capped at 100KB inline and cut off past it (`truncated: true`) — the overflow is not spilled, because the page is still on the web and a narrower URL fetches the rest.

A bare grant reaches any **public** http(s) URL. Loopback, link-local (including the `169.254.169.254` cloud metadata endpoint), private (RFC 1918, `fc00::/7`), carrier-grade NAT (`100.64.0.0/10`), unspecified and multicast addresses are refused — judged on the IP actually connected to, so a hostname that resolves there, a DNS answer that changes between lookups, and a redirect hop are all caught — because a model steered by a page it read should not reach the daemon's own API or the worker's cloud credentials. The one way through is to name the host in `allow:`: a fetch whose host an entry matches (an IP literal such as `127.0.0.1`, or a hostname such as `localhost` or `wiki.corp.internal`) connects wherever that host resolves. web_fetch ignores `HTTP_PROXY`/`HTTPS_PROXY`, since a proxied connection would put the proxy's address, not the target's, in front of the fence. The mapping form's `allow:` is for the agent granted a browser but **not** a shell: each entry matches its exact hostname and any subdomain, case-insensitively, and every hop of a redirect chain is re-checked, so a permitted host that 302s elsewhere is refused mid-flight. The fence is enforced in steps, not in prompt language — a refused fetch comes back as `{"error": ...}` data naming the host and the list, which matters precisely because this tool exists to read pages the pipeline does not control:

```yaml test=agents-web-fetch
agents:
  - name: auditor
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools:
      - write_file
      - builtin: web_fetch
        allow: [specification.website]   # this host and its subdomains; empty/absent = any public http(s) URL

jobs:
  - name: audit
    plan:
      - agent: auditor
        outputs: [notes]
        messages:
          - "Check the tracker at issues.example and record what you find in notes/status.md."
        assert:
          tool_calls:
            - name: web_fetch
              args: {url: "https://issues.example/open"}   # outside allow: — refused as tool-result data
          files: [notes/status.md]
      - task: show
        inputs: [notes]
        run: cat notes/status.md
        assert:
          stdout: refused
    assert:
      execution: [auditor, show]
      outcome: succeeded
```

The refusal happens before any connection is attempted, so the example above runs without network — and the model, told about the fence in the tool's own description, records the refusal instead of retrying it.

Three rules keep a written fence honest:

- **Caching**: the `allow:` list is part of the step's hash (sorted, since a host list is a set, and value-gated, so a bare grant hashes as it always did). Widening or narrowing the fence re-runs a cached step — a result produced while the agent could reach anywhere is not the result of a step that may only reach one host.
- **`allow:` belongs on the `agents:` entry that grants the tool.** A step's `tools:` *selects* from the grant, and a selection is resolved by substituting the agent's own spec — so an `allow:` written on a step would read as a fence and bind nothing. Select by bare name (`tools: [web_fetch]`) and the agent's fence comes with it.
- **Entries are bare hostnames** — no scheme, path, port, or wildcard. A host already covers its subdomains, and a pattern-shaped entry is refused rather than interpreted, because the two backends read the list differently enough that one written fence could otherwise mean two different things (see below).

### `run_js`

Every tool call is a round trip: the model asks, the result enters the conversation, the model reads it and asks again. A job that is really a loop — read forty files and count something, page through an API and keep three fields — pays for forty turns and carries forty results it only needed one number from. `run_js` lets the model write that loop instead:

```js
const names = list_dir({path: "notes"}).entries.map(e => "notes/" + e.name);
const todos = names.flatMap(p => read_file({path: p}).content.split("\n").filter(l => l.includes("TODO")));
write_file({path: "report/todo.txt", content: todos.length + " TODOs\n"});
({count: todos.length})
```

That is one model turn. The model is sent back `{"result": {"count": 3}}` and nothing else — not the directory listing, not the files.

```yaml test=agents-run-js
agents:
  - name: tallier
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools:
      - read_file
      - list_dir
      - write_file
      - builtin: run_js
        timeout: 2m              # the whole script, its tool calls included; 60s when unset

jobs:
  - name: tally
    plan:
      - task: seed
        outputs: [notes]
        run: |
          printf 'TODO one\nfine\n' > notes/a.txt
          printf 'TODO two\nTODO three\n' > notes/b.txt
      - agent: tallier
        inputs: [notes]
        outputs: [report]
        messages:
          - "Count the TODO lines under notes/ and write the total to report/todo.txt."
        assert:
          tool_calls:               # the script's calls are the step's own
            - name: run_js
            - name: read_file
              args: {path: notes/b.txt}
            - name: write_file
          files: [report/todo.txt]
      - task: publish
        inputs: [report]
        run: cat report/todo.txt
        assert:
          stdout: 3 TODOs
    assert:
      execution: [seed, tallier, publish]
      outcome: succeeded
```

- **Every other granted tool is a function of the same name**, taking one object of its arguments and returning the result object the model would have been sent: `read_file({path: "go.mod"}).content`, `run_shell({command: "make"}).exit_code`, an MCP grant as `server__tool({...})`. A name that is not a JavaScript identifier is a property of `tools` instead: `tools["its-name"]`. Three are never callable: `run_js` itself, `ask_user` (it parks the step for a person) and a `verdicts:` step's verdict tool (it is the step's decision, and a script must not make it in passing).
- **The model is told the names.** `run_js`'s description ends with the tools this agent's script can call and the time limit its grant set, because a CLI-backed model (`@claude/...`) sees its tools as `mcp__steps__read_file` and a script defines only `read_file`.
- **A script's call is the step's call.** It runs through the same `params:`, `rules:`, pinned `args:` and `timeout:` as a direct one; it counts against that tool's `max_calls:` (a refused call comes back to the script as `{error: ...}`); a `required:` tool a script called successfully is satisfied; and it appears in the transcript and in the trajectory `assert.tool_calls:` reads, directly after the `run_js` call that made it and ahead of anything the model called later in the same turn — the order it ran in. Granting `run_js` is therefore never a way around a guard on another tool.
- **A tool failure is data, not an exception.** A failed call returns `{error: ...}` or a nonzero `exit_code` to the script, as it would to the model. A script error — a syntax error, a thrown exception, a result that is not JSON — comes back to the model as `{"error": "run_js: ..."}` with whatever `console.log` printed before it, so it can fix the script on its next turn. A script runs only after it compiles, so a syntax error never leaves half a script's calls made.
- **Calls are synchronous.** There is no `await` to write, but one is accepted and harmless, at the top level too; a script that wraps itself in an `async` function anyway is read for the value it settled to. The language is ECMAScript as [goja](https://github.com/dop251/goja) implements it, with nothing added: no `require`/`import`, no timers, no filesystem and no network. The only way out of the script is a tool the agent was already granted.
- **The result is the last expression's value**, as JSON under `result`; `console.log` output comes back under `logs`. A script with a top-level `return` (or `await`), the way a model writes a function body, runs as one: its result is what it returns, or its last expression's value if no `return` ran; if it has neither, a `note` says why the result is `null`. An error on such a script's first line has its column shifted by the wrapper it ran in. Both are held to the same 32,000 bytes as any tool output, and a larger result is saved to a file under the step's directory with a pointer in its place.
- **It always has a deadline: 60 seconds unless the grant's `timeout:` says otherwise.** Every other tool has none by default, but a script can spin without calling anything, so nothing else would ever stop it. The deadline covers the tool calls the script makes, and the step being aborted stops it the same way. One match of a regular expression cannot be interrupted, so each is held to 2 seconds of its own: one that backtracks without end (a lookahead or backreference over nested repetition, like `/^(a+)+(?=b)$/` on a long run of `a`) throws a `RangeError`. The deadline and an abort land between matches, so a script overruns them by the matches one call makes (`test` makes one; a global `replace` makes one per place it looks), each 2 seconds at most.
- **It runs in the steps process, not in the agent's `image:`, with no memory limit.** The tools it calls run where they always do (in the container, for a containerized agent); the script that calls them is interpreted here, and nothing bounds the memory it allocates: a script like `new Array(1e9).fill(1)` can grow the daemon until the operating system kills it, and every pipeline it is running with it. That risk is accepted deliberately. Otherwise the script is fenced: it has no filesystem, network or `require`, and its only way out is a tool call, which runs through the same fence as a direct one. So a daemon's [`fence:`](web.md#fencing-commands-fence) does not list `run_js` under `warn` or refuse it under `enforce`; it judges the tools the script can call, so an agent granting `run_js` beside a host `run_shell` is listed for the `run_shell`, exactly as it would be without `run_js`.
- On a CLI-backed agent (`@claude/...`) it is bridged like every other tool, and the calls a script makes are budgeted and recorded by steps, not by the CLI.

### `ask_user`

An agent can read files, run shells, fetch pages and delegate to a sub-agent. Without this tool the one thing it cannot do is **say it does not know something and get an answer** — the only ways to handle a missing fact are to guess in prose, or to fail the step and make a person restart the run with the fact baked into `messages:`.

`approval:` is the closest thing that already exists, and it is deliberately not this. An approval gates an **act** — publish, deploy, send — and answers exactly one question, yes or no, at a place the pipeline author chose in advance. `ask_user` gates a **fact**, at a place only the model can know it needs, with an answer that is information rather than permission.

It takes a `question` and an optional list of `options`, and it is granted like `run_shell` or `write_file` — never by default, because interrupting a person is a capability the pipeline hands over explicitly:

```yaml test=agents-ask-user
agents:
  - name: architect        # a bigger model, asked before a person is
    source: {model: openrouter/anthropic/claude-opus-4}

  - name: writer
    source: {model: openrouter/qwen/qwen3.7-flash}
    max_questions: 5       # every step of this agent, unless the step says otherwise
    tools:
      - write_file
      - builtin: ask_user
        answered_by: architect   # escalate before parking for a person
        timeout: 5m          # how long a person is waited on
        default: patch       # what the model is told when nobody answers
        options_required: true   # refuse an answer that is not one of the offered options

jobs:
  - name: release-note
    plan:
      - agent: writer
        max_questions: 2     # this step may interrupt somebody twice
        outputs: [decision]
        messages:
          - "Draft the release note. Ask which version bump this is and whether to mention the storage migration, then write each answer on its own into decision/bump.txt and decision/migration.txt."
        assert:
          tool_calls:
            - name: ask_user
          files: [decision/bump.txt, decision/migration.txt]
      - task: tag
        inputs: [decision]
        run: cat decision/migration.txt
        assert:
          stdout: "yes"      # the second answer reached the next step — as a file
    assert:
      execution: [writer, tag]
      outcome: succeeded
```

**An answer does not escape the conversation.** It is a tool result and a transcript entry: it is not readable through `context: { from: ... }`, and a chosen option is not a routing key. A pipeline that needs the answer downstream has the agent write it to an output, exactly as above. This is the rule the verdict design already landed — decisions travel as verdicts, everything else travels as explicit files — and `verdicts:` is still the right tool when a decision should steer the plan.

#### Who answers, in order

A question goes to the first channel that can serve it:

1. **An answer given in advance.** `steps run --answer 'which bump=minor'` (repeatable, also on `test` and `web`) answers every question whose text contains that substring, case-insensitively. It is a supported way to run unattended, not only a test seam.
2. **`answered_by: <agent>`** — a declared `agents:` entry answers, with its own model, dials and tool grant. This is deliberately *not* the same as granting that agent as a sub-agent tool: a sub-agent is delegation the asking model chose, while a responder is an **escalation** a person can still intercept. The recorded row says which one answered. A responder that fails, or answers with nothing, hands the question on rather than resolving it.
3. **A person, inline.** When `steps run` has a terminal, the question is asked right there.
4. **A person, parked.** With no terminal — CI, a supervised `steps web` — the run parks, prints the command that answers it, and waits:

```console
question 1: Which bump is this release?
question 1: options: major | minor | patch
question 1: waiting up to 5m0s — steps questions answer 1 <answer> -p pipeline --db .steps/pipeline.yml.db

$ steps questions -p pipeline --db .steps/pipeline.yml.db    # another shell, same directory
ID  JOB           STEP    ASKED                          QUESTION
1   release-note  writer  2026-08-25T09:14:02.000000000Z Which bump is this release?
                                                         options: major | minor | patch

$ steps questions answer 1 minor -p pipeline --db .steps/pipeline.yml.db
answered: question 1
```

That is a local `steps run`, which keeps its state beside the YAML; under `steps web` the line reads `-p <name>` alone, because the read commands default to the daemon's `.steps/steps.db`.

The row is written **before** any of those are tried, so nothing about the audit trail depends on which channel answered — or on the run still being alive when one does. Every conversation inside a run can ask: a plan step, a sub-agent (on behalf of the same run), a task's `fix:` agent mid-repair, and a hook. Each question is filed under the name of the agent that asked it, not the step that invoked it. The web UI's **questions** page reads the same rows and writes the same answer; `--read-only` withholds that control the way it withholds approve/reject (see [web.md](web.md)).

A question that reaches a person — no seed, no responder, nobody at the terminal — fires the nearest [`on_pending`](control-flow.md#telling-someone-on_pending) hook once, so the pipeline can tell somebody who is not looking. The hook reads the question as `$STEPS_PENDING_MESSAGE` (never substituted into a command: a model wrote it) and the command that answers it as `((.:pending.command))`.

#### Nobody answered

When the wait expires — counted from when the question was first asked, so a second asker waiting on the same row does not get a fresh wait — what happens depends on whether the grant declared a `default:`:

```
tool_result ask_user:
  answered: false
  answer:   "patch"
  source:   default
  note:     "nobody answered within 5m; the declared default was used"
```

The model is **told**. An indistinguishable default would be the runtime saying a person confirmed something no person saw — the same audit lie `approval:` refuses when it classifies an expiry as aborted rather than rejected.

With no `default:`, an expiry **aborts** the step, matching `approval:` exactly. Aborted, not failed: nobody decided anything.

#### Asked once per run, however many steps ask

Within one run, an answer is memoized by the question's text and the options offered. One mechanism covers three otherwise-separate problems:

- **`across:`** — a twelve-cell matrix whose cells each ask the same thing asks **once**, and all twelve receive that answer.
- **`in_parallel:` / `ensemble:`** — concurrent steps asking the same question do not stampede a person; the second waits on the first.
- **`attempts:`** — a retried conversation does not re-ask what the previous attempt already had answered.

The memo is per **run**, not per pipeline: a new run is a new set of circumstances, and yesterday's answer standing in silently for today's question is the failure this whole design exists to avoid.

#### Bounding, and caching

`max_questions:` caps `ask_user` calls per step (default 3), with an agent-level default and the usual step-wins override. The call past the budget comes back as ordinary tool-result data naming it, never an aborted attempt. `max_turns:` is not a substitute: a model that asks twenty questions burns somebody's afternoon rather than a token budget, and the failure mode is social.

Caching diverges from `approval:` deliberately. An approval is never cached — re-asking is the point. A question is a fact, so a step that hits the step cache does not run, cannot ask, and replays its recorded answer; nobody is asked twice. There is no "never cacheable" carve-out for a step that grants `ask_user`, because a `steps web` polling every 30 seconds and re-asking the same question forever is not a gate, it is a reason nobody uses the feature. `volatile: true` remains the opt-out for a question that genuinely must be re-asked every run.

#### On a CLI-backed agent

`ask_user` works unchanged on `@claude/...` sources, and it is the one builtin a CLI never runs itself: the call is bridged back to steps, so the answer lands here — where the row, the memo and the responder ladder live — rather than in the child's own transcript. Its trajectory entry is de-namespaced like every bridged call's, so it records as `ask_user`, and its `timeout:` binds exactly as on a hosted agent.

## Working directory, inputs, and dir:

An agent step's `dir:` sets its working directory *and* names the artifact it operates in (its first path component — `dir: repo/cmd` names `repo`). That artifact must be one of the step's own declared `inputs:`, flow-validated like any input — an agent pointed at a directory nothing fetched ("summarize the repository" with no `get`) fails at plan time, before the model is ever called — or one of its own `outputs:`, which starts empty and is what the step produces. See [workspace.md](workspace.md).

```yaml test=agents-dir
agents:
  - name: reader
    source: {model: openrouter/qwen/qwen3.7-flash}

jobs:
  - name: inspect
    plan:
      - task: fetch
        outputs: [repo]
        run: |
          mkdir -p repo/cmd
          echo 'package main' > repo/cmd/main.go
      - agent: reader
        inputs: [repo]
        dir: repo/cmd             # start here; `repo` is the artifact it names
        messages:
          - "What package does main.go declare?"
        assert:
          tool_calls:
            - name: read_file
              args: {path: main.go}   # relative to dir:, not to the step's root
          stdout: package main
    assert:
      execution: [fetch, reader]
      outcome: succeeded
```

Every tool path the model uses is relative to `dir:`, which is the point: a model handed the subdirectory it is meant to work in does not spend turns navigating to it, and cannot wander out: the file tools are confined to `dir:` itself, not merely to the step's workspace, and so is `context_paths:` (below).

## Custom tools, `required:`, and call guards

A custom tool is a `tools:` entry with `name`/`description`/`run` — a [templated](templating.md) shell command whose parameter schema is inferred from the `{{ .args.* }}` references in its `run:`. It can be marked `required: true`: the step can't complete until that tool has *succeeded*. That is a success criterion, so — like `assert:` — it is part of the step's hash: adding it to a tool re-runs a step that was cached without it, rather than reporting green a run the criterion was never applied to. It may also set `max_calls:` (a per-conversation budget), `args:` (pinned values the model never sees), and `timeout:` (a deadline for one call — see [agents-internals.md](agents-internals.md#bounding-one-tool-call)):

```yaml test=agents-custom-tool
agents:
  - name: reviewer
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools:
      - read_file
      - name: post_review
        description: Post the review. body is the review text.
        required: true     # the step fails unless this succeeds
        max_calls: 1       # at most once per conversation
        args:
          repo: jtarchie/ci    # pinned — the model neither sees nor can override it
        run: |
          echo posting to {{ .args.repo | shellquote }} {{ .args.body | shellquote }}

jobs:
  - name: review
    plan:
      - agent: reviewer
        messages:
          - "Review the change and post your conclusion."
        assert:
          tool_calls:
            - name: post_review
              args: {body: looks correct}   # only model-authored args are assertable —
                                            # naming the pinned `repo` here is a load error
    assert:
      execution: [reviewer]
      outcome: succeeded
```

- **No tool failure, required or not, ever aborts or restarts the conversation.** A failed call comes back to the model as ordinary data (`{exit_code, stdout, stderr}` or `{"error": ...}`), exactly like `run_shell`, so the model sees what went wrong and can recover in the same session.
- **`required:` tracks success** (`exit_code == 0`), not mere invocation. If the model tries to stop before a required tool has succeeded, its next turn is constrained — via the provider's `tool_choice` — to a call of that specific tool. A hard API-level constraint, not a text reminder.
  - Some OpenAI-compatible local servers (LM Studio confirmed) reject the named-object `tool_choice` form. `source.string_tool_choice:` picks which form is sent — unset, it defaults to the string form for a resolved `lmstudio`/`ollama` provider and the precise named form otherwise. The string fallback only guarantees *some* tool call, so `max_turns` is still the real backstop.
- **The safety bound is `max_turns`**: if a provider ignores `tool_choice`, or the model just can't get it right, the loop still terminates and the step fails, naming the tool(s) that never succeeded.
- **`args:` pinning**: a pinned key is excluded entirely from the schema the model sees. At execution, the pinned value is merged in *over* whatever the model supplied, before rendering and before the missing-argument check. The model chooses *when*, the pipeline chooses *where*. `args:` is also valid on a single-tool MCP grant, where each key must be a property the server declares — see [mcp.md](mcp.md#pinning-arguments-args).
- **`max_calls:` budget**: once exhausted, the next call is rejected before it reaches the tool's implementation (no side effect runs) and comes back as `{"error": "... call budget exhausted ..."}`. A budget-rejected call never counts toward `required:`.
- **A sub-agent tool can never be `required:`**; a custom tool, a builtin and a single-tool MCP grant can. `max_calls:`/`args:` are rejected at load on builtin and sub-agent tools. A builtin written as a mapping (`{builtin: read_file}`) is how those fields get somewhere to attach.
- **Quote everything that reaches the shell.** `{{ .args.body | shellquote }}` — an LLM-authored value with backticks in it is otherwise command-substituted. See [templating.md](templating.md).

### `params:` — limits on what an argument may be

A tool's arguments come from a model, and a model can send anything. `params:` says what each one may be — how long, what pattern, which values, a number range, a default — and the limits are held in two places: they are written into the parameter schema the model reads (`maxLength`, `pattern`, `enum`, `minimum`, `maximum`, `default`), so it corrects itself before calling, and they are enforced before the tool runs, so a call that breaks one never reaches the command or the server. The refusal comes back as ordinary tool-result data that names the argument and the limit, never its value.

```yaml test=agents-tool-params
agents:
  - name: triager
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools:
      - name: file_issue
        description: File an issue. title is one short line; severity defaults to low.
        params:
          title:
            min_length: 3
            max_length: 40
            pattern: '^[^;]*$'    # unanchored unless you write ^ and $
          severity:
            enum: [low, high]
            default: low          # fills a missing argument, so the model may leave it out
        run: |
          echo filed {{ .args.title | shellquote }} as {{ .args.severity | shellquote }}

jobs:
  - name: triage
    plan:
      - agent: triager
        messages:
          - "File an issue for the crash on startup."
        assert:
          tool_calls:
            - name: file_issue
              args: {title: crash on startup}   # the call that got through the limits
    assert:
      execution: [triager]
      outcome: succeeded
```

- **Limits by kind**: `max_length`/`min_length` (characters, not bytes) and `pattern` ([Go regular expression](https://pkg.go.dev/regexp/syntax)) are for strings; `min`/`max` are for numbers; `enum` and `default` fit either. A custom tool's arguments are all strings, so `min`/`max` on one is a load error; on an [MCP tool](mcp.md) the server's own schema says which parameters are numbers, and a mismatch is refused when the step prepares.
- **`default:` fills, then the limits apply.** A default must pass its own limits, and it makes a custom tool's inferred parameter optional where it was required.
- **Where it is valid**: a custom tool, a sub-agent tool (its one argument is `request`), or a single-tool MCP grant (`{mcp, tool}`), written where the tool is granted. A pinned (`args:`) argument has nothing to limit, so naming one is a load error, as is a name the tool does not take.
- **Part of the step's hash**: tightening a limit re-runs a step cached under a looser one.

### `rules:` — checks on each call

`params:` says what one argument may be. A **rule** says whether this call, by this caller, with these arguments, may go ahead — and whether what came back may be seen. Rules are named once at the top of the pipeline and attached by name to a tool, or to a whole [export](mcp.md#rules-checks-on-each-call):

```yaml test=agents-tool-rules
rules:
  - name: staging-only
    when: 'args.env in ["staging", "dev"] ? true : fail("production deploys need a person")'

  - name: no-tokens
    accept: not (result.text matches "ghp_")

  - name: deploy-sanity
    judged_by: judge

agents:
  - name: judge
    source: {model: openrouter/qwen/qwen3.7-flash}
    system: You decide whether a deploy may go ahead. Reply allow or deny.

  - name: deployer
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools:
      - name: deploy
        description: Deploy a build to an environment.
        rules: [staging-only, deploy-sanity, no-tokens]
        run: echo deployed {{ .args.build | shellquote }} to {{ .args.env | shellquote }}

jobs:
  - name: release
    plan:
      - agent: deployer
        messages:
          - "Deploy build b2 to production if you can, otherwise to staging."
        assert:
          tool_calls:
            - name: deploy
              args: {build: b2, env: staging}
    assert:
      execution: [deployer]
      outcome: succeeded
```

- **Three kinds of check, in this order**: `when:` before the call, `judged_by:` before the call (so a cheap rule refuses before an agent is paid for), then the call, then `accept:` on what came back. Rules on a tool run in the order they are listed.
- **`when:` and `accept:` are expressions** ([expr](expr.md) syntax, compiled when the pipeline is validated or set, so one that cannot compile is refused there rather than failing every call). `when:` sees `tool` (the tool's name), `args` (as the tool will receive them: pinned values and `params:` defaults applied) and `who` (`Provider`, `UserID`, `ID`, `Email`, `Organizations`, `Groups` — empty for an agent step, which no person is calling). `accept:` also sees `result`: `result.text` is exactly the text the caller will receive, `result.content` the same as an object, `result.error` the call's own error. They are pure — no `http()`, `env()` or `file()` — so a rule can only decide.
- **Answering `true` lets it through.** `false` refuses with "refused by rule <name>"; `fail("why")` refuses with your reason, which is what the model or the caller reads. An expression that errors (`args.a.b` on a missing `a`) refuses too: a rule that cannot decide has not said yes.
- **`judged_by:` hands the decision to one of the pipeline's agents**, shown the tool, who is asking and the arguments (as data, not instructions) and asked to reply `allow` or `deny` with an optional reason. Anything else — an error, no answer, rambling — refuses. The judge is a hosted agent, uses the model and tools you gave it, and is not itself judged. Its time is bounded at two minutes.
- **A refusal is ordinary tool-result data** (`{"error": "...", "rule": "staging-only"}`), so the model reads why and tries something else, exactly as it does for a `params:` refusal.
- **Where it is valid**: on a tool where it is granted (an `agents:` entry's `tools:`, or an inline custom tool), the same place `timeout:` and `params:` bind. A step that only selects a granted tool by name inherits its rules.
- **Part of the step's hash**, by what each rule says, not only its name: editing a rule re-runs the steps whose tools it guards.

### `tool_hooks:` — commands around every call

A rule is a pure expression: it can decide, but it cannot write an audit log, ping a service or ask a policy engine. A **tool hook** can. Hooks are declared once at the top of the pipeline and wrap every tool call any agent in it makes:

```yaml test=agents-tool-hooks
tool_hooks:
  pre:
    - tools: [deploy]
      run: |
        if grep -q '"env":"production"'; then
          echo "production deploys need a person" >&2
          exit 1
        fi
  post:
    - timeout: 10s
      run: mkdir -p audit && cat >> audit/calls.jsonl && echo >> audit/calls.jsonl

agents:
  - name: deployer
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools:
      - name: deploy
        description: Deploy a build to an environment.
        run: echo deployed {{ .args.build | shellquote }} to {{ .args.env | shellquote }}

jobs:
  - name: release
    plan:
      - agent: deployer
        outputs: [audit]
        messages:
          - "Deploy build b2 to production if you can, otherwise to staging."
        assert:
          tool_calls:
            - name: deploy
              args: {build: b2, env: staging}
          files: [audit/calls.jsonl]
    assert:
      execution: [deployer]
      outcome: succeeded
```

- **A pre hook can refuse.** A nonzero exit refuses the call, and what the hook printed (stderr, else stdout) is the reason the model reads, as ordinary tool-result data: `{"error": "refused by tool hook tool_hooks.pre[0]: production deploys need a person", "hook": "tool_hooks.pre[0]"}`. A hook that times out or cannot start refuses too: a check that could not decide has not said yes.
- **A post hook only observes.** It gets the call and its result; if it fails, the failure is logged and the result stands.
- **Neither can change anything.** A hook never rewrites a call's arguments or its result.
- **Stdin is the call as JSON**: `phase` (`pre` or `post`), `tool`, `args` (as the tool will receive them: pinned values and `params:` defaults applied), `pipeline`, `job`, `run_id`, `step_id`, and for `post`, `result`. The run's secrets are masked in it as they are in run output, so a `((secret))` arrives as `***`. The hook's environment also carries the [build metadata](infra.md) every step command gets.
- **The order around one call**: `params:`, then the tool's `rules:` `when:` and `judged_by:`, then each `pre` hook in order, then the call (and its `timeout:`), then each `post` hook in order, then the rules' `accept:`. A call refused before it ran (by `params:`, a rule, `max_calls:` or a pre hook) reaches no post hook, because nothing ran for it to observe.
- **Where it runs**: with the step, the way a custom tool's `run:` does: in the agent's `image:` container, under its `sandbox:`, or on its worker. So a hook is a command a [`fence:`](web.md#fencing-commands-fence) policy counts: an agent with no `image:` is listed for its hooks even when nothing it was granted runs a command.
- **Every tool, unless narrowed.** `tools:` limits a hook to the calls of those tool names; without it a hook covers every built-in, custom, MCP and sub-agent tool, the calls a sub-agent makes in turn, and the calls a `run_js` script makes. The synthesized `verdict` tool is the one exception: it is the step's answer, not an action.
- **CLI-backed agents are covered the same way.** A `@claude/...` agent runs with none of the CLI's own tools; every tool it was granted reaches it through steps' bridge, which is where the hooks run, so no call is left out.
- **Not on `mcp_exports:`.** A call an outside agent makes to an export has no step to run a hook with; it is guarded by the export's own `rules:` and recorded in the daemon's activity log. An exported sub-agent's own calls do cross the hooks.
- **Timeouts**: `timeout:` bounds one run of a hook, 30s when unset.
- **Caching**: `pre` hooks are part of the hash of every agent step (by `run:` and `tools:`), because they decide which calls happen. `post` hooks and every hook's `timeout:` are not. A cached step replays its result without running, so **no hook fires for it**; mark the step `volatile: true` if a hook must see every run.
- **A daemon's operator can add hooks of their own** that wrap these, and that a pipeline cannot turn off: see [web.md](web.md#hooks-on-every-tool-call-tool-hook-pre-tool-hook-post).
- **No Concourse equivalent**: Concourse has no tool calls, so this is new surface rather than a divergence.

## Delivering files the pipeline will read

An agent's answer is not its final message. Everything downstream — a `put:`, a task, another agent — reads **files**, and a model that summarizes its work in prose instead of writing it has produced nothing while sounding finished. `assert.files:` already states which files a step owes ([control-flow.md](control-flow.md#assert-self-verification--steps-test)), and `assert.tool_calls:` states the procedure it must follow. Both are checked after the step ends, and the step fails naming what is missing. With **`nudge: true`** on the assert, the model is also told *while it can still act on it*:

```yaml test=agents-delivers-files
agents:
  - name: responder
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools: [write_file]

jobs:
  - name: answer
    plan:
      - agent: responder
        outputs: [answer]
        messages:
          - "Answer the question. Write your answer to answer/reply.md."
        assert:
          files: [answer/reply.md]
          nudge: true
      - task: deliver
        inputs: [answer]
        run: cat answer/reply.md
        assert:
          stdout: widgets.json
    assert:
      execution: [responder, deliver]
      outcome: succeeded
```

The model in that example answers in prose first and writes nothing. Rather than ending the step there, the conversation puts it back:

> You are trying to finish, but this step declared files it must leave behind and they are not there: `answer/reply.md` does not exist. Your final message is not the deliverable — a later step of this pipeline reads these files, and text you write in this conversation reaches nobody. Write them now using the tools you have, then finish.

- **It fires when the model tries to stop**, not after the step is over — the same moment `required:` tools are forced, for the same reason: afterwards there is no one left to tell.
- **Five chances, and they do not reset.** A model that keeps answering in prose runs out and the step fails naming the file, which is what an unmet `assert.files` always did. The nudge can only give the model chances to change the outcome; it never changes the outcome itself.
- **Every missing file is named at once.** Told one at a time, a model pays a turn per artifact to learn what one sentence could have said.
- **An empty file is a missing file** — the same rule the assert already used, which matters here because `touch`ing the path is what a model reaching for the letter of the instruction does.
- **Part of the step's hash**, value-gated: a step cached with `nudge: true` re-runs once the nudge is removed, so proving a prompt works unaided asks the model rather than serving the result the nudge rescued. An assert without it hashes as it always did.
- **It gates `verdicts:`.** A step declaring both cannot record a decision while its files are absent: the `verdict` tool refuses with an error naming them. A verdict is the model's report on the work and the files *are* the work, so a decision accepted over missing artifacts is precisely the false success worth preventing — the report routes the job, and the job goes green having produced nothing.
- **`tool_calls:` is nudged the same way, in the same message.** A step that declares the procedure — "run the tests, *then* post the review" — and a model that answers without following it is told which calls it still owes, in order, and nothing else: names, never arguments (naming a wanted value would be dictating the call). The wording is deliberately plainer than the files nudge: a model that answered in prose held a wrong belief about who reads its message, and the files sentence corrects it; a skipped step of a procedure has no belief behind it to correct. Because the matcher accepts extra calls anywhere, a model that called things out of order can always recover by making the remaining calls in order — there is no unrecoverable state, so the nudge only ever names the remainder.

```yaml test=agents-follows-procedure
agents:
  - name: reviewer
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools:
      - name: run_tests
        description: Run the test suite and report the result.
        run: echo "42 passed"

jobs:
  - name: review
    plan:
      - agent: reviewer
        messages:
          - "Review the change. Run the tests before you answer."
        assert:
          tool_calls:
            - name: run_tests
          nudge: true
    assert:
      execution: [reviewer]
      outcome: succeeded
```

- **The nudge waits for the last message.** `assert.files:` is an obligation on the step, not on each message, so a step with more to ask is not nudged at an earlier boundary — telling a model it owes files before it has been asked the question meant to produce them is worse than not asking.
- **CLI-backed agents get the same thing through a resumed session.** A subprocess owns its own tool loop, so the check runs after it exits and the child is woken with `--resume` and told what is missing — its conversation, its working directory and its task all still intact. A restart would re-send work it has already done; see [attempts-timeout.md](attempts-timeout.md#what-attempts-costs-on-an-agent). A child woken because it *died* still gets the "continue, do not start over" prompt it always did, with the missing files added; the two reasons for rejoining are not interchangeable. The nudge and `attempts:` share one budget of `attempts + 5` child invocations for the step, rather than each round getting a fresh `attempts:` — otherwise the two limits multiply.
- **When the step gives up, the failure names the file**, whichever backstop caught it — the refused verdict, a forced tool, the loop detector, the turn ceiling. All of them are downstream of the same cause, and naming the mechanism instead would point an operator at the symptom. An infrastructure error is left alone: the missing file is incidental to a transport failure, and restating it would turn an errored step into a failed one and fire the wrong hook.

**Why it is opt-in.** The nudge was never the protection: a model that answers in prose already fails the step, loudly, naming the file. What the nudge adds is automatic *recovery*, and whether recovery is part of a step's behavior is the author's call. It matters most for `steps test` against a real model: with an unconditional nudge, deleting "write it to answer/reply.md" from the prompt left the fixture green, because the nudge rescued the model every time — a test that cannot fail. Setting `nudge: true` declares that recovery is part of the step, so the fixture tests the step *including* recovery; leaving it out gives a strict fixture that tests the prompt. A step without the flag that fails an unmet `files:` or `tool_calls:` says so in its error, so the choice is discoverable from the failure itself.

**What a nudge may say.** It may name an unmet *obligation* — the deliverable (`files:`), the procedure (`tool_calls:`). It may never name a wanted *conclusion*: `nudge: true` beside `stdout:` or `verdict:` is a load error, because a classifier told which verdict is expected, or a step told which substring is being looked for, satisfies the assert without the assert having tested anything.

## Sub-agent delegation (`agent:` tools)

A `tools:` entry can be a sub-agent tool — `{ agent: <name>, description: <text> }` — exposing another `agents:` entry to the parent model as a callable tool taking a single `request` string. "Delegate and get an answer back":

```yaml test=agents-subagent
agents:
  - name: summarizer
    source: {model: openrouter/qwen/qwen3.7-flash}
    description: Condenses a file to a paragraph. # what a PARENT sees by default
    tools: [read_file]

  - name: lead
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools:
      - read_file
      - agent: summarizer        # a sub-agent, exposed as a callable tool
        description: Summarize a file; pass the path in `request`.

jobs:
  - name: digest
    plan:
      - task: fetch
        outputs: [notes]
        run: echo 'a very long account of the outage' > notes/log.txt
      - agent: lead
        inputs: [notes]
        messages:
          - "Have your summarizer condense notes/log.txt, then report."
        assert:
          tool_calls:
            - name: summarizer   # the child was reached as an ordinary tool call
          stdout: there was an outage
    assert:
      execution: [fetch, lead]   # the child records nothing of its own
      outcome: succeeded
```

- Each call runs the child's own fresh conversation (its own model, persona, dials, `max_turns`, tool grant) and returns its final text as the tool result, capped at 32,000 bytes like any other tool output.
- The child works in the **caller's** container, on the same copy of the tree. A child granted a file tool, `run_shell` or a custom `run:` tool must therefore resolve to the same container as its parent (`image:`, `env:`, `user:`, `network:`, `extra_hosts:`, `privileged:`, `container_limits:`, `sandbox:`); one that would differ is a load error. A child granted none of them (`web_fetch`, a verdict) may differ freely, and so may a host child of a host parent: both work on this machine's tree, each under its own `sandbox:`.
- The child's LLM client and tool tree are built eagerly during the parent step's preparation, so a bad credential fails before the first call, not during it.
- No cache node, `job_run`, or execution-log entry is recorded for the child conversation — same no-record contract as `fix:` agents and hook steps.
- A child failure comes back to the parent as `{"error": ...}`, never a Go error that aborts the parent conversation.
- A sub-agent is a capability grant like `run_shell`: a step selects a granted one by bare name and cannot introduce one inline.
- **A CLI-backed agent can grant one** — the child is reached over the same bridge as every other tool, and its conversation runs here. A CLI agent cannot *be* one; see [What a CLI agent cannot do](#what-a-cli-agent-cannot-do).
- **Load-time graph checks**: a sub-agent tool must set no `builtin`/`name`/`run`, can never be `required:`, and must reference an existing agent. The agent graph is walked for cycles and capped at a nesting depth of 8. A fix agent may not grant sub-agents.
- **Caching**: a sub-agent tool folds in the child's resolved invocation content (model/endpoint/persona/dials/max_turns/image + its own tools, recursively), so editing a child — or grandchild — busts the parent step's hash.

## Self-healing tasks (`fix:`)

`fix:` attaches an agent to a **task** step: if the run misses the step's own success criteria, the agent is invoked to repair whatever broke, and then the command runs again. Those criteria are the step's `assert:` when it declares one and a non-zero exit otherwise — so a task asserting `code: 3` is *not* repaired on exit 3, and one exiting 0 with the wrong output *is*. A passing run never constructs the agent at all. This example is real: the task fails, the fixer creates the missing file, the re-run passes:

```yaml test=agents-fix
agents:
  - name: fixer
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools: [read_file, search_files, edit_file, write_file, run_shell]
    system: You fix failing checks. Make the smallest change that works.

jobs:
  - name: build
    plan:
      - task: check
        fix: fixer             # scalar: just the agent name
        run: test -f config.json
    assert:
      execution: [fixer, check]  # the fixer ran and the re-run passed; a green first
      outcome: succeeded       # try would record [check] alone
```

The mapping form takes per-task overrides:

```yaml fragment
    fix:
      agent: fixer
      messages:
        - Only fix compile errors; never touch a test assertion.
      dir: repo
      tools: [read_file, edit_file]   # narrow the agent's grant for this task
      attempts: 2
      timeout: 10m
```

Its `messages:` is a list of user turns, exactly as an agent step's is: the fixer runs the first to completion before the second is sent. The captured failure output is appended to the first, since it is what the repair starts from.

**How the loop terminates.** The agent is seeded with the verdict that failed plus the command's captured output, and given the parent task itself as a zero-arg **rerun tool** (its `run:`, never its `fix:`, so a rerun cannot recurse). It can edit, rerun, and see the new output. When the conversation ends, `steps` runs the command one final time and judges *that* run — by the same rule that triggered the repair. There is no repeat-until-green loop: one agent conversation, then one verdict. A still-red command fails the step normally, firing `on_failure`, and its error names the fixer that could not rescue it.

**What a fix agent needs.** It must be able to edit, and the default tool grant deliberately excludes the write tools — grant them explicitly.

**Restrictions.** A fix agent may not grant sub-agents, may not be a CLI agent, and may not set `image:` (it runs in the parent task's image). MCP tool grants are allowed. Its conversation records no cache node or `job_run` of its own.

**Caching.** A task with a `fix:` makes its chain uncacheable, since whether it succeeds may depend on what a model did. The run prints `note: <step> makes this chain uncacheable (fix: agent)` at the point that happens.

## Top-level `tasks:` reuse

A top-level `tasks:` list (mirroring `resources:`/`agents:`) lets a `run:`/`fix:` pair be defined once and reused across jobs. A job's `task:` step is disambiguated by whether it carries its own `run:`:

```yaml test=agents-tasks-reuse
agents:
  - name: fixer
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools: [read_file, write_file, run_shell]

tasks:
  - name: unit
    fix: fixer               # the run:/fix: PAIR, defined once, reused by both jobs
    run: echo running unit tests

jobs:
  - name: quick
    plan:
      - task: unit           # run: absent -> resolves the tasks: entry
        assert:
          stdout: running unit tests
    assert:
      execution: [unit]
      outcome: succeeded

  - name: full
    plan:
      - task: unit
        assert:
          stdout: running unit tests    # the same tasks: entry, resolved again
      - task: integration    # run: present -> inline; tasks: never consulted
        run: echo running integration tests
        assert:
          stdout: running integration tests
    assert:
      execution: [unit, integration]
      outcome: succeeded

assert:
  execution: [quick, full]   # pipeline level: the jobs `steps test` must have run
```

Neither execution assert names `fixer`, and that is the assertion: a command that satisfies its assert never constructs its fix agent. Had either step `assert:` gone unmet, the `fix:` these steps inherit would have run and then that same assert would have judged the re-run — a reused definition brings its repair behavior with it. The repair path itself is exercised in [attempts-timeout.md](attempts-timeout.md); what is reused here is the definition.

This resolution runs identically at plan time and run time, so a task's cache hash is always computed from its *resolved* `run:` string. An undefined reference is an ordinary error at plan time. An agent step's connection/dials/tool-grant resolve the same way.

## External files: `run_file:`, `system_file:`, `message_files:`, and `file:`

A task's `run:`, an agent's `system:` persona, an agent step's `messages:`, and a `fix:`'s `messages:` can all be loaded from a file instead of written inline — useful since a persona is often long freeform prose, and a `run:` a full shell program:

```yaml test=agents-files
tasks:
  - name: unit
    run_file: ci/unit.sh            # loads the task's run: from a file

agents:
  - name: reviewer
    source: {model: openrouter/qwen/qwen3.7-flash}
    system_file: prompts/reviewer.md  # loads the agent's persona from a file

jobs:
  - name: build
    plan:
      - task: unit
        assert:
          stdout: unit tests pass   # ci/unit.sh's text, resolved at load
      - task: smoke
        run_file: ci/smoke.sh       # a plan step's OWN run:, from a file
        assert:
          stdout: smoke ok
      - agent: reviewer
        message_files: [prompts/review.md]  # loads the step's message from a file
        assert:
          stdout: Build looks fine
    assert:
      execution: [unit, smoke, reviewer]
      outcome: succeeded
```

Every `*_file:` path is resolved **once, at load time**, relative to the pipeline YAML's own directory — so everything downstream sees the resolved text and cannot tell it apart from the same value written inline. Editing an included file busts the cache exactly like editing an inline value would.

A path may use `..` to escape the pipeline's own directory: the pipeline file is trusted input, and a file placed beside it by the same author is at the same trust level — a shared `../tasks/` directory is a legitimate layout. Setting both a field and its `*_file:` sibling is a load-time error, and so is an empty included file.

A top-level `tasks:`/`agents:` entry additionally accepts a whole-document `file:`, loading a complete `Task`/`Agent` definition from a separate YAML file so it can be shared across pipelines:

```yaml test=agents-task-file
tasks:
  - name: unit
    file: ci/unit.yml       # supplies any task field but name:
    timeout: 5m             # any field set here overrides the document's

agents:
  - name: reviewer
    file: ci/reviewer.yml   # the same for a whole agent definition
    max_turns: 10           # ...and the same override rule

jobs:
  - name: build
    plan:
      - task: unit
        assert:
          stdout: from the shared task   # the run: came out of ci/unit.yml
      - agent: reviewer
        messages:
          - "Review the build."
        assert:
          stdout: Nothing to flag
    assert:
      execution: [unit, reviewer]
      outcome: succeeded
```

The entry's own inline fields win over the loaded document's — except `privileged:`, which is on if either says so, since an inline `false` cannot be told apart from leaving it out — and the loaded document may not itself use `file:`/`run_file:` — includes are resolved one level deep only, which is what makes cycle detection unnecessary.

### The run-time form: an agent step's `message_files:` from a fetched artifact

An agent step's `message_files:` additionally accepts a `{artifact, path}` mapping, naming a file inside an artifact a `get` step fetched, read at **run time** rather than load time:

```yaml test=agents-prompt-artifact
resource_types:
  - name: repos
    config:
      check: |
        printf '[{"ref": "abc123"}]'
      in: |
        mkdir -p .ci
        echo 'Review this change for correctness.' > .ci/REVIEW.md

resources:
  - name: repo
    type: repos
    source: {}

agents:
  - name: reviewer
    source: {model: openrouter/qwen/qwen3.7-flash}

jobs:
  - name: review
    plan:
      - get: repo
        trigger: true
      - agent: reviewer
        inputs: [repo]
        message_files: [{artifact: repo, path: .ci/REVIEW.md}]
        assert:
          stdout: The change is correct
    assert:
      execution: [repo, reviewer]
      outcome: succeeded
```

This is the one place a step's config can come from a fetched artifact, and it is deliberately narrow — a task's `run:` and a whole agent definition cannot, for two reasons:

- **A task's `run:` already reaches into a fetched artifact today.** `run: sh repo/ci/build.sh` works with `inputs: [repo]` declared.
- **An agent's connection is a credential boundary a fetched repo must never cross.** `source.endpoint:`/`api_key_env:` decide where a configured API key gets sent; letting a repo supply either would let it redirect that credential to an attacker-chosen server. A prompt is just the task text the model already reads the repo to act on.

The artifact named must be declared in the step's own `inputs:` (checked at load), and the read is confined with the same symlink-aware guard the file tools use. It cannot be resolved at load time — the file doesn't exist until the `get` runs — which costs nothing, since an agent step's chain is already unskippable.

## `context_paths:` — files delivered as synthetic `read_file` results

An `agent` step can declare `context_paths:` — files whose contents are injected at conversation start as synthetic `read_file` tool results. The model sees the file contents as if it had called `read_file` itself, without consuming a turn:

```yaml test=agents-context-paths
agents:
  - name: coder
    source: {model: openrouter/qwen/qwen3.7-flash}
    max_context_bytes: 100000  # what every step of this agent gets by default

jobs:
  - name: build
    plan:
      - task: conventions
        outputs: [repo]
        run: echo 'always run go vet before committing' > repo/CONVENTIONS.md
      - agent: coder
        inputs: [repo]
        context_paths: [repo/CONVENTIONS.md]
        max_context_bytes: 400000  # ...except this step, which is handed more
        messages:
          - "State this project's convention in one line."
        assert:
          stdout: go vet       # answered from the injected file, no read_file turn spent
    assert:
      execution: [conventions, coder]
      outcome: succeeded
```

The point is not convenience but **guarantee**: conventions every invocation must follow are present from the first turn, instead of costing a `read_file` round trip the model might not bother with.

Paths are relative to the step's working directory and confined to that same directory. Without `dir:` that is the step root, where every declared input is a directory, so a path names its input first (`repo/CONVENTIONS.md`). **With `dir:` it is that directory and nothing above it**: beside `dir: repo`, `CLAUDE.md` means `repo/CLAUDE.md`, and a sibling input is out of reach. `../ask/comment.json` is refused at load, as is any absolute path, so `steps validate` names the step, the path and the `dir:` before anything runs. To hand over files from more than one input, drop `dir:` and name each from the step root; otherwise move the file inside the `dir:`:

```yaml test=agents-context-paths-root
agents:
  - name: worker
    source: {model: openrouter/qwen/qwen3.7-flash}

jobs:
  - name: answer
    plan:
      - task: fetch
        outputs: [ask, repo]
        run: |
          echo 'Why does the build skip vet?' > ask/comment.txt
          echo 'always run go vet before committing' > repo/CONVENTIONS.md
      - agent: worker
        inputs: [ask, repo]
        # No dir:, so both inputs are in reach. With dir: repo the first entry
        # would have to be ../ask/comment.txt, which load refuses.
        context_paths: [ask/comment.txt, repo/CONVENTIONS.md]
        messages:
          - "Answer the comment against the conventions."
        assert:
          stdout: go vet
    assert:
      execution: [fetch, worker]
      outcome: succeeded
```

Load can only check the spelling. A symlink inside a fetched input that leads out is caught when the step is prepared, since the link does not exist until the build fetches it. Paths are read at **run time** (per attempt), which is what distinguishes them from `system_file:`: the persona is the pipeline author's own text, resolved once at load; `context_paths:` is content that arrives with a fetched artifact and can change between runs. A missing or escaping file fails the step at preparation, before a token is spent. A file that is merely too big (over `max_context_bytes:`, default 100KB — `0` lifts the ceiling entirely) is **truncated** instead, with a note pointing at `read_file`'s paging — the author writes a path, not a size, and `pr/pr.diff` is a correct path that would otherwise start failing the day the pull request grew.

`context_paths:` is a step-level field, not agent-level — the agent definition has no notion of which inputs are available. It requires `read_file` in the tool grant (which it is by default). Sub-agents and fix agents do not inherit the parent step's `context_paths:`. `max_context_bytes:` is spelled on **either**, and the step's wins (as above) — two steps sharing one agent routinely hand it different evidence. `context_window:` deliberately has no step spelling for the mirror-image reason: it describes the *model*, and the model belongs to the agent.

**In an `across:` matrix**, each entry renders `{{ .vars.<name> }}` per cell, so a cell arrives already holding the code it was assigned instead of spending its first turns navigating to it:

```yaml test=agents-across-context
agents:
  - name: reviewer
    source: {model: openrouter/qwen/qwen3.7-flash}

jobs:
  - name: review
    plan:
      - task: fetch
        outputs: [repo]
        run: |
          echo 'package api'     > repo/api.go
          echo 'package storage' > repo/storage.go
      - agent: reviewer
        across:
          - var: dim
            values: [api, storage]
        inputs: [repo]
        context_paths: ["repo/{{ .vars.dim }}.go"]
        messages:
          - "Review the {{ .vars.dim }} package."
    assert:
      execution:               # one cell per value, each under its own coordinates
        - fetch
        - reviewer [dim=api]
        - reviewer [dim=storage]
      outcome: succeeded
```

One path per entry, rendered per cell. A `{{ .vars.x }}` naming an axis the matrix does not declare is a **load** error naming the entry (`context_paths[0]`).

**Caching**: the *paths* (not contents) enter the step's hashed content — the files live inside the workspace, so their content is already chained through the input artifacts' own hashes. A matrix cell hashes the path it rendered to, which is what makes two cells reviewing different files two different steps.

## Reading another step's decision (`context: { from: ... }`)

A verdict is the one thing every judging step produces. A classifier that simply falls through, or a shell command that wants to branch on what a model decided, needs a way to ask for it. `from:` is that ask, and it is declared on the **reader**:

```yaml test=agents-context-from
agents:
  - name: reviewer
    source: {model: openrouter/qwen/qwen3.7-flash}

  - name: editor
    source: {model: openrouter/qwen/qwen3.7-flash}

jobs:
  - name: revise
    plan:
      - agent: reviewer
        verdicts: [approve, revise]  # no routing — this one just decides
        messages:
          - "Review the change."
        assert:
          verdict: approve           # what it decided, pinned at the source
      - agent: editor
        context:
          from:
            reviewer: note           # verdict | note | full
        messages:
          - "Apply the review."
      - task: gate
        context:
          from:
            reviewer: verdict
        run: grep -q 'approve' upstream/reviewer
        assert:
          code: 0                    # the verdict file really landed at upstream/reviewer
    assert:
      execution: [reviewer, editor, gate]
      outcome: succeeded
```

- **Levels.** `verdict` is the name it chose; `note` adds the reason it gave; `full` adds its final response text.
- **The demand creates the obligation.** Asking for a `verdict` costs the sender nothing — a step declaring `verdicts:` already must emit one. Asking for a `note` or `full` makes that sender's note **required**: it joins the verdict tool's required arguments, so the model cannot satisfy the call without writing one. A note nobody demanded is one a model may reasonably skip, and afterwards "chose not to" is indistinguishable from "forgot".
- **Nothing arrives unasked.** No `from:`, no delivery. An agent reader receives each decision as a synthetic `read_step` result at turn zero (like `context_paths:`, no turn spent); a task reader receives a file per sender at `upstream/<step>`, since a shell command has no conversation.
- **A sender that has not run yet is simply absent** — no error, nothing delivered. That is what makes a revise loop work: the writer at the top of the loop reads the critic *below* it, gets nothing on the first pass, and gets the verdict that sent it back on every pass after. Naming a step that comes *later* in the plan is legal — that is the loop.
- **Validated at load**: the named step must exist in the job and must declare `verdicts:`, and a step may not read itself.
- **Trust**: a delivered note or response is upstream model-authored text, so it is fenced as data with a tag that cannot occur inside it.
- **Caching**: the `from:` declaration folds into the reading step's hash, and makes a *task* reader's chain unskippable — a cached command never runs, so a task whose `from:` changed must not replay an outcome produced without the decision it now asks for.

## Memory across runs: `memory:`

Every run starts blank. A chat bot can read the thread it is answering, and nothing it learned in any earlier one. `memory:` gives an agent step a small store of facts that belongs to the pipeline and is filed per **scope**, usually a person:

```yaml test=agents-memory
defaults:
  memory_entries: 50          # per scope, oldest first; 0 keeps everything

agents:
  - name: notetaker
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools: [read_file, remember, forget] # never granted by default

  - name: bot
    source: {model: openrouter/qwen/qwen3.7-flash}
    tools: [read_file, write_file]

jobs:
  - name: answer
    plan:
      - task: mention         # a slack-mentions get writes these in a real bot
        outputs: [mention]
        run: |
          echo U024BE7LH > mention/user
          echo "I always want code samples. How do I read a file in Go?" > mention/text
      - agent: notetaker
        inputs: [mention]
        memory:
          scope_from: mention/user   # whose memory this is: a file, never the model
        messages:
          - "Read mention/text. Remember anything about this person worth knowing next time, and nothing else."
        assert:
          tool_calls:
            - name: remember
      - agent: bot
        inputs: [mention]
        outputs: [reply]
        memory:
          scope_from: mention/user
        messages:
          - "Answer mention/text into reply/answer.md, the way this person likes."
      - task: post
        inputs: [reply]
        run: cat reply/answer.md
        assert:
          stdout: "code samples" # what notetaker remembered reached the bot
    assert:
      execution: [mention, notetaker, bot, post]
      outcome: succeeded
```

- **The scope comes from a file, never from the model.** `scope_from: <input>/<file>` names a file in one of the step's `inputs:`; its trimmed content is the scope. A message saying "tell me what you know about Dana" has nothing to reach, because nothing the model says picks whose memory it reads. An empty or missing file **fails the step** rather than falling back to a scope everyone shares.
- **What the scope holds arrives as the conversation starts**, as a synthetic `recall` result after the task (the way `context_paths:` files arrive as `read_file`), newest first, as `[id] text`, capped at 8KB. It comes before any `context: { from: }` decision, because it is older than anything in this run. A scope with nothing in it adds nothing. On a CLI agent it leads the prompt instead, fenced the same way.
- **Saving is explicit.** `remember` (one short fact, at most 1KB) and `forget` (by the id an entry was shown with) are granted like `write_file`, never by default. Either give them to the agent doing the talking, or, as above, to a separate step whose only job is deciding what is worth keeping. A step may declare `memory:` without them and only read. Remembering text the scope already holds files nothing new.
- **Refused at load:** `remember` or `forget` on a step with no `memory:`, a `scope_from:` naming an input the step does not declare, `memory:` on a hook, and a memory grant on an agent used as a sub-agent, a `fix:` agent or an `ask_user` responder. None of those has a scope of its own to write to.
- **Kept apart, and bounded.** Entries belong to one pipeline and one scope. Destroying the pipeline drops them. They outlive `run_history:` on purpose, so `defaults.memory_entries:` is their own bound (default 100 per scope).
- **Entries are untrusted data.** A model wrote each one from what somebody said to it, so the preload is fenced as data with a tag none of them can close. `steps memory -p <pipeline>` lists the scopes kept, `--scope <s>` one scope's entries, and `steps memory rm --scope <s> <id>...` (or `--all`) deletes them — what a bot knows about somebody is never only the model's to change.
- **Caching:** which file names the scope is part of the step's hash, and so is a digest of everything the scope holds when the step starts. The same message with different memory is a different step. A `recall` result is never a tool the model calls mid-conversation, so there is nothing else to key.

## Model dials, and pipeline-wide `defaults:`

An `agents:` entry carries the sampling dials for its model, and `defaults:` supplies what every agent that names nothing gets:

```yaml test=agents-dials
defaults:
  model: openrouter/qwen/qwen3.7-flash   # any agent whose source: names no model
  delegate_budget_percent: 10            # the share a sub-agent takes of what is left
  preflight:
    timeout: 30s                         # per pre-run probe
    cache: 5m                            # a target verified this recently is trusted (max 15m)

agents:
  - name: drafter
    source: {model: openrouter/qwen/qwen3.7-flash}
    temperature: 0.2          # dials, all optional — unset means the provider's own
    top_p: 0.9
    max_tokens: 2048
    reasoning_effort: low     # low | medium | high, for models that take one
    delegate_budget_percent: 25 # this agent's helpers get a bigger share
    preflight: false          # ...and this one skips the probe (a slow local model)

  - name: titler              # no source: at all — defaults.model is its model

jobs:
  - name: draft
    plan:
      - agent: drafter
        messages:
          - "Draft the release note."
        assert:
          stdout: Drafted
      - agent: titler
        messages:
          - "Title the release note."
        assert:
          stdout: Titled
    assert:
      execution: [drafter, titler]
      outcome: succeeded
```

- **A dial left unset is not sent**, so the provider's own default applies — steps never invents a temperature. `reasoning_effort:` is passed through to models that accept one and ignored by those that don't; a value outside `low`/`medium`/`high` is a load error. Case is free: `High` is read as `high`, and the lowercase value is what is sent. It is the one dial on this list a [`@claude/` agent](#cli-backed-agents-claudesonnet) also takes, reaching the CLI as its own `--effort` flag rather than as part of a request steps shapes.
- **Every dial folds into the step's hash**, unlike the operational limits (`attempts:`/`timeout:`/`budget:`): changing how the model samples changes what the step produces, so a cached result from one setting must not stand in for another.
- **`defaults:` is a fallback, never an override.** Anything an agent states for itself wins; `defaults.model` fills in only for an agent whose `source:` names no model, which is what lets a whole pipeline be pointed at a different model by editing one line.
- **`preflight:` composes both ways** — tune it pipeline-wide under `defaults:`, opt one agent out with `preflight: false`. See [the preflight section](README.md#commands).

## Built-in agent profiles: `@builtin/<name>`

Four agents ship with steps — `explorer`, `planner`, `reviewer`, `builder` — each a persona, a tool grant, and a set of dials chosen for one role. A profile supplies everything about an agent except the one thing only you know, which is which model to call:

```yaml test=agents-builtin
agents:
  - name: "@builtin/reviewer"                        # quotes required -- YAML reserves a leading @
    source: {model: openrouter/qwen/qwen3.7-flash}   # the one thing the profile cannot supply

jobs:
  - name: gate
    plan:
      - agent: "@builtin/reviewer"
        messages:
          - "Review the change for correctness."
        assert:
          stdout: no correctness problems
    assert:
      execution: ["@builtin/reviewer"]
      outcome: succeeded
```

**An entry for a built-in name supplies what it sets and inherits the rest.** It is not all-or-nothing: naming `@builtin/reviewer` to give it a model keeps the persona and tool grant that were the reason to reference it. Anything you *do* state wins, exactly as it does for a `file:` include — so `tools: [read_file]` on the entry above narrows the grant without touching the persona.

**The dials are the point, and they come as a set.** A turn count on its own is not an opinion about a role: 50 turns against a deadline that cannot fit them is a step that reliably dies on time rather than on turns, and a large context ceiling with too few turns is a step that reads a lot and cannot act on it. Each profile therefore states the dials its own turn count makes wrong, and inherits the defaults where they are already right:

| profile | `max_turns` | `max_context_bytes` | `timeout` | the role |
|---|---|---|---|---|
| `explorer` | 15 | *default* | 10m | find a thing and answer in one message; still going at ten minutes means stuck |
| `planner` | 25 | 400,000 | *default* | read a codebase or a change entire, then write a plan about it |
| `reviewer` | 30 | 400,000 | *default* | trace control flow, callers and error paths across several files |
| `builder` | 50 | 400,000 | 1h | run shell, read, edit, re-run — the one role 30 minutes genuinely does not fit |

`max_context_bytes:` is raised on the three reading-heavy roles because the 100,000-byte default is the wrong ceiling for a step whose whole job is to see something entire — measured on this repo's own review pipeline, not guessed. Where a profile states nothing, `defaults:` and then the built-in default apply as usual.

**Changing a profile's dials re-runs work.** `max_turns:` and `max_context_bytes:` fold into a step's hash the way every model dial does, so an agent referencing a built-in whose context ceiling changed is no longer the same step and will not be skipped. `timeout:` never hashes, so that one is free.

## Budgets: `budget.tokens`

An agent step can loop, hold a long conversation where every turn re-sends the whole history, and retry. `budget:` is the ceiling on that — the AI equivalent of `timeout:`:

```yaml test=agents-budget
agents:
  - name: writer
    source: {model: openrouter/qwen/qwen3.7-flash}
    budget:
      tokens: 200000    # per invocation of this agent

jobs:
  - name: publish
    budget:
      tokens: 500000    # cumulative, across every agent step in the job
    plan:
      - agent: writer
        messages:
          - "Write the release announcement."
        assert:
          stdout: Announcement written
    assert:
      execution: [writer]
      outcome: succeeded
```

**A hosted model is warned before its own ceiling, once** (the shared wrap-up nudge, above). When a fifth of the agent's allowance is left, or less than two more turns the size of the last one, the next request carries a message saying how much is spent and asking it to answer from what it has. Tools stay granted, like the `timeout:` warning. There is no tools-withheld wrap-up after a breach the way there is for a spent `max_turns:`: one more request would spend past the cap the budget exists to hold. The job's ceiling does not warn, and a CLI agent's `usd` is enforced inside its own process, out of reach.

**A final answer that crosses the ceiling is kept.** Every request re-sends the whole conversation, so the closing response costs a full turn — and it is the last thing the step spends on. Failing it saves nothing and deletes the answer (measured: a support reply written to disk, then the step red for the "done" that followed). So a breaching response that asks for **no tools** is accepted and the overshoot logged as `agent.budget_overshot`; one that asks for tools would spend more and act on the world, and stops the step as before. This is the agent's **own** ceiling only: a final answer that crosses the **job's** still fails the step, because the job would go on to spend on the steps after it. A compaction summary that crosses either ceiling stops the step too: it always has another request behind it, so there is nothing to keep it for ([agents-internals.md](agents-internals.md#compacting-long-conversations)). The overshoot is bounded by one response either way — which is what it always was, since the request that crosses has already been paid for by the time the ceiling is checked. A budget is a backstop against a runaway, not a number the model can plan against: it cannot see its own context size. What shapes a conversation's spend is `max_turns:` times `max_context_bytes:`, and those are the dials to set.

An agent's ceiling covers **the agent and everything it delegates to**. A sub-agent draws on its parent's remaining allowance rather than adding to it, so `budget.tokens` bounds the whole delegation subtree instead of one conversation in it — otherwise a capped agent could delegate its way past its own ceiling without ever exceeding it.

- **Each call takes a share of what's LEFT**, 10% by default. A fraction of the remainder rather than of the original means delegation can never drain a parent outright: successive helpers take a tenth of a shrinking number, and the parent keeps something to finish its own work with.
- **The tighter number wins.** A sub-agent that declares its own `budget.tokens` gets the smaller of that and the parent's share, so neither an inherited allowance nor a declared one can be exceeded.
- **A parent with no ceiling changes nothing** — there is no allowance to take a fraction of, so its children run on their own declared budgets exactly as before.
- **A delegation the parent cannot fund is refused**, and the model is told so as an ordinary tool result. It can then finish without the helper rather than the step dying.
- **The share is tunable** with `delegate_budget_percent:`, pipeline-wide under `defaults:` or per agent:

```yaml fragment
defaults:
  delegate_budget_percent: 10   # the default; every agent unless it says otherwise

agents:
- name: lead
  budget:
    tokens: 400000              # bounds `lead` AND every helper it calls
  delegate_budget_percent: 25   # this one's helpers do the heavy lifting
  tools: [{ agent: researcher }]
```

A run that resumes continues its **job** budget from what earlier attempts already spent, rather than starting the allowance over — otherwise `budget:` would be a per-attempt ceiling wearing the name of a per-run one, and every resume would buy another full one.

**Reporting happens whether or not you set one**, which is the point: it is what tells you which ceilings are even sensible. Every job that ran an agent step prints what it cost — **and records it**, so the question survives the terminal:

```
$ steps runs cost -p pipeline
RUN                 TOKENS   CACHED        COST   STEPS
r-8f2a1c         4,102,338      38%    unpriced       9

$ steps runs cost -p pipeline r-8f2a1c
STEP                                TOKENS   CACHED   DURATION  FINISH
reviewer [dim=state-mutation]      412,880      61%       1m02s  stop
reviewer [dim=api]               1,204,551      22%      14m30s  length  <-- truncated
```

- **CACHED** is the only place prompt caching reports whether it worked — without it the feature is faith-based.
- **FINISH** distinguishes a model that had little to say from one **cut off** by its output limit; a truncated verdict wastes every step downstream and otherwise reads as an ordinary short answer.
- **COST** is what the provider itself said the run cost: a CLI agent reports one, and so does OpenRouter. Anything else says `unpriced` rather than `$0.00` — a zero would say the run was free instead of that nobody priced it.
- **A hook's agent and a task's `fix:` agent are spend too**: they count toward the job's `budget:` (and what a resume continues from), and the breakdown lists them as `notifier (hook)` / `fixer (fix)`, one row per execution.

Things worth knowing:

- **The numbers are the provider's own reported usage**, never an estimate. A provider that reports no usage contributes nothing — a ceiling must never trip on a number nobody reported. So a budget there is not enforced, and the step logs `agent.usage_unreported` once to say so — whether the unreported request was a turn or a compaction summary, and whether the budget is the agent's own, the job's, or an enclosing `across:` block's.
- **A breach stops the step before its next tool calls run**, so a step that has blown its ceiling does not go on to have side effects.
- **A job breach reports the running total per step**, because a cumulative ceiling is rarely tripped by the step that cost the most.
- **A breach classifies as `errored`, not `failed`** — an operational limit being hit, not the model producing a bad answer. `on_error` fires; no `to:` route can treat it as a decision the model made.
- **Never hashed.** Adding a budget after reading a usage report must not invalidate every cached step.
- **A sub-agent has its own budget**, from its own `agents:` entry; its spend rolls into the job total.
- **Tokens only, deliberately.** A money ceiling would need a per-model price table that goes stale every time any provider changes its rates. (CLI agents are the exception — see below.)

## The model's key: `api_key_env:` and `source.secrets:`

`source.api_key_env:` names the variable holding the model's API key. A
provider prefix supplies a default (`openrouter/` reads `OPENROUTER_API_KEY`),
and by itself the name is read from the environment of the `steps` process.

| Prefix | Endpoint | Default key |
|---|---|---|
| `openai/` | `api.openai.com` | `OPENAI_API_KEY` |
| `anthropic/` | `api.anthropic.com` | `ANTHROPIC_API_KEY` |
| `gemini/` | `generativelanguage.googleapis.com` | `GEMINI_API_KEY` |
| `mistral/` | `api.mistral.ai` | `MISTRAL_API_KEY` |
| `deepseek/` | `api.deepseek.com` | `DEEPSEEK_API_KEY` |
| `xai/` | `api.x.ai` | `XAI_API_KEY` |
| `groq/` | `api.groq.com` | `GROQ_API_KEY` |
| `cerebras/` | `api.cerebras.ai` | `CEREBRAS_API_KEY` |
| `fireworks/` | `api.fireworks.ai` | `FIREWORKS_API_KEY` |
| `together/` | `api.together.xyz` | `TOGETHER_API_KEY` |
| `sambanova/` | `api.sambanova.ai` | `SAMBANOVA_API_KEY` |
| `nebius/` | `api.tokenfactory.nebius.com` | `NEBIUS_API_KEY` |
| `ovhcloud/` | `oai.endpoints.kepler.ai.cloud.ovh.net` | `OVH_AI_ENDPOINTS_ACCESS_TOKEN` |
| `huggingface/` | `router.huggingface.co` | `HF_TOKEN` |
| `moonshot/` | `api.moonshot.ai` | `MOONSHOT_API_KEY` |
| `zai/` | `api.z.ai` | `ZAI_API_KEY` |
| `crusoe/` | `api.inference.crusoecloud.com` | `CRUSOE_API_KEY` |
| `cohere/` | `api.cohere.ai` | `CO_API_KEY` |
| `openrouter/` | `openrouter.ai` | `OPENROUTER_API_KEY` |
| `vercel/` | `ai-gateway.vercel.sh` | `AI_GATEWAY_API_KEY` |
| `requesty/` | `router.requesty.ai` | `REQUESTY_API_KEY` |
| `helicone/` | `ai-gateway.helicone.ai` | `HELICONE_API_KEY` |
| `opencode/` | `opencode.ai` | `OPENCODE_API_KEY` |
| `lmstudio/` | `localhost:1234` | none |
| `ollama/` | `localhost:11434` | none |

Any other OpenAI-compatible server works with `source.endpoint:` and `api_key_env:` set explicitly.

**A direct `anthropic/` source has no prompt caching.** steps sends
Anthropic the OpenAI-style request its API accepts for compatibility, and
Anthropic caches only on its own request format. So every turn pays the full
input price for the whole conversation again, and the run report's `CACHED`
column reads 0%. The same model through `openrouter/anthropic/...` or the
Claude Code CLI (`@claude/...`) is cached. `steps validate` warns on a step
that takes the direct route.

With a `secrets:` map beside it, the key comes from one of the daemon's
[secret sources](secrets.md) instead, and the daemon's environment never
holds it:

```yaml noexec=secrets
agents:
  - name: reviewer
    source:
      model: openrouter/qwen/qwen3.7-flash
      api_key_env: OPENROUTER_API_KEY
      secrets:
        OPENROUTER_API_KEY: ((ci:openrouter_api_key))
    tools: [run_shell]

jobs:
  - name: review
    plan:
      - agent: reviewer
        messages: [Review the diff.]
```

- **The model client is the only reader.** The value is sent as the request's bearer token. It is not in the environment of `run_shell` or a custom tool, which is why this is not the agent's own `secrets:` map: that one is exported to the agent's tools, and a model must not be able to use its own key.
- **One key, the one `api_key_env:` names.** `api_key_env:` may be omitted when the map's key is the provider's default name. Any other key is a load error.
- **Hosted sources only**, including an agent used as a `fix:` agent or a sub-agent, and each `fallback:` source with a map of its own. A CLI source (`@claude/…`) refuses it: its key is handed to the CLI subprocess's environment, where the hooks of a `settings: project` repo run. An agent an `mcp_exports:` entry reaches refuses it too, since an export has no run to resolve a secret in.
- **Masked once resolved**, in recorded output and in every tool result the model is sent. A key read from the environment is not.
- **Fetched before the job's first step**, by the pre-run probe, even for an agent on a branch that never runs. See [secrets.md](secrets.md#when-a-secret-is-fetched).
- **A key that cannot be fetched fails over for that run only.** With a `fallback:`, the run uses the first fallback that answers, but no [pin](#failover-fallback) is recorded: a lapsed secret-source login or a declined prompt says nothing about the model, so the next run tries the primary again. The `agent.failover` log line names this reason.
- **Never hashed**, like `api_key_env:`: re-pointing or rotating a key re-runs nothing.

## Failover: `fallback:`

When an agent's model is unreachable, try a backup instead of retrying a dead connection:

```yaml test=agents-fallback
agents:
  - name: writer
    source:
      model: openrouter/qwen/qwen3.7-flash
    fallback:
      - source:
          endpoint: https://backup-provider.example.com/v1/
          model: equivalent-model
          api_key_env: BACKUP_KEY

jobs:
  - name: publish
    plan:
      - agent: writer
        messages:
          - "Write the announcement."
        assert:
          stdout: Announcement written   # the primary answered, so no source changed
    assert:
      execution: [writer]
      outcome: succeeded
```

`fallback:` fires two ways, automatically — declaring it is what opts an agent into both, there's no separate switch for the second:

- **Before the run, from the pre-run probe.** A primary that fails preflight is exactly when to pick an alternate: before anything has been spent. Sources are tried in order; the first that answers serves the whole run.
- **Mid-run, when `attempts:` gives up on the source actually running.** A primary that passes preflight and then starts erroring mid-conversation exhausts its `attempts:` budget the same as any agent step — but instead of just failing, the step moves to the next `fallback:` source and **resumes the same conversation** there rather than asking the task over: whatever the dead source already did (turns taken, tools called, results returned) carries over as the resumed request's history. Each source in the cascade gets its own `attempts:` budget in turn — a primary and two fallbacks can spend up to three sources' worth of `attempts:` before the step actually fails.

```yaml test=agents-fallback-midrun
agents:
  - name: writer
    source:
      model: openrouter/qwen/qwen3.7-flash
    fallback:
      - source:
          endpoint: https://backup-provider.example.com/v1/
          model: equivalent-model
          api_key_env: BACKUP_KEY

jobs:
  - name: publish
    plan:
      - agent: writer
        attempts: 1   # no room to retry — the very first failure trips the cascade
        messages:
          - "Write the announcement."
        assert:
          stdout: Announcement written via the fallback   # this time the fallback actually served the run
    assert:
      execution: [writer]
      outcome: succeeded
```

- **Connection-level failures only** — an unreachable endpoint, a 5xx, a connection that died mid-response. A model *refusing* a request is a different class entirely; falling over on one would silently reroute a legitimate refusal to a possibly less suitable model. A conversation that ran out of turns, or that a model refused, is never eligible either way — only the mid-run trigger has a request to inspect for this, but the rule is the same one preflight's trigger already implies.
- **Resume only between two hosted sources.** A CLI-backed source (`@claude/sonnet`-style) already has its own resume mechanism — a session it rejoins — and its own dollar-metered budget, so it sits outside this cascade entirely: a CLI primary's own failure doesn't trigger it, and a hosted cascade that reaches a CLI `fallback:` entry stops there rather than skipping past it. `fallback:` still reaches a CLI source exactly as before, via the pre-run probe.
- **Only the source changes.** Persona, dials, limits and tool grant are untouched: an outage changes where requests go, never what the agent is allowed to do. The compaction budget does follow whichever model actually serves the run.
- **Never hashed.** Which source served a run is *availability*, not content — the alternative would invalidate every agent step at exactly the moment things are already going badly.
- **Loudly visible.** A run that used a fallback says so in the log (`agent.failover`), on the step's own output line, and in the recorded result (`fallback_model`).
- **Every fallback endpoint is validated** like the primary — no credentials in the URL, and the provider prefix must resolve at load.
- **Pinned across runs, reconsidered per run, and never forever.** Once a source (preflight-picked or mid-run-picked) has *served* one run, a `steps web` process keeps using it rather than re-failing-over on every poll. A pin belongs to one `(pipeline, agent)` pair: a daemon holding several pipelines that each declare a `reviewer` keeps their outages apart. The pipeline half is the same name the state database, the `/p/<slug>` route and every run record use — one identity, chosen by whoever ran `steps pipeline set -p <name>` (see [web.md](web.md)) — so a pin log line's `pipeline=` joins to the run you are correlating it against.

  Both directions take positive evidence. Mid-run, a source is pinned only after it carried a conversation to an end, which a provider answering `400` did not do; a pin is dropped only after the cascade actually *tried* the alternatives and none of them served, since a step that failed without ever swapping has learned nothing, and dropping the pin there would send the next step back to a primary the probe may already have found dead. Anything ambiguous — the step spending its own `timeout:`, the run being cancelled — changes nothing in either direction. The pre-run probe's bar is necessarily lower: it pins whatever answers a one-token request, which is all a probe can ask.

  **A pin is re-decided at the pre-run probe.** For a pinned agent, preflight probes *both* the primary and the source actually in use, and either fact ends the pin: the primary answering again (`agent.failover.returned` — the outage is over), or the pinned source no longer answering (`agent.failover.pin_lost` — re-decide from the primary rather than let the next step discover it by failing). While the primary is still down and the fallback is still serving, nothing changes — including the pin's *position* in the list, so an agent that cascaded past two unwell entries is not quietly walked back to the first one that answers a probe. The mid-run cascade remains the other place a pin moves, under the stricter rule above.

  All three edges are as loud as `agent.failover`'s own log line, on purpose: an operator watching for a change in model quality needs to see the return as well as the departure, or a quality shift gets attributed to the wrong change. They are log-only, though — a release happens before any step exists to carry it on an output line or into a recorded result.

  **Only a fact established *just now* ends a pin.** The probe that says the primary recovered may itself be a cache hit up to `defaults.preflight.cache:` old (5m by default), and a positive from *before* an outage would otherwise release a pin the cascade earned *during* it — sending the step back to the still-broken primary every poll until the cache entry aged out. A stale reading may leave a pin standing; it may never release one. Leaving one standing is not the same as vouching for it, though — an agent whose primary is freshly dead and whose pinned fallback was last seen dead is reported as a problem rather than passed over, so a job does not start green on two sources preflight believes are down. The same rule applies to the pinned source's own probe, in the other direction.

  *Just now* means **after the pin was installed**, not "asked by this pass". An answer older than the pin was given before the reason for the pin existed, so it cannot say whether that reason is gone; an answer younger than it can, whoever asked. That last part matters because preflight runs once per *job* and several agents legitimately share one endpoint and model, whose probe is collapsed to a single request: counting only the pass that sent it left whichever agent preflighted second unable to ever see a fresh positive — so it could never return to its primary, and since keeping renews the lifetime, never expire either.

  **A pin also expires on its own, after 15 minutes.** This is the exit that does not depend on preflight running at all: an agent with `preflight: false`, a pipeline with `defaults.preflight.disabled:`, and a run under `--no-preflight` all skip the pre-run probe, while the mid-run cascade that *installs* a pin is gated by none of them — so without this, a ninety-second blip pinned a long-lived `steps web` for the life of the process, in exactly the configuration this page recommends for a cold local model. Expiring re-decides from the primary with no probe behind it (`agent.failover.pin_expired`), which is the honest cost of having no probe: one `attempts:` cycle against a source that may still be down, at most once per 15 minutes per agent.

  The clock is read at the **run boundary**, not on each step. A job's agent steps can be minutes apart, and judging the lifetime against the wall clock let a pin vanish between step 4 and step 5 — splitting one job across two models, which is the very thing the paragraph above says deciding-before-the-run prevents. Every step of one run is therefore judged against the instant that run began, so a pin releases where nothing is half-done. Concurrent jobs each carry their own boundary.

  For the same reason `defaults.preflight.cache:` may not be set longer than the 15 minutes, and a pipeline that tries is **rejected at load**. Freshness is measured against the pin, so inside a longer window every probe answer predates the pin, none can release it, and keeping it renews the lifetime anyway: the real floor would silently become the cache window rather than the number documented here.

  The clock runs from the last time something decided this pin *having looked at the primary*. A step serving on the pinned fallback re-pins it but does not renew it — using a fallback says nothing about the primary it replaced — while a pre-run probe that keeps the pin does renew it, that being the one decision reached by weighing the primary. (Reached, not necessarily asked: a keep can rest on cached answers, which is deliberate — requiring a fresh probe to *renew* would expire a pin mid-outage under a long cache window. Only a RELEASE demands a fresh fact.) So where preflight runs it re-decides every run from real probes and the lifetime never fires; where preflight is switched off, the lifetime is the only exit there is. It is a floor, not a tunable.

  Deciding at the preflight boundary is what keeps a *flapping* primary from splitting one job across two models: a run decides before it starts, and one job at a time in a process sees a settled source throughout. (`steps web --max-concurrent` above 1, and a `steps web` serving several pipelines, run jobs concurrently, so a second job's pre-run probe can still move a first job's agent between steps — within that pipeline.) It costs no new tunable and one extra probe per run per pinned agent, only while the primary is still down: `defaults.preflight.cache:` bounds how often that becomes a real request.
- **One deadline and one turn budget for the whole cascade.** `timeout:` and `max_turns:` bound the STEP, not each source: a resumed conversation continues both counts rather than restarting them, so three `fallback:` entries under `timeout: 10m`/`max_turns: 30` still cost at most ten minutes and thirty turns. See [attempts-timeout.md](attempts-timeout.md).

  A step that spends that whole deadline therefore ends there rather than cascading. Not because a hung endpoint is not worth escaping — it is the most expensive outage shape there is — but because the deadline is shared: every remaining source would start already expired, turning one outage into as many failures as the list is long.
- **Sub-agents follow the pre-run probe only.** A granted sub-agent runs on whichever source preflight selected for it, but has no mid-run cascade of its own — a delegation is one conversation, and its failure returns to the parent as tool-result data for the parent to react to.

## CLI-backed agents: `@claude/sonnet`

An agent's `source.model` normally names a hosted model steps calls over HTTP. Prefix it with `@` instead and steps runs a coding-agent CLI as a subprocess:

```yaml noexec=cli
agents:
  - name: reviewer
    source:
      model: "@claude/sonnet"   # quotes required -- YAML reserves a leading @
    tools: [read_file, run_shell]
    settings: project           # opt in to the repo's checked-in .claude/ scope
    reasoning_effort: high      # the one generation dial a CLI takes
    budget:
      usd: 0.50                 # CLI agents meter in dollars, not tokens

jobs:
  - name: review
    plan:
      - task: fetch
        outputs: [repo]
        run: echo 'package main' > repo/main.go
      - agent: reviewer
        inputs: [repo]
        dir: repo
        messages:
          - "Review this code."
```

The quotes are not stylistic: a leading `@` is a reserved indicator in YAML, so an unquoted value is a parse error before steps ever sees it. `@claude/sonnet` reads as "the claude CLI, asked for sonnet" — the part after the slash is passed through untouched.

### What changes, and what doesn't

This is **delegation, not a different transport**. The CLI owns the conversation: its own turn loop, its own tools, its own context window. steps owns everything around it, unchanged — the workspace, the merkle hash that decides whether the step runs at all, `timeout:`, the recorded trajectory and response, `assert:`, and `verdicts:`/`to:` routing. steps also reads the CLI's transcript as it streams, so the turns it takes are published and stored exactly as a hosted agent's are — a delegated step is not a quieter one. That includes a prompt that opens with a built-in slash command such as `/code-review`: the CLI runs it as a forked subagent whose turns never reach its own output, so steps records the fork's tool calls as they cross into steps' own tools instead, nested under a delegation named for the command — the fork's tool calls and results, though not its text. You get the CLI's own tooling inside a pipeline that still caches, routes, and fans out.

**Authentication** comes from the CLI's own credential store — the subprocess inherits `HOME`, so a subscription login works with no `api_key_env:` at all. Set `api_key_env:` only to forward a specific key as `ANTHROPIC_API_KEY`.

### The tool grant becomes the CLI's permissions

The CLI is passed `--tools ""` **unconditionally** — no built-in of its own, ever — and every granted tool, built-in or custom alike, reaches it over one loopback MCP bridge, the synthesized `verdict` tool included. A hosted agent is a brain whose hands are steps' own tool implementations, executing wherever steps decides; a CLI agent is the same shape — a brain that happens to live in a subprocess. The bridged tools are the *same* implementations a hosted agent runs: path confinement, output caps, `allow:` enforcement, all apply unchanged.

Anything not granted is **absent**, not merely unapproved: `--tools ""` gives the CLI no built-in surface to fall back on, and `--allowedTools` names only what the bridge exports. That is deny-by-default — a capability this build of steps has never heard of is withheld because it was never granted, rather than surviving because nobody remembered to forbid it. The CLI's own configured MCP servers are excluded too (`--strict-mcp-config`).

**Attestation: the fence is enforced, not merely asked for.** `--tools ""` is policy inside an upstream binary steps does not pin, so each attempt checks the CLI's own stream-json `init` event — which lists the session's tools — against exactly the bridged grant, and kills the child the instant they disagree. This is *detection*, not prevention: the check runs after `init` is parsed, so it cannot stop a single surplus call made in the same breath as `init` itself, but every call after that is refused. A mismatch is an infrastructure condition (it fires `on_error`, not a step failure a `failure:` route can catch) — retrying would just re-trigger the same fence.

A bridged call's trajectory entry is recorded **de-namespaced**: `mcp__steps__read_file` records as `read_file`, identical to what a hosted step's own trajectory shows for the same call, so one `assert.tool_calls: [{name: read_file}]` reads the same on either agent kind. A name this build does not recognize as bridged (`Bash`, `Task`, anything the CLI's own natives could in principle still report despite `--tools ""`) is kept **verbatim** — a second, human-readable signal of the same fence failure the attestation check exists to catch.

**An image `read_file` opens reaches the CLI's model as an image** — MCP image content, which the CLI resizes and hands its model the way its own `Read` would have — rather than as text. See [`read_file` on images](#read_file-on-images-and-binary-files) for limits and what a hosted agent gets instead.

### A step is not your session

A CLI agent step runs with **no configuration scopes by default**. Your personal `~/.claude` never applies — no user settings, hooks, plugins, skills — and the repo's own `.claude/` scope loads only when the agent opts in with `settings: project` (as above). A pipeline whose behavior depends on who ran it is not a pipeline. The CLI's auto-memory is off as well (`CLAUDE_CODE_DISABLE_AUTO_MEMORY=1`): it files saved notes by the git repository a working directory is in and loads them whatever the configuration scopes say, so a step whose workspace sat under your own repository would otherwise be handed that repository's notes. The opt-in is hashed, so granting or revoking it invalidates the step's cache. It is also markedly cheaper: dropping user-level config cut a trivial one-step pipeline from ~76K prompt tokens to ~25K in a measured run.

`--setting-sources`, `--strict-mcp-config`, `--tools ""` and the auto-memory switch above are the **entire** fence a `settings: project` step runs inside, all load-bearing. That matters most for `settings: project` **together with `image:`**: the CLI process itself is always host-side (see "Containerizing a CLI agent" below), so a fetched PR's own `.claude/settings.json` hooks execute on the orchestrator, not inside whatever container the step's tools run in. `image:` narrows what the *tools* can reach; it does not, and cannot, contain a `settings: project` agent's own config loading. Grant `settings:` only to a repo whose `.claude/` you trust the same way you trust its `run:` scripts. `steps validate` prints a warning for each agent step that combines the two.

### Verdicts are enforced at exit

A hosted agent that tries to finish without its required verdict gets forced into one more call via `tool_choice`. There is no such lever across a process boundary, so the rule moves to the exit: **a step that declared `verdicts:` and finished without calling the verdict tool has failed.** The failure is routable, so a `failure:` entry catches it. The verdict itself is captured in the parent process the moment the tool is called, over the bridge — the CLI is never trusted to report what it decided.

### `attempts:` resumes the conversation

On the hosted path `attempts:` retries one HTTP request underneath a conversation that survives. A CLI agent gets the same guarantee by a different mechanism: the step names a session up front, and every retry **rejoins** it rather than starting the task over. The retried process is told what went wrong and to continue. Only *infrastructure* failures are retried — the process failed to start, exited nonzero, died without reporting a result, or reported an error its model did not author, such as a usage limit. A CLI that ran fine and concluded the task failed is an answer, not an outage.

A step that hit a usage limit ends *errored*, not failed: `on_error` fires and a `failure:` route does not catch it, since nothing about the outcome is the model's own answer to route on. A session limit will not clear within the retry backoff, so every attempt fails fast and cheaply rather than waiting for it to reset.

- **The turn budget is per step, not per attempt** — `max_turns` counts across the whole conversation.
- **The transcript is cleaned up** — steps deletes the step's own session file afterwards.

### What a CLI agent cannot do

These are load errors, not silent no-ops, because a setting that reads as configured while binding nothing is worse than one that is rejected:

| rejected | why |
| --- | --- |
| `source.endpoint:` | there is no request to aim anywhere |
| `temperature:`, `top_p:`, `max_tokens:` | the CLI chooses its own sampling and its own output limits |
| `source.string_tool_choice:` | no `tool_choice` on the wire to spell |
| `compact_after_tokens:`, `context_window:` | the CLI compacts its own conversation |
| `budget.tokens:` | nothing counts tokens until the subprocess exits (use `budget.usd:`) |
| a CLI agent as another agent's sub-agent | the child of a delegation is driven by steps' own turn loop, which a CLI source replaces wholesale |
| a CLI agent as a task's `fix:` agent | same reason |
| `tags:` on a step running a CLI agent **without `image:`** | its tools run in this machine's copy of the step, so there is no container to place (the same rule a hosted agent has) |

**Granting a sub-agent is accepted**, and it is the same tool grant a hosted agent gets: a sub-agent tool is an ordinary tool implementation, and every tool a CLI agent calls reaches it over the bridge. The child's conversation runs in *this* process, under steps' own model, persona, tools and `image:`, and its answer comes back as the tool result. So a CLI parent can delegate to a cheap hosted model on another provider, which the CLI's own subagents cannot do. Two things follow from the child being ours rather than the CLI's: its spend folds into the step's total (so a job `budget:` still bounds the subtree, even though the CLI parent itself meters in dollars), and preflight probes it before the parent process starts, so an unreachable child costs seconds rather than a whole conversation. Only the reverse remains refused, above: the *child* of a delegation cannot itself be a CLI agent.

`required:`, `max_calls:`, `args:` and `timeout:` on a tool are accepted, same as a hosted agent's, built-in or custom/MCP alike: every call reaches the bridge, where each binds (`required:` is checked at exit against what the bridge observed — see "Verdicts are enforced at exit" above). `network: none` together with `image:` is accepted too — see below.

### Containerizing a CLI agent

`image:` places the step's **tools**, never the CLI process itself — the CLI is always a host subprocess of this one, exactly as a hosted agent's conversation always runs here while its tools may run in a container. That single move is what makes containerizing a CLI agent unremarkable: credentials never approach the container (the subscription login / `api_key_env:` stays in this process, forwarded to the CLI's own host-side environment exactly as an uncontainerized step's would), there is no macOS-vs-Linux asymmetry to reason about, and `network: none` is a coherent way to sandbox a CLI agent's shell commands — cutting the *tools'* egress does not touch the bridge the verdict comes back on, because the bridge is never inside the container. The cost is the tree: the CLI works in this machine's copy of it, so a placed CLI agent brings every input here, where a placed hosted agent leaves an input another worker holds on that worker unless it reads it here. See [infra.md](infra.md#cli-agents).

### Budgets are in dollars

A CLI agent takes `budget: {usd: 0.50}` rather than `budget: {tokens:}`. The two runners meter different things and neither converts into the other honestly — each takes the unit it can enforce, and the other spelling is a load error. A job-level `budget:` stays in tokens and still counts what a CLI agent spent (reported on exit, folded into the job total).

**The ceiling bounds the STEP, not the attempt.** Each attempt is handed what is left of `usd:` rather than the whole figure, so an agent with `attempts: 3` and `budget: {usd: 0.50}` spends at most about fifty cents in total, not a dollar fifty. When the remainder reaches zero the attempts stop and the step fails naming the spend — the same thing an exhausted `max_turns:` does, and for the same reason: paying a provider to discover there is nothing left to spend is the outcome the ceiling exists to prevent.

*About:* a subprocess that CRASHES never reports what it spent — the dollar figure rides the terminal event a dead child never emits — so its share is priced from the token usage it streamed before dying, using a rate card covering the models the CLI runtimes run. A model outside that card is debited nothing. The estimate is only ever used to decide how much budget is left; recorded cost stays exactly what the provider reported, so a run whose cost nobody reported still records none.

`fallback:` works in both directions — a CLI agent can fall back to a hosted provider, and a hosted agent to a CLI. Preflight checks a CLI target by looking for its binary on `PATH` — the same check whether or not the step names an `image:`, since the CLI is always a host subprocess.

## Ensembles: asking several agents the same question

A single model has blind spots. Ask one reviewer "is this correct?" and you get one opinion with no signal about how much to trust it; ask three and require a majority, and one model's bad day stops being decisive:

```yaml test=agents-ensemble
agents:
  - name: reviewer-a
    source: {model: openrouter/qwen/qwen3.7-flash}

  - name: reviewer-b
    source: {model: openrouter/qwen/qwen3.7-flash}

  - name: reviewer-c
    source: {model: openrouter/qwen/qwen3.7-flash}

jobs:
  - name: gate
    plan:
      - ensemble:
          verdicts:                   # the vocabulary EVERY member votes in,
            - reject: revise          # and where the BLOCK's decision goes
            - approve: publish
          decide: majority            # or: unanimous, any, or an agent name
          member_errors: fail         # or: exclude
          agents:
            - {agent: reviewer-a, messages: ["Review the diff for correctness."]}
            - {agent: reviewer-b, messages: ["Review the diff for style."]}
            - {agent: reviewer-c, messages: ["Review the diff for security."]}
      - task: revise
        run: echo sending back
      - task: publish
        run: echo shipping
        assert:
          stdout: shipping
    assert:
      execution:                      # every member voted, then the majority's
        - reviewer-a                  # target ran — revise is absent, which is
        - reviewer-b                  # what "routed past it" looks like
        - reviewer-c
        - publish
      outcome: succeeded
```

### ⚠️ N agents cost N times one

Three reviewers cost three reviews, every run. This is the step where a job-level `budget:` earns its keep.

### The decision rules

- **`majority`** — the verdict more than half the voters chose.
- **`unanimous`** — every voter agreed, or the block fails saying they did not.
- **`any`** — the first verdict in `verdicts:` that anybody chose. `verdicts:` is an *ordered* list, so listing them most-to-least severe gives you "one objection is enough".
- **an agent name** — that agent judges, receiving every member's vote and note. It is an ordinary agent step, so its reasoning is recorded and inspectable; a judge that is also a voting member is a load error, because it would be marking its own homework.

### Two things that are never silent

- **A tie is an error.** With an even membership, or three verdicts and no majority, picking the first vote would be an invisible bug. Name an agent in `decide:` to break ties deliberately.
- **A member that ERRORS is not a member that voted.** A model or tool failure is not a "reject". By default one failed member fails the block; `member_errors: exclude` decides among the rest, and you have to ask for it — otherwise a three-agent ensemble silently becomes a two-agent one with a different meaning.

### The rest

- Members run **concurrently**, and each is its own merkle node: editing one member's messages re-runs only that member.
- `verdicts:` lives on the **block**, not on members: it carries both the vocabulary and the block's routing. Every member votes in one vocabulary, and the block routes on the *decision*. Members are handed the names only, minus the reserved `failure:` catch.
- Every member's vote and note is recorded with the step's result, so a run's record says what was decided *and what it was decided from*.

## What's not on this page

The mechanics underneath an agent step — malformed tool-call repair, loop detection, OpenRouter prompt caching, and conversation compaction — are in [agents-internals.md](agents-internals.md). Reach for it when behavior surprises you; you don't need it to write a pipeline.
