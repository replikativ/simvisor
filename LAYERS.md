# Checkpoints as layers

This fork adds one thing to gVisor: checkpoints that contain only what changed
since an earlier one, and sandboxes that share the memory they have in common.
It exists for [Ableger](https://github.com/replikativ/ableger), which copies
running programs, and which also works with unmodified gVisor.

The branch `layers` is a gVisor release with these commits on top:

1.  **Restore on demand, incremental checkpoints.** `runsc restore --on-demand`
    loads memory when it is first accessed. `runsc checkpoint --incremental` then
    saves only the pages that changed.
2.  **Continue from a checkpoint.** With `runsc checkpoint --leave-running
    --rebase`, a sandbox that keeps running saves only what changed since its
    last checkpoint.
3.  **Shared memory.** Memory that was restored on demand and is only read stays
    in the page cache of the host, once for all sandboxes that were restored from
    the same checkpoint.

Without the new flags, sandboxes and checkpoints work as in gVisor.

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
*   Tested on x86-64 only, and not with GPUs.

## Versions

Tags are named after the gVisor release and the version of the changes, like
`release-20261224.0-layers.1`. Releases have builds and their SHA-256 checksums.
There are no security updates apart from moving to a new gVisor release.

The changes are under the [license of gVisor](LICENSE).
