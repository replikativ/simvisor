# simVisor runtime guide

A checkpoint records the state of a running sandbox. A branch is another
sandbox restored from that checkpoint under a new container ID. The original
can continue running, and each branch can become the parent of further copies.

Start with [two branches](#usage), read the [limits](#limits) before using
your own data, or [run the branch checks](#checking-copies-under-systrap)
to see how much memory and storage a workload uses.

## Where it belongs

simVisor implements checkpoint and restore in `runsc`. You can use the CLI
directly. The Clojure libraries cover different parts of an experiment.

| If you want to… | Use |
|---|---|
| Save a Linux process tree and resume it more than once | simVisor |
| Manage live sandboxes, immutable snapshots and their lifetimes from Clojure | [Ableger](https://github.com/replikativ/ableger) |
| Fork a Clojure computation inside a single process | [Spindel](https://github.com/replikativ/spindel) |
| Assign weights to alternative outcomes and resample them | [Foerster](https://github.com/replikativ/foerster) |

Forking a Clojure computation inside Spindel usually costs less than copying
a sandbox. Use a sandbox when you need to preserve the state of an existing
program, including its native libraries. Ableger also supports upstream
gVisor with full checkpoints.

## What it changes

The branch `simvisor` is a gVisor release with these commits on top. For checkpoints:

1.  **Restore on demand, incremental checkpoints.** `runsc restore --on-demand`
    loads memory when it is first accessed. `runsc checkpoint --incremental` then
    saves only the pages that changed.
2.  **Continue from a checkpoint.** With `runsc checkpoint --leave-running
    --rebase`, a sandbox that keeps running saves only what changed since its
    last checkpoint.
3.  **Sharing checkpoint pages.** On systrap, eligible private copy-on-write
    pages restored on demand can stay in the host page cache until written.
    All restores from the same checkpoint can read those pages.
4.  **Repeatable random numbers.** `runsc --random-seed=X run` makes the random
    numbers that programs get from the kernel a function of `X`.

For Windows programs and databases:

*   32-bit user code on x86-64, as Wine runs it (no 32-bit system calls).
*   Details of memory faults in signals, by Eric Daniels
    ([#17252](https://github.com/gvisor/gvisor/pull/17252)).
*   Completed asynchronous I/O in the mapped ring, and memory barriers after a
    fork, both by Dimko Demchenko
    ([#18070](https://github.com/gvisor/gvisor/pull/18070),
    [#18071](https://github.com/gvisor/gvisor/pull/18071)).
*   Integer socket options are cut to short buffers, mapping a FUSE file without
    support for it returns `ENODEV`, and detached processes of `runsc exec` go on
    after a restore.

Fixes that gVisor may want too:

*   On systrap, when a mapping fails with `ENOMEM`, the sandbox can drop
    host mappings of sandbox memory, then retry the faulting page. Regular
    file mappings keep their original alignment when retried.
    A restored sandbox can still read that page from the shared checkpoint.
    Recovery is best effort. It leaves device mappings and syscall trampolines
    alone. A high `vm.max_map_count` still helps avoid repeated faults. A
    persistent failure can fail the guest access or, if a required unmap
    cannot complete, stop the sandbox.
*   On KVM, the base of the GS segment that a program has set does not reach other
    programs of the same sandbox.

## Usage

Restore requires a rootful sandbox. Use the same privileged shell, runtime
build, state directory and platform settings throughout. Put the directory
containing the chosen `runsc` first on `PATH` and check `runsc --version`.

Start with a suitable OCI bundle in `$PWD/bundle`, a read-only root
filesystem and a long-running process that can resume without reconnecting
to outside services. Run `runsc run --bundle="$PWD/bundle" --detach box`
if the original container is not already running. Choose a directory where
`base` and `next` do not exist and use fresh container IDs for the branches.

```sh
# Save a full checkpoint. Track changes in the running original.
runsc checkpoint --image-path=base --compression=none --leave-running --rebase box

# After the program makes progress, save its changes.
runsc checkpoint --image-path=next --compression=none --leave-running --incremental box
ln base/pages.img next/base_0.img

# Start two independent continuations of the same saved state.
runsc restore --image-path=next --bundle="$PWD/bundle" --on-demand --detach branch-a
runsc restore --image-path=next --bundle="$PWD/bundle" --on-demand --detach branch-b
runsc list
```

Look for `box`, `branch-a` and `branch-b` in the running state. The hard link
lets both restores read unchanged memory from the original pages file. Both
directories must be on the same filesystem for this command. Keep the files
immutable while any copy depends on them.

The second checkpoint omits `--rebase`, so the original continues to track
changes relative to `base`. Add `--rebase` to that checkpoint if the next
incremental save of `box` should instead build on `next`.

A checkpoint does not provide a private copy of an external database, a
writable host mount or a network service. Isolate those resources yourself
or supply them through a driver such as Ableger. To remove just the two
example branches, run `runsc delete --force branch-a` and
`runsc delete --force branch-b`.

An incremental checkpoint needs the pages files of all earlier ones that it is
based on, as `base_0.img` (the oldest), `base_1.img` and so on.

## Shared memory on restore

With systrap, `restore --on-demand` uses adaptive loading by default.
Neither the application nor the caller needs to select a policy. The
optimization applies to eligible non-executable shared mappings of
in-memory tmpfs files, including shared anonymous memory. Applications
can keep writing their files and need no file seals.

A read fault can map immutable checkpoint data directly. Before a write,
pin or file operation needs local backing, the loader removes overlapping
views in this sandbox. Processes in the sandbox see the same changes.
Other restores keep their own state. The loader tracks at most 4,096
views per memory file and falls back to ordinary local loading when it
cannot add a view. If it cannot remove a required view, the access can
fail to prevent stale reads.

A write fault at either edge of a run can extend the mapping by half
the span so far, rounded down to a load unit and capped at 1 MiB per
fault. The span includes speculative pages, so a single write at the
opposite edge of a long run can also load up to 1 MiB. Short runs use
ordinary mapping. A gap restarts the prediction.

Scanning and then overwriting all pages can cost more than loading
locally on first access. A write to a widely shared page can also take
longer because the loader must revoke all its aliases. To diagnose a
regression or disable both optimizations, use
`runsc --experimental-shared-checkpoint-views=local restore --on-demand`
when restoring into a new sandbox. If you create the sandbox separately,
pass the flag to `runsc create` instead. The sandbox retains the policy
selected at creation. Both settings use the same loader and checkpoint
format. The flag accepts `adaptive` to select the default explicitly.

### Mapping lifetime

The file's MappingSet records guest mappings. The memory manager keeps
the translation to sandbox memory even when a read fault maps checkpoint
pages in the host. Only the page loader knows which ranges remain
unloaded. Its view records track temporary host mappings, including
reservations in flight. They do not change the file's translation.

The loader reserves a view before mapping and drops its lock for platform
calls. Before local access, MemoryFile.AwaitLoad must revoke overlapping
views across the sandbox. It can fail. It does not give a writer ownership
of private copy-on-write pages. DataFD and MapInternal use this same gate.
A partial truncate prepares the retained page before publishing the new size.

An explicit unmap removes whole overlapping views. Before address space
reuse the memory manager drops all remaining records for that space.
Best-effort host eviction can leave a conservative record. A later read
can fall back to local loading. Calling MappingSpace.Invalidate from a
fault to remove aliases would require taking other memory managers'
active locks while holding the faulting memory manager's lock.

## Measuring a restore

Run `runsc events --stats <sandbox-id>` on the running root container of
an on-demand restore. Compare `data.restore` before and after the work of
interest. Counters start fresh for each restore and remain available after
loading finishes. They cover the sandbox's main memory file.

*   `loaded_bytes` counts bytes read into local backing by the page loader.
    `waits` counts completed waits for loads and `wait_ns` sums their times.
    Concurrent waits overlap. These times exclude revocation.
*   `views` and `view_bytes` count successful shared checkpoint mappings.
    Aliases and repeated mappings count again, so these numbers cannot
    tell how much memory was saved. Compare the host cgroup's
    `memory.current` or Ableger's held bytes across runs. Guest memory
    usage can include pages the sandbox has not yet loaded.
*   `revoked_views` counts mappings removed to establish local backing.
    `revocation_failures` counts failed requests to remove those mappings.

For example, a scan with many views and few loaded bytes can be cheap,
but check the next update too. A writer may have to load much of what
the scan could borrow.

## Random numbers

With `--random-seed`, `getrandom`, `/dev/urandom`, `/dev/random`, `AT_RANDOM`,
`/proc/sys/kernel/random` and the layout of address spaces are the same in every
run. Each thread has numbers of its own, which depend on how it was started, so
threads and processes that run at the same time don't disturb each other. The CPU
says that it has no `RDRAND` and `RDSEED`. A checkpoint contains the state of the
generators, so all sandboxes that were restored from it draw the same numbers,
until one of them writes to `/dev/urandom`, which changes the numbers that
follow, or gets another `--random-seed` with `restore`.

Network ports that the kernel picks and the serial numbers of keys (`keyctl`)
still come from the host. Clocks and the order in which threads run still differ, and with them programs
that seed themselves from the time. Keys, tokens and all else that has to be
secret can be guessed with a seed: use it for experiments only.

## Limits

*   The pages files are needed for as long as a restored sandbox runs. They must
    not be changed or truncated in that time.
*   A checkpoint can only be restored with the version that took it, on a machine
    with compatible CPU features, as for gVisor.
*   Confused or incomplete pages files are detected in most cases, but
    checkpoints are not protected against tampering. Keep them where only trusted
    users can write.
*   Sandboxes that were restored from the same checkpoint share host memory. One
    of them may be able to learn from access times which pages others use. Don't
    share checkpoints between customers that must not learn anything about each
    other.
*   Memory is only shared on the systrap and ptrace platforms, not on KVM.
*   Tested on x86-64 only, on systrap and KVM, and not with GPUs. It compiles for
    ARM64.

## Versions

A tag such as `release-20261226.0-simvisor.3` identifies both the upstream
gVisor release and the revision of the fork. The `simvisor` branch can be
ahead of the latest [published build](https://github.com/replikativ/simvisor/releases).
Archive the matching runtime with any checkpoints you intend to keep.

The fork receives upstream fixes when we move to a newer gVisor release.
We carry changes for branching here and submit generally useful fixes to
gVisor separately. At each update, check which patches upstream has adopted
and remove duplicates from the fork.

The release script identifies the current base by its upstream tag. A
fresh clone of the fork may only have simVisor tags. Fetch the matching
upstream tag before using the script. For this checkout, run
`git fetch https://github.com/gvisor/gvisor.git tag release-20261231.0`.
Confirm that `git merge-base --is-ancestor release-20261231.0 HEAD` succeeds.

For maintainers, `simvisor/release.sh move <upstream-tag>` replays the
changes on a new local branch. Review the result before running
`simvisor/release.sh build <revision>`. The build command creates a local
tag, runs tests and packages the binaries and checksums. Publication is a
separate step. See the [release script](https://github.com/replikativ/simvisor/blob/simvisor/simvisor/release.sh)
for build settings.

The fork uses the [gVisor license](LICENSE).

## Checking a new upstream release

These commands are manual. They never update a public branch or publish a
build. Use a full clone on the committed tip of `simvisor`. The first command
tests the checker against a tiny local repository. The second checks the fork
against the newest numbered gVisor release.

```sh
simvisor/check-upstream-test.sh
simvisor/check-upstream.sh
```

The checker finds the base from upstream release tags on the first-parent
history. It replays the fork in a disposable clone, prints the commit
comparison and exits unsuccessfully on conflicts or changed, added or
dropped patches. For example, an accepted upstream fix might now be empty.
Review that case before removing the patch. The manual GitHub workflow runs
only this fast check. It requires Actions to be enabled separately.

For the full check, use a trusted Linux x86-64 machine with Docker and
the Ableger dependencies described below. The container tests require
privileged Docker. Use absolute paths for `JDK`, `ABLEGER` and `OUT`.

```sh
export JDK=/path/to/jdk ABLEGER=/path/to/ableger OUT="$HOME/.cache/simvisor"
simvisor/check-upstream.sh --test
```

This builds and tests the candidate even when upstream has not moved.
The full check runs unit and container tests, Ableger, the branch
comparisons and Foerster resampling. It keeps the binary and logs in a new
`verify-*` directory below `OUT`. Compare the reported memory, image sizes
and resampling times with previous builds on the same host. These observations
have no automatic performance threshold. Run `simvisor/release.sh verify`
to check a clean local candidate directly after resolving a conflict.

## Checking copies under systrap

From this checkout, set `ABLEGER` to an Ableger checkout with its test and
Foerster dependencies cached, and `JDK` to a Java home. Run
`simvisor/check-branches.sh /path/to/unpacked-build` once per build. If the
JDK links to configuration outside its directory, pass a read-only Docker
mount after the build directory, e.g. `-v /etc/java-27-openjdk:/etc/java-27-openjdk:ro`.

The check restores four copies of a live Python process from the same
checkpoint, writes distinct changes, and restores each incremental checkpoint.
It checks the parent and its copies, verifies the link to the base pages,
and rejects a missing or full-sized child pages file. Compare the change in held
bytes from one to five live sandboxes.
Held bytes include sandbox overhead and exclude inactive file cache. The
machines cgroup charge includes that cache. Both exclude the Java driver.
Neither measures just the shared guest pages.

The branch check also runs seeded shared-memory operations on Linux
and on two generations of restored sandboxes with the default and the
local override. Two processes check shared bytes after synchronized
writes. The test compares each sequence with Linux and checks that
default restores actually borrow and revoke views. The release script
runs these checks when ABLEGER is set.

The last three lines of SMC results come from Ableger's seeded Foerster
example with eight particles. Compare means and copy counts across builds.
Scheduling can change timings and the number of freezes. These exercises
run under ordinary conditions. The memory manager and systrap unit tests
cover mapping failures without changing machine-wide limits.
