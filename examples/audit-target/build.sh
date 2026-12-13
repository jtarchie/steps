#!/usr/bin/env bash
# Run by the build step from repo/, with the network on: everything a probe boots from must be in ../bin/ when this ends, because a probe has no network and sees only repo/ and bin/.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

CGO_ENABLED=0 go build -trimpath -o ../bin/steps .

# The scripts and notes ride in bin/ with the binary: the probes never see this directory.
cp "$here/boot.sh" "$here/TARGET.md" ../bin/
chmod 0755 ../bin/boot.sh ../bin/steps
