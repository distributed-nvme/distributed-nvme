# dnv_mirror

`dnv_mirror` is the redundancy layer of dnv's SPDK data plane, in place of the md RAID1 that dnv
uses on `main`. Start with the top-level [README.md](../README.md) for the rules and the quick start.

## What it is

1. An out-of-tree SPDK v26.09 bdev module: a mirror of 1 to 3 legs (4 slots). It uses SPDK's bdev
   interface, not SPDK's raid module.
2. Each leg is a bdev, in production a `bdev_nvme` namespace on a different disk node (DN). The
   mirror runs on the pool's primary controller node (CN), under the slice's concat and lvol store.
3. A write is acknowledged when every healthy leg has it.
4. Each leg carries a two-slot superblock: term, instance, generation, every slot's state.
5. A leg that fails a write is excluded by a superblock written to the remaining healthy legs
   before the write completes; the last healthy leg is never failed.
6. The regions a missing leg did not get are kept in memory only, and saved at an orderly stop.
7. A start needs every leg the newest superblock calls healthy (md's rule), and is all or nothing.
   After an unclean stop every region with data is compared, and made equal before it is read.
8. Membership changes (add, re-add, replace, remove, fail) are driven by the CN agent over RPC; the
   agent also gives the bitmap of regions that hold data.
9. Each leg IO has a deadline; a pool-wide lease freezes a primary that can neither reach nor drop a
   healthy leg, and a frozen mirror writes nothing.
10. The code is MIT, written from the design; nothing is copied from Linux or SPDK.

**When one leg fails a write**, the owner thread takes the leg out of the leg set (new writes skip
it and mark its missed map), writes the exclusion superblock to the remaining healthy legs, and
completes the write only once that superblock is durable. If the write failed on every healthy leg
at once, no leg is failed: the write fails upward and its region is made equal before the next read.
Specified in [design/DESIGN.md](design/DESIGN.md) section 5.2 (steps 6 to 8) and section 9.1;
the requirement and failure cases in [design/REQUIREMENTS.md](design/REQUIREMENTS.md).

## Files

| Path | What |
|---|---|
| `mirror/module/` | the module: `dnv_mirror_core.c` (the bdev module, create, start, orderly stop, freeze, lease, status), `_io.c` (the IO path, the leg deadline), `_owner.c` (leg failures, the superblock writer, barriers), `_fill.c` (resync, fills, membership changes, scrub), `_format.c` (on-disk format, start rule), `_rpc.c` (the RPCs); `include/dnv_mirror.h` is the public header |
| `mirror/test/unit/` | six CUnit programs and their `Makefile` |
| `mirror/test/harness/` | the Python VM tests: module tests, NVMe-oF scenarios, mutants, speed ([its README](test/harness/README.md)) |
| `mirror/design/` | the design, carried as it was agreed and corrected after the implementation |
| `mirror/docs/` | the implementation's notes: `ARCHITECTURE.md` (how the code realizes the design), `DESIGN_ISSUES.md` (where the design was unclear and what the code does), `INTEGRATION_NOTES.md`, `PROGRESS.md`, `review/` (review findings and fixes, JSON) |
| [app/dnv_tgt/](../app/dnv_tgt/) | `dnv_tgt.c`, the target program; `dnvtest.c`, `dnvtest.h`, its test RPCs |
| [python/](../python/README.md) | `dnv_rpc.py`, the JSON-RPC client the harness uses (also a command line) |

## Reading order

The design ([design/README.md](design/README.md) has the full list and "the design in ten lines"):

1. [design/REQUIREMENTS.md](design/REQUIREMENTS.md): what the mirror must do for dnv, the failure
   cases F1-F20, the costs accepted on purpose.
2. [design/DECISIONS.md](design/DECISIONS.md): every question and the author's answer.
3. [design/DESIGN.md](design/DESIGN.md): the module itself.
4. [design/CONTRACTS.md](design/CONTRACTS.md): what the parts around it must provide.
5. [design/TEST_PLAN.md](design/TEST_PLAN.md): how to test it.
6. [design/model/README.md](design/model/README.md): the model checker of the superblock and start
   rules.
7. [design/IMPLEMENTATION.md](design/IMPLEMENTATION.md): the first implementation, its results,
   what it did not test.

Then the code side: [mirror/docs/ARCHITECTURE.md](./docs/ARCHITECTURE.md), then
[mirror/docs/DESIGN_ISSUES.md](./docs/DESIGN_ISSUES.md). The design cites SPDK as
`spdk-26.09/<path>:<line>`; those resolve in the clone that `scripts/bootstrap.sh` makes.

## The RPCs

The module's calls, with hand-written JSON-RPC decoders (DESIGN.md section 13 has the parameters
and the status object; [python/README.md](../python/README.md) has the client):

| Call | Does |
|---|---|
| `dnv_mirror_create` | a new mirror over 1 to 3 legs that hold no mirror superblock (or with `wipe`) |
| `dnv_mirror_start` | starts a mirror from its legs' superblocks (refused when a healthy leg is missing; `force` for a forced start) |
| `dnv_mirror_stop` | orderly stop, saving the missed maps |
| `dnv_mirror_delete` | closes the legs and unregisters; writes nothing |
| `dnv_mirror_freeze` | freezes one mirror, or every mirror of a lease group and term |
| `dnv_mirror_get` | the status of one mirror or all |
| `dnv_mirror_add_leg`, `dnv_mirror_readd_leg` | adds an empty leg; brings a known leg back (catch-up or compare) |
| `dnv_mirror_replace_leg`, `dnv_mirror_remove_leg`, `dnv_mirror_fail_leg` | membership changes |
| `dnv_mirror_set_data_regions` | answers the mirror's request for the bitmap of regions that hold data (in pieces when large) |
| `dnv_mirror_scrub` | starts, stops or repairs a scrub |
| `dnv_mirror_set_options` | changes the resync rate or the leg deadline |

Besides the RPCs, the gate (not built) asks a lease group's state through the C call
`dnv_mirror_lease_flag`. `dnv_tgt` adds eight test RPCs (`dnvtest_io`, `dnvtest_io_status`,
`dnvtest_close`, `dnvtest_read_raw`, `dnvtest_load_start`, `dnvtest_load_status`,
`dnvtest_load_stop`, `dnvtest_verify`): pattern IO, raw reads of a leg, and a journaled load whose
journal a verify checks for lost writes and reads that went back in time.

## Build

`make` builds the module into `build/lib/libdnv_mirror.a` and `dnv_tgt` into `build/bin/dnv_tgt`
(`build-rel/` with `VARIANT=release`). The module is compiled against SPDK's installed headers only
(`$(SPDK_DIR)/build/include`, DESIGN.md section 16) with its own flags (see
[mk/dnv.mk](../mk/dnv.mk)), always the way the SPDK tree was configured (debug, ASan and UBSan in the default variant).
`dnv_tgt` links the module and SPDK with `--whole-archive`, and the fork's lvol stack ahead of
SPDK's.

- `make check-app`: `dnv_tgt` registers the 14 `dnv_mirror_*` RPCs and the fork's three new ones,
  and the `nm` audit finds the fork's lvol stack in it.
- `make WITH_MIRROR=0`: links `dnv_tgt` without the module, in the same place (a later plain
  `make` links it with the module again).
- `make WITH_FORK=0 app`, or `make stage-nofork`: `dnv_tgt` with SPDK's stock lvol stack, into
  `build/nofork/`. That is the configuration of the mirror's recorded runs; use it only for
  diagnosis.

## Tests

**Unit tests** (build host), from the top-level folder:
`make unit-run UT="format_ut io_ut concurrency_ut dnvtest_ut owner_ut fill_ut"` (or `make unit-run`
for these and the fork's three). Expected, all passing with no sanitizer
report:

| Program | Tests | What it tests |
|---|---|---|
| `format_ut` | 22 | the on-disk format and the start rule (a table built from the model's situations) |
| `io_ut` | 16 | the IO path, on SPDK's simulated threads |
| `concurrency_ut` | 13 | the IO path and the owner together, on simulated threads |
| `dnvtest_ut` | 12 | `dnv_tgt`'s test RPCs: patterns and the journal |
| `owner_ut` | prints "all ok" | the owner thread, every outside function mocked |
| `fill_ut` | prints "ALL OK" | resync and fills, with fakes |

**The model** (build host, pure Python): `python3 -B mirror/design/model/sbmodel.py --mutants`
(about 13 minutes and 2 GB of memory). Expected: the results stated in
[design/model/README.md](design/model/README.md). Do not run it with `--limit 0` on a small machine
(its README gives the memory the full runs need).

**VM tests** (test VM only): the harness of `test/harness/` runs real `dnv_tgt` processes. From the
top-level folder:

```
scripts/vm-run.sh mirror --repeat 2                       # 20 module tests and 8 NVMe-oF scenarios, twice
scripts/vm-run.sh mirror --module-only --module-args "--only 1"
scripts/vm-run.sh mirror --nvmf-only --nvmf-args "--only primary_crash"
scripts/vm-run.sh mutants --repeat 2 --timeout 300        # the 11 mutants, as recorded
scripts/vm-run.sh --variant release speed --reps 3        # speed, on the release build
```

Expected (the recorded results): module tests 40 of 40 and NVMe-oF scenarios 16 of 16 (`summary.txt`
says 56 passed), no sanitizer report; mutants 10 CAUGHT and `no_epoch_drain` MISSED; speed
completes (it is a measurement, not a gate; compare with
[docs/evidence/mirror/vm/](../docs/evidence/mirror/vm/) and DESIGN.md section 17). With 2048
hugepages, speed item 5 (`replace_copy`) ends "Cannot allocate memory" and the suite exits 1, as
in the recorded run; measure that item with
`scripts/vm-run.sh --variant release speed --reps 3 --only 5 --replace-leg-mb 256`. NVMe-oF
scenario 8 (`full_stack_standin`) puts an lvol store on one mirror; in the default `dnv_tgt` that
store is the fork's, so it is the first test of the two prototypes together.

## The stage the harness runs from

The VM gets a **dnv stage**: a directory shaped like an SPDK tree, assembled by `make stage`
([scripts/stage.sh](../scripts/stage.sh)) and copied by `scripts/vm-run.sh`. Our own files sit
under `<stage>/dnv/`, in the same layout as in the repository, so the harness finds them the same
way in both places:

| Piece | In the repository | In a stage | Override |
|---|---|---|---|
| the harness | `mirror/test/harness/` | `<stage>/dnv/mirror/test/harness/` | - |
| `dnv_rpc.py` | `python/` | `<stage>/dnv/python/` | - |
| `dnv_tgt` | `build/bin/dnv_tgt` | `<stage>/build/bin/dnv_tgt` (also `build/bin/spdk_tgt`) | `DNV_TGT` |
| the mutants | `build/mutants/` | `<stage>/dnv/build/mutants/` | `DNV_MUTANTS_DIR` |
| sanitizer runtimes (debug) | none | `<stage>/build/lib/` | `DNV_LIB_DIR` |
| SPDK's `setup.sh` (named in a hint) | `spdk-26.09/scripts/setup.sh` | `<stage>/scripts/setup.sh` | `DNV_SPDK_SETUP` |
| results | `results/vm/` | `<stage>/dnv/results/vm/` | `DNV_RESULTS_DIR` |

A stage is recognized by its `DNV_SOURCE` file, which names the commit, the variant and the kind;
the harness records that line with every result. Every entry point that starts `dnv_tgt` refuses to
run without the test-VM marker `/etc/dnv-test-vm`. Details, the processes, the stand-ins for the
agents and the data checker: [test/harness/README.md](test/harness/README.md).

## The mutants

A test that never fails proves little. Each mutant is `dnv_tgt` built from the module with one
`DNV_MUTANT_<NAME>` switch that breaks exactly one rule of the design (`make mutants`, into
`build/mutants/dnv_tgt_<name>`); `run_mutants.py` runs each against the tests that should catch it
and reports CAUGHT or MISSED (design/TEST_PLAN.md section 6):

| Mutant | The rule it breaks (DESIGN.md) |
|---|---|
| `no_equalize` | reads of a region not yet compared wait for its equalize (8.3) |
| `early_ack` | a partly failed write is acknowledged only after the exclusion is durable (5.2 step 7) |
| `no_anchor` | the anchor rule (6.4) |
| `start_retry` | a start is all or nothing (7.2 step 7) |
| `any_start` | the start rule: every healthy leg must be given (7.2 step 4) |
| `no_todo_mark` | writes mark the missed maps of out legs (5.2 step 4) |
| `no_epoch_drain` | a fill waits for the epoch drain (9.2); judged equivalent in this code, because the per-region copy barrier already drains |
| `no_freeze_guard` | a frozen mirror writes nothing (11.3) |
| `no_exclude_sb` | a failed leg is excluded by a durable superblock (9.1) |
| `equalize_no_todo` | an equalize marks the region in the todo of non-healthy legs (`DESIGN_ISSUES.md` 1, 13) |
| `tombstone_first` | the removed leg's own copy comes after the remove (9.5; `DESIGN_ISSUES.md` 11) |

The recorded result: 10 CAUGHT, `no_epoch_drain` MISSED. `no_freeze_guard` is caught only by a
timing window of `deposed_primary` (its prediction: "may catch it"): when writes are parked as the
lease freezes the mirror, about one run in seven. The recorded run caught it in 1 of 2; the
re-verification missed it with `--repeat 2` and caught it with `--repeat 20` (top README, section 7;
[docs/evidence/reverification/](../docs/evidence/reverification/README.md)). Use `--repeat 20`.

## Open items

None is settled here; they are the owner's.

- [design/TEST_PLAN.md](design/TEST_PLAN.md) items 4.21-4.27 have no test of their own (the harness
  has module tests 1-20). A multipath leg (5.7) is not tested; the full stack (5.8) only through
  the stand-in.
- [mirror/docs/DESIGN_ISSUES.md](./docs/DESIGN_ISSUES.md): item 8 is an accepted cost (a failed
  write may be seen by a concurrent read and then lost; never an acknowledged one); item 10 lists
  choices the design left open (for example the failure time in the status is wall-clock
  milliseconds); item 13's shutdown behaviour is described only in
  [design/IMPLEMENTATION.md](design/IMPLEMENTATION.md).
- The mutant `no_epoch_drain` is not caught and was judged equivalent; the drain stays in the
  design.
- The parts around the mirror are specified only by what they must provide
  ([design/CONTRACTS.md](design/CONTRACTS.md)): the concat, the gate and the agents are not built;
  the DN target and `bdev_nvme` are stock SPDK, set up as the contracts say (the harness's
  stand-ins do that). Clone features are out of scope
  ([design/REQUIREMENTS.md](design/REQUIREMENTS.md) section 7).
- The design and the investigation record differ on purpose: no durable write-intent map and no
  two-leg floor in the first version (REQUIREMENTS.md section 6). The investigation's open items
  on the mirror are O2, O3 and O17 ([../docs/investigation/DECISIONS.md](../docs/investigation/DECISIONS.md)).
