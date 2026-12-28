<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# dnv_blk4k

`dnv_blk4k` presents 4096-byte blocks over a bdev that has 512-byte blocks. On each data node it
sits directly above the drive and under the node's lvol store, so that the store, its sides and the
mirror's legs have 4096-byte blocks (the mirror takes no other) while the drive stays on SPDK's
userspace NVMe driver. It exists for drives that offer only 512-byte blocks, such as the AWS
instance-store drives the performance kit runs on (decision rows 50 to 52 of
[docs/DECISIONS.md](../docs/DECISIONS.md)). Start with the top-level [README.md](../README.md) for
the rules and the quick start.

## What it is

1. An out-of-tree SPDK v26.09 bdev module, built against an unmodified SPDK. Its IO side follows
   SPDK's passthru module, its control side `dnv_concat`.
2. Block size 4096; block count = the base's bytes / 4096, rounded down; the rest of the base is
   never addressed. Only a base of 512-byte blocks without metadata is taken.
3. One IO in, one IO out: offset and length times 8, the same buffers, the base's status (NVMe
   detail included) passed up unchanged. It never splits, merges or reorders IO: it declares every
   limit of the base divided by 8, so the bdev layer splits above it, and refuses a base whose
   limits cannot be divided so.
4. A type the base lacks natively is not advertised, so the bdev layer emulates it above the
   adapter as on the bare drive (Write Zeroes on the AWS drives).
5. It claims its base; when the base goes away it unregisters itself, as passthru does. Nothing on
   disk, no assembly at examine, nothing in the saved configuration.
6. No promise of atomic writes. Its status names the base's block size and the factor; that a
   4 KiB write is all-or-nothing rests on the drive, on AWS on its torn write prevention (decision
   row 52; [design/DESIGN.md](design/DESIGN.md) section 9).
7. Three RPCs: `dnv_blk4k_create`, `dnv_blk4k_delete` (refused while a store is on the adapter),
   `dnv_blk4k_get`.
8. The code is MIT, written from the design; nothing is copied from Linux or any GPL source.

## Status

The module and its unit tests are as [design/DESIGN.md](design/DESIGN.md) sections 10 and 13
describe them; `dnv_tgt` links the module. Create refuses a base that takes fewer than 8 iovecs
per IO (section 3.2). The lane suite `blk4k` has the ten cases of the design's section 11, listed
in `LANE_CASES[blk4k]` of `scripts/vm-run.sh`; once through, it gives 10 of 10 PASS with no
sanitizer report, and the regression (`scripts/regression.sh`) runs it once. Every case that
compares them checks that the base's `bdev_get_iostat` operations and bytes equal the adapter's:
one IO out for one IO in, also under an lvol store and a mirror over NVMe/TCP.

The DN agent, the lab and the performance kit use the adapter: the DN agent's disk option
`--blk4k` (`agent/dnagent`: the adapter between the disk and the store, made before the store's
load, again after a restart), the kit's raw case rows through the adapter, and
`perf/unclean_load.py --nvme-blk4k`. Two lane cases run them against SPDK, on the Go DN agent
that the lab's World starts beside each DN's `dnv_tgt` (`dnv-agent-test dn --blk4k`):
`lab_dn_role` (the lab's DN role end to end with the adapter under every DN's store) and
`kit_stale_store` (the kit's clear of a store an earlier run left on a drive, over a 512-byte
image: the store `perf/unclean_load.py --nvme-blk4k` leaves, loaded through the DN's adapter and
deleted, the DN agent's store then formatted over it). Section 14 of the design lists the working
choices: points 1 to 8 are kept as built (decision row 108), point 9 is decision row 62 and
[open_questions.md](../open_questions.md) B21.

An AWS instance-store drive (the drives of [docs/MEASURED_VALUES.md](../docs/MEASURED_VALUES.md)
section 1.1) reports no SGL support, NOIOB 0, MDTS 128 KiB, one format of 512-byte blocks, and
torn write prevention fields of 128 KiB (unit), 4 KiB (granularity) and 1 GiB (boundary). With
them, the design's sections 4.7 and 9 say why the NVMe driver's splits never cut a 4 KiB block on
the DN path or the raw case's adapter rows: the buffers that reach the adapter start on 4 KiB
pages and are whole 4096 bytes long, and the split at the transfer limit cuts at multiples of 256
base blocks from a start on a multiple of 8.

## Files

| Path | What |
|---|---|
| [design/DESIGN.md](design/DESIGN.md) | the contract, geometry and declared limits, IO path, removal, create and delete, failure cases, RPCs, the 4 KiB promise and the adapter's limits, tests, and the working choices |
| [design/CITATIONS.md](design/CITATIONS.md) | a checked quote for every `spdk-26.09/<path>:<line>` reference of the design |
| `module/` | the module: `dnv_blk4k.c` (bdev module, geometry and its refusals, create, the base's events, delete, destruct), `dnv_blk4k_io.c` (channels, the IO path), `dnv_blk4k_rpc.c` (RPCs, status JSON), `dnv_blk4k_internal.h` |
| `test/lane/` | `test_blk4k.py`, the lane suite `blk4k` (ten cases, DESIGN.md section 11, the last two the lab's DN role with the adapter under its stores and the kit's stale-store clear), run by `scripts/vm-run.sh blk4k` through `python/dnv_lane.py` |
| `test/unit/` | three CUnit programs on SPDK's simulated threads: `blk4k_io_ut` (8 tests: rows 1-8 of DESIGN.md section 10) and `blk4k_ctl_ut` (6 tests: rows 9-14) on the fake bdev layer they share (`blk4k_ut_fakes.h`), and `blk4k_layer_ut` (7 tests: rows 15-21) on SPDK's real `lib/bdev/bdev.c` over a RAM-disk base; the `Makefile` around `mk/unit.mk` |

## Build and test

On the build host, from the dataplane folder. The build host never starts an SPDK program
(rule 1 of the top-level README, section 2).

```
make                          # builds the module into build/lib/libdnv_blk4k.a, linked into dnv_tgt
make unit-run                 # every CUnit program, the adapter's three among them, with recorded counts
make UT=blk4k_layer_ut unit-run   # one program
make check                    # static checks; check-citations covers design/CITATIONS.md
make check-app                # dnv_tgt carries the adapter's 3 RPCs and its bdev module
```

On the test lane, from a stage (the top-level README, section 4):

```
scripts/vm-run.sh blk4k --repeat 1            # the ten recorded cases, once
scripts/vm-run.sh blk4k --only mirror_on_adapter
```

The suite prints one `DNV-RESULT blk4k.<case> PASS|FAIL` line per case, and `scripts/vm-run.sh`
compares them with the recorded cases (`LANE_CASES`). It runs in the preflight class `fullstack`
(4096 hugepages), so that the lab worlds of its cases `lab_dn_role` and `kit_stale_store` fit.
