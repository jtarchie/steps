#!/usr/bin/env bash
# The docker tier on another machine's daemon: `open` forwards STEPS_TEST_DOCKER_SSH's /var/run/docker.sock over ssh and prints the directory holding the local socket, `close <dir>` ends the forward. `task test` and `task test:race` call it whenever STEPS_TEST_DOCKER_SSH is set; internal/testdocker/CLAUDE.md says what a remote daemon changes for a test.
set -euo pipefail

host=${STEPS_TEST_DOCKER_SSH:?names the ssh host whose docker daemon the tests use}

case "${1:-}" in
open)
  # One path per checkout, not per run: DOCKER_HOST is part of go test's cache key, and a fresh path would rerun every docker package every time. A second `task` in the same checkout replaces the first one's tunnel.
  tmp=${TMPDIR:-/tmp}
  dir="${tmp%/}/steps-docker-$(printf '%s' "$PWD" | cksum | cut -d' ' -f1)"
  ssh -S "$dir/ctl" -O exit "$host" >/dev/null 2>&1 || true
  rm -rf "$dir"
  mkdir -m 700 "$dir"
  ssh -fNT -M -S "$dir/ctl" -o BatchMode=yes -o ExitOnForwardFailure=yes \
    -L "$dir/docker.sock:/var/run/docker.sock" "$host" >&2
  if ! curl -sf --max-time 10 --unix-socket "$dir/docker.sock" http://docker/_ping >/dev/null; then
    ssh -S "$dir/ctl" -O exit "$host" >/dev/null 2>&1 || true
    echo "docker on $host did not answer through the forward" >&2
    exit 1
  fi
  printf '%s\n' "$dir"
  ;;
close)
  dir=${2:?the directory open printed}
  ssh -S "$dir/ctl" -O exit "$host" >/dev/null 2>&1 || true
  rm -rf "$dir"
  ;;
*)
  echo "usage: $0 open | close <dir>" >&2
  exit 2
  ;;
esac
