#!/usr/bin/env bash
# Run by each probe agent, from the step's root, in a container with no network: starts the target, waits until it answers, and leaves it running.
set -euo pipefail

bindir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
state=/tmp/audit
mkdir -p "$state"

# Detached from this shell so the server outlives the tool call that started it.
setsid nohup "$bindir/steps" web --listen 127.0.0.1:8088 --db "$state/steps.db" >"$state/steps.log" 2>&1 &

for _ in $(seq 1 60); do
  if curl -fsS -o /dev/null http://127.0.0.1:8088/ 2>/dev/null; then
    echo "steps web is up on http://127.0.0.1:8088 (log: $state/steps.log)"
    exit 0
  fi
  sleep 1
done

tail -n 40 "$state/steps.log" >&2
echo "steps web did not answer on :8088 within 60s" >&2
exit 1
