# Infrastructure Features

Running pipelines beyond one-shot host execution: containers (`image:` and its settings), remote workers (`tags:`), the artifact store, and the `steps web` scheduling controls (triggers, `passed:`, concurrency, history, shutdown). Examples fenced `noexec=docker` validate but aren't executed by the docs suite; the worker examples run on `local:` workers, against this machine's docker daemon; the rest run as shown.

## Container execution (`image:`)

By default every pipeline-defined command (a resource type's `check`/`in`/`out`, a task's `run:`, an agent's `run_shell`/custom tools) runs on the host via `sh -c`. Setting `image:` on a `resource_types:` entry, a top-level `tasks:` entry, or an `agents:` entry runs that entity's commands in a container from that image instead — **one container per step**, started on the step's first command and removed when the step ends.

```yaml noexec=docker
resource_types:
  - name: releases
    image: alpine/git           # check/in/out run in this image
    config:
      check: |
        git ls-remote --tags https://github.com/jtarchie/ci.git | tail -1 | awk '{print "[{\"ref\": \""$2"\"}]"}'
      in: echo {{ .version.ref | shellquote }} > ref

resources:
  - name: tags
    type: releases
    source: {}

tasks:
  - name: build
    image: golang:1.26          # this task's run: (and fix-loop re-runs) run here
    inputs: [tags]
    run: cat tags/ref && go version

agents:
  - name: reviewer
    source: {model: openrouter/qwen/qwen3.7-flash, api_key_env: OPENROUTER_API_KEY}
    image: python:3.12          # this agent's run_shell/custom tools run here
    tools: [read_file, run_shell]

jobs:
  - name: verify
    plan:
      - get: tags
      - task: build
        image: golang:1.25      # every one of these is a STEP-level override,
        env: [BUILD_TAG]        # applying to this step and no other use of the
        user: root              # tasks: entry above
        network: host
        privileged: true
        container_limits:
          cpu: 512
          memory: 2147483648
      - agent: reviewer
        inputs: [tags]
        messages:
          - "Sanity-check the fetched tag."
```

- **Step-level override**: a `task`/`agent` step's own `image:` overrides the referenced `tasks:`/`agents:` entry's image for that step only. It's inherit-only — a non-empty step `image:` always wins, and there's no way to force host execution from a step when the task/agent sets one. `image:` is invalid on `get`/`put` steps (a put's image comes from its resource type).
- **Container shape**: the step creates one container over the Docker engine API (never by spawning `docker`), with a keepalive as its process, and runs the step's short commands in it as execs: a `when:` guard, an agent's tools, a resource `check:`. **A task's `run:` and a resource's `in:`/`out:` run as the main process of a container of their own** instead, on the same volumes, image, user, network, limits and env, with docker's `json-file` log driver. The runtime keeps a main process's output and exit code for as long as the container exists, which is what lets steps [find the command again](#when-a-machine-goes-away-and-what-is-recorded) after losing contact with it; an exec keeps neither. It costs one container start per command, roughly 0.2 to 1 second. **An untagged step runs exactly as one tagged onto a [`local:` worker](#two-kinds-of-worker)**: its tree is poured into docker volumes and mounted at the step's [working directory](#the-working-directory-in-a-container), never bind-mounted from this machine, so a daemon in a VM, on another machine (`DOCKER_HOST=tcp://…`), or under podman sees the same thing, and what runs on your laptop runs the same way on a remote worker. The step's declared `outputs:` stay in this machine's docker, filed by digest, until something here reads them, exactly as a [placed step's do](#resources-on-workers): the next container step mounts a copy-on-write view of them and nothing moves, while a step with no `image:`, a `put` whose type runs a command here, a resume or a replay pulls them home (the step cache files them where they are) the moment it needs them. `steps runs where` shows the difference in the step's bytes received. The cells of a collecting matrix leave theirs there too, put together into the one collected artifact when the matrix ends. A `get` whose resource type has an `image:` keeps its fetched tree the same way. An output that is also an input from this machine comes home as the step's changes to it — the files it wrote, and the ones it removed — rather than whole, so a one-line edit in a large repository moves about one file; anything written outside `outputs:`, and whatever a command that timed out or was cancelled wrote, stays in the volume and is gone with it. Its `caches:` are volumes on this machine's docker, emptied by `steps clear-task-cache`. `STEPS_WORKER` stays unset, and `steps runs where` lists the step with tag `-`. A step with no tree — a resource `check:` — still runs in a plain container. No host environment variables are passed in; the container starts from the image's own env plus steps' [build metadata](#build-metadata-steps_run_id-).
- **State persists across an agent's commands.** An agent that installs a package, exports a variable, or `cd`s in one `run_shell` call sees it in the next — the calls share one container. As a fresh container per command, the two-call pattern every model reaches for (`pip install x` then `python y`) simply did not work. So does a process left running, which is how an agent step gets [a database or a fake API of its own](#a-dependency-for-one-step). State does *not* carry across steps.
- **A task's `run:` starts from the image's own filesystem**, every attempt. The step's tree, its `outputs:` and its `caches:` are volumes and carry over between [`attempts:`](attempts-timeout.md); what a command left in the container's own filesystem (an `apk add`, a file in `/tmp`) does not, so a second attempt never runs on the first one's leftovers. A `run:` gets no terminal stdin, as under Concourse: a command that may outlive the connection to it cannot read a keyboard.
- **Nothing is left running.** Teardown force-removes the container it created — on the failure and cancellation paths too. A command container is removed once its exit code is taken, and an abort or a `timeout:` stops it when it fires: TERM, ten seconds' grace, then removal by force. It is not created to remove itself, since a self-removing container takes its own postmortem with it. If the steps process is killed outright, the container is labeled with that process's id and host, and the next run on that machine that uses images removes every container whose process is gone; failing that, the keepalive expires (24h) and the container sits stopped until then.
- **Lazy**: a step whose command is skipped, or that fails before running anything, never starts a container.
- **Exit codes pass through unchanged**, including docker-level failures (125 daemon-side, 126/127 unrunnable/missing command). A bad image surfaces to an agent as ordinary tool-result data, not a crash; the failure is reported once and remembered, so it isn't re-attempted on every command in a conversation.
- **Fail-fast validation**: if any `image:` is set anywhere in the config, the job pings the docker daemon before planning or executing anything. Only the daemon is checked: no `docker` binary is needed on `PATH`.
- **Images are pulled up front**, right after that check, rather than implicitly on first use — an implicit pull's progress lands in the first command's output and its download counts against that step's `timeout:`. Images already on the daemon are skipped via a local inspect, so a warm run costs milliseconds; an image that can't be pulled fails the run before any step starts. Two kinds are pulled at step start instead, still outside the step's `timeout:`: an [image a step names by tag](#an-image-by-tag), pulled by the digest the run checked, and an [image a `get` fetched](#an-image-a-get-fetched), which has no reference until its get runs.
- **Cache hashing**: `image` folds into the relevant node content whenever it's non-empty — an image change alters what a command actually executes against.

### A dependency for one step

A spec that needs a database, or an assessment that needs a server to assess, runs that dependency inside its own step's container. Each `run_shell` call and custom `run:` tool of an agent is an exec into the step's one container, so a process one command leaves running in the background is still up for the commands after it, and they reach it on `127.0.0.1`:

```yaml test=infra-background-dependency
agents:
  - name: prober
    source: {model: lmstudio/qwen2.5-coder}
    image: alpine:3
    tools:
      - name: start_api
        description: Start the fake API on loopback port 8080, in the background.
        run: |
          setsid sh -c 'while :; do echo pong | nc -l -p 8080; done' >/dev/null 2>&1 &
      - name: ping_api
        description: Ask the fake API for its answer and record it in reply/ping.txt.
        run: |
          for i in 1 2 3 4 5 6 7 8 9 10; do
            nc 127.0.0.1 8080 </dev/null > reply/ping.txt && [ -s reply/ping.txt ] && exit 0
            sleep 0.2
          done
          exit 1

jobs:
  - name: probe
    plan:
      - agent: prober
        outputs: [reply]
        messages:
          - "Start the API, then ping it."
        assert:
          tool_calls:
            - name: start_api
            - name: ping_api
          files: [reply/ping.txt]
      - task: show
        inputs: [reply]
        run: cat reply/ping.txt
        assert:
          stdout: pong         # only the server start_api left running could have said so
    assert:
      execution: [prober, show]
      outcome: succeeded
```

`start_api` returns at once and leaves the listener running; `ping_api`, a separate exec, finds it on loopback. The docs suite runs this block wherever a docker daemon answers.

Without an `image:`, a command runs on the host instead. There, under `steps web` or any run whose output reaches nobody, what it leaves running in its process group is killed when it ends, as Concourse destroying a task's container would, and only a process that left the group with `setsid` survives; an interactive `steps run` keeps the terminal's foreground group, so leftovers keep running. Either way a leftover still holding the command's output is waited on for two seconds, then let go, and the command's own exit status stands.

- **A task's `run:` is one command in [a container of its own](#container-execution-image)**: start the dependency and use it in the same script. It ends with that script, because the container ends with its command, so a re-run under `attempts:` starts it again from the image.
- **`setsid … &`, output redirected.** `setsid` puts the process in a session of its own, apart from the command that started it. Send its output to a file: a process still writing to the command's stdout holds that stream open after the command ends (about two seconds per command, measured on Docker Desktop) and mixes its lines into the step's.
- **Wait for it to answer.** `&` returns before the process listens, so poll, as `ping_api` does, or use the dependency's own probe (`pg_isready`, `redis-cli ping`).
- **It lives no longer than the step.** An agent's dependency goes when teardown removes the step's container with everything running in it, a task's when its `run:` ends, so the next step, the next run and a retried job each start a fresh one. State is per step, never shared.
- **Only with `image:`.** On the host nothing bounds it: steps does not reap what a command leaves running, so it outlives the step and the run. A host step stops it itself before its command ends (`trap 'kill $pid' EXIT`).

Three rules follow from where the dependency lives:

- **It is co-placed by construction.** It runs in the step's own container, so it is wherever the step is — this machine or any [worker](#remote-workers-tags). A dependency in a second container would need a network between the two, and a docker network belongs to one daemon: it could never follow a placed step.
- **An image's `ENTRYPOINT` is not run.** As in Concourse, steps runs its own command in the container, past the image's `ENTRYPOINT` and `CMD`: a task's `run:`, and the process an agent's tools, a `when:` guard and `assert:` exec into. A server image's entrypoint does not start the server, so a step starts it, as below. What the image needs is `sh` on its `PATH`.
- **The build tree is an input, or scratch — never both an input and an output.** Building the dependency in a directory the step lists in both `inputs:` and `outputs:` makes steps work out what the build deleted there, which on a docker+ worker is the overlay's deletion inference ([#299](https://github.com/jtarchie/steps/issues/299)). Keep the source an input, or build in a directory the step does not declare (gone with the container), and return only the small artifacts it declares as outputs of their own.

#### Warm infra: bake it, or run it outside the pipeline

A dependency whose setup is the expensive part — a schema load, a seeded index — does not have to stay up between runs to start fast. Do the setup once, when the image is built, so the step only opens a data directory that is already full:

```dockerfile
FROM postgres:17-alpine
# Not the image's declared VOLUME: a build writes nothing that survives into a volume path.
ENV PGDATA=/var/lib/postgresql/seeded
COPY schema.sql /tmp/schema.sql
RUN mkdir -p "$PGDATA" && chown postgres "$PGDATA" \
 && su postgres -c 'initdb && pg_ctl -w start && psql -f /tmp/schema.sql && pg_ctl -w stop'
```

```yaml noexec=docker
jobs:
  - name: specs
    plan:
      - task: count
        image: ghcr.io/acme/seeded-postgres:2026-11
        run: |
          su postgres -c 'pg_ctl -w start -l /tmp/postgres.log' >/dev/null
          psql -U postgres -tAc 'select count(*) from widgets'
        assert:
          stdout: "2"
    assert:
      execution: [count]
      outcome: succeeded
```

`pg_ctl -w` backgrounds the server itself and returns once it accepts connections, so it needs neither `setsid` nor a poll. The warm state is versioned with the code that defines it: a schema change is a new image tag, which [moves the step's cache key](#container-execution-image) like any other `image:` change, rather than mutable state on a daemon.

Infra that is genuinely shared — one server many jobs reach over time — belongs to the operator's process manager (systemd, launchd, a compose file), not to a pipeline: nothing in a pipeline stops what it starts, so a pipeline is the wrong owner for something meant to stay up. A step reaches it as it reaches any outside service, by address — from a container on this machine, through [`extra_hosts:`](#host-aliases-extra_hosts).

### The working directory in a container

A container step works in a path that belongs to the container. It is the same on this machine's daemon and on any worker, and it names nothing on the machine that started the step. The layout is Concourse's:

| Step | Working directory |
|---|---|
| `task`, `agent` | `/tmp/build/<8 hex characters>` |
| a `get` (the resource type's `in:`) | `/tmp/build/get`, which is the fetched artifact |
| a `put` (the resource type's `out:`) | `/tmp/build/put`, with each input a directory beneath it |
| a resource `check:` | none: it has no tree |

- **Inputs, outputs and `caches:` are directories under it, by name**: `/tmp/build/<id>/repo`. A step's `dir:` is resolved against it. Nothing in a pipeline changes, since all of these were already relative.
- **The 8 characters are the first four bytes of the SHA-256 of the step's name** (`task: build` is always `/tmp/build/` + the same eight), which is Concourse's rule: the same on every run, in every job, on every worker. That is deliberate. Concourse tried a path that changed with each build and took it back within months because pipelines had come to rely on the stable one, and the cost is measurable: Go keys its build and test caches on the absolute source directory, so with a `caches:`-backed `GOCACHE` a path that moves between runs recompiled every package of the module and re-ran every cached test, where the stable path recompiled nothing and reported every test `(cached)`. npm's cache does not care either way.
- **Do not hard-code it.** Use `$PWD`, or relative paths. Two steps with the same name share a path, each in its own container.
- **An agent is told this path as its working directory**, and nothing it is shown names the host: an oversized tool result is saved under `.steps-agent-out/` in it (see [containers on a worker](#containers-on-a-worker)), and an `assert: files:` reminder spells paths relative to it.
- A step with no `image:` runs on the host, in the step's own directory there, as before.

Where steps differs from Concourse: an `in:` or `out:` here is a shell command template, not an executable handed the directory as its first argument, so it runs **with** `/tmp/build/get` or `/tmp/build/put` as its working directory (Concourse runs the executable from `/` and passes the path).

### An image by tag

A task or agent in a job's plan, or a hook on one of its steps, that names its image by tag (`image: golang:1.23`, on the step or on its `tasks:`/`agents:` entry) runs whatever that tag points at when the run starts, as Concourse checks a task's `image_resource` every build. A tag is a movable name a registry can point at new content at any time; a digest (`sha256:…`) is the fixed fingerprint of one exact image.

```yaml noexec=docker
jobs:
  - name: build
    plan:
      - task: follows-the-tag
        image: golang:1.23             # checked when the run starts
        run: go version
      - task: pinned
        image: golang:1.23@sha256:0f1a73a2c9d1a6b0e4ad8a1a3d3e0c1b2f6f0b8e9c5d4a3b2c1d0e9f8a7b6c5d
        run: go version                # no registry request; works offline
```

- **A tag is a hidden resource.** Each distinct tag becomes a built-in `registry-image` resource steps declares for you (named `steps.image.…`, a prefix no pipeline may use for a resource or a get), and each step that runs the tag gets it, exactly as a step whose `image:` names a get's artifact does. Its versions are the digests the tag has named, kept in the version history and bounded by `version_history:` like any resource's. It is on no resource list, no pipeline graph, and nothing polls it.
- **One check per run.** When a job run starts, steps checks each tag once, anonymously, and every step of the run that uses the tag runs that digest — on this machine and on every worker — so a tag that moves halfway through a run cannot split it. Under `steps web` the check is the run's, never the poller's: a tag costs one registry request per run and none between runs.
- **The run shows it as a get.** Each step that runs a tag has a `get` row under its own, named after the tag, whose transcript prints the full `repository:tag@sha256:…` — so pinning is a copy-paste.
- **Pinning is docker's own grammar**, `repository:tag@sha256:…`, on the step or on its `tasks:`/`agents:` entry; the most specific one wins, as for any `image:`. A pinned image is never checked, so a pinned run makes no registry request.
- **A resource type's tag is checked by what uses it.** A `resource_types:` entry's `image:` tag (or a `type: registry-image` entry's `source:`) is a hidden resource too, checked when a run that gets or puts one of its resources starts and before each poll of them, as Concourse checks a type whenever one of its resources is used; `check`, `in` and `out` then run that digest. A get hashes the digest, so it fetches again after the tag moves. The resource keeps its version history, which belongs to the tag as written: here steps differs from Concourse, where a new type image starts the resource's history over. A failed check runs the digest last filed, else the tag as the daemon finds it. A private image is checked with the login its pull uses (`image_login:`, or `source.username` and `source.password_env`). The resource's page and `steps resources -p <pipeline>` show each type's image as `tag@sha256:…`.
- **A job-level hook's tag** is checked with the run's others, and the hook runs that digest.
- **An `mcp_servers:` entry's tag** is checked by each run whose agents (or mcp-backed resources) reach the server, which then starts in that digest; an agent step hashes it, so the step runs again after the tag moves. `steps mcp tools` and `steps validate --live`, which connect outside any run, look it up too.
- **An MCP export's tag** belongs to no run, so a call checks it: at most once a minute per tag, and every call in between runs the digest last found. An `mcp_servers:` entry the export reaches is checked when the export is first used after a `pipeline set` or a restart, and keeps that digest while the connection lives.
- **Cache**: the step hashes the digest, not the tag, so when the tag moves a step that was cached runs again, and while it stays put the step is skipped as unchanged.
- **When the check fails, the step still runs if it can.** With a digest already filed for the tag, the run uses the newest one, as a get builds from recorded history when its check fails. With none, a step on this machine runs the copy the daemon holds, or the daemon pulls the tag, and the transcript says which; either way it hashes the registry digest the daemon recorded for the image (its own image id only for an image built on this machine), the same one an online run would. Nothing the fallback found is filed as a version. Only when the daemon's pull fails too does the step fail, naming both errors. A step on a worker leaves the tag to the worker's daemon.
- **Not checked**: an image written as a template (an `across:` cell's `image: "golang:{{ .version }}"`, or a `((.:name))` a `load_var:` fills in), which does not exist until the step renders it; and every tag of a pipeline that declares its own `registry-image` type. These keep docker's pull-if-absent.

### An image a `get` fetched

A step's own `image:` may name an artifact an earlier `get` in the same plan fetched, instead of an image. The step then runs in exactly the image that version names, so moving a pipeline onto a new toolchain is a new version upstream rather than an edit to the pipeline.

```yaml noexec=docker
resources:
  - name: toolchain-image
    type: registry-image               # built in; version = {digest}
    source: {repository: ghcr.io/me/toolchain}

jobs:
  - name: implement
    plan:
      - get: toolchain-image
      - task: build
        image: toolchain-image         # runs ghcr.io/me/toolchain@<the digest fetched>
        run: go version
```

- **The reference is `source.repository` + `@` + `version.digest`**, the shape of the built-in [`registry-image`](resources.md#the-built-in-registry-image-type) type; a resource of any type that follows it works. The repository is read only from `source:`, never from the version: a check, a webhook or a `--pin` can choose which content of the author's repository runs, never which repository. The digest must be `sha256:<64 hex>` or `sha512:<128 hex>`; anything else (a tag such as `latest`) fails the step, naming the get.
- **A digest, not a tag, is the point.** A version names one exact image, so which content runs moves only when the resource finds a new version; a step that wants to follow a tag without a resource names it [by tag](#an-image-by-tag).
- **The get must come earlier in the plan**, checked by `steps validate` and `steps pipeline set` like an input. It need not also be in the step's `inputs:` (as in Concourse): the daemon pulls the image, so the artifact's files are never read — an `in:` that writes only metadata is enough.
- **The name is an artifact if it is a resource's name or a get's name in the job.** Artifact names cannot contain `:`, `/` or `@`, so only a bare image name such as `alpine` can collide; the error for a resource no earlier get fetches says to rename the resource if the image was meant.
- **Pulled at step start**, for a step running on this machine: after its get, before its `when:` guard (which runs in the same image), and outside its `timeout:` and `attempts:`. A warm daemon costs a local inspect. A placed step's worker pulls it as it would any image. The transcript notes which reference the step resolved to.
- **Cache**: the resolved reference is what the step hashes, so a new digest runs the step again rather than skipping or reusing it.
- **The pull's login is the resource's**, as in Concourse: a `registry-image` resource's `source.username` and `password_env` go with the pull of exactly the reference its get named, and with no other pull. steps never reads docker's `config.json`, a credential helper or a keychain, so an `image:` written as a string (`image: alpine:3`) is pulled anonymously; a private image comes through a [`registry-image`](resources.md#the-built-in-registry-image-type) get that names a login. A registry's refusal says so.
- **Only a step's own `image:`** (including an agent step's override of its `agents:` entry, and a step hook's). A `tasks:`, `agents:` or `resource_types:` entry naming a resource or any job's get, and an artifact image in a job-level hook, are load errors: none of them can see a build's gets. A task's `outputs:` cannot be an image — only an earlier get of the name satisfies `steps validate` — and an artifact name arriving through a `load_var:` fails the step.

### Colima

**Colima works with no changes and no flag.** `colima start` makes its own docker context the selected one, and the selected context is where steps looks for a daemon (after `DOCKER_HOST`). No `docker` binary is needed for that, or for anything else: steps reads the context from docker's configuration and talks to the socket it names.

### Podman

steps talks to the daemon over the docker engine API, and podman serves a compatible one — so **podman works with no pipeline changes**. `image:`, `network:`, `user:`, `env:` and the rest mean what they mean under docker. Verified by running the whole docker-backed test suite, end-to-end tests included, against podman 6.1 on a macOS `podman machine`.

The one thing to do is say where the socket is. steps finds a daemon the way `docker` does (`DOCKER_HOST`, then the selected `docker context`), and podman writes neither:

```bash
export DOCKER_HOST="unix://$(podman machine inspect --format '{{.ConnectionInfo.PodmanSocket.Path}}')"   # macOS
export DOCKER_HOST="unix://$XDG_RUNTIME_DIR/podman/podman.sock"   # Linux, after: systemctl --user start podman.socket
```

Skip it if `podman-mac-helper` or the `podman-docker` package already put a socket at `/var/run/docker.sock`. A podman connection that is an `ssh://` URI is refused, as an `ssh://` `DOCKER_HOST` is: steps does not dial ssh itself. Map a tag to a [`docker+ssh://` worker](#two-kinds-of-worker) instead, which forwards the remote socket and works through it.

- **Short image names resolve to Docker Hub**, as under docker: `image: alpine:3` works. (The `podman` command line may prompt for a registry; its docker-compatible API does not.)
- **Private registries: no login to make.** steps sends a pull the login its `registry-image` resource names and reads none of docker's or podman's own, so `podman login` changes nothing here.
- **A `podman machine` is rootless unless `podman machine set --rootful` made it otherwise**, and the socket above is then the `core` user's, not root's. `podman machine inspect --format '{{.Rootful}}'` says which.
- **[Building an image](resources.md#the-built-in-registry-image-type) works unchanged, rootless included.** Both build examples there — `moby/buildkit` with `privileged: true`, then a `registry-image` put — passed against podman 6.1 on a macOS `podman machine` (Fedora, SELinux enforcing), rootless and rootful alike, pushing the same digest. Under rootless podman `privileged: true` is root only inside the user's namespace: every capability, no seccomp filter, no SELinux confinement, `/proc` and `/sys` unmasked, and nothing more on the machine than that user has. That is enough for BuildKit to mount and unshare, so the rootful `moby/buildkit` image builds there, `RUN` steps included.
- **The unprivileged rootless recipe is not expressible, and not needed.** `moby/buildkit:rootless` without `privileged:` builds under rootless podman only with security options steps has no field for: `--security-opt label=disable --security-opt seccomp=unconfined` plus either `BUILDKITD_FLAGS=--oci-worker-no-process-sandbox` (an `env:` can say that) or `--security-opt systempaths=unconfined`. Without `label=disable`, SELinux refuses BuildKit's `/dev/pts` mount whatever else is set; `/dev/fuse` was not needed. `privileged: true` is the one knob, and it covers all of these.

A task's `run:` [outlives a dropped connection](#when-a-machine-goes-away-and-what-is-recorded) under podman too, because steps holds to three rules measured on both runtimes: the command container is created with the `json-file` log driver (podman maps it to its file driver; its default `journald` drops lines under load), the resume point is a byte count per stream rather than a timestamp (podman's timestamps are shared by thousands of lines), and following the log only shows output live, never decides it is complete (podman ends a follow early on an exited container, so steps reads the log once more after the exit code). The suite runs no podman test of this.

Not verified, and expected to need care:

- **Rootless podman on a Linux host other than a `podman machine`'s Fedora.** A step's tree is overlay volumes under the daemon's own storage; the machine's rootless podman mounts them, but an older kernel or an AppArmor host (where `privileged:` drops a different confinement) has not been run against. If a step fails mounting its inputs, that is where to look.

### CLI agents

For a [CLI-backed agent](agents.md#cli-backed-agents-claudesonnet) (`source.model: "@claude/..."`), `image:` containerizes the step's **tools** — exactly as it does for a hosted agent — never the CLI process itself. The CLI is always a host subprocess of the `steps` process; only the `run_shell`/custom-tool/MCP execution a bridged call performs happens inside the container, through the same `toolEnv.runner` a hosted agent's tools already run through.

That single fact is why a CLI agent's containerization has none of the machinery a "containerize the whole CLI" design would need:

- **No credentials cross into any container.** The subscription login (or `source.api_key_env:`) stays in the `steps` process's own environment, forwarded to the CLI's host-side subprocess exactly as it would be for an uncontainerized step. There is no macOS-Keychain-vs-Linux-file asymmetry to reason about, because nothing about authentication changed.
- **The bridge stays loopback, always.** The MCP server the CLI's tools reach back through never has to be dialled from inside a container — the CLI itself is never in one — so there is no `host.docker.internal` reach analysis and no wider bind to reason about.
- **`network: none` is a coherent, useful sandbox**, exactly as it is for a hosted agent: cutting the container's egress narrows what the step's shell commands can reach, and never touches the bridge the verdict comes back on, since that bridge was never inside the container.
- **The CLI is needed on the host, always** — `steps validate`'s PATH check applies to every CLI agent uniformly, whether or not any of its steps names an `image:`. A CI runner with docker and no `claude` on PATH gets a validate failure naming the orchestrator, which is the machine that actually needs the binary.
- **A held input stays on its worker for a CLI agent too.** Its tools reach the tree over the bridge and the CLI itself loads nothing from it, so the process runs in an empty temporary directory, removed when the step ends, and only what a hosted agent would read here comes home ([below](#what-travels-and-what-stays)). **`settings: project` is the exception**: the repository's `.claude/` loads from the directory the CLI runs in, and its hooks run commands against whatever files they like there, so the CLI runs in this machine's copy of the step's tree and every input comes home for it. Declared `outputs:` stay on the worker either way.

**`tags:` places those tools on a worker**, by the rule a hosted agent follows: the conversation stays here, the tools move. It needs `image:`, since the container is the thing being placed; `tags:` on a CLI agent without one is refused, as it is for a hosted agent.

```yaml noexec=cli
agents:
  - name: implementer
    image: golang:1.27
    source:
      model: "@claude/sonnet"
    tools: [read_file, write_file, edit_file, run_shell]

jobs:
  - name: build
    plan:
      - task: seed
        outputs: [repo]
        run: echo "package main" > repo/main.go
      - agent: implementer
        tags: [builder]        # --worker builder=docker+ssh://ci@build-box, or builder=local:
        dir: repo
        inputs: [repo]
        outputs: [repo]
        messages:
          - Make the package build, and run go vet.
        assert:
          files: [repo/main.go]
```

- **`run_shell`, the file tools and custom `run:` tools all execute in the container on the worker**, in the step's [working directory](#the-working-directory-in-a-container) with `dir:` applied, and see `STEPS_WORKER`. The step's declared `outputs:` stay on a docker+ worker when it ends, and an `assert: files:` check reads the files it names out of the container, so the check is against what the tools wrote there.
- **What the CLI process itself reads stays on this machine, as it was when the step began**: [`settings: project`](agents.md#cli-backed-agents-claudesonnet) loads the repository's `.claude/` from the orchestrator's copy of the step's inputs, and `context_paths:` are read before the conversation starts. An edit the agent makes to `.claude/` during the step is not seen by the running CLI. This is equally true of an untagged `image:` step, whose container is a volume and never this directory.
- **The CLI's own prompt still names this machine's directory.** steps tells the model the container's working directory, and every tool result it returns names only that. But the CLI is a process started in the orchestrator's copy of the step, and a coding CLI describes its own working directory to its model in a prompt steps does not write. A path the model takes from there does not exist in the container; the tools resolve relative paths, which is what to ask for.
- **Still refused beside `tags:`**, as for a hosted agent: a sub-agent grant, and a stdio `mcp_servers:` entry with a relative `cwd:`.
- The usual reason to do it: a CLI agent that builds and tests a repository otherwise spends the orchestrator's CPU, disk and docker daemon, which is why such jobs are usually held to `max_in_flight: 1`.

One thing containerizing a CLI agent's tools does **not** fence: `web_fetch` is an in-process HTTP implementation on both the hosted and the CLI path, not a shell tool, so `network: none` narrows `run_shell` and custom tools without touching it.

## Remote workers (`tags:`)

Every step of a job runs on the machine `steps` runs on. `tags:` places one somewhere else — a GPU box, a different OS or arch, a machine that holds hardware or credentials the orchestrator does not:

```yaml test=infra-worker
jobs:
  - name: train
    plan:
      - task: prepare
        outputs: [data]
        run: echo seed > data/seed.txt
      - task: train
        tags: [gpu]
        image: alpine:3
        inputs: [data]
        outputs: [model]
        run: |
          echo "trained from $(cat data/seed.txt)" > model/report.txt
          echo "worker: ${STEPS_WORKER:-none}"
        assert:
          stdout: "worker: gpu"
          files: [model/report.txt]
    assert:
      execution: [prepare, train]
      outcome: succeeded
```

The pipeline names a **capability**; the invocation names the **machine**:

```console
steps run --worker gpu=docker+ssh://jt@gpu-box pipeline.yml
```

Keeping machines out of the pipeline file is what lets the same pipeline run on somebody else's fleet — the split Concourse draws between a step's `tags:` and a worker's advertised ones.

### Two kinds of worker

A worker URL's scheme decides how much of the machine steps uses, and it is the one choice here worth making deliberately:

| Scheme | The step runs | The worker needs | Keeps anything between steps |
|---|---|---|---|
| `ssh://host/path` | **bare**, in the worker's own `sh` | sshd, a POSIX shell, `tar` | no |
| `docker+ssh://host` | in a **container** on the worker's own docker daemon | sshd, docker, the ssh user in the `docker` group | yes — inputs and outputs, by content |
| `local:` | in a container on **this** machine's daemon | docker here | yes |
| `aws://…` | in a container on the instance's daemon, reached over SSM | SSM agent, sshd, docker | yes |
| `gcp://…` | in a container on the instance's daemon, reached over IAP | sshd, docker, guest attributes | yes |
| `do://launch/…` | in a container on a droplet's daemon, reached over ssh to its public address | an image with sshd, cloud-init and docker | yes |
| `fly://launch/…`, `fly://stopped/…` | in a container on a Fly Machine's daemon, reached by an ssh TCP forward inside a WireGuard tunnel | an image with dockerd (the default is `docker:dind`) | yes |

Nothing is installed on a worker and no `steps` binary goes anywhere. `?binary=` and `?shim=`, options of a removed per-session agent, are refused when the mapping is read, with a message naming what replaced them, because a mapping that silently ignored them would run the step somewhere other than the operator thinks.

- **`ssh://` is the smallest contract a machine can offer.** The step's tree goes over as a tar stream into a fresh directory, the command runs through the remote shell, and the declared outputs come back as a tar stream; the directory is removed when the step closes. Nothing is cached, so every step of a job re-sends its inputs — the price of asking nothing of the worker but sshd and `tar`. It cannot run `image:`: a placed step naming one is refused before the run starts, naming `docker+ssh://` as the scheme that can. The URL's path chooses the disk (below).
- **`docker+ssh://` drives the worker's dockerd itself**, through its unix socket forwarded over the ssh connection (OpenSSH's `direct-streamlocal` channel) — no second port, no TCP daemon, and no docker CLI on either end. `?sock=` names the socket when it is not `/var/run/docker.sock`, and `?task_cache_max=100GB` bounds the [task caches](workspace.md) the worker keeps. **The worker's sshd must allow TCP forwarding** (`AllowTcpForwarding local` or `yes`): OpenSSH refuses a streamlocal channel when TCP forwarding is off, `AllowStreamLocalForwarding` notwithstanding, and some distributions (alpine among them) ship it off. The ssh user must be able to open the socket, which in practice means the `docker` group. A daemon that does not answer fails the step with exactly those two requirements in the error.
- **On a docker+ worker every step is a container, so every placed step needs an `image:`** — a task, a resource type, an agent. A step without one is refused before the run starts rather than after a machine has been acquired. The step's tree lives in **docker volumes**, not in a directory, which is why a `docker+ssh://`, `aws://`, `gcp://` or `do://` URL takes no path (one is refused when the mapping is read): the daemon keeps its volumes wherever its own `data-root` is.
- **`local:`** is a docker+ worker on this machine's own daemon, found the way `docker` finds it — `DOCKER_HOST`, then the selected `docker context`. It is for trying a tagged pipeline out without a worker, and it is how this page's examples run. The path names the *worker*, not a disk: `--worker a=local:/one --worker b=local:/two` are two workers that share no cache on one daemon, which is what makes "the other worker is cold" testable on a laptop.

### What travels, and what stays

- **The step's tree goes with it, one top-level directory at a time.** Its declared `inputs:` are sent to the worker and the command runs there. On a docker+ worker its declared `outputs:` then **stay on the worker**, a task's and an agent's alike, until a step that runs on this machine reads them (below); on `ssh://` they come back. An `assert: files:` or `shape:` copies only the files it names out of the step's container, each time it or its `nudge:` looks. A collecting matrix's cells leave their outputs on the worker as well: when the matrix ends, the worker holding all of them puts them together into the collected artifact, and only cells that ran on different workers are gathered on this machine instead. An input renamed with `input_mapping:` or `output_mapping:` stays on its worker like any other. Nothing else travels: a large input does not get shipped home again to prove it did not change. A step that times out or is cancelled mid-command brings nothing back.
- **A docker+ worker keeps what it has seen, by content.** Each top-level directory of the step's tree is digested here and looked up on the worker under that digest (an input the build already digested, for the step cache or for an earlier container step, is looked up without walking it again, and an `image:` task that only reads an input does not copy it into its step directory here unless the worker misses it); a hit costs no bytes, so the second step of a job that shares an input sends nothing for it, and neither does the next job. A miss is poured into a new volume once, and published under its digest only after it is whole, so a half-filled tree is never found. The step itself sees a **copy-on-write overlay** over the cached tree: its writes land in a volume of its own and the cached copy is never touched, so one cache entry serves any number of concurrent steps.
- **A hit is re-hashed on the worker before it is used.** The digest is computed by a small script in a pinned `busybox` image, on the worker, against the volume — so nothing crosses the tunnel to check it, and a volume someone edited, or one a crash left half-written, is a miss that gets refilled rather than the wrong tree. The same script digests a step's outputs where they were made. That one image is the only thing steps pulls onto a worker for itself.
- **The cache is bounded at 8 GiB per worker**, by size rather than age, oldest entries out first, never one a running step is mounting. Volumes a crashed session left behind are reclaimed once nothing names them and they are an hour old — long past any live session's first mount. Eviction removes the oldest entry first rather than the least recently used one — a hit cannot restamp a volume's labels, which docker makes immutable — and an entry evicted in the instant between another step finding it and mounting it fails that step's mount by name; the retry refills it. **An output a run still needs is never evicted while the run is in flight**: whatever a step left in docker for a later step is pinned on that worker, by a small marker volume that every `steps` process sharing the daemon reads. A run that succeeds releases its pins; a failed run keeps them until the job's next run finishes, so `--resume` still finds what the latest failure held; and a pin older than 48 hours — a crashed process's — is ignored and removed. Pinned entries still count toward the bound, so a worker can sit above 8 GiB while runs in flight hold more than that.
- **`STEPS_WORKER` names the tag** inside a placed command, and is unset for a step running locally. It is how a script tells the difference, and how the example above proves the tag took effect.
- **One tag.** Concourse intersects a step's tags against a pool of workers advertising theirs; there is no pool here, so a second tag would name a second machine and the step would have no home.
- **An unmapped tag is an error before the run starts**, not a fall back to local execution. A step that says it needs a GPU box, quietly running on a laptop, is the same broken promise `network:` without `image:` is refused for.
- Valid on **task, get and put steps**, on an **agent step that also names an `image:`** (below), on a **resource** (below), and on a **job** or a **`do:`/`in_parallel:` block**, whose steps inherit it (below). Invalid on a get or put whose resource type is `mcp:`- or `expr:`-backed, whose in and out do their file writing inside this process.

### Containers on a worker

- **The daemon that must exist is the worker's**, so the up-front daemon check cannot cover it: a machine acquired for the job does not exist when planning happens. A worker with no daemon fails the first placed step, in the daemon's own words, rather than at load time.
- **The tree is in volumes, so nothing is mounted from a path the daemon might not see.** steps refuses a container mount whose source is a path at all, so no step, untagged or placed, can read an empty directory where its inputs should be.
- **`user:` is resolved in the image.** An explicit `user:` crosses verbatim, as it does for a local container — it is a name the far end resolves, which is also how Concourse treats it. Unset defers to the image's own user, never to this machine's uid: the tree is on another machine's daemon, so the ownership mismatch the local default exists to prevent does not arise. Every volume's root is opened to any user before the step starts, so a non-root `user:` can write its own outputs; files *inside* an input arrive with the modes they were cached with, so such a user reads what is world-readable and cannot overwrite an input's files — the cache is shared across users, so ownership cannot follow the step (Concourse has the same limit).
- **An agent step needs `image:` to be placed, and so a docker+ worker**, and then its file tools travel with its shell. `read_file`, `list_dir`, `search_files`, `edit_file` and `write_file` stop running in this process and run in the same container on the worker that `run_shell` already execs into — one copy of the tree, reached the same way by both. Without `image:` there is no container to put them in, and `tags:` is refused rather than moving only the shell: a model reading one machine's filesystem while writing to another's has no way to tell, and both halves report success.
  - **An input another worker holds stays there** unless this process reads it as the step starts: the input a `context_paths:` file is in, a run-time `message_files: {artifact, path}`'s artifact, and the input `dir:` works in come to this machine, as a host step's do; every other held input is offered to the step's worker by digest, as a placed task's is, and a worker that already holds it moves nothing. The step's declared `outputs:` stay on the worker too (above). A [CLI agent](#cli-agents) is the exception: its process runs here, so every input comes here for it. So this machine's disk holds an artifact only when something that runs here reads it: a host step, a reader in this process (`context_paths:`, `assert: files:`, `load_var:`), or a CLI agent.
  - **The file tools use the image's own userland** — `find`, `grep`, `sed`, `cat`, `head`, `wc`, `tr`, `mkdir`, `readlink` — so nothing is mounted into the container and no binary is pushed to it. An image without them fails the step **at preparation**, naming itself and what it lacks, before a token is spent.
  - **`search_files` still decides everything the model is shown.** `find` only lists candidate paths and `grep` only reports matching lines; the prune list, the glob, `head_limit`, the per-line cap, the byte budget, `files_scanned` and the binary-file skip are all applied here, exactly as they are for an agent running locally. The model's pattern is parsed and re-rendered as a POSIX ERE rather than handed over as written — measured, `\d` is a digit class to alpine's busybox grep and the letter *d* to debian's GNU grep, and a pipeline whose search results depended on its image would be the one thing placement must not change. A pattern with no POSIX form (a non-greedy `*?`, a `\p{...}` class) comes back to the model as a tool error naming the construct, rather than silently matching something else.
  - **This is how a local `image:` agent works too.** A placed agent and a local one run the same code down to the same shell script, so there is no second path to get right, and no behaviour that appears only once a tag is added.
  - **One exception, and only one**: `read_file` may read the step's spill directory from the orchestrator. An oversized `run_shell` output is captured on this side even when the command ran elsewhere, written to a file there, and the model is handed a path for it under its own working directory (`.steps-agent-out/…`), which `read_file` maps back — that file is this process's record of the conversation and was never part of the step's tree, so it exists here and nowhere else, and `run_shell` will not find it. Every other tool, and every other path, goes to the container: anything the model can write has to land where `run_shell` can see it.
  - **A worker lost mid-conversation fails the step, and nothing starts it over.** A reclaimed spot instance is not re-placed either, as it is for a task: a fresh machine would start from the step's *inputs*, silently undoing every edit the model had made outside `outputs:`. `attempts:` on an agent is the retry of one *request to the model* (see [agents.md](agents.md)), never of the conversation, so it has nothing to say here; a CLI agent's, which resumes its session, stops at a lost worker rather than rejoin it.
  - **Before the conversation and after its answer, a worker that does not answer is waited for.** On a `docker+ssh://` worker, the first dial (when the agent's image is probed, before any model call) and the closing fetch of an answered agent's outputs dial sshd again on a refused, reset or timed-out connection, after 1s, doubling to 15s, logging once that the step is waiting for its worker. Each of those two waits is bounded by the agent's `timeout:` on its own (default 30m; with `timeout: 0`, until the job is stopped), apart from the conversation's, so a step can take up to three times it. Nothing has been spent at the first and nothing remains but the outputs at the second, so waiting costs only time, and an `across:` cell waits in its slot rather than freeing it for the next cell to fail the same way; a worker that never comes back holds that slot until the timeout. Only failing to reach sshd is waited out: a host key or credential it refuses, a hostname no resolver knows (most likely mistyped), or a daemon or image that is not there, fails the step at once. `local:` has no connection to lose, and an `aws://`, `gcp://` or `do://` machine keeps its one dial, since a cloud machine that stops answering may have been reclaimed. Between those two moments, a drop *between* tool calls is waited out for up to two minutes, not the whole `timeout:`, since the model is mid-turn: the next call dials sshd again the same way and runs once the worker answers. A command in flight when the worker is lost, or an outage longer than two minutes, still ends the conversation as above, even when the model goes on to answer, and a closing fetch after a conversation that failed tries once.
  - **Refused, each for the same reason — a second tree**: a grant of a **sub-agent** (the child builds its own container, which on a worker is a second copy of the tree), a **stdio `mcp_servers:` entry with a relative `cwd:`** (the server runs here, indexing files the placed agent's edits never reach), each named at load. A **CLI agent** (`@claude/...`) with `image:` is placed by the same rule: see [CLI agents](#cli-agents).

### Reaching the machine

- **The URL's path chooses a disk on an `ssh://` worker**: `ssh://jt@gpu-box/mnt/fast` puts the step's tree under `/mnt/fast`. Absolute, as written. Omit it and the worker's `$TMPDIR` (or `/tmp`) is used, and `/tmp` is the wrong disk in two different ways. Where it shares the root filesystem, a build tree fills it. Where systemd mounts it as **tmpfs** — the default on Amazon Linux 2023, on Fedora, and on recent Debian and Ubuntu releases — it is *memory*, capped near half the machine's RAM, competing with the build for the same resource. Name a path on a real disk for anything past a first try. Nothing measures that disk for you any more, so the same advice covers a filesystem that cannot hold an executable bit — `/mnt/c` under WSL2 (DrvFs), vfat or exfat, CIFS without unix extensions, 9p or virtiofs shares under Lima — where a tree's scripts arrive without their `0111` and come back that way, with no error anywhere: name a path on a native Linux filesystem. Each step's directory is removed when the step ends, and one a killed `steps` process left behind is swept the next time this machine reaches that worker.
- **Authentication** is your SSH agent, or `?identity=/path/to/key` for a specific key (an encrypted key has to go through the agent). Host keys are checked against `~/.ssh/known_hosts`, or `?known_hosts=` — never skipped. Both apply to `ssh://` and `docker+ssh://` alike.
- **A machine with no `known_hosts` entry** — one acquired on demand, used, and destroyed — is pinned by fingerprint instead: `?hostkey=SHA256:...`, exactly as `ssh-keygen -lf` prints it. Naming both it and `?known_hosts=` is an error rather than a precedence rule. A malformed fingerprint is refused when the mapping is read, not when the worker is dialed: a typo that only failed on connection is indistinguishable from the machine having been replaced, which is the alarm the pin exists to raise.
- **`~/.ssh/config` fills in what the mapping leaves out**, so a worker can be named the way you already name that machine: `--worker gpu=ssh://gpu-box` takes `HostName`, `User`, `Port`, `IdentityFile` and `UserKnownHostsFile` from the alias's own entry, `Include`s and all — the alias matched the way `ssh` matches it, lowercased first — with `%h`/`%p`/`%r`/`%d` and a leading `~/` expanded the way `ssh` expands them and a `UserKnownHostsFile` naming several files read as several files. Explicit beats ambient — anything written in the worker URL wins, and the file only answers what the URL did not. A key the URL names and `steps` cannot read is an error; one the *file* names is a candidate, so an absent or encrypted `IdentityFile` in a `Host *` block is skipped rather than fatal, exactly as `ssh` skips it, and so is a `UserKnownHostsFile` that does not exist yet — which leaves the host unknown, never unchecked. Point somewhere else with `?ssh_config=/path/to/config`, or read no file at all with `?ssh_config=none` — the spelling `ssh -F none` uses. The user file only: `/etc/ssh/ssh_config` is not read.
- **A directive outside that subset is refused, by name, rather than skipped.** `ProxyJump`, `ProxyCommand`, `ProxyUseFdpass`, `CanonicalizeHostname` and `HostKeyAlias` are not implemented, and an alias resolved for its `HostName` and then dialed *directly* would run the step on a machine you did not authorize — silently, wherever the direct route happens to work. Reading a config file partially is not the same as not reading it. Their off switches are honored rather than refused, since `ProxyJump none` under a `Host *` that sets one is a host saying dial me directly. `UserKnownHostsFile none` — and its `/dev/null` spelling of the same intent — is refused for the same reason a worker's host key is never skipped — unless `?hostkey=` already pins the key, which answers that question outright. Every one of these says `?ssh_config=none`, which dials the mapping exactly as written.
- **`Match` is understood only as `Match host` and `Match all`, matched against the alias.** A block written on any other criterion — `exec`, `user`, `localuser`, `final`, `canonical`, `tagged` — makes the whole file unreadable here, and the worker is refused rather than dialed from a file half of which was skipped; `Match exec` would mean running a command to decide, which reading a config file does not get to do. A block this *can* read is still only approximately resolved, so it is refused whenever it names a directive in the subset, `Include`s of its own included — tolerable for a block about agent forwarding, and not for one that decides which machine gets the step.
- **A silent connection is a dead one after about 45 seconds.** Every ssh connection steps opens sends a keepalive every 15 seconds and is closed after three go unanswered — OpenSSH's `ServerAliveCountMax`. A tunnel, SSM's above all, can otherwise sit forever after the machine behind it is gone, with the step waiting on it.
- **An EC2 instance is reached with `aws://i-0abc123def456789`**, through SSM: no inbound port, no public address, and no key or host key to configure — the instance's own agent dials out to the AWS control plane, which is what makes a worker behind NAT reachable at all. It is a docker+ worker by construction. The first time this process reaches an instance, one SSM command (`SendCommand`) waits for the instance's docker, creates a `steps` account in the `docker` group, installs this process's ephemeral ssh key there — `restrict,port-forwarding`, expiring after twelve hours, so an orchestrator that never comes back leaves nothing usable behind — and reports the instance's own ssh host key. steps then opens an SSM port-forward to the instance's **sshd on loopback port 22**, rides ssh inside it with that host key pinned, and reaches the docker socket over the ssh connection exactly as `docker+ssh://` does. IAM is the only door: the key arrives over SSM, which IAM vouches for, and the host key it pins arrives the same way. A machine EC2 already calls *running* has no registered SSM agent for another one to three minutes, and its user data may still be installing docker after that, so the dial waits for both rather than failing on the first ask — which is what an acquired worker spends most of its acquisition on. Auth is IAM (`ssm:StartSession`, `ssm:SendCommand`, `ssm:GetCommandInvocation`, `ssm:DescribeInstanceInformation` — and the `ec2:` Start/Stop/CreateFleet/CreateTags/DeleteTags/Terminate/Describe actions if the acquisition rungs below are used), and the instance profile needs `AmazonSSMManagedInstanceCore` and nothing more — the instance holds no AWS credentials of its own. The instance needs docker (user data, or baked into the AMI), sshd (every stock Linux AMI runs it) and the SSM agent. A Windows instance is refused before anything is sent. `?region=` overrides the ambient region.
- **A worker can be acquired for the job rather than named**, on two further rungs of the same `aws://` scheme: `aws://stopped/i-0abc123def456789` starts a **parked** instance, uses it, and stops it again; `aws://launch/lt-0def4567890abcde` **launches** one from a launch template and terminates it when the job ends. The launch template owns the entire EC2 vocabulary — AMI, instance type and overrides, subnet, security groups, instance profile, user data — so steps adds no EC2 configuration surface of its own. A launched machine (`aws://launch/`, `gcp://launch/`, `do://launch/`) carries `steps-worker`/`steps-host`/`steps-pid` tags or labels, stamped in the create request itself so a crash cannot leave an unlabelled one, which is how a machine a killed process never gave back is found ([AWS](aws-workers.md#7-tear-it-down), [GCP](gcp-workers.md#6-tear-it-down)); steps never reads those three back, so they never make a machine steps' to adopt or delete. The one tag steps does read is `steps-owner`, next.
- **Acquisition is per JOB, never per step — and a machine is shared, not owned.** Cloud acquisition costs 20–90 seconds and real money, so the first placed step in a job pays for the machine, every later step reuses it, and a job whose placed steps are all cache hits acquires nothing at all. Under `steps web`, every job, poll and webhook delivery that maps the same worker uses **one** machine (unless the mapping says `?exclusive`, below), counted: the first user starts it and the last one out gives it back — however it ends, including cancelled — so one job finishing never stops a machine another is mid-step on. "The same worker" means the same **machine**, not the same text: a parked instance is its instance and location, and a launched one is its template, version, capacity and location (region, or project and zone; on DigitalOcean, image, size and region). `?hostkey=`, `?idle=` and the order of the parameters may all differ — each mapping still connects its own way — and the shared machine is kept warm for the longest `?idle=` any of them asked for, for as long as it stays in use. So two tags whose template, version, capacity and location all agree share **one** machine, and any of those differing is a separate machine — including a location left to the environment beside the same one written out. A mapping that joins a machine acquired under a different spelling says so in the run transcript. `?idle=` keeps it that much longer after its last user, on the daemon's own timer: nothing waits the window out, and a user arriving inside it finds the machine warm. A one-shot command (`steps run`, `steps test`) has no later user to keep it for, so each job gives its machines back as it ends, whatever `?idle=` says. A parked instance steps finds **already running** is used and left running: steps stops only what it started. It warns about it in the run transcript every time, naming the instance, since a machine nobody stops bills until somebody reads that. A machine steps itself started and finds still running (re-acquired after an eviction) is steps' own, is not warned about, and is still parked by its last user.
- **`?exclusive` gives each job a launched machine of its own, and `?max=` caps how many.** On a launch rung (`aws://launch/…?exclusive&max=3`, `gcp://launch/…?exclusive`, `do://launch/?exclusive`, `fly://launch/?exclusive`) a machine serves one job at a time: a second job running at the same time gets a second machine, and the set of machines one mapping has launched and not yet given back is its **pool**. It trades money for speed — two builds no longer fight over one machine's CPU, disk and docker daemon — not a clean slate: a reused machine still carries the last job's images and caches. A job holds its machine from its first placed step until the job ends, approval waits included, so all of a job's placed steps share it and its parallel steps never wait on each other. With `?max=N`, job N+1 **waits** for a machine to come free, with no limit on how long, and its transcript says so; the wait is not counted against any step's `timeout:`, an abort stops it, and waiting jobs are served first come, first served (Concourse wakes them at random; one process can afford the queue). The machine a job just let go of is handed out first, so the extras a burst launched go unused and are given back on their own `?idle=` windows. A poll's check is exempt, as Concourse exempts checks from `limit-active-tasks`: it rides along on any machine in the pool, busy or not, and launches one only when the pool is empty. `exclusive` and `max` are part of the machine's identity: `aws://launch/lt-0def` and `aws://launch/lt-0def?exclusive` are one shared machine and a separate pool from the same template, and two different `max` values are two pools. Both are refused on a machine that already exists (`ssh://`, `aws://i-…`, `*://stopped/…`) — one machine can only become a lock, which `serial:` and `max_in_flight:` already are — and `?max=` without `?exclusive` is refused, since a shared mapping is always one machine. A job that takes machines from **two or more capped pools** is refused when its pipeline is set, naming the job and the tags: two such jobs could each hold one pool and wait forever for the other's. A stored pipeline that a restart under different `--worker` flags would now refuse for this is not served — it is listed as broken and logged as `web.not_serving` — and the rest of the daemon carries on. A spot eviction retires that one machine, and the evicted job is re-placed through the same pool ahead of jobs already waiting. The count lives in the daemon's memory only, which avoids the leaked and double-counted counts Concourse's shared database rows are known for; a restart forgets the pool, and every machine of it carries the daemon's `steps-owner` mark, so the restarted daemon gives them all back.
- **`?min=` keeps a floor of machines launched, so a build seldom waits for one to boot.** `aws://launch/…?exclusive&max=4&min=2` keeps at least two machines of the pool launched under `steps web`, busy or idle — the minimum size of an autoscaling group, not two spares: with both busy, a third job still launches a third machine, which goes back on its own `?idle=` once the pool is above the floor again. The daemon launches the floor as it starts, right after it gives back what its previous life left running, and a job handed a floor machine finds it warm — booted, its docker up, and whatever images and caches the last job left. A machine a job lets go of goes back to the floor rather than away, whatever `?idle=` says, while the pool holds no more than the floor. Once a minute the daemon asks the cloud about each idle floor machine, and one it reports reclaimed, stopped or gone (a spot machine taken while nobody used it) is given back and replaced, rather than found dead by the next job; on `do://`, which has no spot capacity, the ask is whether the droplet still exists. A launch the cloud refuses is tried again a minute later, never in a loop. Each floor machine carries the daemon's `steps-owner` mark like any other it launches, so a restart sweeps it, and the daemon gives every floor machine back when it stops. `?min=` is refused without `?exclusive` (a shared mapping is always one machine — `?idle=` keeps that one warm), on a machine that already exists, and above `?max=`. It is a policy on the pool, not part of its identity, as `?idle=` is: two tags whose mappings differ only in `?min=` share one pool, which keeps the larger floor. A one-shot command (`steps run`, `steps test`) has no later job to keep a machine for, so it ignores `?min=` and says so once in its transcript, rather than refusing a `--worker` you also give `steps web`. There is no time window in the URL: `steps workers floor <tag> <N>` changes the floor of a running daemon (see [web.md](web.md#keeping-workers-warm)), so cron or launchd keeps machines warm in working hours only. The cost is yours to judge: a floor of two machines for ten hours each weekday is about 440 machine-hours a month.
- **`steps web` marks every machine it starts or launches as its own, so a restarted daemon finds and gives back what a crash left running.** The mark is a `steps-owner` tag (EC2) or label (GCE) whose value names the daemon — a random id minted into its state database the first time it opens, so it survives restarts and two daemons on two databases never claim each other's machines — and the time steps asked for the start. A parked machine is tagged just *before* `StartInstances` and untagged just *before* `StopInstances`, and a launched one is tagged in its create request, so a crash between any two calls leaves a machine reading "not ours", which is the safe side. When the daemon starts, before it serves any pipeline, it lists the instances carrying its own tag that are running or still booting in every region (or project and zone) its `--worker` mappings name, and gives back each one a mapping names: a parked one — an instance some `stopped/` mapping names — is untagged and stopped, and a launched one is terminated or deleted, each logged as `worker.swept`. A launched one counts only if the cloud itself says it came from a mapped launch: on EC2 its `aws:ec2launchtemplate:id` tag (which EC2 writes and no principal can) names a mapped template, and on GCE it carries the `steps-` name steps gives what it creates, in a zone some `launch/` mapping names. The tag is readable by anyone who can list instances, so it is never the only proof — otherwise whoever could write one tag could have the daemon terminate any machine its credentials reach. A machine whose mapping was removed before the restart is therefore not swept. A parked machine found running with the daemon's own tag is its own too, and is parked again by its last user. A tag alone is not proof: if steps tagged a machine and crashed before starting it, and somebody later starts it by hand, it still carries the tag — so steps also compares the time in the tag with the instance's own last start (EC2's `LaunchTime`, GCE's `lastStartTimestamp`), and a start more than 15 minutes away from the tag's time is somebody else's. A machine with no tag, another daemon's tag, or a stale one is never stopped. Writing the tag needs `ec2:CreateTags` and `ec2:DeleteTags` on AWS, and `compute.instances.setLabels` plus `compute.instances.list` on GCP (both in `roles/compute.instanceAdmin.v1`); without them steps logs `worker.owner_tag_denied` once, naming the permission, and carries on as it did before tags — no job fails over it, but a crash's machines are then not found again. One-shot commands (`steps run`, `steps test`) tag nothing: each gives its machines back as its job ends, and has no restart to recover into. An unknown or misplaced worker option (`?capactiy=`, `?idle=` on a machine that already exists) is refused when the mapping is read, since a typo on the knob that decides what a machine costs must not be silently ignored.
- **`?capacity=spot|spot-then-od|od`** chooses what a launched worker asks for — **default: `od`**, stated explicitly in the request, because AWS has no "template decides" semantics for a fleet's capacity type and the knob that decides what a machine costs must not default somewhere silently. Spot uses `price-capacity-optimized` allocation, and `spot-then-od` asks for spot and, when EC2 answers with no instance, asks again for on-demand (a single EC2 request never substitutes one for the other), so a busy pool costs money rather than a failed job, and the run's log says when it paid on-demand and why. A pool with no capacity fails with EC2's own account of why.
- **`?version=` chooses which launch-template version a launched worker is built from** — `$Default` (the default when unstated), `$Latest`, or a version number like `3`. Bare `default` and `latest` spell the first two without the `$` an unquoted shell eats, and `?version=` with no value is refused rather than read as "default", since that empty value is exactly what `?version=$Latest` degrades into. Refused off the launch rung, where there is no template to have versions.

  A launch template is not one editable blob: it is a container of **numbered, immutable versions**, each holding a complete machine shape — AMI, instance type, `BlockDeviceMappings`, subnet, security groups, instance profile, user data. `aws ec2 create-launch-template-version --source-version 1` appends a new one from a delta. **This is the whole of steps' machine-shape surface, and deliberately so**: a job that needs a 200GB disk or a bigger instance type names a version that has one, rather than steps growing a `?disk=` and an `?instance_type=` and, eventually, a second-rate copy of the EC2 API in a URL. `?version=` is refused on the other two rungs because they name a machine whose shape was decided when it was created.

- **A Compute Engine instance is reached with `gcp://worker-1?project=my-proj&zone=us-central1-a`**, through IAP TCP forwarding to the instance's own sshd, and is a docker+ worker by construction. GCP has no SSM-shaped exec channel, so the SSH contract is the transport — the relay tunnel just carries it: the client opens an outbound websocket to Google's relay, and the relay's own range (`35.235.240.0/20`) reaches port 22 on the instance's VPC interface; the docker socket is then reached over that ssh connection exactly as `docker+ssh://` reaches one. The honest comparison with `aws://`: **no public address and no internet-reachable port**, but its firewall must admit that one Google-owned range to 22 — one rule, not zero. Authentication is minted, not configured: the orchestrator process generates an ephemeral key, installs its public half for a `steps` account through instance metadata in the expiring `google-ssh` form (the guest agent stops honoring it after 12 hours, and steps prunes expired entries whenever it installs a fresh one), and verifies the host against the SSH host keys the instance itself published to **guest attributes** — which is what makes a machine created moments ago verifiable at all. The instance's template (or metadata) must set `enable-guest-attributes=TRUE`; `?hostkey=` pins the key instead for an image where it cannot. A machine just created is usually still installing docker when its sshd first answers, so the first connection waits (up to four minutes) for `docker info` to succeed; where the guest agent created the `steps` account before the `docker` group existed, it is added to the group with the passwordless sudo the agent grants, and the connection is reopened, since only a fresh login picks up a new group. `?project=` and `?zone=` locate the instance, falling back to `GOOGLE_CLOUD_PROJECT`/`CLOUDSDK_*` and the ADC credentials' own project; auth is Application Default Credentials (`gcloud auth application-default login`), and the caller needs `roles/iap.tunnelResourceAccessor` plus `roles/compute.instanceAdmin.v1` (which includes the `compute.instances.setLabels` and `compute.instances.list` the `steps-owner` label needs).
- **The same two acquisition rungs exist**: `gcp://stopped/worker-1` starts a parked instance and stops it after the job (`?idle=` holds it warm, exactly as on AWS — note a stopped GCE instance reports the status `TERMINATED`, Compute Engine's word for parked); `gcp://launch/template-1` creates an instance from an **instance template** and deletes it when the job ends. The template owns the entire machine vocabulary — image, machine type, disks, network, service account, provisioning model, metadata — and two `aws://` knobs deliberately do not exist here: **no `?capacity=`**, because a GCE template *decides* its own provisioning model (a spot job names a spot template — set `instanceTerminationAction: DELETE` in it, or a preempted worker's disk keeps billing), where an EC2 fleet request cannot; and **no `?version=`**, because an instance template is one immutable object rather than a container of numbered versions — a different shape is a different template.
- **A DigitalOcean droplet is launched with `do://launch/[image]?region=&size=`**, and launched is the only rung: a droplet you own is `docker+ssh://root@<ip>?hostkey=…`, and a powered-off droplet bills at the full rate, so parking saves nothing. Unlike the other clouds, steps picks the shape when the mapping does not — image `docker-20-04` (DigitalOcean's Docker 1-Click, built on Ubuntu 22.04 despite the slug), region `nyc3`, size `s-1vcpu-1gb` — and `?region=`/`?size=` and an image slug or snapshot id change them. The token is `DIGITALOCEAN_ACCESS_TOKEN`, then `DIGITALOCEAN_TOKEN`. Trust comes through cloud-init, never first use: steps mints the droplet's host key, sends it with this process's login key in the create request's `user_data`, and accepts only that key — the image's own key, offered until cloud-init swaps it, is refused and retried for up to four minutes. The droplet must be reachable on port 22 from the orchestrator, which is weaker than `aws://` (no inbound port) and `gcp://` (Google's relay range only); every droplet carries the bare tag `steps` for a Cloud Firewall to scope that to your address. It is a docker+ worker by construction, with no preemption to watch for. The `steps-owner` stamp is a DO tag (`steps-owner:<stamp>`), and the restart sweep deletes a stamped droplet only in a region a `do://` mapping names and only with the image and size such a mapping launches. Walkthrough: [do-workers.md](do-workers.md).
- **A Fly Machine is launched with `fly://launch/[image]?org=&region=&size=&disk=`, or a parked one started with `fly://stopped/<machine id>?app=<app>`.** The parked rung starts a Machine you created, stops it after the job (or after `?idle=`), and never deletes it: its volume is what keeps images and caches between jobs. One found already running is used and left running unless this daemon's own stamp says it started it. The rest of this bullet is the launch rung. steps picks the shape when the mapping does not — image `docker:dind`, organization `personal`, region `iad`, size `performance-8x`, a 50 GB volume for docker's data. The token is `FLY_API_TOKEN`, then `FLY_ACCESS_TOKEN`, and must be an organization token: each Machine gets an app and a private network of its own, so deleting that one app gives back the Machine and its volume. `?app=<name>` launches into an app you created instead, where a deploy token for that one app is enough; steps then destroys the Machine and deletes its volume itself, and never touches the app. Nothing is reachable from the internet: steps opens a WireGuard tunnel into that network with the token alone, logs in to Fly's own ssh server with a certificate Fly signs for that app, and reaches dockerd on the Machine's loopback by a TCP forward, since that ssh server refuses unix-socket forwards. Fly attests no host key, so the first one a Machine offers is pinned for its life. A lost tunnel is reopened by the next dial. It is a docker+ worker by construction, with no preemption to watch for. The `steps-owner` stamp is Machine metadata, and the restart sweep deletes an app only when it has the name steps generates (`steps-` plus 16 hex digits) and holds just that one stamped Machine, only in an organization and region a `fly://` mapping names, and only with the image and size such a mapping launches; `?app=` refuses such a name, so a shared app is never swept whole. Walkthrough: [fly-workers.md](fly-workers.md).

### When a machine goes away, and what is recorded

- **A preempted GCE worker drains exactly as a spot EC2 one does** — through the same watcher (next), polling GCE's metadata server for either of its two ways of saying so: the `preempted` flag reading TRUE (a market preemption), or a `maintenance-event` of `TERMINATE_ON_HOST_MAINTENANCE` (how `instances.simulateMaintenanceEvent` announces itself on a spot instance, which never touches `preempted`). A `MIGRATE_ON_HOST_MAINTENANCE` event is not a notice: a live migration is a machine the worker keeps. A poll rather than metadata's own `wait_for_change` long-poll: without the last etag, a long-poll misses a flip between two requests until its timeout, which is longer than the notice. The warning is shorter (about thirty seconds against EC2's two minutes) and there is no rebalance-recommendation analog, so every GCE notice is terminal.
- **A reclaimed worker is not a failed step.** A spot instance learns it is going away ahead of time — about two minutes on EC2, about thirty seconds on GCE — through instance metadata and nowhere else. So on an `aws://` or `gcp://` worker, steps keeps one extra ssh command running for the life of the session: a shell loop on the machine itself (it needs `curl` there) that polls the metadata service every few seconds and prints the notice when one appears — EC2's IMDSv2 `spot/instance-action`, GCE's `preempted` or terminating `maintenance-event`. On the machine rather than in a container, because IMDSv2 answers its token request with a hop limit of one, which a container on a bridge network never receives. The loop ends with its ssh session — it watches its own stdin, since sshd signals nothing to a non-pty command when the client goes — so a crashed orchestrator never leaves it polling until the machine reboots. A failure that follows a notice is reported as an eviction rather than as the command's own verdict. The notice can lose the race — GCE has been measured closing the IAP relay before its metadata said a word — so when the connection to an `aws://` or `gcp://` machine drops mid-command with no notice heard, steps asks the cloud itself: an instance it reports stopping, terminated, suspended or gone (waited for up to twenty seconds, since its status can trail the drop) is reclaimed too — and on GCP so is one whose operations log shows a preemption, host error or maintenance termination in the last ten minutes, since a simulated maintenance event was measured leaving the instance `RUNNING` for minutes after its guest stopped answering. Anything else leaves the drop the error it was. If the worker is one steps **acquires** (the `stopped/` and `launch/` rungs of `aws://` or `gcp://`), the step is then re-placed on a freshly acquired machine — up to twice — **without spending the step's `attempts:` budget**, because `attempts:` is your statement about your own work and the cloud taking a machine is neither caused by it nor fixable by it. A worker that merely names a machine that already exists (`ssh://`, `aws://i-*`, `gcp://worker-1`) has nowhere else to go, so it is reported rather than retried against the host that just vanished. Re-placement is refused once the step's own `attempts:` x `timeout:` wall clock has been spent — a bound on when a fresh machine may be taken, so an eviction near the end of the budget can still finish one last round rather than being cut mid-promise. A machine kept warm by `?idle=` is asked after once when a job reuses it, before anything dials it: the same question the `?min=` floor asks its idle machines, asked once however many of the job's steps share the machine (one call on EC2 and DigitalOcean; two on GCE, its operations log and then its status). One the cloud reports stopped, terminated or gone — a spot machine taken while it sat idle, or on `do://` a droplet that no longer exists — is re-placed at once, and the transcript says it was kept warm and reclaimed while idle, naming the cloud's reason; without the ask, an `aws://` machine would have spent four minutes waiting for an SSM agent that was never coming back. If the ask itself fails (a throttle, an API error, a refused credential), the dial goes ahead as if it had not been made, and the job's next step asks again rather than trusting it. An agent step is asked after the same way, before its conversation starts, and placed on a fresh machine when the cloud says its warm one is gone; once the conversation is under way it is never re-placed, since that would replay the model's turns. Any other first connection that fails is followed by one ask too — a job joining a machine another job holds is not asked after beforehand, so this is how one that died under its holder is found — and an `aws://` machine still waiting for its SSM agent is asked after about every thirty seconds of the wait, so a spot machine reclaimed before its agent registered is found within about that rather than four minutes later. Either way a machine the cloud calls gone moves the step to a fresh one, on the same terms as a reclaim mid-command — except an agent step whose conversation is under way, which is reported evicted and never re-placed, and a step on a machine that already exists (`aws://i-*`, `gcp://worker-1`), which has nowhere to go and spends its `attempts:` on it as it would on any unreachable machine. On GCE, a reclaim the operations log recorded before the instance's last start is the previous life's and does not count. A warm machine that does not answer its first connection is treated the same way: it died while nobody was using it (a crash, a partition — nothing that sends the drain notice or that the cloud has caught up with), so it is let go and the step re-placed on a fresh one, once. The price is that a transient failure on this machine's side of that first connection (expired credentials, a throttled API) costs one extra acquisition — never a leaked machine, since the one let go is still given back.

  This is a deliberate divergence from Concourse, which errors the build when a worker vanishes. Two distinctions keep it honest. A command that ran and **chose** a nonzero status still failed — a machine disappearing afterwards does not unsay an answer already given — while a command the shutdown **signalled** is the machine ending it, not the command answering, and counts as infrastructure. And an EC2 *rebalance recommendation* is only advisory: it is reported and the worker is let go once the step finishes, but it never destroys a healthy machine the way a real reclamation does.
- **A dropped connection does not cost a task's `run:` or a resource's `in:`/`out:`** on a `docker+ssh://`, `local:` or untagged `image:` step. Laptop sleep, Wi-Fi, a tunnel reconnecting: the command goes on running on the worker, as the main process of its own container. steps dials the worker again, logs one `shell.docker.reattach` line, re-reads the container's recorded output and skips the bytes it already showed, then takes the exit code. If the command finished during the outage, the rest of its output and its exit code are still there. So an exit 3 is still the step's verdict (`on_failure:`), each line shows once, and the command runs once. steps keeps trying to reach the worker until the step's `timeout:` fires: **a step without `timeout:` waits as long as its worker stays unreachable**, which is right for a laptop asleep for a night and wrong for a worker that never comes back, so give a long step one. The command's output stays on the worker in docker's `json-file` log, unbounded (rotating it would break the byte count), until the step ends and the container goes: a chatty sixteen-hour build costs that much worker disk for that long.
- **A worker that dies mid-step fails the command, as an error.** A crashed machine, a rebooted worker, or a command container somebody removed fails the running command as an *error* — `on_error:` fires, never `on_failure:`, since the command gave no verdict. A dropped *connection* costs at most the command it interrupted: the next one dials again and finds the step's tree where the worker kept it (in its volumes on a docker+ worker, in its directory on `ssh://`), so an `attempts:` retry runs against the same tree rather than a fresh one. A short command that runs as an exec (a guard, an agent's tool, everything on a bare `ssh://` worker) is lost to a drop as before, and is killed before the next one runs, so a retry never races the attempt it replaces in that tree. A machine **reclaimed** by its cloud — said by its notice or, on `aws://` and `gcp://`, by the cloud's own answer about the instance after the drop — is the exception above, re-placed on the acquisition rungs, and so is a machine kept warm by `?idle=` that no longer answers.
- **A worker that keeps failing to answer is stalled, and sent nothing until it answers again.** On an `ssh://` or `docker+ssh://` worker, three failures in a row to reach it (a refused or timed-out dial, a handshake that failed) stall it; a command that ran and exited non-zero never counts, and any session that finishes its handshake starts the count again. While it is stalled a check placed on it is not attempted: the resource keeps its versions, its last-checked time and its last check error, and the resource list and its page say `not polled: worker box stalled since 08:14` (with the date, once it is not today) instead of blaming the resource; no page counts it as failing its check. Resources on other workers are checked as usual. Under `steps web` a step that needs the worker waits for it, with a `waiting for worker box` line in the run, for `--worker-wait` (30m by default), and then errors; for a task, `get` or `put` the wait comes before the step's `timeout:` starts, as a turn on a capped pool does, and the job's own `timeout:` still bounds it. The build is not held back: it starts, and only its step waits, holding the build's place under the job's `max_in_flight:` while it does. One build waits out one outage once: when the wait runs out, its later steps on that worker error at once, saying `this run already waited for it`, until the worker answers again. Steps that began waiting together each wait. Health belongs to the tag, not the machine: two tags mapped to one host stall and return apart. Under `steps run` there is nothing to bring the worker back, so the step errors at once. Meanwhile steps pings it (sshd's handshake, plus its docker daemon's ping on `docker+ssh://`) 15s after it stalled, doubling to every 5 minutes, and puts it back in service after three pings in a row each answered within 5s, since an overloaded machine answers one, slowly. The `worker.stalled` log line names the failure that stalled it, and a failed ping is logged the first time and again only when its error changes, so a mapping that broke (a changed host key, say) says why without a line every ping. Only `--worker-wait` is a setting. A step already running when its worker stalls is left alone, and a cloud worker (`aws://`, `gcp://`, `do://`) never stalls, since one that stops answering is the eviction path's, above. A stall is an *error*, not a failure: `on_error:` fires, and a run that errored on a worker that would not answer, or on one reclaimed past its re-placements, does not count toward [`max_consecutive_failures:`](#circuit-breaker-max_consecutive_failures). Concourse also stalls a worker and stops placing on it, but returns it on one heartbeat, keeps erroring a check on every interval, and errors a step at once; steps waits, deliberately, so a worker that was down for ten minutes costs ten minutes rather than every build that tried in them.
- **The run record says where each step ran.** A finished placed step carries `tag (address)` — in the web UI's step header and in `run_events` — and a step that ran locally carries nothing, so the rows that left stand out. The address only: `?identity=` and `?hostkey=` describe how to authenticate and are not written to the record. An alias is recorded as the alias, not as whatever `~/.ssh/config` resolved it to that day — the mapping is the stable name for the machine, and the resolution is a connection detail that can differ between the machines running `steps`. Nothing else can answer the question after the fact, since `tags:` is deliberately outside the hash.
- **And what that machine turned out to be.** `steps runs where -p <pipeline>` reports, per placed step, the tag, the platform the worker reported (`linux/arm64` — on a docker+ worker the daemon's own, so a `local:` worker on a Mac reads `linux/…`), how many bytes had to be pushed to it (including any piped to it from another worker, since they crossed this machine's link) and how many came back from it (zero for an output nothing here read: the tree stayed on the worker), how much of the worker's disk the step's own volumes hold (`DISK`: its outputs, the upper layers of the copy-on-write views it read its inputs through, and any input poured into the worker's cache for it — never a cached tree it only read, so a consumer on the worker that produced its input costs about what it wrote, and one that turned out to have copied that input instead stands out; weighed on the worker with `du` in the container that digests its outputs, so `-` for a step that held no output there, and on `ssh://`, which keeps no volumes), the uid:gid a bare `ssh://` step ran as (`-` on a docker+ worker, whose step runs as its image's user, rather than an invented `0:0` that would read as root), and the machine — plus the image, if the step ran in one, with the digest that image resolved to on that machine (`golang:1.27@sha256:0f1a73a2c9d1`, shortened; the registry's content digest, or the daemon's own image id for an image built there). A tag moves, so the digest is what says which bytes ran; it is recorded for every step that runs in a container, a `get` or `put` whose resource type sets `image:` included, tagged or not. Add a run id for a specific run; without one, the newest. All of it comes from the worker itself — its `uname` and `id` on `ssh://`, its daemon's own report on a docker+ worker — because nothing on the orchestrator can see it, and it is the set of answers to *it passes on my laptop and fails on the fleet*.

  The run page draws the same rows on each placed step's own row — see [web.md](web.md#the-transcript).

  **A tagged hook is reported too.** `on_failure:`, `ensure:` and their siblings really do acquire a machine — on `aws://launch/` that means launching and billing an instance — and it is the place an operator is least likely to expect one running. A hook is deliberately outside the merkle chain, so that a hook never gets skipped for having succeeded before; that means it has no cached node, and its row is identified by the hook's own scope (`step 0 (task "build") (on_failure hook)`) instead of a content hash.

  **Facts, never a price.** There is no cost column, deliberately: what an instance-hour actually cost is not knowable from inside a run — list prices ignore Savings Plans and Reserved Instances, a spot instance's paid price is reported by no API, and real billing lands up to a day later. A confident wrong number under `COST` is worse than no column, and anyone holding their own rate card can price these rows. This is the opposite call from `steps runs cost`, where the *provider* reports the dollars and steps only records what it was told (and shows nothing when it was told nothing).

- **Caching**: `tags:` does **not** fold into the node's hash. Placement decides where a step runs, not what it produces, and a tree that crossed the wire digests identically to one that never left — so retagging a step, or repointing a tag at a new machine, does not re-run work that already succeeded.

### A whole job, or a block, on one worker

A job that belongs on one machine says so once. `tags:` on the **job** places every step in it and every job-level hook; `tags:` on a `do:` or `in_parallel:` places the steps inside that block instead:

```yaml test=infra-job-tags
jobs:
  - name: train
    tags: [gpu]
    plan:
      - task: prepare
        image: alpine:3
        run: 'echo "worker: ${STEPS_WORKER:-none}"'
        assert:
          stdout: "worker: gpu"
      - do:
          - task: package
            image: alpine:3
            run: 'echo "worker: ${STEPS_WORKER:-none}"'
            assert:
              stdout: "worker: big-disk"
        tags: [big-disk]
    assert:
      execution: [prepare, package, report]
      outcome: succeeded
    ensure:
      task: report
      image: alpine:3
      run: 'echo "worker: ${STEPS_WORKER:-none}"'
      assert:
        stdout: "worker: gpu"
```

```console
steps run --worker gpu=docker+ssh://jt@gpu-box --worker big-disk=docker+ssh://jt@storage pipeline.yml
```

- **The nearest tag wins, and tags never combine.** A step's own `tags:`, then — for a `get` or `put` — its resource's, then the nearest enclosing `do:`/`in_parallel:`, then the job's, then, under `steps web`, the daemon's [`default-tag:`](web.md#keeping-work-off-this-machine-default-tag). Override, never union, so every step still has exactly one home. This is Concourse's rule ([concourse#9606](https://github.com/concourse/concourse/pull/9606), v8.3.0), with the resource slotted in where Concourse has no opinion; the default names the pool an untagged Concourse step goes to.
- **A resource's tag beats an inherited one.** A resource tag states a network fact — the source is only reachable from there — while a job or block tag is a default. Letting the default win would move a fetch onto a machine that cannot reach the source.
- **Only `do:` and `in_parallel:` declare.** `race:`, `ensemble:` and `across:` pass an inherited tag through to what they hold but cannot declare one — wrap the block in a `do:` with `tags:` instead. The block itself runs nothing, so its row in the run record carries no worker; its steps do.
- **A step's hooks go where the step went.** The job's `tags:` reach its job-level hooks, as above, and a step's own `on_failure:`/`ensure:`/… inherit what that step resolved to: a tagged step's untagged hook runs on the step's worker, a `get`'s or `put`'s on its resource's, a tagged `do:`'s on the `do:`'s. This is Concourse's rule. It includes `on_error:`/`on_abort:`, which fire most often *because* that worker died — so a hook that must run here instead cannot opt out (see below) and is restructured: move it onto an untagged `do:` around the tagged step, whose hooks take what the `do:` resolved to, or up to the job when the job carries no tag.
- **A step that cannot be placed whole is refused, inherited tag or not** — an agent without `image:` (hosted or CLI), a get or put of an `mcp:`/`expr:`/`webhook` type (which a daemon's [`default-tag:`](web.md#keeping-work-off-this-machine-default-tag) leaves here rather than refusing). The error names where the tag came from (`inherited from job "train"`); give the step what it needs, or move the tag off the job onto a `do:` around only the steps that belong on the worker. Running it here instead would be a step silently somewhere the pipeline never said. Steps that run no command — `approval:`, `load_var:` — are not placed and ignore an inherited tag. The worker's own kind is checked too, at run start once the mapping is known: a step without an image on a docker+ worker, or with one on `ssh://`, is refused before anything runs — the same move-the-tag advice applies, or give it the image.
- **There is no opt-out yet.** `tags: []` is still refused rather than meaning "run here"; restructure with a `do:` instead. Concourse left it out on purpose too.
- **A job tag moves what its steps carry.** Every untagged `put`'s rendered `source:` and `params:`, and every task's `env:` values, reach the worker without the step saying so. Tag the resource of a deploy `put` that must stay here with nothing — or better, scope the job's tag to a `do:` around the build steps only. An agent's model credentials never move: the conversation stays on this machine and only its tools are placed. `steps runs where` and each step's row in the run record say where it went.
- **The poller is not placed by a job tag.** A resource's check runs where the **resource's** `tags:` say, whichever job reads it; state reachability on the resource.
- **The whole job needs its mapping.** An unmapped job tag is refused before anything runs, even for a job whose every step is a cache hit — the same rule as a step's own tag. Caching is unaffected: tags are outside the hash, so moving a job onto a worker this way re-runs nothing that already succeeded.

### Resources on workers

A source only reachable from a worker's network — a git host inside a VPC, a registry behind a bastion — has to be checked, fetched and pushed from there. `tags:` on the **resource** places all three:

```yaml test=infra-resource-worker
resource_types:
  - name: probe
    image: alpine:3
    config:
      check: printf '[{"ref":"v1","where":"%s"}]' "${STEPS_WORKER:-here}"
      in: printf '%s/%s' {{ .version.where | shellquote }} "${STEPS_WORKER:-here}" > where.txt
      out: printf '{"ref":"pushed","where":"%s"}' "${STEPS_WORKER:-here}"

resources:
  - name: repo
    type: probe
    tags: [vpc]
    source: {}

jobs:
  - name: mirror
    plan:
      - get: repo
      - task: inspect
        inputs: [repo]
        run: cat repo/where.txt
        assert:
          stdout: vpc/vpc
      - get: mirror
        resource: repo
        tags: [edge]
      - task: compare
        inputs: [mirror]
        run: cat mirror/where.txt
        assert:
          stdout: vpc/edge
      - put: repo
        inputs: [repo]
    assert:
      execution: [repo, inspect, repo, compare, repo]
      outcome: succeeded
```

- **The resource's tag covers its check, in and out.** Every `get` and `put` of `repo` runs on `vpc` unless the step names a tag of its own — the `mirror` get above fetches the same resource from `edge`, while the check that found its version still ran on `vpc`: a check is the resource's, wherever the fetch goes, which is why `mirror/where.txt` reads `vpc/edge`. This is a deliberate divergence from Concourse, whose resource-level `tags:` places only the check and has to be repeated on every step: a get's own version check and its `in` have to land on the same machine, and the repetition is the papercut Concourse's docs warn about.
- **The fetched tree stays on the worker until something here reads it.** On a docker+ worker a placed `in:` fills a volume, and the worker digests it where it lies and files it under that digest, telling this machine the digest rather than sending the bytes. The same holds for a placed task's or agent's declared outputs. A later step placed on the **same** worker finds the tree by digest and mounts a copy-on-write view of it: nothing crosses. An untagged step with an `image:` counts as placed on the implicit `local:` worker: what it leaves stays in this machine's docker, and a tree another worker holds is piped into that docker for it. A step that runs *here* — a task with no image, a `put` whose type runs a command here — pulls the tree from the worker the moment it needs it, checks it against its digest, and reads it exactly as it would a local fetch. A step placed on a *different* worker is first looked up there by digest, so a consumer that already holds the tree moves nothing; otherwise this machine pulls it from the holder into a temporary directory, checks the digest, and sends it on, the way Concourse's web node streams one worker's volume into another. The bytes cross this machine's link twice and touch its disk briefly; there is no worker-to-worker path, and `--artifact-store` is not one (below). Either way, a tree crossing from one worker to another **refuses a symlink that leaves it**, as it would landing here: its target names a path on the receiving worker. An `ssh://` worker holds nothing, so its outputs always come home. **A worker that no longer holds a tree fails the step that reads it, by name** — the artifact and the machine — rather than running it against nothing; the tree is gone with the machine, as it is when a Concourse worker goes.
- **The poller places checks too.** `steps web` polls with the same `--worker` mappings, on any rung: a polled check shares its machine with whatever job is using it, so a poll ending cannot stop a machine a job is mid-step on. On an acquisition rung (`aws://launch/`, `aws://stopped/`, `gcp://launch/`, `gcp://stopped/`, `do://launch/`) that means each poll that finds the machine idle starts it and gives it back again — set `?idle=` longer than `--interval` to keep it warm across polls, which is usually what you want: a short `--interval` without `?idle=` means one machine acquired per poll. A job's pre-plan freshness check does **not** start one: under `steps web`, a polled resource whose worker is acquired on demand is not re-checked before the plan, and the job builds from what the poller last recorded, saying so in its transcript. A resource nothing polls, and every resource under a one-shot `steps run`, is still checked before the plan, starting the machine if it has to — nothing else would ever move its history. An unmapped resource tag is refused before anything is polled, and `steps plan` takes `--worker` for the same checks.
- **A version is text the worker wrote.** What a placed `check:` prints becomes `{{ .version.* }}` in the `in:` that runs next — on the step's worker, or on this machine when a step overrides the resource's tag with `local:` — so a version field crossing machines is exactly the untrusted value [templating.md](templating.md#shell-quoting-untrusted-values) says to pass through `shellquote`. The example above does.
- **Shell-backed types only.** An `mcp:` or `expr:` type's in and out write their files from inside this process, so a tag could move only a fraction of the stage; the load refuses it and says so.
- **On a docker+ worker the resource type needs an `image:`**, and its check, in and out run in it on the worker's daemon — the socket the mapping names (`?sock=`, default `/var/run/docker.sock`), or for `local:` the daemon `docker` itself finds. On `ssh://` the type's commands run bare in the worker's shell, and an `image:` there is refused before the run starts, as for a task.

### The life of an `aws://` worker

Four things happen on four different clocks, and knowing which is which explains most of the behaviour above. A **placed step** is one carrying `tags:`; a **rung** is which of the three `aws://` forms you wrote.

```
steps run --worker aws=aws://...  pipeline.yml
│
├─ first placed step
│   │
│   ├─► ACQUIRE ── once per JOB, not per step
│   │     aws://i-0abc...          already running; nothing is acquired
│   │     aws://stopped/i-0abc...  StartInstances, wait for "running"
│   │     aws://launch/lt-0def...  CreateFleet, wait for "running"
│   │
│   ├─► INSTALL ── once per INSTANCE per steps process (SSM SendCommand)
│   │     wait for docker (the user data may still be installing it)
│   │     user "steps" in the docker group
│   │     this process's key: restrict,port-forwarding, expires in 12h
│   │     report the instance's ssh host key, to pin
│   │
│   ├─► CONNECT ── once per STEP
│   │     SSM port-forward to the instance's sshd on 127.0.0.1:22
│   │     ssh as "steps", host key pinned, keepalive every 15s
│   │     docker socket over that ssh connection (streamlocal)
│   │     + one ssh command polling IMDSv2 for a spot notice
│   │
│   └─► RUN
│         inputs found by digest or poured into volumes
│         the step's container runs against them
│         outputs held on the worker under their digests,
│           or read back when something here needs them
│
├─ later placed steps: reuse the machine and its install; CONNECT again
│
└─ job ends (succeeded, failed, or cancelled)
    │
    └─► RELEASE ── when the LAST user of the machine is done
          aws://i-0abc...          nothing; the machine is yours
          aws://stopped/i-0abc...  StopInstances, after ?idle= if set
          aws://launch/lt-0def...  TerminateInstances, after ?idle= if set
```

What that leaves on the instance between steps: the `steps` account and its `authorized_keys` line (expired lines are pruned by the next install), the cache volumes, the `busybox` image the digest runs in, and the images steps pulled. No steps process runs on it, ever. An install that went stale — the key expired, or the root volume was replaced under the same instance id, so the host key changed — is noticed at the next connection and done again, once; the new host key arrives over SSM, which IAM vouches for.

What the instance needs: the SSM agent, sshd (every stock Linux AMI runs both), and docker, which a stock Amazon Linux 2023 AMI does not have — install it in the launch template's user data or bake it into the AMI. Images are pulled by the instance's own daemon, so it needs a route to whichever registry the steps name.

What the instance never holds: AWS credentials. The instance profile needs `AmazonSSMManagedInstanceCore` and nothing else.

**A `gcp://` worker lives the same life on different machinery.** ACQUIRE is `instances.insert` from the template (or `instances.start` for the parked rung); INSTALL is the key written into instance metadata and the host keys read back from guest attributes, plus the one-time wait for docker; CONNECT is the IAP relay websocket carrying the SSH session, with the same socket forward and a watcher polling `preempted`; RELEASE is `instances.delete` (or `stop`). A GCE instance holds no GCP credentials of its own for steps' purposes — the orchestrator's ADC signs the tunnel. One machine-shape note with money attached: name a spot provisioning model **with `instanceTerminationAction: DELETE`** in the template, or every preempted worker leaves a stopped instance whose disk keeps billing.

## Artifact store (`--artifact-store`)

The step cache's remote half: cached step outputs mirrored to a content-addressed store on S3, so bytes evicted locally — or never present on this machine — are materialized back instead of re-earned by running the step. Opt-in, and CLI-only by design: the flag names infrastructure, and pipelines stay portable.

```console
steps run --artifact-store s3://my-bucket/team-prefix pipeline.yml
```

- **It needs a durable `--workspace-root`.** The store mirrors the step cache, and the step cache exists only under a durable root; a run without one logs that the mirror is off rather than refusing.
- **It is not a data plane for placed steps.** A docker+ worker keeps trees in its own volumes by content and a tree between two workers is relayed by this machine, so the flag has no effect on where a placed step's bytes go.
- **The bucket holds bytes, never truth.** Each output travels as one zstd tarball keyed by its content digest, under `<prefix>/blobs/<digest>`. Which digest means what — the mapping from "this work over these input bytes" to "these output digests" — stays in the pipeline's own state database. That split is what makes an S3 lifecycle rule expiring untouched objects always safe: the worst case is a re-upload, never a wrong skip.
- **A machine handed the state file inherits the cache.** A fresh checkout with the `.steps/<name>.db` and the same flag skips the steps the database says succeeded, fetching their outputs by digest — which is what makes a CI runner that persists only the small state file, not the workspace, warm on its second run.
- **What arrives is verified, not trusted**: every fetched tree is re-digested before it is installed, and bytes that do not match their key are refused as an ordinary miss. Every mirror failure — store unreachable, blob expired, index unknown — costs a re-run and nothing else; no mirror failure can fail a build that is otherwise working.
- **Uploads are skipped when the store already holds the digest** (one `HEAD` per output), so an unchanged output is never re-shipped, whoever produced it first — except a digest whose blob this process fetched and found corrupt: the run that re-earns those bytes overwrites it, so the corruption is not re-downloaded by every machine forever.
- **Credentials and region** come from the ambient AWS configuration — the same chain every AWS tool reads — with `?region=` as an override. `?endpoint=` points at an S3-compatible server that is not AWS (minio and friends), switching to path-style addressing.
- Applies to `run`, `test`, and `web`. `volatile:` steps are never cached, so they are never mirrored either.

## Container network (`network:`)

`image:` isolates a command's filesystem view but not its network — a containerized `run_shell` an agent wrote has the same egress the host does. For a step whose commands are model-generated, that is usually the isolation you actually wanted:

```yaml noexec=docker
agents:
  - name: analyzer
    source: {model: openrouter/qwen/qwen3.7-flash, api_key_env: OPENROUTER_API_KEY}
    image: python:3.12
    network: none      # can read the workspace, can't reach anything
    tools: [read_file, run_shell]

jobs:
  - name: analyze
    plan:
      - task: fetch
        outputs: [data]
        run: echo 42 > data/metrics.txt
      - agent: analyzer
        inputs: [data]
        messages:
          - "Analyze data/metrics.txt offline."
```

- Passed to the daemon as the container's network mode, so `none`, `host`, `bridge`, or a named network all work; docker reports a typo itself at container start.
- **Requires `image:`**, checked at load time. A host command uses the host's network, so `network: none` there would be isolation in name only. The one exception is `network: none` beside [`sandbox: true`](#host-sandbox-sandbox), where the OS sandbox does the cutting off.
- A value starting with `-` is rejected at load time, as `user:`'s is.
- Settable on `resource_types:`, `tasks:`, `agents:`, and as a step override (non-empty-wins). Invalid on `get`/`put` steps. Most resource types exist *to* reach the network, so this is rarely what you want on one.
- **Caching**: `network:` folds into the node's hash.

This is not a full sandbox — a command can still reach the host filesystem by absolute path, and `network: host` opts back out entirely.

## Host aliases (`extra_hosts:`)

A container reaches the machine running docker as `host.docker.internal`, which is no help to an app that routes by hostname — a site that serves `www.example.test` and redirects everything else answers that name with a 404 or a redirect the container cannot follow. `extra_hosts:` adds names to the container's own `/etc/hosts` (docker's `--add-host`), so a step reaches the target under the names it really answers to, and the target needs no changes:

```yaml noexec=docker
resource_types:
  - name: site-status
    image: curlimages/curl:8.11.1
    extra_hosts: ["www.example.test:host-gateway"] # list form: name:address
    config:
      check: |
        printf '[{"status":"%s"}]' "$(curl -s -o /dev/null -w '%{http_code}' http://www.example.test:3000/up)"

resources:
  - name: site
    type: site-status
    source: {}

tasks:
  - name: smoke
    image: curlimages/curl:8.11.1
    extra_hosts:                                  # map form: name: address
      www.example.test: host-gateway
      tenant1.example.test: host-gateway
    run: curl -fsS http://tenant1.example.test:3000/up

agents:
  - name: scanner
    source: {model: openrouter/qwen/qwen3.7-flash, api_key_env: OPENROUTER_API_KEY}
    image: curlimages/curl:8.11.1
    extra_hosts: {www.example.test: 192.168.65.254}
    tools: [run_shell]

jobs:
  - name: scan
    plan:
      - get: site
      - task: smoke
      - agent: scanner
        messages:
          - "Probe http://www.example.test:3000 and report what it serves."
```

- Each address is an IP or `host-gateway`, docker's alias for the machine the daemon runs on (on Docker Desktop and colima, your laptop). Anything else is a load error, as is an entry that is not `name:address`.
- **Both spellings mean the same**: a map is stored in name order, a list in the order written, so the same YAML always produces the same cache key. A list may repeat a name; a map cannot.
- **Requires `image:`**, checked at load time, like `network:` — a host command reads the host's own `/etc/hosts`, so there is nothing to add the names to. Unlike `network:`, `sandbox: true` does not make it legal.
- **Refused beside `network: none`**, on the entry or as a step's override of it: the names would resolve and lead nowhere.
- Settable on `resource_types:`, `tasks:` and `agents:` entries, not on a step — a step gets its entry's. It applies on whichever machine the container runs, a tagged worker included.
- `((var))` works in an address, since variables are substituted before the YAML is read — useful when an IP differs between machines, though `host-gateway` usually avoids needing one.
- **Caching**: `extra_hosts:` folds into the node's hash, so changing where a name points re-runs the step.

## Container privileges and limits (`privileged:`, `container_limits:`)

Both sit wherever `image:` does, and both **require `image:`** — a host-executed command has no cgroup to cap and no privilege to raise, so accepting either there would promise something it does not do.

```yaml noexec=docker
resource_types:
  - name: images                # publishing an image needs a daemon of its own
    image: docker:27-dind
    privileged: true
    user: root                  # dind's daemon will not start unprivileged
    network: bridge             # ...and it has to reach the registry
    container_limits:
      cpu: 1024
      memory: 4294967296
    config:
      check: |
        printf '[{"tag": "latest"}]'
      out: |
        docker build -t app . && printf '{"tag": "latest"}'

resources:
  - name: app-image
    type: images
    source: {}

tasks:
  - name: integration
    image: docker:27-dind
    privileged: true            # docker-in-docker needs it
    network: bridge
    container_limits:
      cpu: 512                  # --cpu-shares
      memory: 2147483648        # --memory, in BYTES (2 GiB)
      pids: 16384               # --pids-limit; nested containers count against it
    run: ./run-integration.sh

agents:
  - name: builder               # an agent whose run_shell drives that daemon
    source: {model: openrouter/qwen/qwen3.7-flash, api_key_env: OPENROUTER_API_KEY}
    image: docker:27-dind
    privileged: true
    user: root
    env: [DOCKER_HOST]          # named, never valued — see env: below
    container_limits:
      cpu: 1024
      memory: 4294967296
      pids: -1                  # no cap from steps; the host's own ceiling still applies
    tools: [run_shell]

jobs:
  - name: test
    plan:
      - task: integration
      - agent: builder
        messages:
          - "Build the image and report what failed."
      - put: app-image
```

- **`cpu:` is a share weight, not a core count.** It is docker's CPU shares (`--cpu-shares`), a *relative* weight against other containers contending for CPU — 1024 is the default, so 512 means half a default container's share, and it caps nothing on an idle machine. The name matches Concourse so a pipeline moving between the two means the same thing in both.
- **`memory:` is bytes**, and a hard cap. A container over it is OOM-killed, surfacing as **exit code 137** — worth knowing, since that reads as an ordinary command failure rather than a limit being enforced. Swap does not stretch it: steps sets docker's swap limit equal to it, where docker alone would allow as much swap again.
- **Every container is capped at 4096 processes, whether or not it says so.** `pids:` (docker's `--pids-limit`) raises or lowers that, and `pids: -1` removes it, which leaves whatever ceiling the docker host sets on its own (systemd's `DefaultTasksMax`, for one). The kernel counts threads, and a docker-in-docker step's nested containers count against the outer one, so a heavy parallel build inside dind may need more. The cap is what stops a runaway fork from taking the whole machine with it; Concourse's `container_limits:` has only `cpu` and `memory`, so this field and the default are steps' own.
- **`container_limits:` with none of its fields is a load error** — it would change nothing while reading as if it did.
- **A step's `privileged: true` wins over its task/agent, and there is no way back down** — like `image:`, which has no spelling for "force host execution".
- **Neither is valid on `get`/`put` steps**; set them on the `resource_types:` entry instead.

## Container user (`user:`)

**An unset `user:` is the image's own user**, on every platform. A step's tree reaches its container in volumes, never mounted from this machine, so there is no host ownership to match: the files a step writes come home owned by whoever runs `steps`, whatever uid wrote them in the container.

Set it when the image's user is wrong for the job: an image that installs packages at run time (`apt-get`, `apk add`) or writes to a root-owned path needs root, and one that runs as root by default can be made to run as anyone else.

```yaml noexec=docker
tasks:
  - name: install-deps
    image: ubuntu
    user: root        # this image installs packages at run time; it needs root
    run: apt-get update && apt-get install -y jq && echo ready

jobs:
  - name: setup
    plan:
      - task: install-deps
```

- **`user:` is the escape hatch, and it always wins.** Anything docker's `--user` accepts works: `root`, `1000:1000`, a username in the image.
- **The cost is real**: under the Linux default, an image that installs packages at run time fails, loudly and locally to the step. Reach for `user: root` when you hit it.
- Settable on `resource_types:`, `tasks:`, `agents:`, and as a step-level override (non-empty-wins). Invalid on `get`/`put` steps.
- A value starting with `-` is rejected at load time.
- **Caching**: `user:` folds into the node's hash — running as root and as an unprivileged user are genuinely different executions.

## Host sandbox (`sandbox:`)

A host command reaches everything the operator who started `steps` can. `image:` is the full fence, but on a laptop docker means a VM. `sandbox: true` fences a **host** command with the operating system's own sandbox instead, so a model-directed `run_shell` can only change the step's own workspace:

```yaml test=infra-sandbox
resource_types:
  - name: stamp
    sandbox: true                # check/in/out run fenced too
    config:
      check: |
        printf '[{"n": "7"}]'
      in: echo {{ .version.n | shellquote }} > n.txt

resources:
  - name: build-number
    type: stamp
    source: {}

tasks:
  - name: probe
    sandbox: true
    network: none                # legal without image: only under sandbox:
    inputs: [build-number]
    outputs: [report]
    run: |
      uname > report/os.txt                               # reads stay open: the toolchain is wherever you installed it
      if touch ../escaped 2>/dev/null; then exit 1; fi    # outside the workspace: refused
      mktemp "$TMPDIR/scratch.XXXXXX" > /dev/null         # a private TMPDIR, removed with the step
      cat build-number/n.txt

agents:
  - name: reviewer
    sandbox: true                # its run_shell and custom tools are fenced
    source: {model: openrouter/qwen/qwen3.7-flash, api_key_env: OPENROUTER_API_KEY}
    tools: [run_shell]

jobs:
  - name: build
    plan:
      - get: build-number
      - task: probe
        assert:
          stdout: "7"
      - agent: reviewer
        inputs: [report]
        messages: ["Summarize report/os.txt."]
    assert:
      execution: [build-number, probe, reviewer]
      outcome: succeeded
```

What the fence allows:

- **Writes** only under the step's workspace (its caches included, since a host step's caches live there) and a private `TMPDIR` made for the step and removed after it. The shared temp directory is not writable, because every other step's workspace lives in it.
- **Reads** everywhere except credential paths: `~/.ssh`, `~/.aws`, `~/.azure`, `~/.config/gh`, `~/.config/gcloud`, `~/.config/op`, `~/.kube`, `~/.gnupg`, `~/.netrc`, `~/.docker`, `~/.pgpass`, `~/.pg_service.conf`, `~/.fly/config.yml`, `~/.config/doctl`, `~/.git-credentials`, `~/.config/git/credentials`, `~/.npmrc`, `~/.pypirc`, `~/.cargo/credentials` (and `.toml`), `~/.terraform.d`, `~/Library/Keychains`, and the agent CLIs' login files `~/.claude/.credentials.json`, `~/.claude.json` and `~/.codex/auth.json`, and claude's transcripts in `~/.claude/projects` (the rest of `~/.claude` stays readable), each also by its real path when it is a symlink. A file one of these tools' own variables moved elsewhere (`AWS_SHARED_CREDENTIALS_FILE`, `GOOGLE_APPLICATION_CREDENTIALS`, `KUBECONFIG`, `DOCKER_CONFIG` and the like, as set in the environment `steps` was started with) is denied where it is, as are a worker's `identity=` key and `--local-users-file`. The sqlite state database of the `steps` process running the step is denied too (`--db`, with its `-wal` and `-shm` files and the `.v<n>.bak` copy an upgrade leaves), so a fenced command cannot read recorded runs or the sealed MCP logins; a Postgres database has no file to deny. Reads stay open because a host command needs its toolchain wherever the operator installed it.
- **Network** stays open unless the entry also says `network: none`, which on macOS cuts the command off from everything, loopback and unix sockets included (Linux refuses it, below). Any other `network:` value beside `sandbox:` is a load error, because the sandbox can only cut the network off, not join one.

What the fence does not do. It is a fence on **files**, not a container, and the command still runs as the operator:

- **It does not contain other programs running as the same user.** A fenced command can ask one to act for it, and that program is not fenced. On Linux this is any unix socket the user can reach: a `docker.sock` (which is the whole machine), an ssh-agent, a desktop session bus. On macOS, starting an app through LaunchServices (`open`) and submitting a `launchd` job are refused, and other routes to a running program are not ruled out.
- **On macOS it does not hide the environment of the `steps` process.** A fenced command can read the environment the daemon was started with: `STEPS_ENCRYPTION_KEY`, API keys, anything a `.envrc` exported. Denying the state database is what keeps that key from unsealing the logins from inside the fence; the other values are simply readable. No seatbelt rule stops it (`sysctl-read` by name and `process-info*` were both tried on macOS 27), and it is true of every process the same user runs, so a `steps` that hid its own would leave the shell that started it readable. Linux refuses the equivalent read.
- **Use `image:` when untrusted input steers the command**: a model reading a pull request, an issue or a web page, or a script that came from one. A container has its own users, processes and environment; the fence is for keeping a command you mostly trust from writing where it should not or reading a credential file by accident.

Rules and edges:

- **Darwin and Linux.** On macOS it is built on `sandbox-exec`, which Apple has marked deprecated since macOS 10.12 and still ships; Claude Code and Codex rely on it too. On Linux it is built on [Landlock](https://docs.kernel.org/userspace-api/landlock.html), and needs no root, no user namespaces and no cgo, so it works for an unprivileged user and inside a container under docker's default seccomp profile. On any other OS, or a Linux kernel without it, a sandboxed step fails before its first command, naming why, rather than running unfenced. The pipeline still validates there, so a pipeline is portable to the machine that can run it.
- **Linux needs kernel 6.2 or later with Landlock enabled** (ABI 3, with Landlock in the kernel's `lsm=` list, as stock Ubuntu 24.04 ships it). Older Landlock leaves `truncate` unfenced, so the fence refuses to start rather than be weaker than it says; it never falls back to a partial fence.
- **Linux cannot cut the network**: Landlock blocks TCP but not UDP or unix sockets, so `network: none` beside `sandbox: true` fails the step on Linux, naming why. Use `image:` with `network: none` there.
- **Linux reads are a snapshot.** Landlock only allows, so "read everything but the credentials" is spelled as: every directory above a credential path may be listed, and every other entry beside it is readable. Two edges follow. A file created after the step starts directly in such a directory (in `~`, `~/.config` or `/`; and, since the state database is hidden the same way, in the directory holding it and each directory above that) is unreadable to it until the next step; anything deeper reads as usual. And the names inside a hidden directory stay listable (`ls ~/.ssh` works); their contents do not.
- **On Linux, steps runs the command through itself** (a hidden `steps __sandbox` helper applies the fence, then becomes the command), because Landlock fences the process that asks for it. A workspace that would contain a credential path or the state database (a step working in `~` itself) is refused, since Landlock cannot hide beneath a directory it lets the command write.
- **`mktemp` with no template ignores `TMPDIR` on macOS** and writes to the shared per-user temp directory, which the fence refuses. Write `mktemp "$TMPDIR/name.XXXXXX"`, as above. Go, Python and Node honor `TMPDIR` on their own.
- **A sandbox that cannot apply is an error, not a failed command.** The fence is tried once when the step starts. If `steps` itself runs inside a sandbox that forbids nesting, the step errors there rather than every command exiting nonzero and reading as the step saying no. A fence that applied then and fails on a later command (on Linux, a `PATH` entry relative to the step's directory that holds an `sh`) errors the same way, whatever status the sandbox exited with: a guard never reads it as false, and a task's `on_error` fires, not its `on_failure`.
- Settable on `resource_types:`, `tasks:` and `agents:` entries, and on a task or agent **step** (below). A `when:` guard runs under its step's sandbox.
- **Refused beside `image:`**, including a step's own `image:` over a sandboxed task: a container is already its own fence, and one the OS sandbox cannot reach into. **Refused on a placed step** (`tags:`, inherited or not): the fence is on this machine, and the step would run on another.
- **A delegated sub-agent runs under its own entry's sandbox.**
- **Not fenced by the agent's sandbox**: its stdio MCP servers and a CLI agent's own process are host subprocesses, as under `image:`. A stdio server is fenced by its own [`image:`](mcp.md#a-stdio-server-in-a-container-image).
- **Caching**: `sandbox: true` folds into the node's hash; unset leaves every existing key as it was.

### On a step

An inline `run:` has no entry to ask for the fence, and neither does a job hook, so a task or agent step can say `sandbox: true` itself. It also fences a step whose `tasks:` or `agents:` entry did not ask:

```yaml
tasks:
  - name: tidy
    run: |
      if touch ../escaped 2>/dev/null; then echo escaped; else echo refused; fi

jobs:
  - name: build
    plan:
      - task: scratch
        sandbox: true            # an inline run: has no other spelling
        run: |
          if touch ../escaped 2>/dev/null; then echo escaped; else echo refused; fi
        assert:
          stdout: refused
      - task: tidy
        sandbox: true            # the entry did not ask; this step does
        assert:
          stdout: refused
    assert:
      execution: [scratch, tidy]
      outcome: succeeded
```

- **True only.** A step can add the fence, never take away an entry's, so `sandbox: false` on a step is a load error rather than a setting that silently does nothing.
- **On task and agent steps, hooks included, and on blocks** (below). A `get` or `put` runs its resource type's commands, which the type fences, and a `load_var:` or `approval:` runs none; each is a load error.
- The entry-level rules hold: refused beside `image:` and on a placed step, and `network: none` becomes legal without `image:`. A delegated sub-agent still runs under its own entry's sandbox, not the step's.

### On a block

A block (`do:`, `in_parallel:`, `race:`, `ensemble:`, `try:`) runs no command of its own, but its `when:` guard does, and so does everything inside it. `sandbox: true` on the block fences all of that at once: its guard, every task and agent inside it (their hooks and nested blocks included), and the guard of a `load_var:` or `put:` inside it:

```yaml
jobs:
  - name: build
    plan:
      - do:
          - task: lint
            run: |
              if touch ../escaped 2>/dev/null; then echo escaped; else echo refused; fi
            assert:
              stdout: refused
          - in_parallel:
              - task: test
                run: |
                  if touch ../escaped 2>/dev/null; then echo escaped; else echo refused; fi
                assert:
                  stdout: refused
        sandbox: true            # fences the guard and every step inside
        when: test -d .          # the guard runs fenced too
    assert:
      execution: [lint, test]
      outcome: succeeded
```

- **Add only.** It fences what runs here and nothing else: a step inside that runs in an `image:`, or is placed on a worker (`tags:`), is left as it is, because the fence could not hold there. A `sandbox: false` inside cannot take the fence away.
- **For guards it is already the default.** A guard with nowhere of its own to run (a block's, a `load_var:`'s, a `put:`'s whose type has no `image:`) runs fenced without it ([control-flow.md](control-flow.md#conditional-steps-when)); `sandbox: true` on a block matters for the tasks and agents it holds. The one `sandbox: false` steps accepts is on a block, and it does only the reverse: it keeps the guards inside that block on the host. On a task or agent step it is a load error.
- **Refused on a block with its own `tags:`**, as on a placed step.
- A `get` or `put` inside still runs its type's commands under the type's own fence; only a `put`'s `when:` guard, which runs here when its type has no `image:`, takes the block's.
- A delegated sub-agent still runs under its own entry's sandbox, as with a step's.

## Passing environment through (`env:`)

Commands run with a deliberately narrow environment: a host command sees a fixed allowlist (`PATH`, `HOME`, locale, proxy settings — not the operator's credentials, and not `SSH_AUTH_SOCK`, which a command that needs the ssh agent opts back in by name; the built-in `git` type never does), and a containerized command sees only its image's own environment (plus steps' [build metadata](#build-metadata-steps_run_id-)). That default is the trust boundary: an agent directing `run_shell` should not get read access to everything the operator happened to export.

`env:` opts specific variables back in, by **name**:

```yaml
tasks:
  - name: deploy
    env: [OPENROUTER_API_KEY]   # the name; the value stays in the operator's env
    run: |
      if [ "${OPENROUTER_API_KEY+set}" = set ]; then
        echo "credential reached the command"
      else
        echo "credential was filtered out"
      fi

jobs:
  - name: release
    plan:
      - task: deploy
        assert:
          stdout: credential reached the command   # delete the env: line and this fails
    assert:
      execution: [deploy]
      outcome: succeeded
```

- **Names, never values.** `env: [DEPLOY_TOKEN=hunter2]` is rejected at load time, following `api_key_env:` and a webhook resource's `secret_env:`. The reason is concrete: these fields are hashed into the merkle content map, which is written to `state.db` — a literal would be persisted in cleartext.
- **Works on both execution paths.** On the host the named variables are added to the allowlist; in a container their values are sent to the daemon in the request that creates it, so the secret never appears in an argument vector the host's process list would expose.
- **An unset variable contributes nothing** rather than an empty value, so a command can still tell "not configured" from "configured empty" — with the colon-less shell forms (`${VAR+set}`, as above, or `${VAR-fallback}`); `${VAR:-fallback}` collapses the two.
- **Step-level override**: a `task`/`agent` step's `env:` replaces the referenced entry's for that step only. Unlike `image:` this is *declared*-wins, not non-empty-wins — an explicit `env: []` means "nothing beyond the baseline", which is a real thing to want. Invalid on `get`/`put` steps (set it on the resource type).
- **Caching**: the variable **names** fold into the node's hash. The values do not — a value changing is the operator's environment moving under the pipeline, which steps has never claimed to hash.

## Task parameters (`params:`)

`params:` hands a task values the pipeline writes, as environment variables, as Concourse's task `params:` do. A `tasks:` entry declares the names it reads, each with a default or `~` for none; a step that runs it may override any of them:

```yaml
tasks:
  - name: greet
    params:
      GREETING: hello            # a default
      NAME: ~                    # declared, no default: unset unless a step sets it
    run: echo "$GREETING, ${NAME-nobody}"

jobs:
  - name: release
    plan:
      - task: greet
        params: {NAME: world}    # overrides one; GREETING keeps its default
        assert:
          stdout: hello, world
      - task: count
        params: {COUNT: 3, FLAGS: [a, b]}
        run: echo "$COUNT $FLAGS"
        assert:
          stdout: 3 ["a","b"]
      - task: greet
        across:
          - var: who
            values: [ada]
        params: {NAME: "{{ .vars.who }}"}   # each cell sets its own
        assert:
          stdout: hello, ada
    assert:
      execution: [greet, count, "greet [who=ada]"]
      outcome: succeeded
```

- **A step may only set what its task declares.** A name the `tasks:` entry does not list is a load error naming the ones it does, so a misspelled `NAEM:` fails `steps validate` instead of quietly doing nothing. A divergence from Concourse, which passes an undeclared param through: there the task's file is in another repository and may move on independently, here the entry and the step are read together. An inline `run:` has no declaration to check against and takes any name.
- **Values, so not credentials.** A value is written to the state database as part of the step's cache key, exactly as a `put`'s `params:` are, and a changed value re-runs the step. A credential belongs in [`secrets:`](secrets.md) or [`env:`](#passing-environment-through-env), which hash a reference or a name.
- **A string is passed as written; anything else as JSON**, as Concourse does: `3` is `3`, `[a, b]` is `["a","b"]`, `true` is `true`. `~` (null) leaves the variable unset.
- **A name is a shell variable name** (`[A-Za-z_][A-Za-z0-9_]*`), and may not also be in the step's `env:` or `secrets:`, or be one steps sets itself ([build metadata](#build-metadata-steps_run_id-), `STEPS_PENDING_*`), so no merge order decides a value.
- **`((.:name))`** in a step's `params:` is filled in when the step runs, and an [`across:`](control-flow.md#across--one-step-once-per-combination) cell's `{{ .vars.* }}` with its own values, as on a `put`.

## Build metadata (`STEPS_RUN_ID` …)

Every command inside a run — tasks, `when:` guards, hooks, `in:`/`out:`, an agent's `run_shell` and custom tools, and a CLI agent's process — gets a few variables saying which build it is part of, as Concourse's `BUILD_*` variables do. A `put` can write "built by run X, pipeline revision Y" into a PR body.

| variable | holds | Concourse |
|---|---|---|
| `STEPS_RUN_ID` | the run: the id `steps runs` and the web UI show (16 characters of `A-Z2-7`) | `BUILD_ID` |
| `STEPS_JOB_NAME` | the job | `BUILD_JOB_NAME` |
| `STEPS_PIPELINE_NAME` | the pipeline's name (`steps pipeline set -p`, or `--name`/the file's base name for `steps run`) | `BUILD_PIPELINE_NAME` |
| `STEPS_PIPELINE_REVISION` | the full SHA of the pipeline revision the run was built from — the value `steps runs` abbreviates in its CONFIG column. There is no revision *number* | — |
| `STEPS_URL` | the daemon's address, from `steps web --external-url` | `ATC_EXTERNAL_URL` |

```yaml
jobs:
  - name: release
    plan:
      - task: stamp
        run: |
          printf '%s' "$STEPS_RUN_ID" | grep -Eq '^[A-Z2-7]{16}$' || exit 1
          [ "$STEPS_JOB_NAME" = release ] || exit 1
          [ -n "$STEPS_PIPELINE_NAME" ] || exit 1
          [ ${#STEPS_PIPELINE_REVISION} -eq 64 ] || exit 1
          [ "${STEPS_URL+set}" != set ] || exit 1
          echo "built by run $STEPS_RUN_ID"
        assert:
          stdout: built by run
    assert:
      execution: [stamp]
      outcome: succeeded
```

- **Unset, never empty.** A variable with nothing to say is absent, so test with `${VAR+set}`. `STEPS_URL` is unset under `steps run`/`steps test`, and under `steps web` when `--listen` is a wildcard address (`0.0.0.0`, `::`, `:8088`) with no `--external-url`.
- **A run link** is `$STEPS_URL/p/$STEPS_PIPELINE_NAME/runs/$STEPS_RUN_ID`.
- **Never hashed.** A run id changes every run; keying on it would mean a cached step never hits.
- **A cached task or get replays the first run's output**, so an artifact embedding the run id keeps the id of the run that built it. Read the variables in the `put` or hook that publishes: puts are never cached.
- **Not set for**: `check:` — including a `get`'s version check — because a check is not part of a build and a run id in a version would mint a new version every run; stdio MCP servers, which have no run and outlive commands; and expr/MCP-backed resources, which have no child process.
- **Not nameable in `env:`.** Listing any of the five names is a load error, rather than steps quietly replacing the operator's value. (`STEPS_WORKER`, the placement fact, is separate.)

## Downstream triggers (`trigger: true` + `steps web`)

By default `steps` is a one-shot, single-job CLI. `steps web` adds a long-running mode: it holds the pipelines uploaded to it by `steps pipeline set`, polls every resource named by any `get ..., trigger: true` step across every job of each one, and automatically runs whichever jobs are affected when that resource's latest version changes — including a version produced by another job's own `put`:

```yaml
resource_types:
  - name: countfile
    config:
      check: |
        printf '[{"n": "%s"}]' "$(cat {{ .source.path | shellquote }} 2>/dev/null || echo 0)"
      in: cat {{ .source.path | shellquote }} > n.txt 2>/dev/null || echo 0 > n.txt
      out: |
        next=$(( $(cat {{ .source.path | shellquote }} 2>/dev/null || echo 0) + 1 ))
        echo "$next" > {{ .source.path | shellquote }}
        printf '{"n": "%s"}' "$next"

resources:
  - name: counter
    type: countfile
    source: {path: counter.txt}

jobs:
  - name: publish
    plan:
      - put: counter
    assert:
      execution: [counter]
      outcome: succeeded

  - name: notify
    plan:
      - get: counter
        trigger: true  # steps web runs this job when publish lands a new version
      - task: announce
        inputs: [counter]
        run: echo "counter is now $(cat counter/n.txt)"
        assert:
          stdout: counter is now # which number depends on when the poller ran;
    assert:                      # under `steps test` the plan resolved before the put
      execution: [counter, announce]
      outcome: succeeded

assert:
  execution: [publish, notify]
```

```bash
steps web --interval 30s --max-concurrent 1
steps pipeline set -c pipeline.yml
```

- **Two independent loops, connected only through a durable store-backed queue**: a **poller** checks every trigger resource on `--interval`, diffs the latest version against what's recorded, and enqueues every affected job; a **worker pool** (`--max-concurrent`, default 1) drains that queue by calling the same job runner `steps run` uses. The durable queue means a crash mid-run doesn't lose pending work.
- **At-least-once, never at-most-once**: a resource's recorded version only advances *after* every affected job is durably enqueued. If a check errors or the process crashes mid-poll, the resource stays "dirty" and is retried next poll rather than silently dropped.
- **Each resource is checked independently**, as in Concourse: a failing check (a dead API, an expired token) holds back only its own resource — its reason shows on the pipeline's resources page — while every other resource in the pipeline goes on triggering. A job that also gets the failing resource builds against its last recorded version, and a `passed:` gate keeps judging the green versions already recorded.
- **Cold start builds the newest, seeds the rest.** A resource checked for the first time records everything it reports, marks everything below the newest as already taken, and triggers once on the newest — so a fresh (or freshly lost) state database can't mass-re-run every job the moment `watch` starts, and can't sit silent forever either. Concourse builds the single version its first check reports; this is the same outcome for a check that reports a window.
- **Dedup, ordering, and per-job concurrency**: a resource going dirty twice before a worker claims the row enqueues its affected job once — but a job already running can still get a fresh pending row queued behind it, so a version change mid-run isn't dropped. Claiming respects the job's [`max_in_flight:`](#max_in_flight--how-many-builds-of-one-job-at-once) — unlimited when unset, forced to 1 by `serial:`/`serial_groups:`.
- **Graceful-shutdown carve-out**: a job interrupted by SIGINT/SIGTERM mid-run — one that is [`interruptible:`](#interruptible--what-a-shutdown-does-to-a-running-build), or that outlasted the shutdown's grace — is *not* marked failed: its row and its run are left "running", and the next startup [resumes the run](workspace.md#a-daemon-restart-resumes-the-build-it-interrupted) — the steps it finished are skipped — recovering a hard crash and an interrupted shutdown the same way. A step's own `timeout:` expiring is not an interruption; that build failed.

## Step renaming (`resource:`)

A `get` step's `resource:` names the resource to fetch when it should differ from the step's own name — mirroring Concourse's `get.resource`:

```yaml
resource_types:
  - name: greetings
    config:
      check: |
        printf '[{"word": "hello"}]'
      in: echo {{ .version.word | shellquote }} > word.txt

resources:
  - name: repo
    type: greetings
    source: {}

jobs:
  - name: aliased
    plan:
      - get: source      # the artifact (and directory, step name, to: target) is "source"
        resource: repo   # the resource whose check/in runs is "repo"
      - task: show
        inputs: [source]
        run: cat source/word.txt
        assert:
          stdout: hello
    assert:
      execution: [repo, show] # recorded under the RESOURCE name, not the alias
      outcome: succeeded
```

The **artifact name is the `get:` value**; the **resource fetched is `resource:`**, defaulting to the `get:` value when omitted. This lets one resource appear under a task-friendly name, or twice in a plan under two names. Pair it with a task's `input_mapping:` (see [workspace.md](workspace.md)) to feed a reusable task's pinned input name from an aliased get.

A `put` step takes the same field, mirroring Concourse's `put.resource`: the **step name is the `put:` value** — what the terminal, `steps runs steps`, `assert.execution` and a `to:`/`verdicts:` target call it — and the **resource published to is `resource:`**. One resource published several times for different reasons gets a name per reason instead of one word repeated:

```yaml
resource_types:
  - name: emoji
    config:
      check: echo '[]'
      out: |
        echo {{ .params.add | shellquote }}
        echo '{}'

resources:
  - name: reaction
    type: emoji
    source: {}

jobs:
  - name: triage
    plan:
      - put: acknowledge # the step is "acknowledge"...
        resource: reaction   # ...the out: that runs is "reaction"'s
        params: {add: eyes}
      - put: answered
        resource: reaction
        params: {add: white_check_mark}
    assert:
      execution: [acknowledge, answered] # recorded under the STEP name
      outcome: succeeded
```

The terminal line names both when they differ (`put: acknowledge (resource: reaction)`).

- **Triggers resolve by the underlying resource**: `steps web` polls the *resolved* resource once no matter how many aliases reference it.
- **Load-time**: `resource:` is valid only on `get` and `put` steps and must name an existing resource. A `put:` naming no resource, with no `resource:`, says so and points at `resource:`.
- **Recording differs by kind**: an aliased `get` is recorded under the resource name (`execution: [repo, show]` above), a renamed `put` under its step name. A put records no resource version either way; what it publishes is the resource's `out:` result.
- **Caching**: an unaliased `get` or `put` hashes byte-identically to before this feature; an aliased `get` folds the artifact name into its hash, and a `put` whose name differs from its resource folds the name, so two otherwise-identical puts are two rows.

## Circuit breaker: `max_consecutive_failures:`

`steps web` runs unattended, and a job that fails on every new version will keep firing on every new version — burning model spend on a failure no automatic retry is going to fix:

```yaml
jobs:
  - name: nightly-summary
    max_consecutive_failures: 3
    plan:
      - task: summarize
        run: echo summarizing
        assert:
          stdout: summarizing
    assert:
      execution: [summarize]
      outcome: succeeded      # a green run also clears the breaker's count
```

```
Fri 02:00  nightly-summary failed (1/3 consecutive)
Sat 02:00  nightly-summary failed (2/3 consecutive)
Sun 02:00  nightly-summary HELD after 3 consecutive failures — release with: steps jobs release nightly-summary -p <pipeline>
```

- **It counts triggered RUNS, not the `attempts:` retries inside one** — conflating them would trip the breaker on ordinary flakiness a retry would have absorbed.
- **Consecutive, not cumulative.** A job that fails, passes, then fails is flaky, not broken. Any success resets the count.
- **Tripping is loud**: a `web.job_held` log record, and the job reads `⊘ held` on the jobs board and its own page.
- **An interrupted run does not count.** Ctrl-C is an operator, not a broken job. Nor does a run that errored because of its worker: one that would not answer (see [stalled workers](#when-a-machine-goes-away-and-what-is-recorded)), or one reclaimed by its cloud after its re-placements ran out. Such a run neither adds to the count nor clears it, as Concourse errors rather than fails a build whose worker vanished.
- **Release is manual, deliberately** (`steps jobs release <job> -p <pipeline>`, or **Release** on the job's page). Not *resume*: that word is `--resume <run>`'s, continuing a failed run. Any successful run clears the breaker — including a manual `steps run`, the natural way to confirm a fix.
- **It holds back automatic triggers only.** A new version or a webhook delivery is skipped while the job is held; a person pressing Trigger in the web UI gets a run, since that is how somebody tries a fix from there. Unattended auto-resume would defeat the safety purpose.
- **Off by default.** A job that declares no ceiling never pauses; the count is still kept, so turning a breaker on later starts from a real number.

## How much history to keep: `run_history:`

`steps web` runs for weeks, and every build it does writes a run row, an event per step, what each agent step spent, the full text of every agent conversation, and a cached node per step. None of that used to be cleaned up. Measured on a pipeline answering Slack mentions overnight, one build cost about **23KB** — so a hundred builds a day added a couple of megabytes a day, forever, and three quarters of it was cached nodes and agent conversations.

`defaults.run_history:` caps it per job, keeping the newest:

```yaml
defaults:
  # Runs are much bigger than versions, so the two caps are not the same number:
  # a version is a few dozen bytes and a run is tens of kilobytes.
  run_history: 20
  version_history: 50

jobs:
  - name: summarize
    plan:
      - task: write
        run: echo summarized
        assert:
          stdout: summarized
    assert:
      execution: [write]
      outcome: succeeded
```

- **Per job, not pipeline-wide.** A global cap makes the least active job the least inspectable, because a busy neighbour evicts its history. Twenty runs of `summarize` and twenty of `deploy`, not twenty between them.
- **Default 100**, or `--run-history` on `steps run`/`steps web`. The pipeline wins when both are set, because it is the thing that knows how much its jobs write. One job can ask for a different number with [`build_log_retention:`](#one-job-keeps-a-different-number-build_log_retention).
- **`--max-run-history` is the operator's ceiling**, and the one flag here the pipeline does not beat: a daemon holds pipelines other people upload, so `--max-run-history 50` brings every job's cap down to 50 — a `run_history: 0` or a `builds: 0` included — and leaves a smaller one alone. Concourse's `CONCOURSE_MAX_BUILD_LOGS_TO_RETAIN` is the same knob.
- **`0` keeps everything**, the same convention [every other limit here uses](attempts-timeout.md#zero-means-no-limit) — including `version_history:`. That is a real choice with a real cost, not a safe default.
- **A reaped run takes its whole story with it** — events, per-step records, agent spend and transcripts, and the [full output kept in the database](web.md#live-runs) for a step its record elided — so the run pages and `steps runs cost` reach back exactly as far as the cap.
- **A job or resource the pipeline stops declaring is forgotten outright.** Remove a job from the file and its runs, cached steps, queue rows and `passed:` records are deleted when the new configuration is adopted (the next `steps run`, or a `steps pipeline set`, which names what will go before it asks); remove a resource and its versions and check state go the same way. Nothing can reach them by name any more, so keeping them would be keeping what no command or page can show. A job with a build still running goes when that build ends. Two things to know: **renaming a job or resource in the file is removing one and adding another**, so its history does not follow the new name; and putting a removed job back gets it back empty. Approvals are kept, because the record that somebody allowed a deploy outlives the job that asked. This is a deliberate difference from Concourse, which hides a removed job and keeps every build until the pipeline is destroyed.
- **Recorded configurations go with them too.** Each distinct pipeline a run was started from is stored once (that is the `CONFIG` column and the [`…/config/:sha` page](web.md)), and one no surviving run points at is reclaimed. It has no cap of its own and needs none: reachability is the bound. Two things follow from that rather than from `run_history:`. A configuration nothing ever ran under — every save an operator makes while `steps web` watches the file — is reclaimed at the next swap, so an afternoon of editing costs one row rather than one per save. And `0` here, which means no limit on *runs*, does not mean unbounded configurations: the sweep still runs, and what it keeps is what a surviving run says it executed. The newest is always kept, because it is the one the next run will name.
- **It also bounds the step cache**, but by COUNT rather than by age — cached steps are capped at a generous multiple of this number and the oldest go first. The distinction matters: a pipeline that is fully cached does no new work, so it adds no new cache entries, so nothing is ever evicted from it. Eviction happens only while new entries are being made, which is when the old ones are going stale anyway. What losing one costs is a re-run of a step whose content had not changed; nothing is recomputed *wrongly*.
- **What is NOT trimmed is what would change behavior.** Recorded resource versions have their own separate limit (`version_history:`), the per-job version cursor is never touched, and the chain-level "this content already succeeded" index is aged out on the same horizon rather than tied to node retention — so bounding history never re-answers a version a job has already handled, and never re-triggers.
- **Agent memory is not history.** What an agent step [remembers](agents.md#memory-across-runs-memory) is meant to outlive the run that wrote it, so reaping a run keeps the fact and forgets only which run it came from. Its bound is its own, `memory_entries:`, per scope.
- **An agent's conversation goes with its run.** It is stored once, in the run's events. A cached step outlives the run that did the work, so its page still says what the step was asked and what it answered, but the turns in between are gone once the run is.

### One job keeps a different number: `build_log_retention:`

A deploy job is worth keeping longer than a lint job. `build_log_retention:` on a job overrides `run_history:` for that job alone, with the field names [Concourse](https://concourse-ci.org/docs/jobs/#build_log_retention) uses:

```yaml
defaults:
  run_history: 5

jobs:
  - name: deploy
    build_log_retention:
      # This job's cap, in place of run_history: 5. Omit to keep the default.
      builds: 20
      # The newest green run survives however many red ones follow it,
      # taking a red run's place inside the 20 rather than adding a 21st.
      minimum_succeeded_builds: 1
    plan:
      - task: ship
        run: echo shipped
        assert:
          stdout: shipped
    assert:
      execution: [ship]
      outcome: succeeded
```

- **`builds:`** is how many runs to keep, newest first. `0` keeps everything; omitted, the job keeps `run_history:`.
- **`minimum_succeeded_builds:`** keeps the job's newest that-many succeeded runs even when they are older than `builds:` would reach. They count toward `builds:`, so the total stays the cap: a job that has gone red for a week still shows its last green run, which is the one to compare against. It needs `builds:` above 0 beside it, and may not be larger.
- **Concourse's `days:` is not supported.** An age window keeps every run inside it however many there are, and this database is bounded by count on purpose.
- **A reaped run is deleted whole**, as under `run_history:`. Concourse keeps the build row and drops only its logs; here an empty row would still hold the cached steps and recorded configuration it names, so nothing would shrink.

## `passed:` — only run against versions that are green upstream

Without it, `steps web` will trigger `deploy` on a commit the `test` job **already failed on**, and there is no way to say otherwise. This is a correctness gap, not a convenience:

```yaml
resource_types:
  - name: commits
    config:
      check: |
        printf '[{"ref": "abc123"}]'
      in: echo {{ .version.ref | shellquote }} > ref

resources:
  - name: repo
    type: commits
    source: {}

jobs:
  - name: unit
    plan:
      - get: repo
        trigger: true
      - task: test
        inputs: [repo]
        run: echo tests pass for "$(cat repo/ref)"
        assert:
          stdout: tests pass for abc123
    assert:
      execution: [repo, test]
      outcome: succeeded

  - name: deploy
    plan:
      - get: repo
        trigger: true
        passed: [unit]       # only a version unit went green on
      - task: release
        inputs: [repo]
        run: echo deploying "$(cat repo/ref)"
        assert:
          stdout: deploying abc123
    assert:
      execution: [repo, release] # unit ran green first, so the version was released
      outcome: succeeded

assert:
  execution: [unit, deploy]      # declaration order, which is why unit's green counts
```

```
commit abc123 → unit    FAILED
commit abc123 → deploy  waiting: no version has passed [unit] yet
commit def456 → unit    ok
commit def456 → deploy  ok
```

- **A job records the versions it fetched or put only when the whole job succeeds.** `passed:` means "that job ran green against this exact version"; a job that failed after its `get` proves nothing about what it fetched.
- **Per version, not per job.** A job green on `v1` does not release `v2` — "the tests passed at some point" is exactly the claim that lets a bad commit deploy.
- **`passed: [a, b]` means both**, not either.
- **Versions must have passed TOGETHER.** When a job constrains two resources on the same upstream job, the versions it runs with must have been green in the *same* upstream build — two versions that passed in different builds have never been proven to work together:

  ```
  upstream build 1:  repo=r2  config=c1   ok
  upstream build 2:  repo=r1  config=c2   ok

  deploy (repo + config, both passed: [upstream])
    r2 + c2  ->  held      # each was green, never together
    r1 + c2  ->  released  # green together in build 2
  ```

  The job builds the newest such set, `steps run` included: per upstream job one green build holding every resource that job constrains, the jobs agreeing on any resource they share (Concourse's group resolver). A build is newer by its versions' discovery order rather than by when it finished, so a rerun of an old build does not jump ahead of a newer version. With no set green together the get fails, rather than building a pair nothing tested. A `version: every` get still walks its green versions one at a time.
- **Only a `trigger: true` get starts a job.** Upstream going green releases a job when one of its `trigger: true` gets has a version no run of the job has taken yet; a newer version on a `passed:` get without `trigger:` is fetched by the next build but starts none. A job whose gets are all `passed:` without `trigger: true` runs only when someone triggers it — as in Concourse.
- **A failed run used its versions.** A run takes its versions when it starts, so a job that failed on `v1` — or was aborted, or is still running — is not released for `v1` again; it waits for a new version to pass upstream, or for someone to press Trigger (or Retry). That is Concourse's rule, and it is why a failing gated job no longer runs every poll until the [circuit breaker](#circuit-breaker-max_consecutive_failures) holds it. A run stopped before it took any version (refused by preflight or an image pull) used nothing, and is released again.
- **A held-back job is not a lost trigger.** The version stays current, and the upstream job going green releases it: `steps web` judges its gated jobs again as soon as a build succeeds, without running a check or waiting for the next poll, so a chain of `passed:` jobs costs its builds and not an `--interval` per link. Every poll judges them too.
- **Load-time checks.** `passed:` is get-only, may not name its own job, and may not name a job that neither gets nor puts the same resource — that last one would be a deadlock spelled as a typo. A `put:` only in a job-level `on_failure`/`on_error`/`on_abort` hook does not count: those run only when the build is not green, so nothing they publish can pass.

### A version a job put counts as having passed it

A `put:` records the version it prints against the build, exactly as a `get:` does, so a later job can consume what an upstream job published. The check never has to report that version:

```yaml
defaults:
  preflight:
    disabled: true

resource_types:
  - name: registry
    config:
      check: |
        echo '[{"digest":"from-check"}]'
      in: echo {{ .version.digest | shellquote }} > digest.txt
      out: |
        echo '{"digest":"sha-1"}'

resources:
  - name: toolchain-image
    type: registry
    source: {}

jobs:
  - name: build-toolchain
    plan:
      - put: toolchain-image
    assert:
      execution: [toolchain-image]
      outcome: succeeded

  - name: implement
    plan:
      - get: toolchain-image
        passed: [build-toolchain]  # the digest build-toolchain published
      - task: use
        inputs: [toolchain-image]
        run: cat toolchain-image/digest.txt
        assert:
          stdout: sha-1
    assert:
      execution: [toolchain-image, use]
      outcome: succeeded

assert:
  execution: [build-toolchain, implement]
```

- A put's version counts from the moment the build is green, even if the check never reports it. A build that put and then failed passes nothing.
- Every version a build fetched or put counts, several per resource allowed; the last one put is the newest.
- Nothing printed (or printing that is not a JSON object) records nothing, and a version over 4 KiB is printed with a warning and not recorded, so the gate stays shut.
- A `--resume`d run does not re-record a put an earlier attempt ran: the run prints a line saying so, and the gate stays shut rather than opening on a guess.
- A gated `get` with nothing green yet fails with `no version of <resource> has passed [<jobs>] yet`.

## `max_in_flight:` — how many builds of one job at once

By default a job's builds are **unlimited**, bounded only by `steps web --max-concurrent`. Cap it per job when the work is not safe to overlap but does not need full serialization:

```yaml
jobs:
  - name: integration
    max_in_flight: 2   # at most two builds of this job at a time
    plan:
      - task: test
        run: echo testing
        assert:
          stdout: testing
    assert:
      execution: [test]
      outcome: succeeded
```

- **Unset is unlimited**, matching Concourse. The worker pool is the real backstop.
- **`serial:`/`serial_groups:` force 1** and take precedence. Setting `max_in_flight:` alongside either is a **load error** rather than silently being overridden.
- **A job the pipeline no longer describes defaults to 1** — a queue row can outlive its job definition, and serializing something nobody can describe is the conservative reading.
- Note the same word means cell concurrency on an [`across:` step](control-flow.md#concurrent-cells-max_in_flight). That overload is Concourse's; the two sit on different things.

## `serial:` / `serial_groups:` — stop jobs racing each other

`steps web --max-concurrent 4` runs jobs concurrently. For anything that deploys, publishes, or otherwise mutates the outside world, that is a hazard:

```yaml
jobs:
  - name: deploy-staging
    serial: true                # never two builds of me at once
    serial_groups: [deploy-lock]  # and never at the same time as anyone else in the group
    plan:
      - task: deploy
        run: echo deploying staging
        assert:
          stdout: deploying staging
    assert:
      execution: [deploy]
      outcome: succeeded

  - name: deploy-prod
    serial_groups: [deploy-lock]
    plan:
      - task: deploy
        run: echo deploying prod
        assert:
          stdout: deploying prod
    assert:
      execution: [deploy]
      outcome: succeeded

assert:
  execution: [deploy-staging, deploy-prod]
```

```
10:00:01  deploy-prod (v1) started
10:00:04  deploy-staging waiting: lock held by deploy-prod
10:03:20  deploy-prod (v1) done
10:03:20  deploy-staging started
```

- **`serial: true` forces one build at a time.** It is [`max_in_flight: 1`](#max_in_flight--how-many-builds-of-one-job-at-once) in Concourse's older spelling, and it does something: an unset job is unlimited. `serial: false` is just that default spelled out — writing `serial: true` beside `max_in_flight:` is a load error, since the number would do nothing.
- **The lock is taken inside the claim**, in one atomic statement — a read-then-claim would have a race exactly where the lock is supposed to be.
- **"Queued" and "blocked on a lock" look different.** A blocked job says who is holding it; otherwise a held job is indistinguishable from an idle watcher.
- **Membership is synced from the pipeline on every `steps web` startup.** A group removed from the YAML stops holding a lock immediately.

## `interruptible:` — what a shutdown does to a running build

`steps web` gets SIGTERM (a restart, a redeploy, a machine going down) while a job is mid-deploy. Whether that build is allowed to finish is the question this answers:

```yaml
jobs:
  - name: deploy-prod
    plan:
      - task: deploy
        run: echo deploying
        assert:
          stdout: deploying
    # default: shutdown WAITS for a running build to finish
    assert:
      execution: [deploy]
      outcome: succeeded

  - name: nightly-report
    interruptible: true     # ...this one can just die
    plan:
      - task: report
        run: echo reporting
        assert:
          stdout: reporting
    assert:
      execution: [report]
      outcome: succeeded

assert:
  execution: [deploy-prod, nightly-report]
```

- **The default is to wait**, matching Concourse. Half-applying a deploy because someone restarted the daemon is the failure this exists to prevent.
- **The wait is bounded** (10 minutes). A job needing longer should carry its own `timeout:`, which still applies. The daemon logs `web.job.shutdown_wait` for each build it is waiting on; one still running when the grace ends is cancelled and re-queued like an interruptible one.
- **A second SIGINT or SIGTERM ends the wait.** Every process the daemon started is killed and it exits by that signal; the builds it was waiting on are left `running` and [resume](workspace.md#a-daemon-restart-resumes-the-build-it-interrupted) at the next startup, as after a crash.
- **`interruptible: true`** is cancelled the moment the daemon is told to stop. Its queue row stays `running`, so the next startup [resumes it](workspace.md#a-daemon-restart-resumes-the-build-it-interrupted): the steps it finished are skipped, and only the one cut off runs again — or, for a task's `run:` in a container, is picked back up where it is: the shutdown leaves that command running, with its volumes, for the restart to adopt. An abort still stops it.
- **Only a shutdown waits.** Destroying a pipeline cancels its running build at once, whatever this field says, and so does renaming one — which re-queues the build under the new name.
- **This affects `steps web` only.** `steps run` is a person at a terminal, and ctrl-C there is always immediate.

## `supersede:` — a newer push replaces the build of an older one

Somebody pushes three fixes to one pull request in five minutes. With `version: every` each push is its own build, and the first two answer a question nobody is asking any more while they hold the workers the third waits for. `supersede:` on that get names the version field that says which builds are the same piece of work, and an older build of the same value is stopped once a newer version of it arrives:

```yaml
resource_types:
  - name: prs
    config:
      # Three pushes: two to pull request 7, one to pull request 8 between them.
      check: |
        echo '[{"number":"7","sha":"a1"},{"number":"8","sha":"c3"},{"number":"7","sha":"b2"}]'
      in: |
        echo {{ .version.number | shellquote }} > number
        echo {{ .version.sha | shellquote }} > sha

resources:
  - name: pr
    type: prs
    source: {}

jobs:
  - name: test
    plan:
      - get: pr
        trigger: true
        version: every
        supersede: number      # one build per pull request: a newer push replaces the older one
      - task: check
        inputs: [pr]
        run: echo "testing pull request $(cat pr/number) at $(cat pr/sha)"
        assert:
          stdout: testing pull request
    assert:
      execution: [pr, check, pr, check]   # 8 at c3, then 7 at b2; 7 at a1 never builds
      outcome: succeeded
```

- **The field is the pipeline's to name.** "The same pull request" is `number` on a `github-prs` version, a branch on a [webhook](webhooks.md) push's `version:`; steps does not guess. A version without the field is in no group: it is never stopped and stops nothing.
- **Waiting versions are dropped before they start**, without a worker: a build takes only the newest waiting version of each group, and the older ones are passed over as the job's cursor moves past them. They leave no run of their own.
- **A running build is stopped the way [an abort](web.md) stops it**, through the same cancel: its `on_abort` and `ensure` hooks run, it caches nothing, and its run reads **superseded**, naming the newer version, rather than aborted. It is not a failure — the [circuit breaker](#circuit-breaker-max_consecutive_failures) neither counts it nor clears its count, and a restart does not build it again. The daemon asks each running build once a second, so the stop does not wait on the newer build's own claim, which `max_in_flight:` and the worker pool may be holding behind the very build it replaces.
- **Only the job's ordinary builds.** A retry, a resume or a run pinned to a version is somebody naming that build, and a newer version does not overrule them. A build a daemon restart resumed is left to finish as well.
- **The [resources page](web.md) says superseded** for a version of the group a newer one replaced, in the job's column, whether it was dropped waiting or stopped running.
- **Only where `version: every` is**, on a get the build fetches (a plan step, or a branch of an `in_parallel:` plan step), and on one get per job: anywhere else it is a load error. A job without it — a main-branch job, where every commit's result matters — builds every version to the end, beside one that sets it on the same resource.
- **A deliberate divergence from Concourse**, which has no such setting (see [conformance.md](conformance.md)).

## Webhooks

`steps web` polls on an interval. For a service that sends webhooks, a `type: webhook` resource skips the poll entirely: each delivery the daemon receives **is** a version, recorded before the sender is answered, and a job that gets it reads the payload. See [webhooks.md](webhooks.md) for the providers, filtering, and how to expose only the delivery route through a tunnel.
