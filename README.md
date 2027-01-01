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

## What a branch costs

* **Restore on demand.** A copy can start before all of its memory has
  been read. On supported platforms, copies can read eligible pages from
  the same checkpoint through the host page cache.
* **Save changes.** An incremental checkpoint writes changed memory pages
  and references older files for the rest. The running sandbox can continue
  while you keep its checkpoint as a branching point.
* **Choose the input.** The caller decides what each copy does next. For
  experiments, a seed can make kernel random numbers repeatable. Clocks,
  scheduling and external services can still change the result.

Each live sandbox has its own overhead. Writes can make shared pages private,
and a workload that rewrites most of its memory can approach the cost of a
full copy. The [runtime guide](SIMVISOR.md) explains how to measure this
with an application.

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
