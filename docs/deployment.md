# Running steps for a team: one web machine, a pool of workers

How to run steps as a team's CI on AWS: one small machine that holds the pipelines and decides what runs, every build on machines rented for it and given back afterwards, pull requests starting builds and getting a pass or fail mark on GitHub. It ends with a working setup and the arithmetic for what it costs.

Every piece below has its own page; this one says how they fit and which choices decide speed and cost. It is AWS end to end, since an AWS worker needs no inbound port at all. [GCP and DigitalOcean](#on-gcp-or-digitalocean) differ in a few places, listed at the end.

Terms:

- **Web machine**: the one machine running `steps web`, the daemon. It holds the pipelines and the state database, polls for new work, and serves the UI. It runs no builds itself.
- **Worker**: a machine a build's steps run on, in containers on its own docker.
- **Worker pool**: the workers steps launches for builds and gives back afterwards. You do not create them; steps does, from a template you write.
- **Launch template**: AWS's saved description of a machine (disk image, size, network, permissions). steps launches workers from one.
- **AMI**: the disk image a machine boots from.
- **On-demand**: an ordinary cloud machine at the list price, yours until you stop it.
- **Spot**: spare cloud capacity sold cheaply, which the cloud may take back at short notice (about two minutes on AWS).
- **Cold start**: a build that has to wait for a machine to be launched and prepared, rather than finding one already running.

## The shape

```
 GitHub ◀── poll for pull requests, set commit statuses ── web machine (on-demand, small)
                                                           steps web, sqlite on its own disk
                                                                     │
                                                       SSM, outbound only
                                                                     │
                                        ┌────────────────────────────┼────────────────────────────┐
                                        ▼                            ▼                            ▼
                                   worker (spot)               worker (spot)               worker (spot)
                                one build at a time         one build at a time         one build at a time
```

No machine in this picture accepts an inbound connection. The workers are reached the way [aws-workers.md](aws-workers.md) describes: their own SSM agent dials out to AWS, and steps rides that. The web machine finds pull requests by asking GitHub, so it needs no inbound port either; [webhooks](#starting-builds-faster-webhooks) are the optional faster path, and the only reason to open one.

## The choices that decide speed and cost

- **The web machine is small and on-demand, never spot.** It holds the state database and every queued build; a spot reclaim would stop all of them. It does little work itself: the builds happen on workers, and the GitHub types run inside the daemon as API calls.
- **Every step goes to a worker by default.** [`default-tag:`](web.md#keeping-work-off-this-machine-default-tag) is the daemon's setting that places every untagged step and resource on one worker mapping, so a pipeline author who forgets `tags:` does not run a build on the web machine.
- **One build, one machine.** `?exclusive` on the worker mapping gives each running build a machine of its own, so two builds never fight over one machine's CPU, disk and docker. `?max=` caps how many machines the pool may hold at once; a build past the cap waits for one to come free.
- **One large machine per build, not several small ones.** A machine is acquired **per job**: the job's first step that runs on a worker pays for it and every later step reuses it, its parallel steps included ([infra.md](infra.md#remote-workers-tags)). A step names one tag, and an exclusive pool hands one build one machine. So more machines make more builds run at once, not one build run faster; the way to make one build faster is a bigger machine and a test runner that uses all of it (`go test -p`, `make -j`, `pytest -n`), inside the step.
- **Spot, with on-demand as the fallback.** `?capacity=spot-then-od` asks for spot and takes on-demand when spot has none, so a busy day costs more money rather than failed builds. A worker reclaimed mid-step is replaced and the step run again on a fresh machine, up to twice, without spending the step's `attempts:` ([infra.md](infra.md#when-a-machine-goes-away-and-what-is-recorded)). An agent step is the exception: it fails rather than restart a conversation on a machine without its edits.
- **Warm when busy, nothing at night.** `?idle=` keeps a machine for that long after its build, so the next build finds it running with its images and caches. `?min=` keeps a floor of machines launched even with nothing to do, and [`steps workers floor`](web.md#keeping-workers-warm) changes it on a schedule, so working hours start warm and nights cost nothing.
- **Bake what every build needs into the machine image.** A worker launched from a stock image installs docker, then pulls every container image the build names. Baking docker and those images into your own AMI turns minutes of every cold start into nothing (see [where the time goes](#where-a-cold-starts-time-goes)).
- **A newer push replaces the older build.** [`supersede:`](infra.md#supersede--a-newer-push-replaces-the-build-of-an-older-one) stops the build of a pull request's previous commit once a newer one arrives, so three quick pushes cost one build's worth of machine, not three.

## 1. The workers

Build the worker side exactly as [aws-workers.md](aws-workers.md) does, steps 1 to 3: the worker's IAM role with `AmazonSSMManagedInstanceCore` and nothing else, a security group with no inbound rules, and a launch template. Keep the template's id (`lt-…`). That page uses a `t4g.small`, which is right for trying it and wrong for builds: pick the shape here.

**Size.** One build gets the whole machine, so size it for your slowest test suite with full parallelism, and give it a root disk big enough for the images, the build's trees and the worker's cache of them (bounded at 8 GiB per worker, [infra.md](infra.md#what-travels-and-what-stays)) plus [task caches](workspace.md#task-caches-caches), which are not bounded on a worker unless they set a `ttl:`. A new launch template version carries the change; steps' `?version=` names which one the pool launches from:

```bash
aws ec2 create-launch-template-version --launch-template-id "$LT" --source-version 1 \
  --launch-template-data '{"InstanceType":"c7g.4xlarge",
    "BlockDeviceMappings":[{"DeviceName":"/dev/xvda",
      "Ebs":{"VolumeSize":100,"VolumeType":"gp3","DeleteOnTermination":true}}]}'
```

`c7g.4xlarge` is an example, not advice: arm64 like the AMI from aws-workers.md, 16 vCPUs. Measure your own suite on two sizes before choosing.

**A machine image with everything already on it.** Launch one machine from the template, pull onto it every image a build uses, and save the result as your own AMI:

```bash
ID=$(aws ec2 run-instances --launch-template "LaunchTemplateId=$LT,Version=2" \
  --query 'Instances[0].InstanceId' --output text)
# wait for SSM, as in aws-workers.md step 4, then:
aws ssm send-command --instance-ids "$ID" --document-name AWS-RunShellScript \
  --parameters 'commands=["docker pull ghcr.io/acme/ci:2026-12-01","docker pull concourse/git-resource","docker pull buildpack-deps:bookworm-scm"]'
# when that command has finished:
AMI=$(aws ec2 create-image --instance-id "$ID" --name steps-worker-2026-12-01 \
  --query ImageId --output text)
aws ec2 wait image-available --image-ids "$AMI"
aws ec2 terminate-instances --instance-ids "$ID"
aws ec2 create-launch-template-version --launch-template-id "$LT" --source-version 2 \
  --launch-template-data "{\"ImageId\":\"$AMI\"}"
```

What to pull:

- **Your CI image**: one image with the language toolchain and whatever the tests need running beside them (a database, a fake service), built and tagged by you. Its services start inside the step's own container; [infra.md](infra.md#warm-infra-bake-it-or-run-it-outside-the-pipeline) shows how to bake one so it starts with its data already loaded.
- **The images your resource types run in**: here `concourse/git-resource` for the pull request clone below, and `buildpack-deps:bookworm-scm`, which steps uses for a built-in `git` resource placed on a worker ([resources.md](resources.md#running-it-in-an-image)).
- **steps' own `busybox`**, the one image steps pulls onto a worker for itself, to digest trees; its exact reference is `Image` in [`internal/treedigest/treedigest.go`](../internal/treedigest/treedigest.go).

**Change the tag when you change the image.** steps pulls an image only when the worker's docker does not already have it, so a worker keeps whatever copy of a tag it holds ([infra.md](infra.md#an-image-a-get-fetched)). A new CI image gets a new tag (a date works), a new AMI with it pulled, and a new template version.

## 2. The web machine

One on-demand instance, small (two vCPUs and a few GB of memory are plenty for the daemon; it runs no builds), on Linux. It needs:

- **A disk that outlives the process.** The state database (sqlite) and the daemon's workspace root live on it. An EBS root volume is persistent for as long as the instance exists; do not use the instance store. Size it for the state database plus the store of cached trees, which `--store-max-bytes` bounds (8 GiB by default).
- **An IAM role, not keys.** steps finds AWS credentials the way the AWS SDK does by default, and on an EC2 instance that includes the instance's own role, so nothing secret is written to the machine. The role needs:
  - the SSM and EC2 actions steps calls on workers: `ssm:StartSession`, `ssm:SendCommand`, `ssm:GetCommandInvocation`, `ssm:DescribeInstanceInformation`, `ec2:CreateFleet`, `ec2:CreateTags`, `ec2:DeleteTags`, `ec2:DescribeInstances`, `ec2:TerminateInstances` ([aws-workers.md](aws-workers.md) explains each). AWS itself may require more around `CreateFleet`, such as permission to hand the worker's role to the machine it launches (`iam:PassRole`); its refusal names the missing action, and [aws-workers.md](aws-workers.md#when-it-does-not-work) lists the common ones.
  - `secretsmanager:GetSecretValue` on the secrets below.
  - `AmazonSSMManagedInstanceCore`, so you can reach the web machine itself through SSM, as steps reaches the workers.
- **No inbound ports.** Reach the UI and the CLI through an SSM port forward from your laptop:

  ```bash
  aws ssm start-session --target "$WEB" --document-name AWS-StartPortForwardingSession \
    --parameters '{"portNumber":["8088"],"localPortNumber":["8088"]}'
  ```

  `http://localhost:8088` is then the UI, and `steps pipeline set --target http://alex:$PASSWORD@localhost:8088` sets pipelines. For a team that wants a plain URL, put a reverse proxy with TLS in front instead and set `external-url` and `allowed-host` (below); [web.md](web.md#security) and [authentication.md](authentication.md) say what changes once the daemon is reachable from elsewhere.

## 3. The daemon's configuration

Every `steps web` flag can live in one [config file](web.md#configuration-file), owned by the daemon's user and readable by nobody else:

```yaml config
web:
  db: /var/lib/steps/steps.db
  workspace-root: /var/lib/steps/workspace
  listen: 127.0.0.1:8088
  external-url: http://localhost:8088
  interval: 1m
  max-concurrent: 4
  fence: warn
  local-users-file: /etc/steps/users
  secret:
    source:
      aws:
        command: aws secretsmanager get-secret-value --secret-id {{ .path | shellquote }} --query SecretString --output text
        lookup:
        - path: steps/{{ .pipeline }}/{{ .name }}
```

Then the service itself, under systemd or anything that restarts it:

```bash
steps web --config /etc/steps/steps.yml \
  --default-tag build \
  --worker 'build=aws://launch/lt-0def4567890abcde?version=3&region=us-east-2&capacity=spot-then-od&exclusive&max=4&min=1&idle=15m'
```

The worker mapping and the default tag that names it are on the command line here, side by side; both can go in the file too, as `default-tag:` and a `worker:` map. What each piece does:

- **`max-concurrent: 4`.** How many builds of one pipeline may run at once. The default is **1**, which on its own would leave a four-machine pool running one build at a time. Match it to `max=`. With several pipelines sharing the pool, `max=` is still the cap on machines, and a build past it waits, without limit and without counting against its steps' `timeout:`. `--max-runs` caps runs across every pipeline.
- **`external-url`.** The address every step and every [commit status](#4-a-pipeline) links to. `http://localhost:8088` works for whoever has the port forward open; a proxied hostname works for everyone.
- **`fence: warn`.** Lists every command a pipeline would run outside a container. With every step on a worker, every step runs in an image and counts as fenced, so `warn` should list nothing; once it does not, switch to `enforce`, which refuses such a pipeline instead ([web.md](web.md#fencing-commands-fence)).
- **`local-users-file`.** Accounts, as bcrypt hashes from `htpasswd -nbB` ([authentication.md](authentication.md#several-people-local-users)). A daemon with a secret source refuses to start without some sign-in, even on loopback, since any step could otherwise read another pipeline's secrets. Add `role:` rules once more than one person has an account; with none, everyone signed in is an admin.
- **`secret:`.** Credentials come from AWS Secrets Manager when a step needs them, through the web machine's role. `((aws:gh_token))` in the `app` pipeline reads the secret `steps/app/gh_token`. Nothing is stored in the state database. More than one `lookup:` path needs a `missing:` rule; see [secrets.md](secrets.md#defining-sources).
- **The worker URL.** `aws://launch/<template id>` launches from the template; `version=3` is the version with the baked AMI; `capacity=spot-then-od`, `exclusive`, `max=4`, `min=1` and `idle=15m` are the choices above. Every option is described in [infra.md](infra.md#remote-workers-tags), and a misspelled one is refused at startup rather than ignored.
- **`--default-tag build`.** Every step and resource that names no `tags:` goes to `build`. A step that cannot run on a worker (an agent with no `image:`, a task with `fix:`) is refused when the pipeline is set, naming the step. The GitHub types, `webhook`, `cron` and the other types that run inside the daemon stay on the web machine, as they must.

**Warm in working hours only.** `min=1` keeps one machine launched from the moment the daemon starts. Lower it in the evening and raise it in the morning, from cron on any machine that can reach the daemon:

```bash
0 8 * * 1-5  steps workers floor build 2 --target http://ops:$PASSWORD@localhost:8088
0 19 * * 1-5 steps workers floor build 0 --target http://ops:$PASSWORD@localhost:8088
```

The floor lives in the daemon's memory, so a restart goes back to the URL's `min=` ([web.md](web.md#keeping-workers-warm)).

**A restart loses nothing.** The daemon reloads every pipeline from its database, keeps queued builds, resumes interrupted ones ([web.md](web.md#what-a-restart-does)), and gives back any worker it launched before it went down, found by the `steps-owner` tag it stamps on each.

## 4. A pipeline

A pipeline that builds every pull request, cancels the build of a commit a newer push replaced, and reports the result on the commit:

```yaml noexec=secrets
resource_types:
  - name: github-prs
    image: concourse/git-resource   # the pull request is cloned on the worker, in this image

resources:
  - name: pr
    type: github-prs
    source:
      repo: acme/app
      checkout: git
    secrets:
      GH_TOKEN: ((aws:gh_token))

  - name: status
    type: github-status
    source:
      repo: acme/app
    secrets:
      GH_TOKEN: ((aws:gh_token))

jobs:
  - name: test
    plan:
      - get: pr
        trigger: true
        version: every
        supersede: number            # a newer push to the same pull request replaces this build
      - put: started
        resource: status
        inputs: [pr]
        params: {state: pending}
      - do:
          - task: test
            image: ghcr.io/acme/ci:2026-12-01
            inputs: [pr]
            caches:
              - path: .gocache       # kept on the worker while it stays warm
            run: |
              export GOCACHE="$PWD/.gocache"
              cd pr && go test -p "$(nproc)" ./...
        on_success:
          put: passed
          resource: status
          inputs: [pr]
          params: {state: success}
        on_failure:
          put: failed
          resource: status
          inputs: [pr]
          params: {state: failure}
        on_error:
          put: errored
          resource: status
          inputs: [pr]
          params: {state: error}
```

- **No `tags:` anywhere.** The daemon's `--default-tag` places the clone and the test task on a worker. The same file still runs on a laptop with `steps run`, where nothing places it.
- **`checkout: git` with an image** is what lets the pull request's tree be cloned on the worker. The default checkout downloads the tree onto the web machine and would send it to the worker on every build, so under `default-tag` it is refused at set time ([web.md](web.md#keeping-work-off-this-machine-default-tag)). The poll for new pull requests and the GitHub API calls stay on the web machine.
- **The commit status** is the built-in [`github-status`](resources.md#github-status-a-builds-result-on-the-commit) put. Its hooks sit on a `do:` rather than the job, because a job-level hook has no inputs and so cannot say which commit; that page explains it. A superseded build is stopped as an abort, which none of these hooks answers, so its commit keeps `pending`; the newer commit gets its own status.
- **`caches:`** keeps `.gocache` on the worker between builds of this step ([workspace.md](workspace.md#task-caches-caches)). A launched worker takes its caches with it when it is given back, so the cache only helps a build that lands on a machine `?idle=` or `?min=` kept running.
- **`go test -p "$(nproc)"`** is the fan-out: one large machine, all of its cores, inside one step.

Set it, then check what the daemon would refuse or list, before anybody's pull request finds out:

```bash
steps validate --config /etc/steps/steps.yml pipeline.yml   # on the web machine: the same default-tag and fence
steps pipeline set -c pipeline.yml -p app --target http://alex:$PASSWORD@localhost:8088
```

## Starting builds faster: webhooks

A `github-prs` resource is polled every `interval`, so a push waits up to a minute with the configuration above before its build is queued. A [`webhook`](webhooks.md) resource has no poll: GitHub's delivery is the version, recorded the moment it arrives. The price is the one inbound path this setup otherwise avoids: a tunnel or reverse proxy that forwards only `/p/<pipeline>/hooks/<resource>` to the daemon ([webhooks.md](webhooks.md#exposing-it)).

Whichever starts the build, mind what a **poll** costs. A resource is checked where it is placed, so under `default-tag` an untagged built-in `git` resource is checked on the worker pool: on an exclusive pool a check rides along on any machine already launched, busy or not, and launches one only when the pool is empty ([infra.md](infra.md#remote-workers-tags)). With `min=0` at night, a `git` resource polled every minute would launch a machine for its check whenever the pool had emptied. The `github-*` types above are checked inside the daemon and never launch anything; a `git` resource is worth an `?idle=` longer than `--interval`, or a floor.

## Where a cold start's time goes

A build that finds no machine running pays for one, in this order. The figures are the ones steps' own documentation gives; your region, instance type and AMI move them.

| Phase | What happens | How to shrink it |
|---|---|---|
| Launch | `CreateFleet` until EC2 says running: part of the 20–90 seconds a cloud acquisition costs | nothing steps controls; a warm machine skips it |
| SSM registration | the instance's agent registers with AWS, another one to three minutes after "running" | a warm machine skips it |
| docker | the template's user data installs docker; steps waits up to four minutes for it | bake docker into the AMI |
| Install | one SSM command creates the `steps` account and its key, once per machine per daemon | nothing to do; it is seconds |
| Image pulls | each image the build names, plus steps' `busybox`, pulled by the worker's docker | bake them into the AMI |
| Inputs | each input the worker has not seen is sent, once, then found by content | a warm machine already holds them |
| Caches | `caches:` start empty on a new machine | a warm machine keeps them |

A warm machine (`?idle=`, `?min=`) skips every row but the inputs it has not seen. To see where a slow build spent its time, read its run page: worker starts and image pulls are noted there. `steps runs where -p app` lists, per step, the machine, the image digest that ran and how many bytes were sent to the worker.

## What it costs

Prices change, so here is the arithmetic and where to find each input, not a table of rates. Look the rates up for your region on the AWS pricing pages, or for spot, with `aws ec2 describe-spot-price-history --instance-types c7g.4xlarge --product-descriptions Linux/UNIX`.

**The web machine**, a fixed monthly cost:

```
web = on-demand hourly rate × 730 hours
    + root volume GB × EBS gp3 rate per GB-month
    + public IPv4 hourly rate × 730, if it has a public address
```

**The workers**, which scale with how much you build:

```
worker hours = floor hours + build hours
floor hours  = machines in the floor × hours a day it is up × days
build hours  = builds × (cold start + build time + idle window) / 60, for builds the floor did not absorb
workers      = worker hours × (spot rate, or on-demand rate when spot had none)
             + worker hours × root volume GB × gp3 rate per GB-month / 730
```

A worked example, in machine-hours rather than dollars: a floor of two machines for ten hours each weekday is 2 × 10 × 22 = **440 machine-hours** a month. Forty builds a day that overflow the floor, each with a 3-minute cold start, a 12-minute build and a 15-minute idle window, are 40 × 30 / 60 = 20 hours a day, or **440** more over 22 days, if no two of them share an idle machine; builds arriving inside another's idle window share it and cost less. Multiply the total by the spot rate you looked up.

What the arithmetic leaves out, each a line to check on your own bill:

- **Data transfer** out of AWS. Pulling images into a worker is inbound; pushing results somewhere outside AWS is not.
- **Spot fallback**: `spot-then-od` pays the on-demand rate for every hour spot had no capacity.
- **Model spend**, if pipelines run agent steps: `steps runs cost -p app` shows what each provider reported.
- **A leaked machine.** steps tags what it launches so a crash's leftovers can be found ([aws-workers.md](aws-workers.md#7-tear-it-down)), and a restarted daemon gives back its own; check after any crash anyway.

steps deliberately prints no dollar figure of its own: what a machine-hour really cost depends on discounts, spot prices and billing that no API reports at run time ([infra.md](infra.md#when-a-machine-goes-away-and-what-is-recorded)).

## On GCP or DigitalOcean

The setup is the same; the worker URL and the cloud side differ.

- **GCP** ([gcp-workers.md](gcp-workers.md)): `gcp://launch/<instance template>?project=…&zone=…`. Workers are reached through Google's IAP relay, so their firewall admits one Google range on port 22. There is no `?capacity=` or `?version=`: a spot worker is a spot instance template (with `instanceTerminationAction: DELETE`, or a preempted worker's disk keeps billing), and a new shape is a new template. Spot notice is about thirty seconds rather than two minutes. Credentials are Application Default Credentials, which a Compute Engine web machine gets from its service account.
- **DigitalOcean** ([do-workers.md](do-workers.md)): `do://launch/<image>?region=…&size=…`. Droplets are reached on port 22 at their public address, so a Cloud Firewall on the `steps` tag must admit the web machine's address. There is no spot capacity, so no `?capacity=` and no reclaim to plan for. The image must already have docker; a snapshot with your images pulled is the baked AMI's equivalent. The token is `DIGITALOCEAN_ACCESS_TOKEN` in the daemon's environment.
- **Fly.io** ([fly-workers.md](fly-workers.md)): `fly://launch/?org=…&region=…&size=…&disk=…`. Nothing to set up but an organization token as `FLY_API_TOKEN` in the daemon's environment: no image, template, firewall rule or inbound port. For a daemon whose token should reach nothing else, create one app and add `?app=<name>`: a deploy token for that app is then enough. `fly://stopped/<machine id>?app=<name>` starts a Machine you created and stops it after, which is the baked AMI's equivalent: its volume keeps the images. Each Machine gets an app, a private network and a volume of its own, all deleted with it, so nothing is baked: a fresh Machine pulls every image, and `?idle=` or `?min=` is what keeps a warm one. The daemon needs UDP 51820 outbound for the tunnel.

`?exclusive`, `?max=`, `?min=`, `?idle=`, `default-tag:` and `steps workers floor` work the same on all three.
