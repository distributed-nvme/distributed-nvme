# dnv mirror design

> **Carried design** (2026-12-06): the folder `mirror-design/` of the original desktop, now
> `mirror/design/`. It kept its layout: its files name each other as before, and its
> `spdk-26.09/<path>:<line>` citations resolve against upstream SPDK v26.09, the clone the bootstrap
> makes in `spdk_prototype/spdk-26.09/`. Only references that left the folder were rewritten
> (mechanically); nothing else changed, except the default of `tools/check_citations.py --spdk`,
> adapted to this layout (`docs/HISTORY.md`). SPDK paths without a prefix mean SPDK's own tree.

The design of `dnv_mirror`, the RAID1 bdev module for dnv's SPDK data
plane: an out-of-tree SPDK 26.09 module that mirrors each slice's data over
1 to 3 legs on different disk nodes, under the concat and lvol store of the
slice, on the pool's primary controller node.

This folder is self-contained. The only thing outside it that it refers to
is the SPDK 26.09 tree at `spdk-26.09/` in the repository root that holds
this folder; every such reference carries a file and line, and
`CITATIONS.md` has a checked quote for each.

## Status (2026-12-06)

- The design is complete and agreed (`DECISIONS.md`).
- A first implementation was built and tested on one VM (2026-12-06). It
  found six gaps and several unclear places; their fixes are written into
  the design (`DECISIONS.md`, "Found while implementing and testing";
  failure cases F15 to F20 in `REQUIREMENTS.md`). What it built, how it
  tested, its results and what it left untested are in `IMPLEMENTATION.md`.
- The model of the superblock and start rules has been run; see
  `model/README.md` for its results. Every configuration run to the end
  passes every check (the largest covers 269 million states), the one too
  large to finish found no violation in the part it explored, and every
  broken variant that breaks a safety rule is caught. Its first runs found
  two holes in the rules as first written; both are fixed in the design.
- All SPDK citations were checked against the tree with
  `tools/check_citations.py` (130 citations, no problems).

## Read in this order

1. `REQUIREMENTS.md`: what the mirror must do for dnv, the failure cases it
   must survive, and the costs accepted on purpose.
2. `DECISIONS.md`: the questions, the author's answers, the two rules the
   model added, and what the first implementation found.
3. `DESIGN.md`: the module itself.
4. `CONTRACTS.md`: what the blobstore, the concat, the DN target and agent,
   bdev_nvme's settings, the CN agent and the gate must provide.
5. `TEST_PLAN.md`: how to test it.
6. `model/README.md`: the model, its checks, bounds and results.
7. `IMPLEMENTATION.md`: the first implementation: what was built and
   tested, the results, what was not tested, and notes for the next one.

## Files

| Path | Content |
|---|---|
| `REQUIREMENTS.md` | dnv in brief, the stack, the requirements R1 to R17, the failure cases F1 to F20, accepted costs |
| `DECISIONS.md` | Every question and answer, word for word, and what the model and the first implementation found |
| `DESIGN.md` | On-disk format, in-memory state, IO path, superblock changes, start, resync, membership, orderly stop, lease, scrub, RPCs, concurrency rules, build |
| `CONTRACTS.md` | What the parts around the mirror must provide, and where stock SPDK falls short |
| `TEST_PLAN.md` | Unit, module and NVMe-oF tests, mutant builds, the data checker |
| `IMPLEMENTATION.md` | The first implementation: what was built, how it was tested, results, what was not tested, notes for the next one |
| `CITATIONS.md` | Every SPDK reference with its quote |
| `model/sbmodel.py` | The exhaustive model (Python 3, no dependencies) |
| `model/README.md` | What the model checks, its bounds and results |
| `tools/check_citations.py` | Checks every citation against the SPDK tree |

## The design in ten lines

1. 1 to 3 legs (4 slots); a write is acknowledged when every healthy leg has it.
2. A two-slot superblock per leg holds the term, a random instance, the generation and every slot's state.
3. A failed leg is excluded by a superblock on the remaining healthy legs before the write completes; the last healthy leg is never failed.
4. The map of regions a missing leg did not get lives in memory only, and is saved only at an orderly stop.
5. A start uses the newest superblock among the given legs and needs every leg it calls healthy (md's rule); it is all or nothing.
6. Every new healthy set shares a leg with the previous one (the anchor rule); a replace is an add, then a remove.
7. After an unclean stop, every region with data is compared, and a region is made equal before any read of it.
8. The agent supplies the bitmap of regions with data, from the store's used clusters, and drives every membership change.
9. Each leg IO has a deadline; a stuck IO is ended by a reset of the leg; bdev_nvme's own timeout and NVMe Abort are not used.
10. A pool-wide lease freezes a primary that can neither reach nor drop a healthy leg; a frozen mirror writes nothing.

## Re-checking

```
python3 tools/check_citations.py        # citations against spdk-26.09
python3 -B model/sbmodel.py --mutants   # the model, and every broken variant
```
