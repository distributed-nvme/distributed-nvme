# Checks 1, 2 and 4: a fresh clone on the build host

Build host: an x86-64 desktop with an Ubuntu 24.04 userland (Linux Mint 22.3), kernel 7.0, gcc 13.3,
GNU Make 4.3, Python 3.12, 32 hardware threads. The clone was made with `git clone --branch
spdk-prototype-wip file://<repository>` into a neutral directory, at commit `01ded271` (the code that was
verified; the later commits change documentation only, see README.md here). `make check` and
`make lint-rpc` were run again after the documentation commit was pulled into the clone.

## Check 1: bootstrap and build, both variants

Steps of the quick start, each with its exit status and seconds (`scripts/bootstrap.sh --release --jobs 16`
cloned SPDK v26.09 from github.com and built both trees):

| Step | Command | Exit | Seconds |
|---|---|---|---|
| clone | `git clone --branch spdk-prototype-wip file://<repository>` | 0 | 2 |
| dependencies | `scripts/install-deps.sh` (prints the apt command; the packages were installed already) | 0 | 0 |
| bootstrap | `scripts/bootstrap.sh --release --jobs 16` (clone from github.com, both trees built) | 0 | 88 |
| build, debug | `make JOBS=16` | 0 | 6 |
| build, release | `make VARIANT=release JOBS=16` | 0 | 5 |
| unit tests | `make JOBS=16 unit-run` | 0 | 5 |
| static checks | `make JOBS=16 check` (first run: README.md was not committed yet, so the portability check stopped with exit 2; run again after the documentation commit was pulled: exit 0, below) | 0 | 2 |
| RPC lints | `make JOBS=16 lint-rpc` | 0 | - |
| stages | `make JOBS=16 stage`, `make VARIANT=release JOBS=16 stage` (used for checks 5-8) | 0 | - |

Both `make` and `make VARIANT=release` finished without a warning (0 lines with "warning" in the
logs of the two builds and the two `make stage` runs); the guard and the nm audit ran in both and were
clean.

## Check 2: unit tests (debug, ASan + UBSan)

```
unit tests, debug (SPDK_DIR=spdk-26.09, BUILD_DIR=build)
  program          result   tests  passed  failed   asserts  sanitizer  seconds  expected
  blob_ut          PASS       805     805       0    246888          0        3  805 tests
  lvol_ut          PASS        55      55       0      2370          0        0  55 tests
  vbdev_lvol_ut    PASS        58      58       0      4000          0        0  58 tests
  concurrency_ut   PASS        13      13       0      2037          0        0  13 tests
  dnvtest_ut       PASS        12      12       0      3253          0        0  12 tests
  fill_ut          PASS         -       -       -         -          0        1  "all ok"
  format_ut        PASS        22      22       0      2913          0        0  22 tests
  io_ut            PASS        16      16       0       480          0        0  16 tests
  owner_ut         PASS         -       -       -         -          0        0  "all ok"
all 9 unit-test programs passed (logs: unit-logs)
```

## Check 4: static checks

`make check`:

```
== portability (plan 7.6)
check_portable: self-test passed
check_portable: 365 files; 208 Markdown links, 835 path tokens, 1321 spdk-26.09 citations checked; 0 findings
== citations: mirror/design/CITATIONS.md against spdk-26.09
130 citation rows, 150 inline references, 0 problems
== generated RPC header: regenerated, SHA-256 against RPC_AUTOGEN_SHA256
build/gen/spdk_internal/rpc_autogen.h: SHA-256 6c0a90ab37786985e67614b224aadc769e4f913d7579ea3f8b0e2406eb37dc9a, regenerated identically
== guard: no stock copy of a fork file (plan 5.6)
guard: fork objects: clean (7 .d file(s), 197 dependencies, 13 of them fork files)
guard: spdk_tgt: clean (1 .d file(s), 17 dependencies, 0 of them fork files)
guard: nvmf_tgt: clean (1 .d file(s), 17 dependencies, 0 of them fork files)
guard: bdevperf: clean (1 .d file(s), 34 dependencies, 0 of them fork files)
guard: bdev_svc: clean (1 .d file(s), 17 dependencies, 0 of them fork files)
guard: esnap: clean (1 .d file(s), 67 dependencies, 8 of them fork files)
guard: blob_ut: clean (1 .d file(s), 43 dependencies, 8 of them fork files)
guard: lvol_ut: clean (1 .d file(s), 38 dependencies, 5 of them fork files)
guard: vbdev_lvol_ut: clean (1 .d file(s), 41 dependencies, 6 of them fork files)
guard: mirror module, dnv_tgt, mirror unit tests: clean (21 .d file(s), 549 dependencies, 0 of them fork files)
== guard, negative control: SPDK's own lib/blob/zeroes.c, compiled in place, must be refused
guard: negative control: FAILED: 3 stock file(s) that the fork replaces
the guard fires, as it must
== nm audit (plan 5.9)
bin/dnv_tgt: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
spdk/spdk_tgt/spdk_tgt: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
spdk/nvmf_tgt/nvmf_tgt: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
spdk/bdevperf/bdevperf: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
spdk/bdev_svc/bdev_svc: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
spdk/esnap/esnap: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
mutants/dnv_tgt_any_start: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
mutants/dnv_tgt_early_ack: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
mutants/dnv_tgt_equalize_no_todo: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
mutants/dnv_tgt_no_anchor: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
mutants/dnv_tgt_no_epoch_drain: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
mutants/dnv_tgt_no_equalize: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
mutants/dnv_tgt_no_exclude_sb: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
mutants/dnv_tgt_no_freeze_guard: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
mutants/dnv_tgt_no_todo_mark: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
mutants/dnv_tgt_start_retry: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
mutants/dnv_tgt_tombstone_first: fork lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=1)
== nm audit, negative control: SPDK's own spdk_tgt is stock
spdk-26.09/build/bin/spdk_tgt: stock lvol stack (spdk_bs_init=1 spdk_bs_set_abandoned=0)
spdk-26.09/build/bin/spdk_tgt: FAIL: expected the fork lvol stack, found spdk_bs_init=1 spdk_bs_set_abandoned=0
the audit refuses it as a fork build, as it must
make check: all checks passed
```

`make lint-rpc`:

```
lint-rpc: overlay build/lint-rpc/overlay
lint-rpc: genrpc.py --rpcs (SPDK's lints, then the decoders)
  lints pass; header build/lint-rpc/rpc_autogen.h, SHA-256 6c0a90ab37786985e67614b224aadc769e4f913d7579ea3f8b0e2406eb37dc9a
lint-rpc: genrpc.py --doc (SPDK's lints, then the documentation with its examples)
  lints pass; documentation build/lint-rpc/jsonrpc.md (15106 lines)
  the fork's schema has 300 RPC methods
lint-rpc: the overlay's header is identical to build/gen/spdk_internal/rpc_autogen.h
lint-rpc: ok
```

`python3 -B mirror/design/model/sbmodel.py --mutants` (the mirror's model checker): output identical, line
for line and ignoring the timings, to the recorded `docs/evidence/mirror/model/mutants.log`.

```
	Elapsed (wall clock) time (h:mm:ss or m:ss): 14:02.27
	Maximum resident set size (kbytes): 1973092
== the design's rules ==
two-legs               design               state limit reached after 20000001 states (175.0s)
three-legs             design               state limit reached after 20000001 states (174.9s)
three-legs-two-takeovers design               state limit reached after 20000001 states (253.9s)
two-legs-takeovers     design               ok: 1399708 states, 3990712 transitions, 104510 starts (10272 with a leg down), 86575 refused-start states, 103748 reads by later primaries (15.3s)
one-leg-replaced       design               ok: 394081 states, 956438 transitions, 10876 starts (2714 with a leg down), 9931 refused-start states, 22494 reads by later primaries (3.7s)
two-legs-one-replaced  design               ok: 7105758 states, 18948850 transitions, 178176 starts (63032 with a leg down), 231611 refused-start states, 490651 reads by later primaries (68.1s)
== mutants (each breaks one rule) ==
-- any-start: start from whatever fenced legs call themselves healthy (no check that every leg the newest superblock names is present)
two-legs               any-start            VIOLATION after 408 states (0.0s): I3: t2 has started but older t1 can still reach L1 of its healthy set
three-legs             any-start            VIOLATION after 772 states (0.0s): I3: t2 has started but older t1 can still reach L1 of its healthy set
-- quorum-start: start from any n-m+1 fenced legs, dropping missing healthy legs (the floor rule, used without a floor or grant)
two-legs               quorum-start         VIOLATION after 408 states (0.0s): I3: t2 has started but older t1 can still reach L1 of its healthy set
three-legs             quorum-start         VIOLATION after 4419 states (0.1s): I3: t2 has started but older t1 can still reach L2 of its healthy set
-- single-swap: replace in one superblock write (new leg in, old leg out), written to the new healthy set only
one-leg-replaced       single-swap          VIOLATION after 3780 states (0.1s): I3: t2 has started but older t1 can still reach L0 of its healthy set
two-legs-one-replaced  single-swap          VIOLATION after 23612 states (0.5s): I3: t2 has started but older t1 can still reach L0 of its healthy set
-- early-ack: acknowledge a write that failed on a leg before the new superblock is on the remaining healthy legs
two-legs               early-ack            VIOLATION after 2014 states (0.0s): A1: t1 acknowledged w1, which is missing from L0 of t2's healthy set
three-legs             early-ack            VIOLATION after 15071 states (0.3s): A1: t1 acknowledged w1, which is missing from L1 of t2's healthy set
-- no-equalize: after an unclean start, serve reads without first making the healthy legs equal
two-legs               no-equalize          VIOLATION after 58823 states (1.6s): P2: t2 read from L0 lost write(s) {1} that an earlier read returned
three-legs             no-equalize          VIOLATION after 177467 states (4.9s): P2: t2 read from L0 lost write(s) {1} that an earlier read returned
-- no-fence: start without fencing: the DN admits every primary
two-legs               no-fence             VIOLATION after 396 states (0.0s): I3: t2 has started but older t1 can still reach L0 of its healthy set
three-legs             no-fence             VIOLATION after 1705 states (0.0s): I3: t2 has started but older t1 can still reach L0 of its healthy set
-- remove-no-tombstone: remove a leg without writing a 'removed' superblock to it
one-leg-replaced       remove-no-tombstone  ok: 329198 states, 816249 transitions, 9773 starts (2446 with a leg down), 8758 refused-start states, 19225 reads by later primaries (5.5s)
two-legs-one-replaced  remove-no-tombstone  state limit reached after 3000001 states (64.9s)
-- copy-during-write: copy a re-added leg while a write issued before it joined is still in flight
two-legs               copy-during-write    VIOLATION after 151058 states (3.2s): P1: t1 read from L0 misses acknowledged write(s) {1}
three-legs             copy-during-write    VIOLATION after 739958 states (23.4s): P1: t1 read from L0 misses acknowledged write(s) {1}
-- no-anchor: when the superblock that adds a leg fails on every leg of the previous healthy set, keep the new leg as the only healthy leg
two-legs               no-anchor            VIOLATION after 1066593 states (34.1s): A1: t1 acknowledged w1, which is missing from L1 of t2's healthy set
one-leg-replaced       no-anchor            VIOLATION after 27251 states (0.4s): A1: t1 acknowledged w1, which is missing from L0 of t2's healthy set
-- start-retry: when the first superblock of a start fails on a leg, retry the start without that leg
two-legs-takeovers     start-retry          VIOLATION after 584790 states (12.4s): I3: t3 has started but older t2 can still reach L0 of its healthy set
```
