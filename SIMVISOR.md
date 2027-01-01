# simVisor

simVisor is our fork of gVisor for programs that are copied while they run. It
adds checkpoints that contain only what changed since an earlier one, sandboxes
that share the memory they have in common, random numbers that can be repeated,
and what Windows programs in Wine and some databases need. The command is still
`runsc`.

## Where it belongs

simVisor runs programs and saves and restores them. It knows nothing about
probabilities or language models. Those are in libraries above it, which can be
used without it:

| | What it does |
|---|---|
| [Foerster](https://github.com/replikativ/foerster) | Probabilistic programming: which copies to make, what they weigh, which go on |
| [Spindel](https://github.com/replikativ/spindel) | Forks Clojure programs inside one process. Foerster's models run on it |
| [Ableger](https://github.com/replikativ/ableger) | Sandboxes as immutable values for Clojure, and programs in them as Foerster models |
| simVisor | Makes the copies of Ableger cheaper, and their random numbers repeatable |

Copying a whole operating system costs much more than a fork in Spindel, so
Foerster does not build on it. It is for programs that exist already and that
nobody wants to port first. Ableger also works with unmodified gVisor, where each
copy saves and loads all memory.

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

Changes that gVisor takes disappear here with the next release.
Without the new flags, checkpoints work as in gVisor.

## Usage

```sh
# a running container: a complete checkpoint, and later one with the changes
runsc checkpoint --image-path=a --compression=none --leave-running --rebase box
runsc checkpoint --image-path=b --compression=none --leave-running --rebase --incremental box
# b needs the pages of a
ln a/pages.img b/base_0.img
runsc restore --image-path=b --on-demand --bundle=... copy
```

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

Tags are named after the gVisor release and the version of the changes, like
`release-20261226.0-simvisor.2`. Releases have builds and their SHA-256 checksums.
There are no security updates apart from moving to a new gVisor release.
`simvisor/release.sh move` puts the changes on one, and `simvisor/release.sh build`
builds, tests and packs the result.

The changes are under the [license of gVisor](LICENSE).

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
