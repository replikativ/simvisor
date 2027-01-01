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

# Check the committed fork in a disposable clone. No remote writes.
set -euo pipefail
export LC_ALL=C
cd "$(dirname "$0")/.."
case "$*" in
  ""|--test) ;;
  *) echo "Usage: $0 [--test]" >&2; exit 2 ;;
esac
if [[ ${1:-} == --test ]]; then
  : "${ABLEGER:?set ABLEGER to an Ableger checkout}" "${JDK:?set JDK to a Java home}"
fi
if [[ $(git rev-parse --is-shallow-repository) != false ]]; then
  echo 'The check needs the complete history of the fork.' >&2
  exit 1
fi
upstream=${UPSTREAM:-https://github.com/gvisor/gvisor.git}
head=$(git rev-parse HEAD)
scratch=$(mktemp -d)
cleanup() {
  if [[ -f $scratch/testing ]]; then
    make -C "$scratch/src" bazel-shutdown || echo "Check the build container for $scratch/src" >&2
  fi
  rm -rf -- "$scratch"
}
trap cleanup EXIT

# Fork clones do not necessarily have upstream tags. Resolve annotated and
# lightweight tags, ignoring other release lines and release candidates.
git ls-remote --tags "$upstream" 'refs/tags/release-*' >"$scratch/remote"
awk '
  $2 ~ /^refs\/tags\/release-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]\.[0-9]+(\^\{\})?$/ {
    name = $2
    sub(/^refs\/tags\//, "", name)
    if (sub(/\^\{\}$/, "", name)) peeled[name]=$1
    else tag[name]=$1
  }
  END {for (name in tag) print name, (name in peeled ? peeled[name] : tag[name])}
' "$scratch/remote" | sort -Vr >"$scratch/releases"
read -r latest target <"$scratch/releases" || { echo 'No upstream releases found.' >&2; exit 1; }
git rev-list --first-parent "$head" >"$scratch/history"
base=$(awk 'NR==FNR {if (!($2 in tag)) tag[$2]=$1; next} $1 in tag {print tag[$1]; exit}' \
  "$scratch/releases" "$scratch/history")
[[ -n $base ]] || { echo 'No upstream release on the first-parent history.' >&2; exit 1; }
echo "Fork $head on $base. Latest upstream $latest ($target)."

# Docker mounts the clone but not the source repository. Do not borrow
# objects via alternates, or the runtime may be stamped as version 0.0.0.
git clone --quiet --no-checkout --no-tags . "$scratch/src"
cd "$scratch/src"
git switch -q --detach "$head"
git config user.name 'simVisor rebase check'
git config user.email 'check@example.invalid'
git fetch -q --no-tags "$upstream" "refs/tags/$base:refs/tags/$base"
git merge-base --is-ancestor "$base" "$head"
# range-diff omits merges. Flattening them can lose conflict resolutions.
if [[ $(git rev-list --count --merges "$base..$head") != 0 ]]; then
  echo 'The fork contains merge commits. Review them before replay.' >&2
  exit 1
fi
if [[ $base != "$latest" ]]; then
  git fetch -q --no-tags "$upstream" "refs/tags/$latest:refs/tags/$latest"
  [[ $(git rev-parse "$latest^{commit}") == "$target" ]] || exit 1
  git merge-base --is-ancestor "$base" "$target" || { echo 'Upstream history diverged.' >&2; exit 1; }
  git -c rerere.enabled=false rebase --onto "$target" "$base"
  git range-diff --no-color --no-patch "$base..$head" "$target..HEAD" | tee "$scratch/patches"
  if ! awk '$3 != "=" {exit 1}' "$scratch/patches"; then
    echo 'Review changed, added or dropped patches before moving the fork.' >&2
    exit 1
  fi
fi
git diff --check "$target" HEAD
echo "Candidate $(git rev-parse HEAD), $(git rev-list --count "$target..HEAD") fork commits."
if [[ ${1:-} == --test ]]; then
  touch "$scratch/testing"
  bash simvisor/release.sh verify
fi
