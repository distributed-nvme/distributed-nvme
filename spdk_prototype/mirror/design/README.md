# dnv mirror design

The design of `dnv_mirror`, the RAID1 bdev module for dnv's SPDK data
plane: an out-of-tree SPDK 26.09 module that mirrors each slice's data over
1 to 3 legs on different disk nodes, under the concat and lvol store of the
slice, on the pool's primary controller node. The module that implements it
is `mirror/module/`; where the code reads the design in its own way is
[mirror/docs/DESIGN_ISSUES.md](../docs/DESIGN_ISSUES.md).

The design cites the SPDK 26.09 tree, `spdk-26.09/` in the
`spdk_prototype` folder that holds `mirror/design/` (the clone
`scripts/bootstrap.sh` makes); every such reference carries a file and
line, and `CITATIONS.md` has a checked quote for each. SPDK paths without
the `spdk-26.09/` prefix mean SPDK's own tree. Other files of the
`spdk_prototype` folder (the code, the decisions, the open questions, the
measured values) are named by their path from that folder.

## State

- The design is complete; `DECISIONS.md` gives its decisions and their
  reasons. Failure cases F15 to F20 in `REQUIREMENTS.md` cover the parts
  the model does not: regions, fills, hung IO, forced starts and saved
  maps.
- The model of the superblock and start rules (`model/README.md`): every
  configuration run to the end passes every check (the largest covers 269
  million states), the one too large to finish shows no violation in the
  part explored, and every broken variant that breaks a safety rule is
  caught.
- The implementation, how it is tested against `CONTRACTS.md`, its
  figures and what it does not test: `IMPLEMENTATION.md`.
- `tools/check_citations.py` checks the 130 citations against the tree;
  the expected result is no problem.

## Read in this order

1. `REQUIREMENTS.md`: what the mirror must do for dnv, the failure cases it
   must survive, and the costs accepted on purpose.
2. `DECISIONS.md`: the design's decisions with their reasons, the two
   rules the model requires, and the rules for the parts the model does
   not cover.
3. `DESIGN.md`: the module itself.
4. `CONTRACTS.md`: what the blobstore, the concat, the DN target and agent,
   bdev_nvme's settings, the CN agent and the gate must provide.
5. `TEST_PLAN.md`: how to test it.
6. `model/README.md`: the model, its checks, bounds and results.
7. `IMPLEMENTATION.md`: the implementation: what is built, how it is
   tested, the expected results and measured figures, what is not tested,
   and SPDK facts for whoever changes it.

## Files

| Path | Content |
|---|---|
| `REQUIREMENTS.md` | dnv in brief, the stack, the requirements R1 to R17, the failure cases F1 to F20, accepted costs |
| `DECISIONS.md` | Every decision with its reason, the rules the model requires, and the rules for regions, fills, hung IO, forced starts and saved maps |
| `DESIGN.md` | On-disk format, in-memory state, IO path, superblock changes, start, resync, membership, orderly stop, lease, scrub, RPCs, concurrency rules, build |
| `CONTRACTS.md` | What the parts around the mirror must provide, and where stock SPDK falls short |
| `TEST_PLAN.md` | Unit, module and NVMe-oF tests, mutant builds, the data checker |
| `IMPLEMENTATION.md` | The implementation: what is built, how it is tested, expected results and figures, what is not tested, SPDK facts |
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

`make check-citations`, from the `spdk_prototype` folder, runs the first
for this folder and every other design folder.
