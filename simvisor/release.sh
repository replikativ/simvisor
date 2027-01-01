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

# Build this fork from a gVisor release and our commits on top of it. Nothing is pushed or published.
#
#   simvisor/release.sh move release-20270115.0    put our commits on another gVisor release, on a new branch
#   simvisor/release.sh verify                     build and test without a release tag
#   simvisor/release.sh build 1                    tag version 1, build, test, and pack it into $OUT
#
# Needs Docker. JOBS and MEMORY limit what it uses. ABLEGER, a checkout of github.com/replikativ/ableger
# with JDK, a Java home, adds its tests. SKIP_TESTS=1 only builds.
set -euo pipefail
cd "$(dirname "$0")/.."
UPSTREAM=https://github.com/gvisor/gvisor.git
OUT=${OUT:-$HOME/.cache/simvisor} JOBS=${JOBS:-6} MEMORY=${MEMORY:-6g}
say() { echo "== $*"; }
die() { echo "$*" >&2; exit 1; }
clean() { [ -z "$(git status --porcelain)" ] || die "Commit your changes first"; }
base() { git describe --tags --abbrev=0 --match 'release-*' --exclude '*-layers*' --exclude '*-simvisor*' HEAD; }

move() {
  local new=$1 old; clean; old=$(base)
  git fetch -q --no-tags "$UPSTREAM" "refs/tags/$new:refs/tags/$new"
  git switch -q -c "simvisor-$new"
  say "moving $(git rev-list --count "$old..HEAD") commits from $old to $new"
  # A commit that the release has already is left out by itself.
  git rebase --onto "$new" "$old" || die "Resolve the conflicts, then: git rebase --continue"
  git log --oneline "$new..HEAD" | cat
}

run_tests() {
  local dir=$1 log=$2 bin t=$OUT/container-test
  say "unit tests"
  make test TARGETS="//pkg/sentry/guestrand:guestrand_test //pkg/sentry/pgalloc:pgalloc_test //pkg/sentry/mm:mm_test //pkg/sentry/state/stateio:stateio_test //pkg/sentry/kernel:kernel_test \
    //pkg/sentry/platform/systrap:systrap_test //pkg/sentry/platform/systrap/usertrap:usertrap_test \
    //pkg/sentry/fsutil:fsutil_test //pkg/sentry/fsimpl/gofer:gofer_test" \
    OPTIONS="--jobs=$JOBS --test_output=errors" >"$log.unit" 2>&1 || die "Failed, see $log.unit"
  say "container tests of checkpoints, restore and exec"
  make build TARGETS=//runsc/container:container_test OPTIONS="-c opt --jobs=$JOBS" >"$log.container" 2>&1 || die "Failed, see $log.container"
  bin=$(readlink -f bazel-bin)/runsc/container/container_test_
  t=$(mktemp -d "$OUT/container-test-XXXX"); cp -rL "$bin/container_test" "$bin/container_test.runfiles" "$t/"
  # shellcheck disable=SC2016
  docker run --rm --name "simvisor-test-$$" --privileged --cgroupns=private --memory "$MEMORY" --cpus "$JOBS" -v "$t:/t:ro" -v /tmp \
    -e TEST_SRCDIR=/t/container_test.runfiles -e RUNFILES_DIR=/t/container_test.runfiles -e TEST_TMPDIR=/tmp -e TEST_WORKSPACE=_main \
    -e TEST_UNDECLARED_OUTPUTS_DIR=/tmp -w /t/container_test.runfiles/_main --entrypoint /bin/sh gvisor.dev/images/default:latest -c '
      mkdir /sys/fs/cgroup/t; for p in $(cat /sys/fs/cgroup/cgroup.procs); do echo $p > /sys/fs/cgroup/t/cgroup.procs; done 2>/dev/null
      exec /t/container_test "$@"' sh --test_platforms=systrap -test.timeout 25m -test.v -test.run "${CONTAINER_TESTS:-Checkpoint|Restore|Exec}" \
    >"$log.container" 2>&1 || { grep -a -- '--- FAIL' "$log.container"; die "Failed, see $log.container"; }
  echo "$(grep -ac '^--- PASS' "$log.container") passed"
  if [ -n "${ABLEGER:-}" ]; then
    say "tests of Ableger"
    RUNSC_DIR=$dir INCREMENTAL=1 MEM=$MEMORY sh "$ABLEGER/dev/test.sh" >"$log.ableger" 2>&1 || die "Failed, see $log.ableger"
    grep -aE '^Ran|failures' "$log.ableger"
    say "differential memory checks against Linux"
    local -a mounts
    read -r -a mounts <<< "${MOUNTS:-}"
    MEM=$MEMORY bash simvisor/check-branches.sh "$dir" "${mounts[@]}" >"$log.branches" 2>&1 || die "Failed, see $log.branches"
    grep -aE 'checks passed|sequence passed|smc secs' "$log.branches"
  fi
}

compile() {
  local dir=$1 log=$2
  make copy TARGETS=//:release DESTINATION="$dir" OPTIONS="-c opt --jobs=$JOBS" >"$log.build" 2>&1 || die "Failed, see $log.build"
}

verify() {
  clean
  : "${ABLEGER:?set ABLEGER to an Ableger checkout}" "${JDK:?set JDK to a Java home}"
  mkdir -p "$OUT"
  OUT=$(mktemp -d "$(realpath "$OUT")/verify-XXXXXXXX")
  say "verification output in $OUT"
  mkdir "$OUT/runtime"
  compile "$OUT/runtime" "$OUT/test"
  local version
  version=$(git describe --always --tags --exclude 'release-*-staging' --abbrev=12 --dirty)
  "$OUT/runtime/runsc" --version | grep -Fxq "runsc version $version" || die "Expected runtime version $version"
  run_tests "$OUT/runtime" "$OUT/test"
}

build() {
  local tag name dir log; clean
  [ "$(uname -m)" = x86_64 ] || die "Only tested on x86-64"
  tag=$(base)-simvisor.$1 name=$(base)-simvisor.$1-linux-x86_64 dir=$OUT/$name log=$OUT/$name.log
  [ ! -e "$dir" ] || die "$dir exists"
  # The build writes the tag into the version, which also decides what checkpoints it can restore.
  [ "$(git rev-parse -q --verify "$tag^{commit}" || true)" = "$(git rev-parse HEAD)" ] || git tag -a "$tag" -m "$tag"
  mkdir -p "$dir"; say "building $tag"
  compile "$dir" "$log"
  "$dir/runsc" --version | grep -q " $tag\$" || die "The version is wrong: $("$dir/runsc" --version | head -1)"
  cp LICENSE AUTHORS SIMVISOR.md "$dir/"
  [ -n "${SKIP_TESTS:-}" ] || run_tests "$dir" "$log"
  # Same files, same archive: names in order, no users, the time of the commit.
  chmod -R u+w,go-w "$dir"
  tar -C "$OUT" --sort=name --owner=0 --group=0 --numeric-owner --mtime="@$(git log -1 --format=%ct)" -cf - "$name" | gzip -n >"$OUT/$name.tar.gz"
  (cd "$OUT" && sha256sum "$name.tar.gz" | tee "$name.tar.gz.sha256")
  say "for deploy/Dockerfile of Simmis:"
  echo "ARG GVISOR=${tag:8:10}"; echo "ARG FORK=$tag"; echo "ARG FORK_SHA256=$(cut -d' ' -f1 "$OUT/$name.tar.gz.sha256")"
  for a in x86_64:amd64 aarch64:arm64; do
    echo "ARG GVISOR_SHA512_${a#*:}=$(curl -fsS "https://storage.googleapis.com/gvisor/releases/release/${tag:8:10}/${a%:*}/gvisor.tar.bz2.sha512" | cut -d' ' -f1)"
  done
  say "to publish, after your review:"
  echo "git push git@github.com:replikativ/simvisor.git HEAD:simvisor $tag"
  echo "gh release create $tag -R replikativ/simvisor --prerelease $OUT/$name.tar.gz $OUT/$name.tar.gz.sha256"
}

case ${1:-} in
  verify) [ $# = 1 ] || die "usage: $0 verify"; verify ;;
  move|build) [ $# = 2 ] || die "usage: $0 move <gVisor release> | build <version>"; "$@" ;;
  *) die "usage: $0 verify | move <gVisor release> | build <version>" ;;
esac
