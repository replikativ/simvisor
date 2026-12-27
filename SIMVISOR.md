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
3.  **Shared memory.** Memory that was restored on demand and is only read stays
    in the page cache of the host, once for all sandboxes that were restored from
    the same checkpoint.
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

*   A program that needs more memory mappings than the host allows a process
    (`vm.max_map_count`) goes on, on systrap. It gets slower at that point, so a
    high limit is still better.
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
