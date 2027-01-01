#!/bin/bash
# Exercise a local build with Ableger. Arguments after the directory are
# Docker options for dev/run.sh, e.g. read-only mounts for JDK configuration.
set -euo pipefail
cd "$(dirname "$0")/.."
: "${ABLEGER:?set ABLEGER to the Ableger checkout}" "${JDK:?set JDK to a Java home}"
export RUNSC_DIR INCREMENTAL=1
RUNSC_DIR=$(realpath "${1:?pass the directory containing runsc}")
shift
test -x "$RUNSC_DIR/runsc"
sh "$ABLEGER/dev/run.sh" "$PWD/simvisor/branch-memory.clj" -e CHECK_SHARED_VIEWS=1 -v "$PWD/simvisor:/simvisor:ro" "$@"
ALIASES=:foerster sh "$ABLEGER/dev/run.sh" "$ABLEGER/dev/smc.clj" -e N=8 -e LIVE=12 "$@"
