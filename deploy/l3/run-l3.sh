#!/usr/bin/env bash
# L3 Linux-only tests: openat2 submount refusal (L3-PS-04), statx mount id (L3-PS-05), RENAME_NOREPLACE, and the
# L3-SW-08 umount probe. Run on a Linux host or in WSL2 from anywhere inside the repository:
#     deploy/l3/run-l3.sh            # as root for the bind-mount and umount cases, otherwise those are skipped
#     L3_SUDO=1 deploy/l3/run-l3.sh  # build as the current user, run the test binary through sudo
# Extra arguments are passed to the test binary, e.g. -test.v.
set -euo pipefail
cd "$(dirname "$0")/../.."
repo=$(pwd)
out="$repo/bin/agent-l3.test"
mkdir -p "$repo/bin"
GOOS=linux go test -c -o "$out" ./internal/agent
run=("$out" -test.run 'L3|Linux' -test.v "$@")
cd internal/agent
if [ "$(id -u)" -ne 0 ] && [ "${L3_SUDO:-}" = 1 ]; then
  exec sudo "${run[@]}"
fi
if [ "$(id -u)" -ne 0 ]; then
  echo "note: not root, the bind-mount (L3-PS-04) and L3-SW-08 cases will be skipped" >&2
fi
exec "${run[@]}"
