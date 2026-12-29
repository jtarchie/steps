# Running a pipeline on a Fly.io worker

How a `fly://` worker works, what to set up on the Fly.io side, and a pipeline that uses one.

A `fly://` worker is a Fly **Machine** (Fly's word for an on-demand virtual machine) running Docker. There are two ways to get one:

- **`fly://launch/`** creates a Machine for the job and deletes it afterwards. Nothing persists, so every job pulls its images again. Setup is one API token.
- **`fly://stopped/<machine id>?app=<app>`** starts a Machine you created once and stops it again after the job. Its disk keeps the images and build caches between jobs, and a start takes a few seconds. See [A parked Machine](#a-parked-machine).

Neither needs an image built, a template, a firewall rule or an inbound port.

## The defaults, up front

`fly://launch/` alone is a complete mapping:

| Option | Default | Change it with |
|---|---|---|
| image | `docker:dind` | `fly://launch/<image>` |
| organization | `personal` | `?org=my-org` |
| region | `iad` | `?region=sjc` |
| size | `performance-8x` (8 CPUs, 16 GB) | `?size=performance-2x` |
| disk | 50 GB | `?disk=100` |

- **Image.** Any image that has `dockerd` works. steps starts it with `dockerd --host=unix:///var/run/docker.sock --host=tcp://127.0.0.1:2375`, and a Machine whose Docker never answers fails the step after three minutes saying so. Machines are amd64 only.
- **Size.** A Fly preset, `shared-cpu-Nx` or `performance-Nx`. Below `performance-8x` the volume writes slowly enough to halve image pulls (measured in [#426](https://github.com/jtarchie/steps/issues/426)), which is why the default is that large.
- **Disk.** A Fly **volume** (a persistent disk) mounted where Docker keeps images and step data. It is created with the Machine and deleted with it.
- `?idle=`, `?exclusive`, `?max=` and `?min=` work exactly as on the other clouds.
- `?app=` puts Machines in an app you created, so a much smaller token is enough. See [One app, or an app per Machine](#one-app-or-an-app-per-machine).

## What happens, and what it costs you in trust

```
your laptop ──WireGuard, opened with the API token──▶ the app's private network
                                                            │
                                    Machine's private address, port 22 (Fly's ssh server)
                                                            │
                                          127.0.0.1:2375 ◀── ssh TCP forward
                                                │
                                             dockerd ──▶ the step's container, its volumes
```

1. steps creates a Fly **app** (Fly's container for Machines) named `steps-<random>`, on a **private network of its own**, so nothing else in your organization can reach the Machine and it can reach nothing else.
2. It creates the volume and the Machine in that app, and waits for the Machine to report `started`.
3. It opens a **WireGuard tunnel** into that one network. The tunnel runs inside the steps process: nothing is installed, and no `flyctl` is needed.
4. It asks Fly for a short-lived **ssh certificate** for this process's key and that one app, and logs in to the ssh server Fly runs in every Machine.
5. Docker listens only on the Machine's loopback address. steps reaches it by a TCP forward over that ssh connection, and from there every placed step runs in a container exactly as on `docker+ssh://`.
6. When the job ends the app is deleted, which deletes the Machine and the volume with it; or all three are kept for `?idle=`.

Three honest differences from the other clouds:

- **The host key is trusted on first use.** Fly publishes no host key for a Machine, and the key changes on every boot. steps pins whichever key the Machine first offers and refuses any other for the rest of its life. What vouches for the first one is the tunnel: only your organization's token reaches that private address.
- **Docker listens on a TCP port without TLS, on loopback.** Fly's ssh server refuses unix-socket forwards, so the socket alone cannot be reached. Only processes inside the Machine can connect to that port, and a step's container on Docker's default network cannot reach the host's loopback. A step given `network: host` could.
- **Sending files from your machine is slow.** Uploading through the tunnel was measured at single-digit MB/s. Inputs a step fetches on the worker are unaffected; a large tree produced on your own machine and handed to a placed step is where it shows.

If the tunnel is lost — a laptop that slept, a network that changed — the next step opens a new one to the same Machine. Fly grants a tunnel session for as long as the token lives, up to 24 hours (measured); a Machine kept warm past that under `steps web` has its session extended, and failing that gets a new tunnel on the next dial.

## One app, or an app per Machine

A Fly **app** is the container Machines live in, and steps can use one two ways.

| Question | `fly://launch/` | `fly://launch/?app=ci-workers` |
|---|---|---|
| The app | created for each Machine, deleted with it | yours, created once; steps never creates or deletes it |
| Token needed | an **organization token**, which can act on every app in the organization | a **deploy token** for that one app, which can touch nothing else |
| Giving a Machine back | one call: delete the app, and the Machine and volume go with it | two calls: destroy the Machine, then delete its volume once Fly lets go of it |
| What a crash can leave | an app named `steps-<16 hex digits>` | a Machine, or a volume with no Machine; the restart sweep deletes both |
| Network | each Machine alone on its own private network | every Machine from the mapping on the app's one network |

Pick `?app=` when the daemon's token should not reach your other apps. Pick the default when you would rather have nothing to create and each job isolated from the next.

To use `?app=`, create the app on a private network of its own, and a token for it:

```bash
fly apps create ci-workers --network ci-workers
export FLY_API_TOKEN="$(fly tokens create deploy -a ci-workers)"
```

```bash
steps web --worker "fly=fly://launch/?app=ci-workers&idle=10m"
```

`?org=` is refused with `?app=`: the app already belongs to an organization. Keep the app for steps alone. The sweep only deletes what carries this daemon's own marks, but one ssh certificate logs in to every Machine in the app.

## A parked Machine

`fly://stopped/<machine id>?app=<app>` is for work that wants a warm disk: the Machine's volume keeps every pulled image and build cache, and a stopped Machine bills only for that volume, not for CPU or memory.

Create the app, the volume and the Machine once, then stop it:

```bash
fly apps create ci-workers --network ci-workers
fly volumes create docker -a ci-workers -r iad -s 50 --vm-size performance-8x --yes
fly machine run docker:dind -a ci-workers -r iad --vm-size performance-8x \
  --volume docker:/var/lib/docker --restart no --detach \
  -- dockerd --host=unix:///var/run/docker.sock --host=tcp://127.0.0.1:2375
fly machine stop <machine id> -a ci-workers
export FLY_API_TOKEN="$(fly tokens create deploy -a ci-workers)"
```

`fly machine run` prints the Machine id. The `dockerd` command has to be exactly this one: steps reaches Docker on `127.0.0.1:2375` inside the Machine. `--restart no` keeps Fly from starting the Machine again behind steps' back.

```bash
steps web --worker "fly=fly://stopped/<machine id>?app=ci-workers&idle=10m"
```

What steps does with it:

- **Stopped:** it starts the Machine, uses it, and stops it when the job ends, or after `?idle=`.
- **Already running:** it uses the Machine and leaves it running, with a warning, because it may be somebody else's work in progress. The exception is a Machine this same daemon started before it restarted, which it stops when the job is done.
- **Never deleted.** The Machine, its volume and the app are yours.

`?org=`, `?region=`, `?size=` and `?disk=` are refused here: a parked Machine already has its shape and its place. `fly machine update` changes them.

## Setting up Fly.io

This is for the default, an app per Machine. For `?app=`, the section above is the whole setup.

One API token, scoped to an organization, exported where steps runs:

```bash
export FLY_API_TOKEN="$(fly tokens create org -o my-org)"
```

`FLY_ACCESS_TOKEN` is read when `FLY_API_TOKEN` is not set. Two kinds of token do not work:

- **A deploy token.** It is scoped to one app, and steps creates an app per Machine.
- **`fly auth token`.** It prints your login's token, which expires within minutes. The tunnel ends when the token does, and so does steps' ability to delete what it launched: a job that outlives the token fails and leaves its app running.

The same holds for any token with an expiry (`fly tokens create org -x 12h`): give it longer than your longest job plus its `?idle=`.

## The pipeline

```yaml noexec=credentials
jobs:
  - name: burst
    plan:
      - task: make
        outputs: [data]
        run: echo seed > data/seed.txt

      - task: on-a-machine
        tags: [fly]
        image: alpine:3
        inputs: [data]
        outputs: [report]
        run: |
          cat data/seed.txt > report/out
          uname -m >> report/out
          echo "$STEPS_WORKER" >> report/out

      - task: publish
        inputs: [report]
        run: cat report/out
```

The pipeline names a capability (`tags: [fly]`); the invocation names the machine:

```bash
steps run --worker "fly=fly://launch/?org=my-org&region=sjc" pipeline.yml
steps web --worker "fly=fly://launch/?org=my-org&idle=10m"
```

Acquisition is **per job**: the first placed step creates the Machine and every later placed step in that job reuses it; a job whose placed steps are all cache hits creates nothing. Under `steps web`, concurrent jobs share one Machine per mapping; `fly://launch/?exclusive&max=3` gives each job a Machine of its own instead, at most three at once ([infra.md](infra.md#remote-workers-tags)).

## What it costs

Fly bills a Machine per second while it runs and a volume per provisioned GB. An app, Machine and volume that steps deleted bill nothing. See [Fly's pricing page](https://fly.io/pricing/) for current rates.

## Finding what a crash left behind

Every Machine steps creates carries metadata set in the create request itself: `steps-worker` (which mapping, as a hash), `steps-host` and `steps-pid` (which process), and under `steps web`, `steps-owner` (`<daemon id>-launch-<unix seconds>`).

Under `?app=` a Fly volume carries no metadata, so its name is all there is to read. Every volume steps creates there starts `steps_`: `steps_<hash>` for a daemon, `steps_run` for a one-shot `steps run`. Two rules clean them up:

- **At a daemon's start:** it deletes its own stamped Machines in that app, each with its volume, and then any volume under its own name that no Machine holds.
- **Before every launch into the app:** any `steps_` volume that no Machine has held for 15 minutes is deleted, whoever made it. A launch attaches its volume within seconds, so one unattached that long is a leftover. This is what cleans up after a `steps run` that was killed: the next launch does it.

A volume attached to a Machine is never touched by either rule, and neither is one whose name does not start `steps_`.

A parked Machine that a crashed daemon left running is stopped by the same start-up sweep, if a `fly://stopped/` mapping still names it.

Without `?app=`, a restarted `steps web` finds its own: before serving any pipeline it lists the apps named `steps-` plus sixteen hex digits — the name steps gives each app it creates — in every organization a `fly://` mapping names, and deletes one only when it holds a single Machine, and that Machine carries its own `steps-owner` stamp, was created within fifteen minutes of that stamp, is in a region a mapping names, and has the image and size a mapping there launches. Metadata alone is never proof, since anyone holding the token could write it. An app you created for `?app=` is never deleted, and `?app=` refuses a name of that shape.

Anything else — a one-shot `steps run` killed mid-job, say — is listed by name:

```bash
fly apps list | grep -E '^steps-[0-9a-f]{16}\b'
fly apps destroy steps-0123456789abcdef --yes

# under ?app=
fly machine list -a ci-workers
fly volumes list -a ci-workers
```

## When it does not work

**`no Fly token`** — neither `FLY_API_TOKEN` nor `FLY_ACCESS_TOKEN` is set in the environment steps runs in.

**`the token cannot see an organization named …`** — `?org=` names an organization the token was not created for, or the default `personal` is not the one you meant.

**`the token sees no app named …`** — `?app=` names an app that does not exist, or one the token is not for. The message carries the command that creates it.

**`deleting volume … which bills until it is gone`** — under `?app=`, Fly kept refusing to delete a volume for a minute after its Machine was destroyed. A daemon tries again every five minutes until it is gone, logs `worker.swept` when it is, and sweeps at its next start if it stops first. After a one-shot `steps run`, delete it by hand with `fly volumes destroy`, or leave it to the next launch into the app.

**`creating a Fly app for …`** — the token cannot create apps: a deploy token, or a read-only one.

**`creating a … Machine in … for …`** — the region has no host with room for that size and volume. Try another `?region=` or a smaller `?size=`.

**`docker never answered on Machine …`** — the image does not run `dockerd`. Use the default, or an image that has it.

**`… 403 unauthorized: token expired`**, or a step failing mid-run with `EOF` — the token expired while the job ran. Delete the app by hand (below is how to find it) and use an organization token that outlives the job.

**`opening a tunnel into app …`** — the WireGuard gateway refused the token, or UDP port 51820 outbound is blocked where steps runs.

**`one that is already running cannot be named`** — the mapping is `fly://<something>` with no rung. Use `fly://launch/` or `fly://stopped/<machine id>?app=<app>`.

**`a parked Machine is found through its app`** — `fly://stopped/<machine id>` needs `?app=<app>`.

**`has the name steps gives an app it creates for each Machine`** — `?app=` names an app called `steps-` plus sixteen hex digits, which is the name a start-up sweep deletes whole. Give the shared app another name, such as `ci-workers`.

**`app … has no Machine …`** — the id is wrong, or the Machine is in another app. `fly machine list -a <app>` prints the ids.

**`… was already running, so steps did not start it and will not stop it`** — a warning, not a failure. Stop the Machine yourself if nothing else is using it: `fly machine stop <machine id> -a <app>`.

## See also

- [infra.md](infra.md) — `tags:`, the acquisition rungs, `?idle=`, and what a docker+ worker keeps
- [aws-workers.md](aws-workers.md), [gcp-workers.md](gcp-workers.md), [do-workers.md](do-workers.md) — the same walk on the other clouds
