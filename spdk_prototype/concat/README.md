<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# dnv_concat

`dnv_concat` is the concat layer of dnv's SPDK data plane, in place of the dm-linear target that dnv
uses on `main`. One concat per slice joins the slice's mirrors end to end, and the slice's lvol store
sits on it: member 0 is the metadata mirror, the others are data mirrors (row 13 of
[docs/DECISIONS.md](../docs/DECISIONS.md)). Start with the top-level [README.md](../README.md) for
the rules and the quick start.

## What it is

1. An out-of-tree SPDK v26.09 bdev module, built against an unmodified SPDK. It uses SPDK's bdev
   interface, not SPDK's raid module (why not: section 2 of
   [mirror/design/CONTRACTS.md](../mirror/design/CONTRACTS.md)).
2. Members keep the order the agent gives. A member is appended while the concat is open; the size
   grows and the change is announced, and the agent then grows the store. Members are never removed
   on request, and nothing shrinks.
3. A pass-through with an address map: nothing on disk, no assembly at examine, nothing in the saved
   configuration.
4. A member's status, NVMe detail included, passes up unchanged. A removed member leaves a hole
   that fails IO; neither a failing nor a removed member takes the concat offline.
5. Read, write, Unmap and Write Zeroes are cut at member ends and passed down as the same commands;
   Write Zeroes is never turned into writes. No write cache, no flush, and a member that reports a
   volatile write cache is refused.
6. Four RPCs: `dnv_concat_create`, `dnv_concat_append`, `dnv_concat_delete` (refused while an lvol
   store is on the concat), `dnv_concat_get`.
7. The code is MIT, written from the design; nothing is copied from Linux or any GPL source.

## Status

The module, its two unit-test programs and the lane suite `concat` (7 cases, recorded in
`scripts/vm-run.sh`) are built as [design/DESIGN.md](design/DESIGN.md) sections 10 to 12 describe
them; `dnv_tgt` links the module. Expected results: `concat_io_ut` 8 of 8 and `concat_ctl_ut` 9 of
9 under `make unit-run`; the suite 7 of 7 `DNV-RESULT concat.*` lines PASS on a debug stage, no
sanitizer report. The suite is in the regression of the top-level README (section 4,
`scripts/regression.sh`). Section 13 of the design lists the design's working choices, kept as
built (decision row 108).

## Files

| Path | What |
|---|---|
| [design/DESIGN.md](design/DESIGN.md) | the contract, states, concurrency rules, IO path, append, removal, delete, failure cases, RPCs, tests, and the design's working choices |
| [design/CITATIONS.md](design/CITATIONS.md) | a checked quote for every `spdk-26.09/<path>:<line>` reference of the design |
| `module/` | the module: `dnv_concat.c` (bdev module, create, the control queue: append, removal, delete, destruct), `dnv_concat_io.c` (channels, IO path, channel visits), `dnv_concat_rpc.c` (RPCs, status JSON), `dnv_concat_internal.h` |
| `test/unit/` | two CUnit programs on SPDK's simulated threads, `concat_io_ut` (8 tests: rows 1, 3-8 and 16 of DESIGN.md section 10) and `concat_ctl_ut` (9 tests: rows 2, 9-15 and the RPCs), the fake bdev layer they share (`concat_ut_fakes.h`), and the `Makefile` around `mk/unit.mk` |
| `test/lane/` | `test_concat.py`, the lane suite `concat` (seven cases, DESIGN.md section 11), run by `scripts/vm-run.sh concat` through `python/dnv_lane.py` |

## Build and test

On the build host, from the spdk_prototype folder. The build host never starts an SPDK program
(rule 1 of the top-level README, section 2). The module is listed in `DNV_NEW_MODULES` of the top
`Makefile`:

```
make                          # builds the module into build/lib/libdnv_concat.a, linked into dnv_tgt
make unit-run                 # every CUnit program, the concat's two among them, with recorded counts
make UT=concat_io_ut unit-run # one program
make check                    # static checks; check-citations covers design/CITATIONS.md
make check-app                # dnv_tgt carries the concat's 4 RPCs and its bdev module
```

On the test lane, from a stage (the top-level README, section 4):

```
scripts/vm-run.sh concat --repeat 1           # the seven recorded cases, once
scripts/vm-run.sh concat --only member_removed
```

The suite prints one `DNV-RESULT concat.<case> PASS|FAIL` line per case, and `scripts/vm-run.sh`
compares them with the recorded cases (`LANE_CASES`). The four cases with a store
(`md_on_member0`, `grow_under_load`, `member_error_status`, `member_removed`) create it as the lab
does, with `md_size` equal to member 0's size: they need the fork's metadata-size option (fork
changes 32 to 34, the change table of [blobstore/README.md](../blobstore/README.md)).
