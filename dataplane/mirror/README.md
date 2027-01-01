# dnv_mirror

`dnv_mirror` is the redundancy layer of dnv's data plane: on the pool's primary controller node,
each group of a slice is a mirror over its legs. Start with the top-level [README.md](../README.md)
for the rules and the quick start.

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
7. A start needs every leg the newest superblock calls healthy (the start rule), and is all or
   nothing.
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
| `mirror/module/` | the module: `dnv_mirror_core.c` (the bdev module, create, start, orderly stop, freeze, lease, status, the superblock read of any bdev), `_io.c` (the IO path, the leg deadline), `_owner.c` (leg failures, the superblock writer, barriers), `_fill.c` (resync, fills, membership changes, scrub), `_format.c` (on-disk format, start rule), `_sbjson.c` (the answer of `dnv_mirror_read_superblock`: a bdev's two superblock slots as JSON), `_lease.c` (the lease objects: the flag of each lease group and term, its three values, the count of running mirrors; design issue 20 of `DESIGN_ISSUES.md`), `_rpc.c` (the RPCs); `include/dnv_mirror.h` is the public header |
| `mirror/test/unit/` | nine CUnit programs and their `Makefile` |
| `mirror/test/harness/` | the Python VM tests: module tests, NVMe-oF scenarios, mutants, speed ([its README](test/harness/README.md)) |
| `mirror/design/` | the design: requirements, decisions, the module, its contracts, the test plan, the model checker |
| `mirror/docs/` | the implementation's notes: `ARCHITECTURE.md` (how the code realizes the design), `DESIGN_ISSUES.md` (where the design is unclear and what the code does), `INTEGRATION_NOTES.md` (the contracts between the module's source files) |
| [app/dnv_tgt/](../app/dnv_tgt/) | `dnv_tgt.c`, the target program, and `dnv_tgt.h`, the functions its sources share; `dnv_tgt_info.c` and `dnv_tgt_probe.c`, its own RPCs; `dnvtest.c`, `dnvtest.h`, its test RPCs |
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
7. [design/IMPLEMENTATION.md](design/IMPLEMENTATION.md): the implementation, how it is tested,
   what it does not test, and notes on SPDK for a next one.

Then the code side: [mirror/docs/ARCHITECTURE.md](./docs/ARCHITECTURE.md), then
[mirror/docs/DESIGN_ISSUES.md](./docs/DESIGN_ISSUES.md). The design cites SPDK as
`spdk-26.09/<path>:<line>`; those resolve in the clone that `scripts/bootstrap.sh` makes.

## The RPCs

The module's calls, with hand-written JSON-RPC decoders (DESIGN.md section 13 has the parameters
and the status object; [python/README.md](../python/README.md) has the client):

| Call | Does |
|---|---|
| `dnv_mirror_create` | a new mirror over 1 to 3 legs that hold no mirror superblock (or with `wipe`) |
| `dnv_mirror_start` | starts a mirror from its legs' superblocks (refused when a healthy leg is missing; `force` for a forced start; `uuid` the array it expects, `min_term` the floor of the group's last forced start, `dry_run` to decide only; a refusal that wrote nothing, other than a parameter error (-32602), says `nothing written: `) |
| `dnv_mirror_stop` | orderly stop, saving the missed maps |
| `dnv_mirror_delete` | closes the legs and unregisters; writes nothing |
| `dnv_mirror_freeze` | freezes one mirror, or every mirror of a lease group and term |
| `dnv_mirror_get` | the status of one mirror or all (`fill_stop`: the last fill that stopped for want of a readable source) |
| `dnv_mirror_add_leg`, `dnv_mirror_readd_leg` | adds an empty leg; brings a known leg back (catch-up or compare) |
| `dnv_mirror_replace_leg`, `dnv_mirror_remove_leg`, `dnv_mirror_fail_leg` | membership changes (`replace_leg` takes the optional `wipe` of `add_leg`: DESIGN_ISSUES 22) |
| `dnv_mirror_set_data_regions` | answers the mirror's request for the bitmap of regions that hold data (in pieces when large) |
| `dnv_mirror_scrub` | starts or stops a scrub, or repairs regions; the product only starts scrubs and reports their mismatches, and no agent calls `repair` (decision row 157) |
| `dnv_mirror_set_options` | changes the resync rate or the leg deadline |
| `dnv_mirror_read_superblock` | reads both superblock slots of any bdev, a mirror's leg or not, without a claim, a read per slot, and answers each slot decoded, with the reason it does not decode, or as unread |

Besides the RPCs, the gate (`dnv_gate`, [gate/README.md](../gate/README.md)) reads a lease
group's state through two C calls: `dnv_mirror_lease_flag` (its three values: DESIGN_ISSUES 20)
and `dnv_mirror_lease_valid_until`, the lease's expiry, which the gate compares with the clock
when it passes an IO to its base and when the IO comes back (DESIGN_ISSUES 23).
`dnv_tgt` adds eight test RPCs (`dnvtest_io`, `dnvtest_io_status`,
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

- `make check-app`: `dnv_tgt` registers the 15 `dnv_mirror_*` RPCs, the fork's seven new lvol
  RPCs and those of dnv's other modules, it carries `dnv_mirror_lease_flag`, and the `nm` audit
  finds the fork's lvol stack in it.
- `make WITH_MIRROR=0`: links `dnv_tgt` without the module, in the same place (a later plain
  `make` links it with the module again).
- `make WITH_FORK=0 app`, or `make stage-nofork`: `dnv_tgt` with SPDK's stock lvol stack, into
  `build/nofork/`, for diagnosis only.

## Tests

**Unit tests** (build host), from the top-level folder:
`make unit-run UT="format_ut io_ut concurrency_ut dnvtest_ut lease_ut owner_ut fill_ut core_ut tgt_probe_ut"`
(or `make unit-run` for all 21 programs of the folder). Expected, all passing with no sanitizer
report:

| Program | Tests | What it tests |
|---|---|---|
| `format_ut` | 32 | the on-disk format and the start rule (a table built from the model's situations, and tests of the expected array UUID, a superblock slot that was not read, the term floor and the layout checks); what a create zeroes; the answer of `dnv_mirror_read_superblock`, each slot's reason, an unread slot and the whole JSON object |
| `io_ut` | 16 | the IO path, on SPDK's simulated threads |
| `concurrency_ut` | 13 | the IO path and the owner together, on simulated threads |
| `dnvtest_ut` | 12 | `dnv_tgt`'s test RPCs: patterns and the journal |
| `lease_ut` | 13 | the lease objects (`dnv_mirror_lease.c`, built alone): the flag's three values, the count of running mirrors, a loss against the moves, the status's pair from one read of the flag, also while a loss lands; the lease's expiry (0 at first, forward only, also from four threads at once) and a leg's contact, which completions out of order never move back |
| `owner_ut` | prints "all ok" | the owner thread, every outside function mocked; a retry of a failed superblock write never lands on the slot of the durable one |
| `fill_ut` | prints "ALL OK" | resync and fills, with fakes; the leg operations refuse a leg with an unread superblock slot, and a fill with no readable source records where it stopped |
| `core_ut` | 4 | the create (`dnv_mirror_core.c`) on SPDK's real bdev layer over RAM legs, the module's owner threads polled: the start of every leg's data area zeroed before any superblock write, natively and through the layer's emulation; a leg that fails the zeroing; a create refused before its writes writes nothing |
| `tgt_probe_ut` | 8 | `dnv_tgt`'s `dnv_tgt_probe_bdev` (`app/dnv_tgt/dnv_tgt_probe.c`, #included), its bdev calls and JSON-RPC answers faked, on simulated threads: the result, the refused params, no bdev, a failed read, a timeout and the late completion that frees the context, a second call while a read of the bdev is in flight, the io-wait queue, the shutdown answer |

**The model** (build host, pure Python): `python3 -B mirror/design/model/sbmodel.py --mutants`
(about 13 minutes and 2 GB of memory). Expected: the results stated in
[design/model/README.md](design/model/README.md). Do not run it with `--limit 0` on a small machine
(its README gives the memory the full runs need).

**VM tests** (test VM only): the harness of `test/harness/` runs real `dnv_tgt` processes. From the
top-level folder:

```
scripts/vm-run.sh mirror --repeat 1                       # 37 module tests and 8 NVMe-oF scenarios, once
scripts/vm-run.sh mirror --module-only --module-args "--only 1"
scripts/vm-run.sh mirror --nvmf-only --nvmf-args "--only primary_crash"
scripts/vm-run.sh mutants --bdev-module mirror --repeat 2 --timeout 300    # the mirror's 11 mutants, up to twice
scripts/vm-run.sh --variant release speed --reps 3        # speed, on the release build
```

Expected: with `--repeat 1`, `summary.txt` says 45 passed (module tests 37 of 37, NVMe-oF
scenarios 8 of 8), with `--repeat K` K times as many; no sanitizer report; the mutants 10 CAUGHT
and `no_epoch_drain` MISSED. A sanitizer report, a failed `assert()` in a process's log or an
unclean exit of any process fails the test, and so does a planned kill -9 or SIGSTOP of a process
that is not running ([test/harness/README.md](test/harness/README.md)). `mirror --repeat 1` is
an entry of the folder's canonical regression ([README.md](../README.md) section 4,
`scripts/regression.sh --list`), whose `mutants --repeat 2 --timeout 300` runs these 11 mutants
with the other modules'.
Speed completes (it is a measurement, not a gate; compare with DESIGN.md section 17 and
[docs/MEASURED_VALUES.md](../docs/MEASURED_VALUES.md) section 5). With 2048 hugepages, speed item
5 (`replace_copy`) ends "Cannot allocate memory" and the suite exits 1; measure that item with
`scripts/vm-run.sh --variant release speed --reps 3 --only 5 --replace-leg-mb 256`. NVMe-oF
scenario 8 (`full_stack_standin`) puts an lvol store on one mirror; in the default `dnv_tgt` that
store is the fork's, so it tests the mirror and the fork's lvol store together. The full stack
(`mirror/design/TEST_PLAN.md` 5.8) is the lab's ([../lab/README.md](../lab/README.md)).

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

A stage is recognized by its `DNV_SOURCE` file, one line that names the folder's source tree
(`tree=<id>`), the variant, the kind and the SPDK version; the harness records that line with
every result. Every entry point that starts `dnv_tgt` refuses to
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
| `no_freeze_guard` | a frozen mirror writes nothing and fails parked IO at once (11.3) |
| `no_exclude_sb` | a failed leg is excluded by a durable superblock (9.1) |
| `equalize_no_todo` | an equalize marks the region in the todo of non-healthy legs (`DESIGN_ISSUES.md` 1, 13) |
| `tombstone_first` | the removed leg's own copy comes after the remove (9.5; `DESIGN_ISSUES.md` 11) |

Expected: 10 CAUGHT, `no_epoch_drain` MISSED, which `run_mutants.py` marks expected-equivalent
([open_questions.md](../open_questions.md) B14). Module test 28, `freeze_fails_parked_writes`
(decision row 30 of [docs/DECISIONS.md](../docs/DECISIONS.md)), catches `no_freeze_guard` in
every run: writes parked on an exclusion superblock that a slow leg holds for seconds must fail at
once when the mirror freezes; the mutant leaves them parked
([test/harness/README.md](test/harness/README.md), "Mutant catchers"). Without it, only a timing
window of `deposed_primary` catches that mutant (writes parked as the lease freezes the mirror),
about one run in seven. The regression runs every mutant's catchers up to twice,
`--repeat 2`, with every module's mutants; once a mutant is caught, no further repetition of
its catchers runs.

## Open items

What is still open about the mirror is in [open_questions.md](../open_questions.md); the rows
cited here are those of [docs/DECISIONS.md](../docs/DECISIONS.md).

- [design/TEST_PLAN.md](design/TEST_PLAN.md) items 4.21-4.27 are module tests 21-27 (row 30;
  [test/harness/README.md](test/harness/README.md), "Tests 21-27"). 4.23 is tested through the
  lease's rule on held writes only (no stock bdev keeps a reset from ending), tests 25 and 27 have
  limits of their own, test 29 does not see the replace's zeroing, and the harness runs on malloc
  legs in one machine over loopback: [open_questions.md](../open_questions.md) B18. A multipath
  leg (5.7) is out of scope: a leg moves by the mirror's replace, the copy running through the
  primary (row 86). The full stack (5.8) is tested by the lab ([../lab/README.md](../lab/README.md)),
  beside the harness's stand-in.
- [mirror/docs/DESIGN_ISSUES.md](./docs/DESIGN_ISSUES.md): item 8 is an accepted cost (a failed
  write may be seen by a concurrent read and then lost; never an acknowledged one); item 10 lists
  choices the design leaves open (for example the failure time in the status is wall-clock
  milliseconds); item 13's shutdown behaviour is described in
  [design/IMPLEMENTATION.md](design/IMPLEMENTATION.md) and
  [mirror/docs/INTEGRATION_NOTES.md](./docs/INTEGRATION_NOTES.md). The three are accepted as they are
  (row 86; [open_questions.md](../open_questions.md) B13).
- The mutant `no_epoch_drain` is not caught and is judged equivalent; the drain stays in the
  design (row 86; [open_questions.md](../open_questions.md) B14).
- The lease: a new primary skips its lease wait on the evidence of clean starts (row 139); the CN
  agent stops a mirror in order only under a term it served (under another it deletes the
  mirror), and the worker starts a planned handover only once the primary reports its term
  served. A deposed primary's gates are silent from its
  lease's expiry, the send of its newest successful leg IO plus the lease, whatever its process
  does (row 141; DESIGN_ISSUES 23); its flag is set at its next lease check (DESIGN_ISSUES 21).
  An idle leg whose every probe takes more than about half the lease is failed by the lease rule
  (DESIGN_ISSUES 21, the probe bound). A freeze by name of a group's only running mirror makes a
  gate above it fail IO at once ([open_questions.md](../open_questions.md) A4). `wipe` on a replace or an add can wipe an out,
  detached member of the same mirror ([open_questions.md](../open_questions.md) A14).
- The parts around the mirror are specified by what they must provide
  ([design/CONTRACTS.md](design/CONTRACTS.md)): the concat and the gate are modules of this
  folder ([../concat/README.md](../concat/README.md), [../gate/README.md](../gate/README.md)), the
  agents are dnv's Go agents in the repository around this folder (the CN agent, `agent/cnagent`,
  drives the mirror), which the lab drives on the lane ([../lab/README.md](../lab/README.md)); the
  DN target and `bdev_nvme` are stock SPDK, set up as the contracts say (the harness's stand-ins do
  that too).
  Clone features are out of scope for the mirror ([design/REQUIREMENTS.md](design/REQUIREMENTS.md)
  section 7); clones and transfers use the blobstore's esnap clones (row 24).
- Not built (decision row 157): no durable activity log, so an unclean takeover compares every
  region that holds data, hours on a large pool ([open_questions.md](../open_questions.md) B28);
  no repair in place and no scrub repair, so a leg IO error takes the whole leg out while another
  leg of the group is healthy (never the last healthy leg), and a scrub only reports (B29); and the
  lineage rule stays too broad and too narrow (A12).
- The design does without a durable write-intent map and a floor of two in-sync legs, on purpose
  (REQUIREMENTS.md section 6): one healthy leg is enough to write, the last healthy leg is never
  failed, and membership lives on the legs' superblocks (row 96).
