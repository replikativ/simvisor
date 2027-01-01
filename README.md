# simVisor

Run a Linux program up to a decision, save the sandbox, and continue from
that point more than once. Each copy resumes with the processes and memory
captured in the checkpoint. The program can be an existing native binary.

Suppose a delivery simulation spends most of its time loading a city map.
Checkpoint it once the map is in memory. Restore a copy for each route and
give each copy a different input. If route B looks promising, checkpoint
that branch and try two departure times.

```text
load city ── checkpoint ──┬── route A
                          └── route B ── checkpoint ──┬── earlier departure
                                                      └── later departure
```

simVisor is an experimental fork of [gVisor](https://github.com/gvisor/gvisor)
maintained by [Replikativ](https://github.com/replikativ). The executable is
still called `runsc`. This is an independent project with no Google affiliation
or endorsement.

## How branches share memory

A saved machine behaves like a persistent value. You can keep using the
original after you derive a new version. A running copy can still mutate
its memory. The immutable part is the checkpoint.

* **Read.** On-demand restore brings in pages as the program accesses
  them. On systrap, several sandboxes can read eligible pages directly
  from the same checkpoint through the host page cache.
* **Write.** A private page uses copy-on-write. A shared file needs a
  different rule. If a writer and a reader share the map in route B, the
  reader must see B's update. simVisor removes the affected checkpoint
  mappings in B before using local memory there. Route A can keep reading
  the original. The application can use ordinary writable shared memory.
* **Save again.** An incremental checkpoint records where to find unchanged
  pages in earlier files and writes new page data for the rest. Keep those
  files while any descendant needs them.

## What four copies cost

We kept a Python program running, restored four copies and had all of
them scan a 64 MiB shared file. Each copy then changed about one eighth
of the pages. The first two numeric columns show **additional memory for all four
copies** above the original with its checkpoint. The last column shows the
size of one child's new memory image.

| Runtime and restore mode | After reads | After writes | Child `pages.img` |
|---|---:|---:|---:|
| gVisor, full | 337.6 MiB | 337.2 MiB | 70.9 MiB |
| simVisor, full | 335.7 MiB | 337.2 MiB | 70.8 MiB |
| simVisor, incremental with local shared pages | 313.1 MiB | 314.4 MiB | 8.2 MiB |
| simVisor, incremental with adaptive sharing | **55.6 MiB** | **90.8 MiB** | **8.2 MiB** |

Both incremental runs saved small files. Only the last let all four readers
borrow the shared file's pages. The gap shrinks as copies write more. A
program that reads then replaces everything can pay extra for removing
those mappings.

These are medians of three runs per mode on Linux x86-64 with systrap,
gVisor `release-20261231.0` and [release-20261231.0-simvisor.1](https://github.com/replikativ/simvisor/releases/tag/release-20261231.0-simvisor.1).
The cgroup samples include sandbox overhead and file cache. Peaks may
be higher. [Reproduce the comparison](SIMVISOR.md#compare-four-copies)
or [follow a page through a checkpoint](SIMVISOR.md#how-a-checkpoint-reuses-pages).

## Why Simmis uses branches

In [Simmis](https://github.com/replikativ/simmis), people and agents can
try changes from the same version of a project. A file revision alone
cannot resume a native planner halfway through a calculation. A sandbox
checkpoint can preserve its warmed caches and worker processes too.
Copies still draw on the room's resource budget.

Sequential Monte Carlo (SMC) makes the same operation useful many times.
Each particle represents one possible history. When a new travel time
arrives, [Foerster](https://github.com/replikativ/foerster) weights those
histories by how well they explain it. Resampling may select the same
history three times. [Ableger](https://github.com/replikativ/ableger)
can preserve the waiting program once and give its continuations different
future draws. They can share the map and take different routes.

[Run a small SMC example](SIMVISOR.md#run-sequential-monte-carlo) to see
how many times the program is frozen and copied. The example uses an
explicit probabilistic model. The runtime alone cannot infer what an
observation means.

## Try it

On Linux x86-64, download a [simVisor build and its checksum](https://github.com/replikativ/simvisor/releases).
Keep `runsc` and its matching `gvisor-bin/` directory together. To build the
current checkout with Docker instead, run the following from the repository
root.

```sh
out=$(mktemp -d)
make copy TARGETS=//:release DESTINATION="$out" OPTIONS="-c opt"
export PATH="$out:$PATH"
runsc --version
runsc help checkpoint
```

[Restore two branches from one running container](SIMVISOR.md#usage) with
the command line, or use [Ableger](https://github.com/replikativ/ableger)
to manage snapshots and copies from Clojure. For probabilistic programs,
[Foerster](https://github.com/replikativ/foerster) can decide which copies
to keep and resample.

## Before you branch

* Keep checkpoint files immutable and available to every dependent copy.
  Use the same runtime build to save and restore them.
* Give each branch a suitable filesystem and control its external effects.
  Restoring a process cannot undo an email or a database commit.
* Use seeded randomness only for experiments. Keep checkpoints private
  and read the [limits](SIMVISOR.md#limits) before sharing a machine.

## Project and upstream

Report fork-specific problems in [simVisor issues](https://github.com/replikativ/simvisor/issues).
Include the `runsc` version, platform and steps to reproduce. Keep private
checkpoint contents out of public reports.

We replay the fork's changes on gVisor releases. See the
[versioning notes](SIMVISOR.md#versions), the [upstream project guide](https://github.com/gvisor/gvisor/blob/master/README.md)
and the [Apache 2.0 license](LICENSE).
