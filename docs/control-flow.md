# Control Flow

Five distinct, easy-to-conflate mechanisms for shaping how a job's plan executes, plus the self-verification (`assert:`) that makes fixtures out of them. All are opt-in; a pipeline that uses none of this hashes and behaves exactly as if the feature didn't exist.

- **`do:`** (group) runs several steps as one, so a single hook covers the whole group.
- **`try:`** (tolerate) wraps a step so its failure or error does not stop the plan — best-effort notifications, cleanup, or metrics pushes.
- **`when:`** (guard) runs *before* a step and decides whether it runs at all.
- **`to:`** (route) runs *after* a step and decides which step runs next — including jumping backward to form a loop.
- **Hooks** (`on_success`/`on_failure`/etc.) *react* to a step's outcome with a nested side-step, and never change control flow — you can't build a loop with a hook.

On a failing step with both a hook and a route: the hook fires first (react), then the route reroutes (route).

## Hooks (`on_success`/`on_failure`/`on_error`/`on_abort`/`ensure`)

Any plan step, or the whole job, can carry hooks. A hook is itself a full step — any kind but `get`, `load_var:`, `approval:` or `ask:`, blocks and `across:` included — so it can `run:` a command, `put:` a resource, invoke an `agent:`, or do several of those in a `do:` or `in_parallel:`, and may recursively carry its own hooks. A sixth hook, `on_pending`, fires when a run starts waiting on a person rather than on an outcome; it has [its own section](#telling-someone-on_pending).

```yaml
jobs:
  - name: build
    plan:
      - task: work
        run: echo building
        on_success:            # step-level hook
          task: record
          run: echo built cleanly
        ensure:
          task: cleanup        # runs whatever happened above
          run: echo tidying up
    assert:
      execution: [work, record, cleanup, announce, sweep] # step, its hooks, then
      outcome: succeeded                                  # the job's — page, alert
                                                          # and note-abort are absent
    on_success:                # job-level hooks (inline alongside plan:)
      task: announce
      run: echo the whole job passed
    on_failure:                # exactly one on_* fires, chosen by classification
      task: page
      run: echo a step said no
    on_error:
      task: alert
      run: echo the infrastructure said no
    on_abort:
      task: note-abort
      run: echo someone pressed ctrl-c
    ensure:                    # and this one runs whatever happened
      task: sweep
      run: echo tidying the job
```

- **Hooks observe, they don't consume.** A failing step's `on_failure` runs, and the failure still propagates — the job fails, `steps run` exits nonzero. This is the opposite of "swallow the error": a hook never clears a failure (only a matching `assert.execution` does that — see below). The one way a hook changes an outcome is upward: a failing `on_success` or `ensure` fails an otherwise-green step/job — and the step's node is recorded failed — since a broken notification or cleanup shouldn't read as success. A failing `on_failure`/`on_error`/`on_abort` is only logged.
- **Classification** buckets every step error against the job context: **failed** (a task-level failure — nonzero exit, a red fix verdict, a required tool that never succeeded, or the step's own `timeout:` expiring), **errored** (everything else unmarked — workspace setup, docker, LLM transport, a resource check), or **aborted** (`ctx.Err() != nil`, i.e. SIGINT/SIGTERM mid-run, or one run stopped with `steps runs abort` — see [web.md](web.md#aborting-a-run)). A docker-level exit (125/126/127) classifies as *failed*, since it's indistinguishable from the command's own exit code.
- **Ordering**: the single matching `on_*` hook runs, then `ensure` always runs last. Hooks reached after cancellation run under a 60-second grace period detached from the canceled context, so they complete but not forever.
- **A row, but no cache identity**: a hook step records no cache node and no `job_run` — the enclosing step/job records the aggregate outcome. It is a row in the run's transcript, though, labelled like `hook  on_failure · task page`: a step hook sits under the step it guards, a job hook after the plan, and the row carries the hook's output, notes and agent turns.
- **Step hooks fold into the step's content hash**: editing a hook — or the top-level `tasks:`/`agents:` entry it references — busts the parent step's cache. A skipped (cached) step fires no hooks, since it didn't run.
- **Job hooks are never hashed** and fire on every `RunJob` invocation, even a fully-cached one, since they don't alter what any step executes. A job-level hook may not declare `inputs:`/`outputs:` (it runs in an empty per-build workspace); step-level hooks keep full support.

A hook that has more than one thing to do says so with a block, exactly as a plan does:

```yaml
jobs:
  - name: build
    plan:
      - task: work
        run: "false"
        on_failure:            # two reactions, in order
          do:
            - task: say-why
              run: echo the build broke
            - task: page
              run: echo paging the on-call
    assert:
      execution: [work, say-why, page, tidy, notify]
      outcome: failed          # work's failure, which no hook clears
    ensure:                    # best-effort, both at once
      try:
        in_parallel:
          - task: tidy
            run: echo tidying
          - task: notify
            run: "false"       # tolerated by the try:, so ensure stays green
```

- **A block hook means what the block means in a plan**: a `do:` stops at its first failing step, an `in_parallel:` runs every branch and fails if any did, a `race:` keeps its first success, an `across:` runs every cell. The steps inside keep their own hooks.
- **Nothing inside a hook is cached either.** Its steps record no node and fill no step cache, so a second run runs every one again — including a task with `outputs:` that would be reused in a plan.
- **Its steps are rows under the hook's row**, so the transcript reads `hook  on_failure` with `say-why` and `page` beneath it.

## Conditional steps (`when:`)

Any step but a `get` — a hook step or a block (`do:`, `in_parallel:`, `approval:`, …) included — can carry `when:` — a shell command whose **exit code** decides whether the step runs: 0 runs it, nonzero skips it.

```yaml
jobs:
  - name: guarded
    plan:
      - task: scout
        outputs: [risk]
        run: echo low > risk/level.txt
      - task: deep-review                   # skipped: the guard exits 1
        inputs: [risk]
        when: grep -q high risk/level.txt   # scalar shorthand
        run: echo auditing everything
      - task: report                        # runs: the guard exits 0
        inputs: [risk]
        when: {run: test -s risk/level.txt} # mapping form
        run: cat risk/level.txt
        assert:
          stdout: low
      - task: escalate                      # skipped, so alert/ is never written
        inputs: [risk]                      # the guard reads it, so it declares it
        outputs: [alert]
        when: grep -q high risk/level.txt
        run: echo paging > alert/page.txt
      - task: page                          # skipped too: an unwritten input reads
        inputs: [alert]                     # as absent to the guard, not as an error
        when: test -s alert/page.txt
        run: echo paged the on-call
    assert:
      execution: [scout, report]            # deep-review is absent — that IS the skip
      outcome: succeeded
```

- **The exit code is the whole contract.** A nonzero exit is a legitimate *false* (`grep -q` matching nothing, `test -f` on a missing file) and never a failure. Only a runner-level error — the command couldn't even be started (bad cwd, bad image, dead docker daemon) — fails the step. Note a shell "command not found" is exit 127, i.e. a false guard, not an error.
- **A guard runs where its step runs, and one with nowhere of its own runs fenced.** A task's or agent's guard runs in its `image:` or `sandbox:`. A guard on a step that runs no command of its own — a block, `load_var:`, `approval:`, or a `put:` of a type with no `image:` (the built-in Slack, GitHub and Linear types, an `expr:` type) — runs under the [host sandbox](infra.md#host-sandbox-sandbox), exactly as `sandbox: true` would fence it: it may write only its own directory and may not read the operator's credential files, and reads elsewhere and the network are as `sandbox: true` leaves them. On a machine with no OS sandbox it runs plainly, and a daemon's [fence](web.md#fencing-commands-fence) lists it. `sandbox: false` on a block keeps the guards inside it, its own included, on the host, where the fence lists them; a guard that needs more than its inputs belongs in a task.

```yaml
jobs:
  - name: fenced-guard
    plan:
      - do:                       # a block runs no command of its own,
          - task: never           # so its guard runs in the host sandbox
            run: echo ran
        when: touch ../escaped    # refused: the guard may write only its own directory
      - task: after
        run: echo after
    assert:
      execution: [after]          # the refused write read as a false guard
      outcome: succeeded
```

- **A false guard that printed something says what.** The skipped step's row reads `when: guard was false · it printed: <its first line>`, stderr first, masked like any step output and cut to one short line, so a write the sandbox refused (`Operation not permitted`) does not pass for a quiet false.
- **A guard-skipped step skips only itself; the plan continues.** This is different from a cache hit, which stops the whole remaining chain.
- A skipped step fires no hooks and records no cache node, `job_run`, or execution-log entry — the same contract as a cached skip. That's what lets `assert.execution` prove a step was skipped.
- The guard runs under the step's own resolved image and container settings (`user:`, `network:`, `privileged:`, `container_limits:`; a put's come from its resource type), over the same inputs the step itself would get — including ones it inherits from a `tasks:` entry, an `input_mapping:` rename, and a put's `inputs: all` — but closed without capturing outputs, so a guard can never publish artifacts. A guard that reads a file has to declare the artifact holding it, exactly as the step does. A block runs no command of its own, so its guard sees nothing — except a `do:`, which may declare `inputs:` for exactly this: they stage files for its `when:` and nothing else (the steps inside still declare their own), and are refused on a `do:` with no `when:` ([templating.md](templating.md#a-guarded-capture) has the example).
- **An input an earlier guarded step never produced is simply absent to the guard**, not an error: `when: test -s answer/reply.md` on a step whose `answer` was written by a step that itself got skipped reads false and skips, which is the point of writing it. The step's own run still requires every declared input, so a misspelled name is still an error — just at the moment the step actually runs. When a guard is why the input is missing, the error names the skipped step: `artifact "answer" was never produced: step "reply", which outputs it, was skipped (when: guard was false)`. If the reader should run anyway, have an earlier step that always runs list the artifact in its `outputs:` too; the reader then gets an empty directory. `steps validate` warns of this before a run: an unguarded step whose input is made only by one guarded step. It stays quiet when two guarded steps make the artifact, which is how an if/else is written.
- The guard command is folded into the step's content hash, but its *outcome* is a run-time fact the planner can't know, so any chain containing a `when:` step is unskippable — never recorded as a reusable "this whole chain succeeded" hash.
- Invalid on `get` steps (a get fans the remainder of the plan out per version, so a conditional get has no coherent meaning), and on an `in_parallel:` holding one: the build has already taken the versions its gets bind, so a skipped block would use them up unfetched.
- This is how an agent decides routing without typed outputs: an `agent` step writes a verdict into a declared output artifact, and the next step's `when:` tests that file. The model proposes; a deterministic command disposes; both are visible in the YAML.

## Tolerated failure (`try:`)

A `try:` wraps a single inner step (any kind but `get`: a task, put, agent, block, `approval:`, or another try) so a **failure or infrastructure error** of that step doesn't stop the plan. The web UI draws a tolerated failure as `⊘ tolerated`, not as a failure of the run:

```yaml
jobs:
  - name: ship
    plan:
      - task: build
        run: echo ok
      - try:
          task: notify       # fails — and the plan shrugs
          run: "false"       # (assert: is rejected on both halves of a try:)
      - task: after
        run: echo still running
        assert:
          stdout: still running  # the plan really did carry on past the failure
    assert:
      execution: [build, notify, after] # notify ran and failed; the wrapper hid it
      outcome: succeeded
```

The wrapper is **transparent**: the only thing it changes is whether the plan walker stops. Everything that *observes* the outcome sees the truth.

- **The wrapped step runs exactly as it would unwrapped.** Its `when:` guard decides whether it runs at all, its own hooks fire on its real outcome, and its node records that outcome. The wrapper records a second node, `succeeded` when the failure was tolerated.
- **Everything but an abort is tolerated** — Concourse's line exactly (its TryStep masks failures, errors and timeouts, and propagates only cancellation). A task-level failure, an infrastructure error (docker, transport, workspace), and an expired `timeout:` are all shrugged off; an abort (Ctrl-C) still stops the run and exits non-zero — tolerating it would report a green job for a canceled build and march the plan into steps whose context is already dead. See [conformance.md](conformance.md).
- **`to:` routing sees the real outcome**, because toleration happens *after* routing. `to: {failure: cleanup}` on the wrapper is reachable. The target name is the wrapped step's own name (task/put/agent).
- **Hooks on the wrapper** also observe the real outcome, so `on_failure` on a `try:` fires when the wrapped step failed.
- **The wrapper is the plan-positioned step**, so `to:` and `max_visits:` belong on it and are rejected on the step it wraps (where they would load and never fire). `verdicts:` (targets and all) stays on the `agent:` step being wrapped, since that is what the agent runtime reads — a tolerated agent still routes on its verdict.
- **`assert:` is rejected anywhere inside a `try:`**, on the wrapper and on the step it wraps alike. `assert:` is what makes a step a `steps test` fixture and `try:` swallows exactly the failure it reports, so such an assert could never fail a run.
- **Composability:** `try:` nests and composes with `attempts:`/`timeout:` on the wrapped step — retry a few times, then shrug.
- **Artifacts flow through unchanged**: a wrapped task's `outputs:` are available to later steps exactly as if it were unwrapped (note that a *tolerated* step may not have produced them — a later `inputs:` on that artifact is a static contract, not a runtime guarantee).
- **Not covered: lost outputs.** If steps itself misfiles the outputs of an `across:` matrix, the run stops there even inside a `try:`, since the next step would read one cell's files as if they were all of them.
- **Output visibility**: when an outcome is tolerated, the run prints `try: <name> failed (tried, continuing)` — or `errored`, naming the class — so the transcript doesn't read all-green while quietly eating one.
- **Invalid on get steps**, rejected at load time.
- **Valid as a hook body**: `ensure: { try: { put: slack-notify } }` is the usual home for best-effort notification — a failing `on_success`/`ensure` hook otherwise fails an otherwise-green step, and the wrapper is what stops that.
- **Always unskippable**: the try wrapper and everything downstream of it always executes — removing `try:` from a step changes its identity, so re-running after an edit must not read a stale cache.

The timeout case deserves its own fixture — an expired `timeout:` classifies as *failed* ([attempts-timeout.md](attempts-timeout.md#timeout-classification)), and the shrug covers it exactly as Concourse's does:

```yaml
jobs:
  - name: shrug
    plan:
      - try:
          task: slow
          timeout: 1s      # expires — a failure, per Concourse — and try: eats it
          run: sleep 5
      - task: after
        run: echo carried on
        assert:
          stdout: carried on
    assert:
      execution: [slow, after]
      outcome: succeeded   # a timed-out step inside try: is not a red job
```

## Step transitions (`to:`/`max_visits:`/`verdicts:`)

A step routes to another step **in the same get-segment** based on its outcome, including jumping backward to form a bounded loop. Two spellings, one per kind of outcome: a `task`/`put`/verdict-less `agent` carries `to:`, a binary `success`/`failure` map; an `agent` carries `verdicts:`, an ordered list that declares its vocabulary **and** its targets together.

A task loop, modelless and complete — `bump` advances state (and always succeeds, so its write is captured), `check` decides and routes backward until it's satisfied:

```yaml
jobs:
  - name: converge
    plan:
      - task: seed
        outputs: [state]
        run: touch state/visits.txt
      - task: bump
        inputs: [state]
        outputs: [state]            # read-modify-write: each visit continues the last
        run: echo visit >> state/visits.txt
      - task: check
        inputs: [state]
        to: {failure: bump}         # backward — so max_visits is required
        max_visits: 5
        run: test "$(wc -l < state/visits.txt)" -ge 3
      - task: done
        run: echo converged
        assert:
          stdout: converged
    assert:
      execution: [seed, bump, check, bump, check, bump, check, done] # three laps
      outcome: succeeded
```

And verdict routing — the agent's decision picks the next step:

```yaml test=control-verdicts
agents:
  - name: critic
    source: {model: openrouter/qwen/qwen3.7-flash}

jobs:
  - name: review
    plan:
      - task: draft
        outputs: [notes]
        run: echo 'first draft' > notes/draft.txt
      - agent: critic
        inputs: [notes]
        verdicts:
          - approve: publish   # route: record the verdict and jump forward
          - revise: draft      # backward — the loop max_visits: bounds
          - failure: escalate  # reserved: the step errored or decided nothing
        max_visits: 3
        messages:
          - "Read notes/draft.txt. Approve it, or send it back."
        assert:
          verdict: approve
      - task: escalate
        run: echo paging a human
      - task: publish
        run: echo publishing
        assert:
          stdout: publishing
    assert:
      execution: [draft, critic, publish] # escalate is absent: the route jumped past it
      outcome: succeeded
```

- **Routing keys**: `success`/`failure` for a task/put/verdict-less agent, or a verdict name for a verdict agent. An errored or aborted step produces no key and never routes — it propagates, so a loop can't spin during shutdown or mask an outage. A `to.failure` route consumes the failure (the job doesn't also fail).
- **Agent verdicts (`verdicts:`)** is the N-way judge. A step declaring verdicts gets a synthesized *required* `verdict` tool whose enum is exactly the declared names in declaration order — the model must call it (see [agents.md](agents.md)). The choice becomes the routing key. Agent-only (an `ensemble:` counts — its members vote and the block routes on the decision).
  - **An entry is a name, or a `name: target` pair.** Bare means *record the verdict and fall through in declaration order* — a classifier whose product is the decision needs no targets at all, and gets the forced tool anyway. `- approve: next` is the same thing said explicitly.
  - **The order is load-bearing** twice over: it is the enum the model is offered, and it is `decide: any`'s precedence for an ensemble. That is why targets live in this list rather than a `to:` map beside it — a YAML map has no order, and the two lists had to be cross-checked key for key to catch a typo in either.
  - **`failure:` is reserved** for "the step errored or never emitted a verdict". It is excluded from the enum (the model cannot choose it; the runtime arrives at it) and it must name a target — bare `failure` would mean "tolerate the failure and carry on", which is `try:`'s job. `success` is not a verdict name: a verdict already *is* the step's success.
  - **`to:` and `verdicts:` are mutually exclusive.** A step carrying both is refused at load, with the new form in the message.
- **A `--resume` replays the route the first attempt took.** Each pass through a step is recorded with the key it produced, so a resumed run routes on what the step did last time rather than walking the plan in written order: a step a `to:` jumped past stays unvisited, the step a consumed `failure:` route led to is skipped as done, and `max_visits:` continues from the count the first attempt reached instead of starting over. A replayed jump prints as `route: a --success--> c (visit 1, replayed)`. A run recorded before steps kept outcomes resumes as it always did: its finished steps are skipped in plan order and nothing is replayed.
- **Reading a route back.** The step that routed says where it sent the plan, on its own row: `route: gate --failure--> editor (visit 1/3)` in the terminal, and in the web UI a target beside the step's name. A failure the route consumed is drawn as routed (`↪`), not failed, and is not counted as the run's failure. In the web UI, a loop's steps are gathered into one block with a numbered tab per pass, the way Concourse tabs a retried step. Each tab shows how its pass ended as a glyph and says it in words to a screen reader ("pass 1 of 2, routed to editor"), and the newest pass is shown until you pick another. `steps runs steps <run>` lists each pass with its number and the key it produced.
- **`next`** is the one target that is not a step name: *continue in declaration order*. It exists because a verdict must name a target and a **container has none** — `in_parallel:`, `race:`, `across:`, `ensemble:` and `approval:` have no name to be jumped to, so without it an author whose next step is one of those has to route *past* it. That is not equivalent, and quietly so: routing past an `approval:` skips the human gate the pipeline exists to have. `next` is always forward, so it never requires `max_visits:`, and it is a real route rather than a fall-through — `failure: next` **consumes** the failure, which is how a step says "carry on anyway":

```yaml
jobs:
  - name: fall-through
    plan:
      - task: flaky
        run: "false"         # no assert: here — one would decide success itself,
        to: {failure: next}  # and the failure is what the route consumes
      - task: report
        run: echo carrying on
        assert:
          stdout: carrying on
    assert:
      execution: [flaky, report]
      outcome: succeeded     # the route consumed the failure, so the job is green
```

  The word is reserved on the value side: a step actually named `next` inside a `to:`-using segment is a load error naming the collision.
- **`max_visits:`** caps how many times a step executes (per plan walk, so `version: every` gives each version its own budget), and is required at load time for any step whose `to:` routes backward. Exceeding it is a job-level failure, reaching the job's own `on_failure`/`ensure` — distinct from the step's own per-iteration `on_failure`.
  - **The last pass is not wasted.** Put the limit on whichever step jumps back. When that is the step that does the work (`fixer` routes `success:` back to `unit`), its last pass still goes back to be tested. The job fails only if the plan then needs `fixer` again, and the error quotes the failure that sent it there. When it is the step that judges (`check` routes `failure:` back to `bump`), the job fails on its last failed check, because another `bump` would have nothing left to check it.
- **Get-segment restriction**: a target must be within the same segment (the run of non-get steps between gets; an `in_parallel:` holding a get starts a new one, with the block as its first step) — a jump can't cross a `get` anyway, since the plan re-enters over a truncated slice per version. `to:`/`verdicts:` are invalid on `get` steps and hook steps. Step names must be unique within a `to:`-using segment. `next` on the segment's **last** step resolves one past the end, which is where an unrouted final step goes anyway.
- **A routed segment has to be walkable, and load checks it.** Two shapes are refused, because the YAML alone proves each is a mistake:
  - **A step nothing can reach.** If `lint` carries `to: {success: ship, failure: report}` and nothing routes to the `test` step written after it, `test` never runs. The same goes for the quieter spelling, `to: {success: ship}` alone: a failure no route catches ends the job, so the plan never carries on into `test` either. Write `failure: next` if that is what was meant.
  - **A loop no outcome leaves.** If every verdict of `review` routes back to `draft`, `max_visits:` still ends the loop, but only by failing the job, after every lap has been paid for.

  What counts as a way forward is what the runner does: an unrouted success, a bare verdict and `next` carry on in declaration order, and so does a step with a `when:` guard (it may be skipped) or a `try:` wrapper (its failure is tolerated). The check reads the graph only; it never guesses whether a command will exit 0.
- **Caching**: `to:`/`max_visits:`/`verdicts:` fold into the step's content hash; `verdicts:` matters because it changes the synthesized tool set, and its entries hash as an ordered array so a reorder AND a retarget each bust it. There's no structural cache change — the planner walks declaration order ignoring `to:` targets, because any routing step's chain is already unskippable.

> **Consuming a verdict without routing on it.** A verdict is also readable downstream: a later step declaring `context: { from: { <step>: verdict|note|full } }` is handed what that step decided — as a synthetic `read_step` result for an agent, as a file for a task. It needs no route between the two steps, which is what makes a bare-verdict classifier's decision usable. See [agents.md](agents.md).

## Assert (self-verification) + `steps test`

`assert:` lets a pipeline verify its own behavior — the mechanism that turns a hooks/control-flow fixture into a runnable regression test. This whole fixture *deliberately fails* and stays green, because the assertions say the failure is the point:

```yaml
jobs:
  - name: failing-fixture
    plan:
      - task: boom
        run: "false"
        on_failure:
          task: alarm
          run: echo the failure was observed
    assert:
      execution: [boom, alarm]  # these ran, in this order — and that clears the failure
      outcome: failed           # and the plan really did fail
```

- **`assert.execution`**, on a job (ordered task/agent/hook names that must have run) or the pipeline top level (ordered job names). **A matching job `assert.execution` clears the plan's failure** — evaluated after hooks — so a fixture of deliberately-failing tasks stays green as long as the recorded order matches. A mismatch fails the job with a want/got diff and is never itself cleared. Execution asserts are never hashed (they're meta-checks, like job hooks).

  **What records a name**: a task/agent/put by its own name, a get by its resource name, a `load_var:` by the var it captures, a matrix cell by its coordinates (`review [dim=api]`), and a hook by its step name. Containers (`do:`, `in_parallel:`, `race:`, `ensemble:`, `across:`) record nothing of their own — their children do. Entries land as each thing *completes*, which is why a step precedes its hooks. Nothing at all is recorded for a skipped step, a cached step, a sub-agent conversation, or a cancelled `race:` loser — which is exactly what lets this assert prove something did **not** run.
- **`assert.outcome`**, on a job only: `failed` or `succeeded` — what the plan *concluded*, as opposed to which steps ran. `outcome: failed` requires the plan to have produced an error and then clears it; `outcome: succeeded` requires none, and is **not** a no-op — it opts the job out of the clearing rule above, so a plan failure stays a failure.

  This exists because `assert.execution` structurally cannot express "this job should have failed": a defect that swallows a failure runs the same steps in the same order, so the assert matches either way — and then the match clears the very difference under test. `outcome:` is the observation `execution:` can't make; the two compose.
- **`assert: {stdout, code}`**, on a task/agent step (`code` is task-only — agents have no exit code). A matching `stdout` substring plus exact `code` makes a non-zero-exit task a *success*; a mismatch is a task-level failure, so `on_failure` fires. It judges the run the step actually ended on: with `attempts:` that is the final attempt — an assert is the oracle over an outcome, not a replacement for producing one. This folds into the step's content hash, since it changes the success criteria:

```yaml
jobs:
  - name: expected-exit
    plan:
      - task: probe
        run: |
          echo checking
          exit 3
        assert:
          stdout: checking
          code: 3
    assert:
      execution: [probe]
      outcome: succeeded     # the matching assert is what makes exit 3 a success
```

- **`assert.verdict`**, on an agent step that declares `verdicts:`: the name the model must have emitted, matched exactly. A classifier's product *is* the choice, so without this a fixture passes on whatever the model decided:

```yaml test=control-classifier
agents:
  - name: triage
    source: {model: openrouter/qwen/qwen3.7-flash}

jobs:
  - name: label
    plan:
      - agent: triage
        verdicts: [bug, feature, question]    # all bare: record the choice, route nowhere
        messages:
          - "Classify this report: the app crashes on launch."
        assert:
          verdict: bug
    assert:
      execution: [triage]
      outcome: succeeded
```

  Naming a verdict outside the declared list, or setting it on a step with no `verdicts:`, is a load error: the assert could never match on any run.
- **`assert.tool_calls`**, on an agent step only: an ordered list of `{name, args}` entries the model's tool calls must satisfy, as an ordered subsequence (extra calls are fine) with subset-matched `args`. Values compare as strings. The trajectory records every call the model requested with its own arguments, *before* any `max_calls:` budget check or `args:` pinning — so a budget-rejected call still appears, and a pinned value is deliberately not matchable (asserting on a pinned key is caught at load time). `stdout`, `verdict` and `tool_calls` are ANDed when all are set.
- **`assert.files`**, on a task or agent step: every listed path must exist as a **non-empty** file among the step's captured outputs, checked in the step's own working directory before capture. It's the one assert that checks what a step *wrote* rather than what it *said* — an agent (or a task's `run:`) that reports success in prose without producing anything is otherwise undetectable by `stdout:`/`code:` alone. Each path is artifact-relative: the first segment must name one of the step's `outputs:`, the same rule `context_paths:` follows.

```yaml
jobs:
  - name: wrote-something
    plan:
      - task: draft
        outputs: [answer]
        run: |
          mkdir -p answer
          echo "the answer is 42" > answer/reply.md
        assert:
          files: [answer/reply.md]
    assert:
      execution: [draft]
      outcome: succeeded
```

  A missing file or an empty one fails the assert. Two shapes are load errors instead, because neither could ever pass: a path naming no declared output, and a bare artifact name like `answer` — that is the output *directory*, and a directory is never a non-empty file. Name a file inside it.

- **`assert.shape`**, on a task or agent step: a map from an artifact-relative path (the same rule as `files:`) to the [JSON Schema](https://json-schema.org/understanding-json-schema/) its content must match. It is the gap `files:` leaves: a file can exist, be non-empty, and still be the wrong document — an object where a list of findings was owed, or a finding with no severity — which `files:` waves through and only a downstream step notices.

```yaml
jobs:
  - name: shaped-output
    plan:
      - task: review
        outputs: [report]
        run: |
          mkdir -p report
          echo '[{"id": "idor-1", "severity": "high"}]' > report/findings.json
        assert:
          shape:
            report/findings.json:
              type: array
              items:
                type: object
                required: [id, severity]
                properties:
                  id: {type: string}
                  severity: {enum: [low, medium, high]}
    assert:
      execution: [review]
      outcome: succeeded
```

  A finding written without its severity fails the step that wrote it, and the message says where: `report/findings.json does not match its schema: at '/0': missing property 'severity'`. At most ten problems are listed. A missing, empty or non-JSON file fails too.

  The schema is written in the pipeline and checked when it loads: one that is not a JSON Schema, or a path naming no output, is a load error. Draft 2020-12 is assumed unless `$schema:` names another. `$ref:` may point only inside the schema itself (`#/$defs/finding`), never at a file or a URL. `format:` is not checked, as the standard allows. With `nudge:` the message goes to the model, so describe the form of the answer and not the answer: an `enum:` of one value hands it over.

- **`assert.nudge`**, on an agent step only: with `nudge: true`, an unmet `files:`, `shape:` or `tool_calls:` entry is put back to the model *before* the step fails. A model that tries to finish while a declared file is missing or a declared call has not been made is told what it still owes, at the moment it tries to stop, and gets to act — up to five times, after which the step fails exactly as it would have. Opt-in, because a nudge is automatic recovery rather than detection, and a fixture whose model is always put back cannot prove its prompt asked for the file at all. It is a load error beside `stdout:` or `verdict:`, which name the conclusion rather than an obligation. See [agents.md](agents.md#delivering-files-the-pipeline-will-read) for what the model is told and why.
- **`steps test <pipeline.yml>`** runs every job in declaration order (forced, and with taken `version: every` versions re-opened, so the execution log is deterministic across reruns), prints per-job PASS/FAIL, and checks the pipeline-level `assert.execution`. It is how every example in these docs is verified.

## `do:` — several steps as one

A plan is already sequential, so `do:` is not about ordering. It is about **containment**: the block is a single plan step, so one hook on it observes the whole group's outcome.

```yaml
jobs:
  - name: ship
    plan:
      - do:
          - task: migrate
            run: echo migrating
          - task: deploy
            run: echo deploying
          - task: smoke-test
            run: echo smoke passed
        on_failure:
          task: rollback       # fires if ANY of the three failed
          run: echo rolling back
    assert:
      execution: [migrate, deploy, smoke-test] # the children, in order; the block
      outcome: succeeded                       # itself records nothing
```

Without it that rollback has two spellings and both are worse: repeat the hook on all three steps and keep them in sync, or hoist it to the job, where it also fires for failures that have nothing to do with the group.

In a green run that rollback never fires, so the claims it exists for get their own deliberately-failing fixture — the deploy breaks, and the assertions pin both halves of the contract:

```yaml
jobs:
  - name: ship-broken
    plan:
      - do:
          - task: migrate
            run: echo migrating
          - task: deploy
            run: "false"
          - task: smoke-test
            run: echo smoke passed
        on_failure:
          task: rollback
          run: echo rolling back
    assert:
      execution: [migrate, deploy, rollback] # smoke-test absent: the failure stopped the
      outcome: failed                        # block; rollback present: the block's hook saw it
```

- **A failing step stops the block**, and the block reports that failure. Deliberately unlike `across:`, which runs every cell: a matrix asks which combinations work, while a `do:` block is one piece of work spelled in several steps — deploying after the migration failed is not a partial answer, it is a worse outcome.
- **The block records nothing of its own.** It is a container, like `in_parallel:`; its children record themselves in declaration order, so `assert.execution` names the children and then the hook.
- **Artifacts flow through in order.** A child may consume an earlier child's output exactly as two consecutive plan steps do. What the block produces stays visible to steps after it.
- **The block takes no operation fields.** `inputs:`, `run:`, `image:`, `messages:` and friends belong on the steps inside; a block fetches nothing and runs nothing of its own.
- **`try:` works inside**, tolerating only its own step, exactly as it does in a plain plan.
- **A `get:` is not valid inside**, as it is not inside `try:` or `race:`: a get is an input of the build, picked before the build starts, and the build reads its inputs from the plan's own steps and from [`in_parallel:`](#in_parallel--several-steps-at-once) blocks there. To fetch several things at once, that is the block to use.
- **`to:` and `max_visits:` belong on the block, not on its children.** A child has no plan position to be routed to, so those would load cleanly and never fire. They are load errors on a child, naming the fix.
- **Caching**: the block hashes its children's content in declaration order. Sequence *is* its meaning, so two blocks with the same children in a different order are correctly two different nodes, and moving a step into or out of a block changes its identity.

## `in_parallel:` — several steps at once

A plan is otherwise strictly sequential, so independent work waits on itself: three downloads run one at a time, and one slow resource check stalls everything behind it.

```yaml
jobs:
  - name: verify
    plan:
      - in_parallel:
          limit: 2      # max in flight; omit for unbounded
          fail_fast: true   # cancel the siblings on the first failure
          steps:
            - task: lint
              run: echo linting
            - task: test
              run: echo testing
            - task: vet
              run: echo vetting
    assert:
      execution: [lint, test, vet] # declaration order, not completion order
      outcome: succeeded           # outcome: is what catches a SWALLOWED branch
```

A bare list is shorthand for a block with only `steps:`, as in Concourse — the form to reach for when there is no `limit:` or `fail_fast:` to set:

```yaml
jobs:
  - name: verify
    plan:
      - in_parallel:
          - task: lint
            run: echo linting
          - task: test
            run: echo testing
    assert:
      execution: [lint, test]
      outcome: succeeded
```

- **The block fails when any branch fails.** `fail_fast:` decides only whether the siblings are cancelled or allowed to finish — never whether the failure counts. That distinction is not hypothetical: the first implementation swallowed a child failure under `fail_fast: false`, and a job containing a failing parallel step reported PASS.
- **Every failure is reported**, not just the first. Debugging a parallel block, the useful question is whether one branch broke or all of them did.
- **Classification follows the worst branch.** An errored branch (infrastructure) outranks a failed one (the step said no), so `on_error` fires rather than `on_failure`. A sibling `fail_fast:` cancelled is not one of them: it is recorded *aborted*, and the block is as failed as the branch that failed it — as in Concourse, which drops those cancellations from the block's outcome.
- **Branches start in declaration order** and, with `limit:`, are admitted in that order.
- **`assert.execution` stays deterministic.** Branch names are recorded in declaration order, not completion order. The block itself records nothing — it is a container.
- **A branch cannot consume a sibling's output.** Concurrent branches have no order between them, so that would be a race; the plan-time answer is "that artifact is not available here" rather than "sometimes". Everything the branches produce IS available to the steps after the block. Two branches producing the same artifact is a load error, including across nested blocks. The name compared is the plan's, after `output_mapping:`, so branches running one task shape can map its output apart — Concourse reads it the same way (example below).
- **The block itself takes no operation fields**, same as `do:`.
- **A `get:` may be a branch**, which is how a plan fetches every input at once (example below). It is an input of the build exactly as a get at the top of the plan is, as in Concourse: its version is picked before the build starts and recorded with it, and `trigger:`, `passed:`, `version:` (`every` included) and `params:` mean what they mean there. This holds for an `in_parallel:` that is a plan step, and for one nested only inside other such blocks; a get under `do:`, `try:`, `race:`, `across:` or a hook is a load error.
- **`limit:` and `fail_fast:` are hashed**, unlike `attempts:`/`timeout:`/`budget:`. They are not "how hard to try": they change which steps run at all, so a cached result from one setting must not satisfy the other.
- **A block caches like the steps inside it.** Its hash folds in every branch, so when every branch could be cached on its own — tasks, nested blocks of the same — a build whose chain already succeeded skips the block like a task. One uncacheable branch (a `put:`, an agent, a `get:`, whose version is not in the block's hash) makes the whole chain re-run, and the run says which: `note: in_parallel makes this chain uncacheable (in_parallel block: put step)`. The same holds for `do:`, `race:` and `ensemble:`; `try:` and `across:` never cache.

Fetching every input at once is the block most Concourse plans open with:

```yaml
resource_types:
  - name: counter
    config:
      check: echo '[{"n":"1"}]'
      in: echo {{ .version.n | shellquote }} > n.txt

resources:
  - name: source
    type: counter
    source: {}

  - name: tools
    type: counter
    source: {}

jobs:
  - name: build
    plan:
      - in_parallel:
          - get: source
            trigger: true
          - get: tools
      - task: compile
        inputs: [source, tools]
        run: test "$(cat source/n.txt)$(cat tools/n.txt)" = 11
    assert:
      execution: [source, tools, compile]
      outcome: succeeded
```

To regression-test a parallel block, use `assert.outcome` — `assert.execution` alone structurally cannot catch a swallowed branch failure (both builds run the same branches, so the assert matches either way and then *clears* the difference under test). This is that fixture, the exact shape of the original bug:

```yaml
jobs:
  - name: verify-broken
    plan:
      - in_parallel:
          fail_fast: false   # let the siblings finish — the failure must still count
          steps:
            - task: lint
              run: echo linting
            - task: test
              run: "false"
            - task: vet
              run: echo vetting
    assert:
      execution: [lint, test, vet] # every branch ran to completion
      outcome: failed              # and the one red branch still failed the job
```

Branches that run one task shape map its output apart, so the block writes two artifacts rather than racing for one:

```yaml
jobs:
  - name: build
    plan:
      - in_parallel:
          - task: linux
            outputs: [bin]
            output_mapping: {bin: bin-linux}   # the same task-config name in both branches...
            run: echo linux > bin/os
          - task: darwin
            outputs: [bin]
            output_mapping: {bin: bin-darwin}  # ...captured as two artifacts, so no race
            run: echo darwin > bin/os
      - task: package
        inputs: [bin-linux, bin-darwin]
        run: echo "$(cat bin-linux/os)+$(cat bin-darwin/os)"
        assert:
          stdout: linux+darwin
    assert:
      execution: [linux, darwin, package]
      outcome: succeeded
```

## `race:` — first success wins

Run a fast/cheap path and a slow/reliable path at the same time, keep whichever finishes successfully first, cancel the other:

```yaml
jobs:
  - name: summarize
    plan:
      - race:
          steps:
            - task: fast
              outputs: [summary]
              run: echo quick take > summary/text.txt
            - task: slow
              outputs: [summary]
              run: sleep 2 && echo thorough take > summary/text.txt
      - task: read
        inputs: [summary]          # the winner's summary/, whoever wrote it
        run: cat summary/text.txt
        assert:
          stdout: quick take       # `fast` won, so its artifact is the block's
    assert:
      execution: [fast, read]      # the cancelled loser records nothing
      outcome: succeeded
```

### ⚠️ This costs more, not less

Running both branches **always costs both**, every time, even when the fast one wins. The value is "never wait for the slow path", not "spend less". If you reached for `race:` to save money, you want caching or plain retries instead.

### ⚠️ It is unsafe for side-effecting steps

Cancelling a loser stops only **future** work. A branch that already filed an issue, sent a notification, or pushed a commit keeps that side effect. `race:` is safe for read/generate-only steps; for anything that changes the outside world, run one branch.

Cancellation is also *bounded*, not instantaneous: killing `sh -c "sleep 5; …"` kills the shell but not the `sleep` it forked, so a cancelled step is given a short grace period before it is abandoned.

The rest of the rules:

- **"First success" means completed without error** — not a judgment about output quality. A fast but mediocre answer still wins. Gate quality with a downstream `assert:`/`verdicts:` step.
- **The winner's outputs are the step's outputs**, so a downstream step never has to know which branch won. Every branch must therefore declare the *same* `outputs:` — a mismatch is a load error.
- **A loser never writes over the winner.** The first branch to write the race's outputs holds them until it finishes; a branch done in the meantime waits for that outcome (`race: fast holds the race's outputs; slow waits for its outcome`), and writes only if the holder failed. "First success" is therefore the first success of a branch that could keep its outputs.
- **A race needs at least two branches.** One runner is a step with extra words.
- **When every branch fails, the block fails** and reports all of them. A hedge is not a guarantee.

## `across:` — one step, once per combination

Run the same step for every combination of some values, instead of writing out a near-identical step per cell and keeping them in sync by hand:

```yaml
jobs:
  - name: matrix
    plan:
      - task: matrix-test
        across:
          - var: go_version
            values: ["1.25", "1.26"]
          - var: package
            values: [agent, pipeline]
        run: echo testing {{ .vars.package }} on go {{ .vars.go_version }}
    assert:
      execution:                   # the product, last axis varying fastest
        - matrix-test [go_version=1.25 package=agent]
        - matrix-test [go_version=1.25 package=pipeline]
        - matrix-test [go_version=1.26 package=agent]
        - matrix-test [go_version=1.26 package=pipeline]
      outcome: succeeded
```

`across:` is a **modifier**, not a container: the step it sits on is still a task (or a put, or an agent), it just runs once per cell. `{{ .vars.<name> }}` substitutes into the command, the image, the prompt, the working directory, the step's own name, each entry of an agent step's `context_paths:`, and every string in a put's `params:` — so a fan-out cell can be *handed* the file it was assigned rather than told to go find it.

### The headline: per-cell caching

Concourse re-runs the **entire** matrix on any change. Here each cell is hashed and cached individually, so changing one value in one axis re-runs only the cells that value appears in.

That works because cells are **siblings**, parented on the step before the block rather than on the block itself — the block's own hash folds in every cell, so parenting cells under it would make one cell's edit change every cell's identity, which is exactly the whole-matrix re-run this exists to avoid.

Cells that are puts or agents are never skipped, for the same reasons those steps never are anywhere else: side effects and non-determinism. Nor is a cell the [step cache](workspace.md#step-output-cache-volatile) would never reuse — one declaring `outputs:`, `volatile:`, a `when:`, `to:`, `context: { from: ... }`, or hooks, or reading a `((.:name))`.

A cell's identity is its chain, which says what the steps before it were *told* to do, not what they *wrote*. So once the chain holds an agent, a `volatile:` step, or anything else the run names in `note: … makes this chain uncacheable`, no cell after it is skipped: a cell reading what an agent wrote would otherwise be reported unchanged against bytes it never saw.

### The rest

- **Cells run in declaration order, not concurrently** — unless the step says `max_in_flight:` (below). Put an `in_parallel:` inside a cell if a cell's own work should overlap.
- **A failing cell does not stop the others** — unless the step says `fail_fast: true` (below). A matrix asks "which of these combinations work", and stopping at the first red one answers that for exactly one cell. Every failure is reported.
- **Classification follows the worst cell**, as it does for `in_parallel:`: an errored cell (infrastructure) outranks a failed one, so `on_error` fires rather than `on_failure`. Concourse answers the same way.
- **Cells are named for their coordinates** — `check [mode=fast suite=unit]` — unless you interpolate a variable into the name yourself.
- **An empty axis, a duplicate `var:`, or a misspelled `{{ .vars.x }}` are load errors.** Each would otherwise mean silently running the wrong matrix.
- **Hooks fire once, around the whole matrix**, as in Concourse: a hook on an `across:` step guards the step, not each cell. `on_success` fires only when every cell passed, and `ensure` once whatever happened:

```yaml
jobs:
  - name: matrix
    plan:
      - task: test
        across:
          - var: shard
            values: [a, b]
        run: echo testing shard {{ .vars.shard }}
        ensure:
          task: tidy
          run: echo tidying once
    assert:
      execution:                   # one tidy, after every cell
        - test [shard=a]
        - test [shard=b]
        - tidy
      outcome: succeeded
```

### A width a step decides: `from_file:`

An axis can take its values from a JSON array an earlier step wrote, so the matrix is as wide as that step said — "review each of these findings", where nobody knew the findings when the pipeline was authored:

```yaml
jobs:
  - name: fan-out
    plan:
      - task: scan
        outputs: [findings]
        run: printf '["alpha","beta"]' > findings/items.json
      - task: investigate
        across:
          - var: item
            from_file: findings/items.json    # instead of values:
        inputs: [findings]
        run: echo investigating {{ .vars.item | shellquote }}
    assert:
      execution:                   # width decided by what scan wrote, not by the file
        - scan
        - investigate [item=alpha]
        - investigate [item=beta]
      outcome: succeeded
```

This is "the step plans, the pipeline executes": one step produces a work list, and each item becomes its own cell — independently hashed, cached and reported — instead of one agent grinding through the whole list in a conversation that outgrows its window.

**Nothing carries the list but an ordinary artifact.** The producer declares `outputs:` as it would for any other file; the axis names a path inside that artifact. The first path component is the artifact, exactly as it is for `dir:`, and it must be fetched or produced earlier in the plan — a load error otherwise.

- **A JSON array of strings.** Anything else — an object, a list of objects, numbers, unparsable text — fails the block naming the file. An item that needs structure carries a *path*: the producer writes one file per item, the array holds the paths, and cells take `context_paths: ["{{ .vars.item }}"]` (which renders per cell).
- **`values:` and `from_file:` are mutually exclusive per axis**, and an axis needs one of them. Otherwise a file axis is an ordinary axis: it may sit beside static axes or other file axes; the product is taken as usual.
- **An empty array runs nothing, and says so** — `across: 0 cells (findings/items.json is empty); nothing to run` — and the plan carries on. "The scan found nothing" is a legitimate success; a pipeline that wants an empty list to fail asserts that where the file is written.
- **Quote an item before it reaches the shell.** `run:` is handed to `sh -c`, and an item a model wrote is untrusted text — `{{ .vars.item | shellquote }}` keeps `$(...)`, backticks and `;` inert, exactly as [templating.md](templating.md)'s `shellquote` does. It is the one function an `across:` template has.
- **At most 1000 items per axis, and 1000 cells per matrix**, and the file itself is capped at 1 MiB. Nobody reviewed the length of an array a model wrote, and an unbounded one turns an upstream typo into an unbounded bill. The cell cap is the product of every axis, static ones included, so two file axes of 40 items each are refused before any cell runs.
- **The path is confined at load**: absolute paths and any `..` that climbs out of the workspace are load errors.
- **Planning**: a static matrix expands at load, so `steps plan` shows every cell. A file matrix can't — its width isn't knowable until the producing step runs — so it hashes its *declaration* at plan time, and its templates are still checked at load. A chain through any `across:` block is unskippable, which here is load-bearing: **the producing step re-runs every run**, so the file the axis reads is always the file this run wrote. The cells themselves still hash and cache individually.

### One put per item

A put is a cell like any other, and every string in its `params:` renders with the cell's vars, nested maps and lists included. That is how a pipeline publishes one thing per item a step decided on: the step writes one file per item, and each cell's params name its own:

```yaml
resource_types:
  - name: tracker
    config:
      check: printf '[]'
      out: |
        set -e
        title=$(cat {{ .params.title_file | shellquote }})   # a path that did not render fails the put
        echo "filing: $title" >&2

resources:
  - name: issues
    type: tracker
    source: {}

jobs:
  - name: file-children
    plan:
      - task: split
        outputs: [children]
        run: |
          printf '["login","search"]' > children/items.json
          echo "Fix the login page" > children/login.title
          echo "Speed up search" > children/search.title
      - put: issues
        across:
          - var: child
            from_file: children/items.json
        inputs: [children]
        params:
          title_file: children/{{ .vars.child }}.title    # each cell reads its own
    assert:
      execution:
        - split
        - issues [child=login]
        - issues [child=search]
      outcome: succeeded
```

**Concourse does not allow this**: its `across:` refuses a `put` step. steps allows it because publishing per item is exactly the fan-out a planning step exists to feed, and a put cell is never skipped, so each one publishes. A `get:`'s params are not rendered.

### Collected outputs: `outputs:` on the matrix

A matrix's cells are clones of one step, so they declare the same output names — and without collection the last capture would silently erase the others'. `outputs:` on an `across:` step means the block **collects**: each cell writes its declared output exactly as any step does, and the capture lands under the cell's own coordinates. Downstream consumes the lot as ONE artifact:

```yaml
jobs:
  - name: review-matrix
    plan:
      - task: review
        across:
          - var: dim
            values: [api, errors]
        outputs: [findings]              # the block collects
        run: echo {{ .vars.dim }} looks fine > findings/report.txt
      - task: merge
        inputs: [findings]               # findings/api/report.txt, findings/errors/report.txt
        run: test "$(ls findings | wc -l)" -eq 2 && cat findings/*/report.txt | tr '\n' ' '
        assert:
          stdout: api looks fine errors looks fine   # exactly two cells, both contents intact
    assert:
      execution:
        - review [dim=api]
        - review [dim=errors]
        - merge
      outcome: succeeded
```

The cell's own view is unchanged — it writes `findings/report.txt` and never sees the coordinates. The directory layout is one segment per axis value, declaration order, so it is derived entirely from declared things.

- **Collision-proof by construction.** Each cell captures to its own destination, so N cells share one declared name without clobbering each other, serially or concurrently. For a `from_file:` matrix it is the only shape that can work at all, since per-cell artifact names cannot be load-validated when the width is decided mid-run.
- **Axis values become directory names**, so on a collecting matrix they must match the artifact-name charset and be unique within their axis — a load error for `values:`, a read-time error naming the item for `from_file:`.
- **A failed or `try:`-tolerated cell contributes no directory** — capture only runs on success — and the consumer walks what survived. This holds all the way down to nothing surviving: the block creates the artifact **empty** before its cells run, so a matrix whose cells all failed hands the consumer an empty directory, not a missing input.
- **The block replaces the artifact wholesale, each run** — an earlier same-named artifact or a wider expansion's stale directories can never merge into this run's collection.
- **The collect position is the only place a cell may declare outputs.** An output buried in a hook or a nested block would be captured at its plain name by every cell — the exact clobber collection removes — so it is a load error. So are `outputs:` on a `try:` wrapper around the matrix and a collecting matrix wrapping another `across:` step.
- **Declared on the step, not inherited** from a `tasks:` entry — the step is where a reader looks to see whether a matrix collects.
- **A task cell that produces outputs is never cell-cached.** A skipped cell captures nothing, so a rerun would hand the consumer a directory with a hole where that cell's contribution was. Re-running is the only honest answer.

### A ceiling that degrades: `budget:`

A wide matrix of agent cells is one whose total cost is easy to underestimate — especially when a step decided the width mid-run. `budget:` on the block caps what its cells spend **together**:

```yaml test=control-across-budget
agents:
  - name: reviewer
    source: {model: openrouter/qwen/qwen3.7-flash}

jobs:
  - name: bounded-review
    plan:
      - agent: reviewer
        across:
          - var: dim
            values: [api-boundaries, error-paths, concurrency]
        budget:
          tokens: 1000        # cells stop being admitted once this is spent
        messages:
          - "Review the {{ .vars.dim }} dimension."
      - task: publish
        run: echo publishing what we got
        assert:
          stdout: publishing what we got
    assert:
      execution:                   # cell one overspent the allowance, so cells two
        - reviewer [dim=api-boundaries]   # and three were never admitted — and the plan
        - publish                     # carried on anyway, which is the whole point
      outcome: succeeded
```

```
budget: across stopped after 1 of 3 cells (spent 2,000 of 1,000 tokens)
```

- **It stops, it does not fail.** When the allowance is gone the matrix starts no further cell, the cells already running finish and keep what they recorded, and **the plan carries on**. That is the opposite of the job and agent ceilings, and deliberately so: "review eight of the twelve dimensions and publish" beats "spend the same money and publish nothing".
- **Checked before a cell starts, never mid-cell.** A cell that has begun runs to completion.
- **A rerun finishes the work.** The cells that ran are recorded; running again with a larger allowance picks up where the last one stopped.
- **Tokens only.** `usd` is enforced inside a CLI agent's own subprocess, against itself — it cannot see what the matrix's other cells have spent. Rejected at load.
- **Measured as a delta on the job's own accumulator**, so a cell's retries and sub-agents count. Not hashed, like every other operational limit.
- **It is not a hard cap.** A cell that overruns is not cut off mid-flight. What bounds the overshoot is the reservation below, not the ceiling itself.

#### Making it bind at any width: `reserve_per_cell:`

Admission can only see what **finished** cells reported, and a cell only finishes once something waits for its slot. So on its own the ceiling is blind to the cells it is deciding against: the first `max_in_flight:` cells are admitted against a total of ~0, and at a width covering every cell there is no serialization point anywhere in the block, so the budget bounds *nothing*.

A reservation fixes that by charging the allowance up front for work not yet reported, and **pausing** once it is committed:

```yaml fragment
- across:
  - var: dim
    from_file: dimensions/items.json
  max_in_flight: 6            # full width; the budget binds anyway
  budget:
    tokens: 3600000
    reserve_per_cell: 900000  # what admission charges a cell that has not reported
  agent: reviewer
```

Four cells are admitted against reservations alone; the fifth waits. As each finishes, its reservation is replaced by what it actually spent, and the next admission decides on that real number. Cells that come in **under** their reservation hand the difference back — the common case, and the reason this is a reservation and not a hard pre-allocation.

> **Waiting, not dropping.** A refusal caused by *spend* is permanent, because spend only grows. A refusal caused by *reservations* is temporary, because in-flight cells release theirs as they finish — so the block pauses instead of truncating. A six-cell matrix costing ten tokens a cell runs all six against a 3,600 allowance; it does not stop at four having spent forty.

> **Reserve is a pacing knob.** Reserve high and the matrix runs narrower, waiting for real numbers sooner — less overshoot, less concurrency. Reserve low and more cells start blind, which is where overshoot comes from. Neither setting loses a cell.

- **Where the number comes from**, first match winning: the block's `reserve_per_cell:`, then the cell agent's own `budget.tokens` (you already declared what one invocation may cost, so a block often needs no new config at all), then nothing — and with nothing, the block admits exactly as it did before reservations existed, warning included.
- **A too-large reservation costs concurrency, not cells.** The matrix simply runs narrower while it waits for finished cells to report.
- **Across-only, and only with `max_in_flight:` above 1.** The same field on an agent's or a job's `budget:` is a load error: neither admits anything, so a reservation there would read like configuration and bind nothing. On a serial matrix each cell's real spend is known before the next is admitted, so a reservation would decide nothing — also a load error.
- **A CLI agent supplies no reservation.** Its ceiling is `budget.usd`, metered in dollars inside its own subprocess, which cannot be compared against a token allowance — such a block needs an explicit `reserve_per_cell:` to bind.
- **The run warns when nothing is reserved at all** and the width covers every cell — the one case that still admits every cell blind, since no reservation means nothing for admission to pause on.

### Concurrent cells: `max_in_flight:`

Serial cells are the right default for a hand-written matrix. They are the wrong default for a wide one — especially a `from_file:` fan-out, where the cells are N independent agents an earlier step decided on:

```yaml
jobs:
  - name: wide
    plan:
      - task: review
        across:
          - var: dimension
            values: [api-boundaries, error-paths, concurrency, performance]
        max_in_flight: 4    # four cells at a time
        run: echo reviewing {{ .vars.dimension }}
    assert:
      execution:            # concurrent, but merged back in declaration order
        - review [dimension=api-boundaries]
        - review [dimension=error-paths]
        - review [dimension=concurrency]
        - review [dimension=performance]
      outcome: succeeded
```

- **Unset or `1` is the serial walk**, unchanged. This is opt-in, unlike `in_parallel:`'s `limit:` where an absent value means unbounded — each default matches the contract its own block already had. A value at or above the cell count is effectively unbounded.
- **Cells are admitted in declaration order.**
- **`assert.execution` stays deterministic**: each cell records into its own log, merged back in declaration order at the join.
- **A failing cell does not cancel its siblings** unless the step says `fail_fast: true` (below); every cell runs and every failure is reported, exactly as in the serial walk.
- **`max_in_flight:` is not hashed**, unlike `in_parallel:`'s `limit:`/`fail_fast:` and the matrix's own `fail_fast:`. Those change which steps run at all; this changes only how many run at once — so widening a matrix whose cells are all cached re-runs nothing.

#### One variable at a time

`max_in_flight:` also goes on a single variable, as in Concourse, and says how many values of *that one* run at once: a number, or `all`. Every Go version together, but one operating system after the other:

```yaml
jobs:
  - name: per-variable
    plan:
      - task: build
        across:
          - var: os                 # unset: one at a time
            values: [linux, darwin]
          - var: go
            values: ["1.25", "1.26"]
            max_in_flight: all
        run: echo building {{ .vars.os }} with {{ .vars.go }}
    assert:
      execution:
        - build [go=1.25 os=linux]
        - build [go=1.26 os=linux]
        - build [go=1.25 os=darwin]
        - build [go=1.26 os=darwin]
      outcome: succeeded
```

- **The limits multiply.** Three regions under `all` and two versions under `max_in_flight: 2` is six cells at once.
- **Once one variable sets it, the others default to `1`.** With none set, only the step's own `max_in_flight:` applies.
- **A value keeps its place until every combination under it is done.** `darwin` does not start while any `linux` cell is still to finish. So put the variable you want to walk slowly first.
- **The step's own `max_in_flight:` still caps the whole matrix**, which Concourse has no way to say: `all` on two variables with `max_in_flight: 5` beside `across:` is never more than five cells.
- **Not hashed**, like the step's own.

### Stopping early: `fail_fast:`

Sometimes the matrix is not asking which combinations work but whether all of them do, and once one is red the rest are wasted work. `fail_fast: true`, beside `across:` as in Concourse, stops the matrix at its first failing cell:

```yaml
jobs:
  - name: smoke
    plan:
      - task: probe
        across:
          - var: region
            values: [east, west, north]
        fail_fast: true          # east fails, so west and north never run
        run: test {{ .vars.region }} != east
    assert:
      execution:
        - probe [region=east]
      outcome: failed
```

- **Default `false`**: every cell runs and every failure is reported, as above.
- **Serial walk**: the matrix stops after the failing cell; later cells never start.
- **Under `max_in_flight:`**: running cells are cancelled and pending ones are never admitted — the same rules as `in_parallel:`'s `fail_fast:`. A cancelled cell is recorded *aborted*, not failed, and the matrix fails exactly as the cell that failed it (an errored cell still outranks a failed one, so `on_error` fires rather than `on_failure`). The failure always counts.
- **Valid on a `parallelism:` step** too, which is an `across:` underneath; on any other step it is a load error.
- **Hashed into the matrix, never into a cell**, like `in_parallel:`'s `fail_fast:`: it changes which cells run, so it moves the matrix's own node, but a cell's key stays put — turning it on or off re-runs no cached cell.

### Sharding: `parallelism:`

Sometimes the axis is just "run N copies" — a test suite split into shards, where each copy needs only its slot number and the total. `parallelism: N` is that matrix without the hand-written axis: `across:` over an implicit 1-based `index`, plus a `count` var no hand-written axis could carry (an axis knows its values, not its width):

```yaml
jobs:
  - name: sharded
    plan:
      - task: unit
        parallelism: 3
        run: sh -c 'echo "slot {{ .vars.index }} of {{ .vars.count }}"'
    assert:
      execution:
        - unit [index=1]
        - unit [index=2]
        - unit [index=3]
      outcome: succeeded
```

- **It IS an `across:` matrix** — desugared at load, so per-cell caching, coordinate naming, collected `outputs:`, `budget:`, `fail_fast:` and the failure rule (every shard runs and every failure is reported unless `fail_fast: true`) all apply exactly as written above. Some diagnostics accordingly name `across`. One honest caveat to the caching rule: `count` renders into every shard, so changing N rewrites every cell that interpolates it and re-runs them all — which is what a sharded suite needs, since shard assignments depend on the total.
- **Shards run concurrently by default**: `parallelism: N` implies `max_in_flight: N`, and an authored value wins (`parallelism: 6` with `max_in_flight: 2` runs two at a time). One edge: `max_in_flight: 0` is indistinguishable from unset here, so under `parallelism:` it means N, never serial — write `max_in_flight: 1` to serialize shards. The matrix default is serial because hand-written cells often mean to run in order; N copies of one command have no order to mean.
- **Task steps only, and not beside `across:`** — a matrix that also needs real axes declares the shard axis itself, and `{{ .vars.count }}` exists only under `parallelism:`. At most 1000 shards, the same ceiling every matrix width has.
- **The command learns its slot by interpolation, never injected env** — `env:` passes operator variables through by name and cannot carry values, so a tool that wants environment is spelled `run: sh -c 'SHARD_INDEX={{ .vars.index }} SHARD_COUNT={{ .vars.count }} ./run-tests'`.
- **With `tags:`, every shard lands on the one worker the tag names**, concurrently. On an `aws://launch/…` worker the machine is still acquired once per job — the first shard to arrive pays for it, the rest share it. There is no Concourse counterpart to `parallelism:`; Concourse's nearest primitive is its `across:` step.

## `approval:` — a human in the plan

Agent pipelines eventually gate something that cannot be undone — publishing, deploying, sending. `approval:` is the place in a plan to stop and ask. It parks the run until someone decides, so it can't be executed by the docs suite:

```yaml noexec=approval
agents:
  - name: writer
    source: {model: openrouter/qwen/qwen3.7-flash}

jobs:
  - name: publish
    plan:
      - agent: writer
        outputs: [draft]
        messages:
          - "Draft the release announcement into draft/summary.md."
      - approval:
          message: "Draft is in draft/summary.md — publish?"
          timeout: 24h
        on_abort:
          task: nag
          run: echo nobody decided within 24h    # expiry classifies as aborted
      - task: post
        inputs: [draft]
        run: cat draft/summary.md
```

```
$ steps run pipeline.yml
…
approval 1: Draft is in draft/summary.md — publish?
approval 1: waiting up to 24h0m0s — steps approvals approve 1 -p pipeline --db .steps/pipeline.yml.db  |  steps approvals reject 1 -p pipeline --db .steps/pipeline.yml.db

$ steps approvals -p pipeline --db .steps/pipeline.yml.db    # another shell, same directory
ID  JOB      REQUESTED             MESSAGE
1   publish  2026-08-05T14:02:11Z  Draft is in draft/summary.md — publish?

$ steps approvals approve 1 -p pipeline --db .steps/pipeline.yml.db
approved: approval 1
```

The `--db` is there because a local run keeps its state beside the YAML, in `.steps/pipeline.yml.db`, while the read commands default to a daemon's `.steps/steps.db`; a run under `steps web` prints `-p <name>` alone.

### Three outcomes, deliberately different

| outcome | classification | why |
|---|---|---|
| approved | the plan continues | |
| rejected | **failed** | a person decided; `on_failure` fires and a `to:` route can act on it |
| expired | **aborted** | nobody decided anything |

Conflating the last two would make a silent expiry indistinguishable from a rejection, and "the deploy was rejected" is a very different thing to read in a log from "the deploy was never looked at".

### ⚠️ v1 scope: anyone who can run the CLI can approve

Stated deliberately rather than left to be discovered. Who decided is recorded, but not checked against anything: a decision made in a daemon's browser is recorded under the [local user](authentication.md#several-people-local-users) who signed in, and one made with `steps approvals approve` under `$STEPS_APPROVER`, `$USER`, or `$LOGNAME` — shown as `(this machine, unverified)`, because nothing verified that name. It is an **audit record**, not an authorization check: any account can decide any approval.

### The rest

- **The audit trail is a row, not a chat message.** Who approved, when, and why a rejection was a rejection must not depend on external chat history.
- **A decision cannot be overwritten.** Deciding an already-decided approval is an error; the record is a record.
- **A restart keeps the approval a run is waiting on.** A daemon that restarts while a run waits on an `approval:` resumes the run onto the approval it already made — the same id, so whoever was shown it can still decide it — instead of asking again. The wait is measured from when it was first asked, so a restart does not give a person a fresh `timeout:`. A decision made while the daemon was down is found when the run resumes. A rejected or expired approval is not carried over: if the step is retried, a person is asked afresh.
- **Nothing about an approval is cacheable.** A cached "they said yes once" must never stand in for asking again.
- **Telling someone is `on_pending`'s job**, below. The step also prints the message and the exact command to answer it, and logs `job.approval_pending`.

### `ask:` — the pipeline asks a person

`approval:` asks for permission. `ask:` asks for a **fact** — which version bump, which environment — and hands the answer to the steps after it, with no model involved. The name is both the artifact the answer is written to and, when `options:` are given, the capture later steps read:

```yaml test=control-flow-ask
jobs:
  - name: release
    plan:
      - ask: bump
        question: "Which bump?"
        options: [major, minor, patch]   # a closed list; the answer must be one of them
        timeout: 1s                  # short so this page can run it; a real one waits hours
      - ask: notes
        question: "Anything for the release notes?"
        default: nothing to add      # stands in when nobody answers
        timeout: 1s
      - task: tag
        inputs: [notes]
        run: echo "((.:bump)) release, notes $(cat notes/answer)"
        assert:
          stdout: major release, notes nothing to add
    assert:
      execution: [bump, notes, tag]
      outcome: succeeded
```

This page runs it with `--answer "which bump=major"`, the [same seed](agents.md#ask_user) an agent's `ask_user` question takes; otherwise it is answered in the web UI's questions page, with `steps questions answer <id> <answer>`, or at the terminal running `steps run`, exactly as an `ask_user` question is.

- **A closed list is captured; free text is not.** With `options:`, the answer is written to `<name>/answer` and readable as `((.:name))`, shown rather than masked. Without them it is only written to the file, never captured: a person's free text substituted into a `run:` would be a shell command they wrote. Read the file, as `tag` does.
- **Nobody answering is not a no.** With `default:`, an expired question takes it and is recorded as answered by default; without one the step ends **aborted**, as an expired approval does. The wait is `timeout:`, a day when unset.
- **Never cached.** The answer reaches the steps after it through the file or the capture, as a `load_var:` value does.
- **Asked once per run, at each place it sits.** The question is keyed by where in the run it is asked, as an approval is: a `--resume` runs the step again and finds the answer this run was already given, without asking; one that expired unanswered is asked afresh. A new run, or a replay, asks again.
- **Not in a hook**, as `approval:` is not. A `when:` can branch on the answer by reading the file: give the guarded step `inputs: [bump]` and `when: grep -qx major bump/answer`.
- **A parked run holds its place.** Under `serial:` or `max_in_flight: 1`, nothing else in the job runs while it waits.

### Telling someone: `on_pending`

A parked approval or `ask:`, or a question an agent asks with [`ask_user`](agents.md#ask_user), is seen only by someone watching `steps web` or the terminal. `on_pending` is a hook that runs once, when the run starts waiting on a person, so the pipeline can tell somebody who is not looking — through any resource you `put:` to, or any task or agent. On the job it covers every park in the plan; on a step or a block it covers that step and everything inside it. Here both approvals expire, because nobody answers in one second:

```yaml slack=pending-dm
resources:
  - name: operator-dm
    type: slack-reply
    source:
      channel: U024BE7LH        # a user id DMs

jobs:
  - name: publish
    plan:
      - approval:
          message: "Publish the release?"
          timeout: 1s           # short so this page can run it; a real gate waits hours
    assert:
      execution: [tell]
      outcome: failed           # expired: nobody answered
    on_pending:                 # every park in this plan
      put: tell
      resource: operator-dm
      params: {text: "((.:pending.job)) is waiting on approval ((.:pending.id)): ((.:pending.message)) | ((.:pending.command))"}

  - name: deploy
    plan:
      - approval:
          message: "Deploy to production?"
          timeout: 1s
        on_pending:             # the nearest one wins
          task: page
          run: echo "paging on-call about approval ((.:pending.id)), $STEPS_PENDING_MESSAGE, until ((.:pending.expires_at))"
    assert:
      execution: [page]
      outcome: failed
    on_pending:
      put: tell
      resource: operator-dm
      params: {text: "never sent: the step's own on_pending replaces this one"}

assert:
  execution: [publish, deploy]
```

What the hook reads, as `((.:pending.<field>))` and, in any command it runs, as `STEPS_PENDING_<FIELD>`:

| field | what it is |
|---|---|
| `id` | the approval's or question's id |
| `kind` | `approval`, `ask` for an `ask:` step, or `ask_user` for an agent's question |
| `job` | the job that is waiting |
| `message` | the approval's `message:`, the `ask:` step's `question:`, or the question as the model wrote it |
| `options` | the choices offered, as a JSON list; empty for an approval, and for a question offered none |
| `command` | the exact `steps approvals approve <id> -p <pipeline> …`, or `steps questions answer <id> <answer> -p <pipeline> …`, that answers it |
| `url` | the approvals or questions page narrowed to this one (`/p/<pipeline>/approvals?id=<id>`) under `steps web`; empty under `steps run`, which has no address to link to |
| `expires_at` | when it expires unanswered, RFC 3339 in UTC, counted from when it was asked |

- **The nearest one fires, and only it.** A step's `on_pending` replaces its job's and any enclosing block's for that step. This is the one place hooks differ from the others, where a step's `on_failure` and its job's both fire: both firing here would send every notice twice.
- **Once per park, before the wait.** A daemon that restarts while a run waits resumes onto the same approval and does not announce it again; the store records when it was announced (`notified_at`). An approval decided while nobody watched is not announced on resume.
- **Only a question a person must answer is announced.** One a `--answer` seed or an `answered_by:` agent settles is not, nor one put to a person at the terminal running `steps run`, who is already being asked. Twelve `across:` cells asking the same question reach one row and send one notice: the cell that asked it announces, the others wait on its row. A question's notice runs beside the wait rather than before it, so a slow `put:` does not eat into how long a CLI agent's tool call may take; the step does not finish until the notice has.
- **Its failure does not change the wait.** A failing `on_pending` is logged and noted on the run, and the run keeps waiting; the approval's outcome is the approval's own. Its outcome hooks (`on_success`, `on_failure`, `on_abort`) already say what was decided, so there is no hook for "resolved".
- **`message` and `options` are refused in `run:`** (and `image:`, `dir:`, `file:`) at load: a captured value is substituted into a command as text, and for an `ask_user` park that text is the model's, so it could carry a shell command. It can carry a Slack `<!channel>` or a link just as well; quote it, as `publish` does, when it reaches a chat message. Read `$STEPS_PENDING_MESSAGE` in a command, as `page` does, or pass it in `params:` or `messages:`, which are data. The other fields are steps' own and are allowed anywhere.
- **A park cannot park.** The body takes any hook body but `approval:`, `ask:` and an agent granted `ask_user`, and `on_pending` is not valid inside another hook, or on a `get`, neither of which ever waits on a person. `((.:pending.*))` exists only inside the body, so a capture named `pending` is refused where it would be hidden.
- **Never cached**, like every hook; it is folded into the step's hash like the others.
