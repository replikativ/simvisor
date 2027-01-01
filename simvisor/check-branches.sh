#!/bin/bash
# Copyright 2026 The gVisor Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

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
