# Workspace Isolation

Every step runs isolated: its working directory is materialized from its own declared `inputs:` and nothing else, and only its declared `outputs:` are captured back. A `get` fetches into the build's artifact store; a `task`/`agent`/`put` step sees an artifact only by naming it. There is no shared mutable directory and no way to opt into one — an artifact reaching a step that never declared it would be ambient data flow, and every flow in this DSL is opt-in.

```yaml
jobs:
  - name: build
    plan:
      - task: generate
        outputs: [meta]              # an empty meta/ exists; its content is captured
        run: echo 42 > meta/answer.txt
      - task: consume
        inputs: [meta]               # sees meta/ because it says so — and nothing else
        run: cat meta/answer.txt
        assert:
          stdout: "42"               # the artifact really crossed the step boundary
      - task: blind
        run: test ! -e meta          # declared nothing, sees nothing
        assert:
          code: 0                    # test(1) agrees meta/ is absent here
    assert:
      execution: [generate, consume, blind]
      outcome: succeeded
```

- **`inputs:`/`outputs:` are optional and default to empty.** An absent `inputs:` means the step mounts nothing; a pure-compute step legitimately declares nothing. An agent step's `dir:` also names the artifact it works in (its first path component) and is validated the same way.
- **Declared inputs are validated against producers.** An `inputs:` (or agent `dir:`) naming an artifact nothing earlier fetched or produced is a plan-time error — "this step reads an artifact nobody produced" fails before any command or model runs. The one exception is an agent `dir:` naming one of the step's own `outputs:`, which exists, empty, before the step runs.
- **`put` steps compose a read view the same way** from their own `inputs:`. There is no implicit "all artifacts so far" view, but `inputs: all` on a put is the explicit escape hatch:

```yaml
resource_types:
  - name: archive
    config:
      out: |
        ls a b            # the put's view really holds both artifacts

resources:
  - name: bundle
    type: archive
    source: {}

jobs:
  - name: publish
    plan:
      - task: one
        outputs: [a]
        run: echo 1 > a/one.txt
      - task: two
        outputs: [b]
        run: echo 2 > b/two.txt
      - put: bundle
        inputs: all     # every artifact produced so far; valid only on put steps
    assert:
      execution: [one, two, bundle]  # `ls a b` in out: would fail if either were missing
      outcome: succeeded
```

## Read-modify-write

A name in both `inputs:` and `outputs:` materializes the artifact's current content and captures it back over the artifact after the step succeeds. This is how a revise loop carries state between visits — the looping step declares the same artifact both ways and each visit continues from the last captured state:

```yaml
jobs:
  - name: accumulate
    plan:
      - task: start
        outputs: [log]
        run: echo first > log/entries.txt
      - task: append
        inputs: [log]                 # starts from what `start` captured…
        outputs: [log]                # …and its changes become the new content
        run: echo second >> log/entries.txt
      - task: show
        inputs: [log]
        run: wc -l < log/entries.txt
        assert:
          stdout: "2"                 # both entries survived — the read-modify-write held
    assert:
      execution: [start, append, show]
      outcome: succeeded
```

A step that *fails* captures nothing, so put the state-advancing write in a step that succeeds.

## Name mapping (task steps only)

`input_mapping:`/`output_mapping:` are `{task-config-name: plan-artifact-name}`, mirroring Concourse: a reusable `tasks:` entry with pinned input/output names can be pointed at whatever a job actually produced without editing the task. The directory on disk keeps the task-config name; the artifact copied in / captured out uses the plan name:

```yaml
tasks:
  - name: count-lines          # a reusable task, written against "src"
    inputs: [src]
    outputs: [report]
    run: wc -l src/* > report/count.txt

jobs:
  - name: audit
    plan:
      - task: fetch
        outputs: [handbook]
        run: printf 'a\nb\n' > handbook/pages.txt
      - task: count-lines
        input_mapping: {src: handbook}      # the plan's "handbook" appears as src/
        output_mapping: {report: audit-notes} # captured as "audit-notes"
      - task: check
        inputs: [audit-notes]
        run: cat audit-notes/count.txt
        assert:
          stdout: "2"                       # the mapped-in handbook is what got counted
    assert:
      execution: [fetch, count-lines, check]
      outcome: succeeded
```

Mapping keys must be a subset of the resolved task's declared inputs/outputs, and mapping values must be plain artifact names.

## Where trees live: `--workspace-root`

Where a machine keeps its build trees is the operator's decision, not the pipeline's: a pipeline names no machine. `steps run`, `steps test` and `steps web` take it as a flag, and a daemon's [configuration file](web.md#configuration-file) as `workspace-root:`:

```sh
steps run pipeline.yml --workspace-root /var/lib/steps/workspace
steps web                       # workspace/ beside its state database, always
```

- **`steps run` defaults to `workspace/` beside its state database** (`.steps/workspace` next to the pipeline file), as `steps web` does, so the step cache, task caches and the resource cache work with no flag. This is a change: `steps run` used a temp directory removed at exit, so a second run of an unchanged step now reuses its outputs. `volatile:` on a step runs it every time; `--force` runs every step of one run, still filing what they make, so the next run without it is answered by the forced run's outputs. A failed run's build tree stays there for `--resume`; `steps run` never sweeps its default root, because pipelines beside each other share it. Under a root you name, the startup sweep of leftover build trees spares the trees this pipeline's failed and interrupted runs kept, so `--resume` still finds them.
- **`steps test` defaults to a temp directory** removed when it exits, so a test keeps nothing between runs. Name a root to keep its caches.
- **`steps web` always has a durable root** (except under [`artifacts: placed`](web.md#keeping-files-off-this-machine-artifacts), whose default is a scratch directory): `--workspace-root`, or `workspace/` beside its sqlite state file (`.steps/workspace` for the default database, and in the working directory for a postgres one). Every pipeline it serves builds there.
- **`workspace:` in a pipeline is a load error** that names where each of its keys went: `root:` is `--workspace-root`, `cache.resources:` is gone (the resource cache is always on, below), `cache.max_entries:` is `--resource-cache-max`, and `strategy:` needs no replacement.
- **One store for what the caches keep.** Every tree the step cache and the resource cache keep on this machine is filed once, by its content hash, under `store/` in the root. Which entry names which tree is kept in the state database. A resource cache entry is shared by every pipeline in it, as Concourse shares resource caches across pipelines: its key covers everything that decides the fetched bytes. A step cache entry is not: its key names the pipeline, because the same step in another pipeline runs under that pipeline's secrets and over its own `caches:`, neither of which the key holds, so a second pipeline's identical step runs rather than being handed the first one's outputs. Two steps that produce the same bytes still cost one tree. A tree is removed once the database's last entry naming it is evicted; a tree some other state database sharing the root named is left for it. Two state databases sharing one root share bytes, not entries: each keeps its own index, so work cached through one is a miss through the other, run again and filed once more onto the same tree. **The store is bounded by bytes**, as a worker's docker cache is: `--store-max-bytes` (default 8 GiB) of file bytes, least recently used tree evicted first, never the one just filed. An entry whose tree was evicted is a miss, and its step runs again. A tree whose bytes no longer match its hash — edited by hand, say — is never handed to a step: it is removed and the lookup is a miss, so the step runs.
- **A step that runs on this machine works at the same path every run** — a task or agent with no `image:` and no `tags:` gets `steps-work/<hash>` under the root, the hash of pipeline, job and step name, so a tool that keys its own cache on the source directory (Go's build cache) stays warm between runs. Stable when free: a run of the step that overlaps another (two `across:` cells, two builds of one job) takes a throwaway directory as before, the rule [`caches:`](#task-caches-caches) follows. Timing decides speed, never which files a step sees: the path is emptied before every use, so a step there sees its declared inputs and outputs and nothing an earlier run left. Not under `--keep-workspace`, whose step directories stay in the build tree to be read, nor on a resume. A container step's path is already stable inside its container.
- Each input is a copy, and a copy-on-write one where the filesystem offers it: `cp -c` (APFS clonefile) on macOS, `cp --reflink=auto` on Linux (btrfs, XFS with reflink). The root is never hashed, so moving it invalidates no one's cache. The `inputs:`/`outputs:`/mapping declarations themselves **are** hashed unconditionally: they're the step's executed view, so changing them re-runs the step.
- This is corruption hygiene, not a sandbox: shell commands can still reach outside the materialized directory via absolute paths, same as always.
- The provider is built once per CLI invocation and validated at startup — wrong platform, wrong filesystem, missing binaries all fail fast, before any step runs.
- **A root whose filesystem cannot hold an executable bit is refused**, and measured rather than assumed: startup writes a file under the root, sets `0700`, reads the mode back, and removes it. The bit is content — the step cache hashes it — so a root on vfat or exfat (whose `fmask`/`dmask` synthesize a fixed mode), on CIFS without unix extensions, or on 9p/virtiofs under Lima or Docker Desktop would hand back trees whose scripts are no longer scripts, with the cache reading the loss as an edit and nothing reporting it. This is the same refusal a worker gets at the handshake (see [infra.md](infra.md)), for the same reason, on a directory you name rather than a machine you dial.
- **Leftovers from a crashed run are swept at startup** (a SIGKILL'd process never removed its build directory). The sweep only touches directories this provider created, is best-effort, and is skipped under `--keep-workspace` — that flag means "leave the files for me to look at".
- **A step's full output is not in the workspace.** When a step prints past what its record holds, the whole output is stored in the state database, not under the root, because it belongs to the run rather than the build tree and lives exactly as long as the run's record does. See [web.md](web.md#live-runs).
- **`outputs:` on an `across:` step collects**: each cell's capture lands under the cell's own coordinates inside the declared artifact (`findings/alpha/…`) — see [control-flow.md](control-flow.md).

## Cross-build resource cache

Agent and `put` steps make their chains unskippable, so without a cache a real run re-fetches every `get` from scratch. Under a durable root a fetched version is kept and reused by later builds, as Concourse's resource caches are: no pipeline switch, no per-resource opt-out.

- **A cached version's `in:` does not run again.** That is the resource contract — the same version materializes the same content — and it is Concourse's behavior. A type whose `in:` has side effects beyond writing the directory (bumping a counter, posting a notification) is outside that contract; make what varies part of the version.
- **Keyed on content, not plan position** — a hash of the type's `in:` command, the resource's `source:`, the get's `params:`, the version, and execution settings (`image:`/`env:`/`user:`/`network:`), deliberately *not* the get node's merkle hash, so two jobs fetching the same version share one entry.
- **Bounded by count, never age**: `--resource-cache-max` entries (default 50), least-recently-used evicted first.
- **A small tree is filed in the state database, not the store.** A fetched version whose tree packs to 1 MiB or less (a `cron` tick, a webhook body, an issue) rides in its own cache row, so a get that ran on no worker leaves nothing under `store/`. Anything larger is a store tree as before. Read back, the bytes are checked against the row's digest, and a mismatch is a miss. A row is served only to the workspace root that filed it (its id is the `cache-id` file there), so a new or emptied root is still an empty cache.
- **One exception: an `s3` get with `private: true`** is fetched every build, because its `url` file is a link signed for that build ([resources.md](resources.md#the-built-in-s3-type)).
- **A failed fetch is never cached.** **A cache failure never fails a build** — anything wrong falls back to fetching. The startup sweep spares it.
- **A tree in docker stays in docker.** A `get` whose resource type has an `image:` leaves its tree in docker — on its worker (`tags:`), or this machine's daemon when it has no tag — filed there by digest. The cache records which docker holds which digest, not the bytes, so a hit hands the next build that same tree and the first container step to read it mounts a copy-on-write view of it: nothing crosses to this disk unless a host step reads it. A hit first asks that docker to keep the tree for the run (the pin a run's own held outputs get), and one it has since evicted is a miss: the get fetches again. See [infra.md](infra.md#resources-on-workers).
- **A host `get` costs a copy** on a hit (copy-on-write where the filesystem offers it), but no fetch.

## Step output cache (`volatile:`)

The resource cache above keeps what a `get` fetched. This one keeps what a **task or agent step produced**, so the steps that cost money can skip too.

It turns on by itself under a durable root (which `steps run` and `steps web` have by default) — there is no second switch. A step is looked up before it runs, and on a hit its declared `outputs:` are restored into the artifact store and the plan carries on with the next step:

```
agent: reviewer
skip: reviewer (same inputs as an earlier run — outputs reused)
```

Opt a single step out with `volatile:`:

```yaml
jobs:
  - name: publish
    plan:
      - task: stamp
        volatile: true      # produces an artifact, but reads the clock to do
        outputs: [stamp]    # it — so a recorded answer would be a stale one
        run: date +%s > stamp/at
        assert:
          files: [stamp/at]
    assert:
      execution: [stamp]
      outcome: succeeded
```

- **The key is the work, plus the bytes it reads, within one pipeline.** A step's own hashed content (its command or prompt, image, tool grant, declared inputs/outputs and mappings) combined with a content digest of each input artifact as materialized. Deliberately **not** the step's merkle node hash, which carries the whole chain that led to it: two jobs of one pipeline doing the same work over the same bytes share one entry (two pipelines do not; see the store, above), and an upstream step that re-ran and answered *differently* changes the digest, so this step misses and runs. The digest covers paths, file bytes, the executable bit and symlink targets — never mtimes or ownership, which would miss on every run.
- **Agent steps are cached like task steps, and for the same reason.** An agent step is a task running a model; the contract in both directions is that a step's declared inputs identify its work. An agent reaching past them through `run_shell` is the same bargain as a task's `run:` doing it — which is what `volatile:` is for.
- **A step that declares no `outputs:` is never cached.** A hit restores declared artifacts and nothing else, so for such a step there is nothing to reuse — skipping it would just drop whatever its `run:` did, which is why `put:` is excluded too. A step with no outputs therefore already re-runs every time; `volatile:` is how a step *with* outputs says the same thing.
- **What else is never cached**, for the same reason: a step with `verdicts:` or `to:` (a decision the store records and routing keys on), one declaring `context: { from: ... }` (it reads an upstream decision the key cannot see), one with hooks (a hit fires none, like any skip), and an `across:` cell. A `when:` guard is *not* a bar: it is evaluated first, and a step it lets through is work like any other.
- **`volatile:` is only valid on task and agent steps**, and never on a hook — anywhere else it would read as configured while binding nothing, so it is a load error.
- **Requires a durable root.** Same reason the resource cache does: an entry has to outlive the run that wrote it. Without one, nothing is cached and nothing is stored.
- **A hit costs a copy out of the store** (copy-on-write where the filesystem offers it) and a hash of what was copied, never a model call. **A failed step is never cached**, and **a cache failure never fails a build** — anything wrong falls back to running the step. Entries are bounded by count (200), least-recently-used evicted first.
- **A container step's outputs stay in docker**, a task's and an agent's alike. They stay where the step ran — on its worker, or this machine's daemon for an untagged `image:` step — filed there by digest, and the entry records which docker holds which digest rather than the bytes. A hit hands the outputs on as those same held trees, so the next container step mounts a copy-on-write view of them and nothing crosses to this disk unless a host step reads them. The bytes are bounded by that docker's own cache (by size, oldest first, never what a run in flight has pinned); a hit first pins them for the run, and an entry whose trees docker has since evicted is a miss, so the step runs. With `--artifact-store` the outputs still come home, since an off-machine mirror needs the bytes. A collecting matrix's cells are put together on the worker that holds them all, and come home only when they ran on different workers. An `assert: files:` or `shape:`, a task's or an agent's, its `nudge:` included, copies only the files it names out of the step's own container, each up to 16 MiB, and judges those here. An output that is also one of the step's inputs from this machine comes home as the step's changes to it. Each tree that does come home is one `workspace.brought_home` line in the daemon's log, naming the artifact, the worker that held it and what read it here (`step <name> reads it on this machine`, the step cache, the resource cache): the list of what a pipeline placed on workers still copies to this machine. A `load_var:` and an `across:` axis's `from_file:` do not copy it: each reads its one file from the docker that holds the tree (a `workspace.read_held` line names the artifact, the holder and the bytes), under the same size cap as a read here. So do a container agent's `context_paths:` and run-time `message_files:`, and the files a `github-*`, `linear-*` or MCP-backed `put` names in its `params:`, each file up to 16 MiB (`github-assignee` still brings its inputs home). A `when:` guard runs in a container on the worker its step runs on, over the tree already there; the input `dir:` works in still comes home. A path that is a link or a directory there, or that passes through a link, is read from a copy brought home instead, as is any file the holder could not hand over. A step that edits an input a worker holds (`inputs: [repo]`, `outputs: [repo]`) leaves the edited tree there too, copied flat into a volume of its own when the step ends, so the tree it read stays as it was for anything else that names it.

## Task caches (`caches:`)

A directory a task or agent step keeps between runs, on the machine that ran it — Concourse's [task caches](https://concourse-ci.org/tasks.html#caches). For a build tool's own cache (`GOCACHE`, `node_modules`, `~/.m2`): the step still runs, it just starts warm.

```yaml
jobs:
  - name: build
    plan:
      - task: compile
        caches:
          - path: .gocache    # relative to the working directory
        run: |
          if [ -e .gocache/built ]; then echo warm; else echo cold; fi
          touch .gocache/built
      - task: compile         # the same step name in the same job: the same cache
        caches:
          - path: .gocache
        run: |
          if [ -e .gocache/built ]; then echo warm; else echo cold; fi
        assert:
          stdout: warm
    assert:
      execution: [compile, compile]
      outcome: succeeded
```

On a `tasks:` or `agents:` entry it applies to every step using that entry; a step's own `caches:` replaces the entry's, and `caches: []` turns them off. On an agent, it is where `run_shell` builds land:

```yaml test=workspace-agent-cache
tasks:
  - name: test
    caches:
      - path: .gocache
    run: GOCACHE=$PWD/.gocache true

agents:
  - name: builder
    source:
      model: lmstudio/qwen3.8
    tools: [run_shell]
    caches:
      - path: .cache

jobs:
  - name: build
    plan:
      - task: test
      - agent: builder
        messages:
          - Build it.
    assert:
      execution: [test, builder]
      outcome: succeeded
```

- **Scoped like Concourse's**: pipeline + job + step name + path. Renaming any of them starts a fresh cache; two steps sharing a name in one job share one. Every `across:` cell of a step shares its cache.
- **Empty on first use**, and on any other machine — a cache lives where the step ran. A step placed on a worker (`tags:`) keeps its cache on that worker: a docker volume on a `docker+ssh://`, `local:` or cloud worker, a directory under the worker's root on an `ssh://` one. Nothing crosses the wire either way.
- **The place for what a retry needs again.** A container task's `run:` starts each attempt from its image's own filesystem, so a package installed outside the tree is gone by the second attempt; installed under a cache path (or into the tree), it is still there.
- **Kept whatever the step's exit code**, as Concourse keeps it. A step skipped from the step cache never runs, so never touches its task cache.
- **Never hashed, never an artifact.** A warm cache must not make identical work look different, so it reaches neither the merkle hash nor the step cache's key, is not passed to other steps, and is never captured or mirrored to the artifact store.
- **Paths**: relative, inside the working directory. A cache may sit inside an input (`src/node_modules`), shadowing that part of it; it may not be or contain an input, overlap an output, or overlap another cache — a load error each.
- **Concurrent runs of one step**: the first takes the cache, a second starts empty, and whichever finishes last is kept. (Concourse starts both warm from a copy; steps moves the directory rather than copying it, so a multi-GB cache costs nothing to attach.)
- **Lifetime**: here, under a durable root they outlive the run, least-recently-used evicted past 50; without one they last only the run, like everything else in a temp root. On a worker they are bounded only by a `ttl:` (below) — as Concourse's are — so a long-lived worker's disk is yours to watch, unless its mapping sets a size: `docker+ssh://ci@build.example?task_cache_max=100GB` (a whole number of `MB`, `GB` or `TB`) keeps that worker's caches under it, removing the least recently mounted first and never one a running step has mounted. The worker is measured when a step connects, at most once every ten minutes, so the caches can pass the size between measurements. Each removal is logged as `venue.docker.task_cache_evicted` with the volume, pipeline and bytes, and the step's span carries `steps.task_cache.bytes`, `steps.task_cache.evicted` and `steps.task_cache.evicted_bytes`. The same span carries `steps.task_cache.expired` when a `ttl:` emptied a cache on a `docker+` worker, and `steps.task_cache.reaped` when that worker dropped one its pipeline no longer names.
- **Expiring (`ttl:`)**: a cache with a `ttl:` (a Go duration of at least 1s) that went unused longer than that is emptied when a step next mounts it, so that step starts cold — Concourse v8.3's task cache `ttl`. Without one a cache never expires. `@builtin/kaniko-build` and `@builtin/oci-build` set `ttl: 720h` on theirs ([resources.md](resources.md#the-built-in-registry-image-type)); redeclaring `caches:` on a `tasks:` entry or a step replaces that, and an entry with no `ttl:` turns it off. Under `1s`, zero and negative included, is a load error, as in Concourse. Last use is when steps filed the cache back (this machine, `ssh://`) or mounted it (a docker volume), measured by the clock of the machine that holds the cache, never the daemon's against a worker's: the entry's mtime here, a `<key>.used` file stamped by the worker's `date` on an `ssh://` one, and the creation time of an empty stamp volume the worker's docker remakes at each mount. A cache from before its `ttl:` was set, or with no readable stamp, counts as used now. Never one a running step holds: here and on `ssh://` it has moved into that step's directory, and docker refuses to remove a mounted volume, so that step's mount keeps it warm. The reap below also drops an `ssh://` worker's expired caches when a step connects.

```yaml
jobs:
  - name: build
    plan:
      - task: compile
        caches:
          - path: .gocache
            ttl: 720h         # emptied when next mounted after 30 days unused
        run: |
          if [ -e .gocache/built ]; then echo warm; else echo cold; fi
          touch .gocache/built
      - task: compile
        caches:
          - path: .gocache
            ttl: 720h
        run: |
          if [ -e .gocache/built ]; then echo warm; else echo cold; fi
        assert:
          stdout: warm
    assert:
      execution: [compile, compile]
      outcome: succeeded
```

- **Reaped when the pipeline stops naming it**, as Concourse's `set-pipeline` reaps the caches of removed jobs and steps: when a placed step connects to its worker, that pipeline's caches there that its current config no longer declares (a renamed or removed job, step or path) are removed. Only that pipeline's, only on that worker, and never one a running step has mounted. A worker is only reached when a step is placed on it, so a worker nothing runs on keeps what it has; this machine's own caches under the root are bounded instead, least-recently-used past 50.
- **Reaped when the pipeline goes**, as Concourse's go with a destroyed pipeline's jobs: `steps pipeline destroy` removes the pipeline's caches on the daemon's machine: the ones its last config declares under the workspace root, and every cache volume labelled as the pipeline's on the daemon's docker endpoint (untagged `image:` steps and `local:` workers). The destroy answers first; the removal runs behind it. `steps pipeline rename` does the same for the old name: a cache is keyed by the pipeline's name, so the renamed pipeline starts cold (Concourse keys them by job and keeps them). A one-off from `steps run --target` is destroyed once it is trimmed, so its caches go with it. Still never one a running step has mounted, and never a volume steps did not name as that pipeline's cache, whatever its labels say. Untagged `image:` steps share one cache namespace on a docker endpoint, so a `steps run`, or a second daemon, pointed at the same docker with a pipeline of the same name uses those same volumes, and loses them to the destroy too. A placed worker (`ssh://`, `docker+ssh://`, cloud) keeps a destroyed pipeline's caches: the daemon does not reach it to remove them.
- **Clearing**: `steps clear-task-cache pipeline.yml -j build -s compile` empties the step's caches so its next run starts cold — Concourse's `fly clear-task-cache`. `-c .gocache` clears one path (compared cleaned, so `./.gocache/` is the same path). It clears this machine's copy under `--workspace-root` (pass the one the runs used; a daemon's is `workspace/` beside its state database), and for a placed step the worker's too, which takes the same `--worker <tag>=<url>` a run does; an unmapped tag is refused before anything is removed. A cache a running step is using is refused by the worker's docker daemon: reported, the rest still cleared, and the command exits nonzero. On this machine and on an `ssh://` worker a running step has moved its cache into its own directory, so a clear then finds nothing to remove, and the run files the cache back when it ends; as Concourse leaves a cache in use alone, clear again once the run is done. A `launch` worker took its caches with it when the job ended, so there is nothing to clear; a `stopped` one keeps them on a disk only a start reaches, so it takes `--start`, which starts it, clears and stops it again.

## Resuming a failed run

If a step fails, re-running the job from the beginning pays for every expensive step again — and for agent steps it is **lossy**: an agent is not deterministic, so re-running does not reproduce the output that already passed review.

```
$ steps run pipeline.yml --job publish
... 50 minutes ...
steps: error: put "repo": failed to push some refs
run: K7QP2XM4  (resume with: steps run <pipeline> --resume K7QP2XM4)

$ steps run pipeline.yml --resume K7QP2XM4
skip: planner       (already succeeded)
skip: coder         (already succeeded)
skip: reviewer      (already succeeded)
put: repo
```

- **This is not the merkle cache.** The cache asks "has this *content* succeeded before", which is deliberately never true for a put or an agent. A resume asks something narrower and answerable for exactly those steps: "did **this run** already do this one".
- **A failed run keeps what its finished steps left**, which is what the resumed steps continue from, and no build tree on this machine: the record of where each artifact is lives in the run's row of the state database, and goes when `run_history:` reaps the run.
- **Under a durable root a failed run files its artifacts into the store** and keeps only a record of their content hashes, in the state database, so a failed run costs the store's bounded bytes, shared with every identical tree, rather than a copy of its build nobody reclaims. A resume clones each input it reads straight back out of the store, proven against its hash. The trees stay pinned against the store's eviction for 48 hours, the window a docker worker pins a run's held outputs for; past that they are ordinary bytes `--store-max-bytes` may take, and a resume that finds one gone is refused before anything runs, naming the artifact. A resume that succeeds gives its pins back. With every artifact filed the tree itself is removed, and the resume makes it again and removes it when it goes green. `--keep-workspace` keeps the artifacts in the tree instead, to be looked at, and the run then says `workspace kept at <dir>`; so does a run a daemon shutdown interrupts, which the restart resumes at once. Under a temp root (`steps test`'s default) there is no store and the tree is kept as is. (Changed in #259: a failed run's `artifacts/` used to stay in the tree. Changed in #412: the emptied tree and its `held.json` used to stay.)
- **What docker holds for the run is remembered with the run.** An output a container step left in docker instead of bringing home is recorded in the run's row of the state database, so a resumed (or `--replay`ed) step that reads it pulls it then, as the run that made it would have. The held output stays pinned against the worker's cache eviction until the run succeeds, the job's next run finishes, or 48 hours pass, whichever is first, so the job's latest failure can be resumed within that window. An older failure's output is no longer protected, though a resume still finds it until the worker needs the space. If the daemon or worker no longer holds it — evicted after that, or the machine gone — the step that reads it fails naming the artifact and the worker.
- **The job name comes from the run id.** `--resume <id>` alone is enough.
- **Steps are recorded as done on success only.** A failed step is exactly the one a resume must run again.
- **A `load_var:` always runs again**, and so does a block holding one. Its value lives only in the attempt that captured it, so a resume captures it afresh from the kept workspace — the step that failed reads `((.:name))` as before, still hidden.
- **A step reading `context: { from: ... }` refuses the resume when the step it reads would be skipped.** An agent's decision is held only by the attempt that made it, so the reader would be handed nothing; the resume is refused before anything runs, naming both steps. Start a new run.
- **A run is one build.** A `version: every` get builds each version as a run of its own, so a resume continues exactly the version that failed; its siblings are other runs, green or not. `steps runs steps -p <pipeline> <run>` lists what a resume will skip.
- **A resume rebuilds the run against every version it was created with.** Every get's version is recorded as the run starts — fixed gets and `--pin` included, as Concourse records every input of a build — and a resume binds each get to exactly that, never to what the check reports now: a branch re-pushed while the run sat failed is still built at the commit the run began with, and a pinned run resumes with its pin. What no longer exists cannot be rebuilt, so a run whose version its resource's history no longer holds (its `source:` moved, which empties it; `version_history:` keeps a kept run's inputs) refuses the resume, naming the version, rather than choose another. A run that failed before its first get has nothing recorded and resolves as a new run would.
- **A resume never runs a finished step again, so a fix that belongs to an earlier step is a replay, not a resume.** `steps run <pipeline> --replay <run> --from <earlier step>` forks the failed run, skips what came before that step, and runs it under the edit at the versions the run was created with ([`--replay`](README.md#re-running-one-step---replay)).
- **A resume skips finished steps by their place in the plan, so an edit may not move them.** Fixing the step that failed, or anything after it, resumes under the fix; an edit that puts a different step where a finished one was — one inserted ahead of it, or the plan reordered — is refused before anything runs, naming the position and both steps, since the replay would otherwise credit the newcomer as done without running it.
- **A get is not fetched again once a later step of its build succeeded.** Its artifact is kept exactly as the skipped steps left it — a checkout the planner and implementer changed is what the retried reviewer sees — and it says so, `skip: repo (already fetched)`; its hooks do not fire, as for any skip. `steps runs steps` lists no gets: a get is kept whenever a later step of its build is listed. Capturing a step's outputs replaces the artifact without a rename, so a process killed mid-capture can leave it partial or missing; missing is refused (below), partial is what the retried step sees.
- **A run keeps what it made** while it has work left (a green build's is removed). So a resume is refused before anything runs — no hooks, no run put back in flight — when the build still has work left and what it would continue from is gone: a tree kept with files in it (`--keep-workspace`, an interrupted run) that was removed, or a filed artifact the store no longer has; a kept tree that lacks an artifact the resume would keep fails at that get, naming the artifact and the tree. A `version: every` cursor already took the version, so a plain new run will not select it again: start one with `--pin <field>=<value>` to rebuild it. A run whose build went green and failed only in a job hook or assertion has nothing to keep: its gets fetch again into a fresh tree, every plan step is skipped, and the job's hooks run on real artifacts.

## A daemon restart resumes the build it interrupted

When `steps web` stops with a build running, the next start picks the build up rather than starting it over. This is the same resume as `--resume`, done for you: Concourse's build tracker re-runs a build the restart orphaned, and the steps it finished short-circuit.

- **The run keeps its id.** Its queue row goes back on the queue carrying the run, and the run it starts is the same run continued: same page, same history, one entry in `steps runs`.
- **Every step the run finished is skipped**, of every kind — a task, a get, an agent, a put. **The step that was cut off runs again from scratch**, in the tree the finished steps left, unless its command is still there to pick up (next).
- **A container command the restart interrupted is picked back up.** A task's `run:` on a `docker+ssh://`, `local:` or untagged `image:` step runs as the main process of a container of its own (see [infra.md](infra.md#container-execution-image)), so it keeps running while the daemon is down. The resumed step finds it by a name derived from the run, the step's place in the plan and its attempt, adopts the volumes it is writing, shows the output from where the last daemon stopped recording it, and takes its exit code; its `outputs:` are the ones that command wrote. A command that finished while the daemon was down is picked up the same way. A command that is gone (removed, a worker rebooted) is the case above: the step runs again. Steps inside `in_parallel:`, `across:`, `ensemble:` and `race:` are found by their branch or cell; a hook's command is not picked up. A get's `in:` and a resource `out:` survive a [dropped connection](infra.md#when-a-machine-goes-away-and-what-is-recorded) but not a restart: the resume runs them again.
- **The workspace is kept for it.** The restart's sweep of stale build directories under the root leaves the tree of every run it is about to resume.
- **Agent steps are never reattached.** A conversation lives inside the daemon, and a CLI agent's tools call back into it, so a restart ends the conversation it was in. What recovers an agent is this resume (a finished agent is never asked again), the [step cache](#step-output-cache-volatile) (an agent whose inputs did not change is restored rather than run), and [`attempts:`](attempts-timeout.md) (the interrupted agent's own retry budget).
- **A run somebody aborted is never resumed**, and neither is one that had already finished when the process died: the restart closes its queue row with the run's own status rather than queueing it again.
- **When there is nothing to resume in, the job is built from the top as a new run** — the tree is gone, or the run's record cannot be trusted (the reasons `--resume` refuses, above). The interrupted run stays aborted beside it, and the daemon logs `web.job.resume_refused` saying why.
- **Which builds a shutdown interrupts at all** is [`interruptible:`](infra.md#interruptible--what-a-shutdown-does-to-a-running-build)'s question; a build that was waited for and finished needs no resume. A daemon killed outright (`SIGKILL`, a lost machine) leaves every build running, and every one is resumed.

See also [infra.md](infra.md) for `image:`, which composes with workspace isolation — a containerized step still only sees its declared inputs/outputs.
