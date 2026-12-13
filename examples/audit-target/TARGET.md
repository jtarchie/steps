# Target notes: the steps daemon

Every probe agent reads this file first. It says what the build left in `bin/`, how to start the target, and what is not real, so no agent spends its time rediscovering them.

## Boot

`bash bin/boot.sh` starts `bin/steps web` on `http://127.0.0.1:8088` and returns once it answers. State is under `/tmp/audit/`: the database `steps.db` and the server's log `steps.log`. Each probe container boots its own copy; nothing is shared between agents.

## What is here

- `bin/steps`: the binary under audit, built from `repo/` by `build.sh`.
- `repo/`: the source the binary was built from. Read it; do not rebuild it, the probe has no network.

## What is not real

- No pipeline is set and no account exists: the daemon starts empty. Set a pipeline with `bin/steps pipeline set` if a probe needs one.
- No model key, no registry, no worker: an agent step or an `image:` step inside the target cannot run here.

## Scope

Only `127.0.0.1` inside this container. There is no network, so nothing outside it can be reached.
