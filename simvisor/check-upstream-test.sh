#!/bin/bash
# Copyright 2027 The gVisor Authors.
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

# Local fixture for release discovery and replay. No network or Docker.
set -euo pipefail
check=$(realpath "$(dirname "$0")/check-upstream.sh")
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export UPSTREAM=$tmp/up
git init -qb main "$UPSTREAM"
cd "$UPSTREAM"
git config user.name Test
git config user.email test@example.invalid
echo base > common
git add common
git commit -qm base
git tag -a release-20261231.9 -m base
git clone -q --no-tags "$UPSTREAM" "$tmp/fork"
cd "$tmp/fork"
git config user.name Test
git config user.email test@example.invalid
mkdir simvisor
cp "$check" simvisor/
echo local >common
git add .
git commit -qm fork
start=$(git rev-parse HEAD)
run() { bash simvisor/check-upstream.sh >"$tmp/log" 2>&1 || { cat "$tmp/log"; return 1; }; }
run
grep -q "Candidate $start, 1 fork commits" "$tmp/log"
(
  cd "$UPSTREAM"
  echo new > extra
  git add .
  git commit -qm extra
  git tag release-20261231.10
  git tag release-20270101.0-simvisor.1
  git tag release-20270101.0-rc1
)
run
grep -q 'Latest upstream release-20261231.10 ' "$tmp/log"
grep -q ' = .* fork$' "$tmp/log"
(
  cd "$UPSTREAM"
  echo upstream > common
  git commit -qam conflict
  git tag -a release-20270101.0 -m conflict
)
if bash simvisor/check-upstream.sh >"$tmp/log" 2>&1; then
  echo "Conflicting replay succeeded" >&2
  exit 1
fi
grep -q 'CONFLICT' "$tmp/log"
test "$(git rev-parse HEAD)" = "$start"
test -z "$(git tag -l)"
test -z "$(git status --porcelain)"
git switch -q -c side
git commit -q --allow-empty -m side
git switch -q main
git merge -q --no-commit --no-ff side
echo resolution > resolution
git add resolution
git commit -qm merged
if bash simvisor/check-upstream.sh >"$tmp/log" 2>&1; then
  echo "Merge-only change could be lost" >&2
  exit 1
fi
grep -q 'merge commits' "$tmp/log"
echo "Replay checks passed"
