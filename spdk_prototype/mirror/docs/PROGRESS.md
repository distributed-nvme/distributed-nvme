# dnv_mirror implementation progress

> Carried 2026-12-06 from the mirror's worktree; paths rewritten mechanically to this folder's
> layout, nothing else changed (labels: the note atop [ARCHITECTURE.md](ARCHITECTURE.md)). SPDK paths
> without a prefix mean SPDK's own tree. Superseded by README.md: "How to build and run" (marked).

Resume point for this work. Brief: `IMPLEMENTATION_BRIEF.md` (local only, not in the repo). Design
(read-only): `mirror/design/`.
Implementation choices: `ARCHITECTURE.md`. Design gaps and readings:
`DESIGN_ISSUES.md`.

Rules kept: nothing written under `<project-root>/`;
git read-only in this worktree (all work uncommitted); SPDK processes only
on the VM (<test-vm>); unit tests on the desktop.

## Status (2026-12-06)

| Phase | State |
|---|---|
| Read the design | done |
| Model run (`sbmodel.py --mutants`) | done, matches mirror/design/model/README.md (below) |
| SPDK v26.09 clone + debug/ASan/UBSan build (`spdk-26.09/`) | done |
| Architecture + shared headers | done (`ARCHITECTURE.md`, `mirror/module/*.h`) |
| Module implementation (8 parallel agents + integrator) | done, builds `-Werror` (`INTEGRATION_NOTES.md`) |
| Build system, `dnv_tgt` test app, `dnvtest` IO/checker RPCs | done |
| Unit tests (desktop, ASan/UBSan) | 6 programs pass: format_ut 22 tests/2913 asserts, io_ut 16/480, concurrency_ut 13/2037 (real io.c+owner.c on SPDK simulated threads), dnvtest_ut 12/3253, owner_ut 19 groups, fill_ut 39 scenarios |
| Module tests (VM, one process, TEST_PLAN 4.1-4.15 + 5 more) | 20 tests; see "Final run" |
| NVMe-oF tests (VM, TEST_PLAN 5.1-5.7, 5.8 stand-in) | 8 scenarios; see "Final run" |
| Code review against the design (6 dimensions, verified) | done: 28 findings, 27 confirmed (`mirror/docs/review/review1.json`) |
| Fix round 1 (6 fixers + integrator) | done: all 27 confirmed findings fixed (`mirror/docs/review/fix1.json`, INTEGRATION_NOTES "Fix round 1") |
| Second VM run (fixed build) | module 18/18, NVMe-oF 7/7 PASS; 3x repeat: 54/54 and 21/21 PASS |
| Mutant builds (do the tests catch a broken mirror?) | 10 of 11 caught, 1 equivalent (below) |
| Speed measurements (DESIGN 17) | done with a release build (below) |
| Removed leg's own copy after durable (DESIGN_ISSUES 11) | done in fix round 1 |
| Full-stack stand-in (lvol store on a mirror, crash, takeover) | done, PASS (below) |
| Final run of every suite, 2 reps | module 40/40, NVMe-oF 16/16 PASS, no sanitizer report |

## Test results

### Final run (current tree, debug + ASan + UBSan, 2 reps; `docs/evidence/mirror/vm/final_*`)

Module tests 20 × 2 = 40/40 PASS; NVMe-oF scenarios 8 × 2 = 16/16 PASS
(including the full-stack stand-in). No ASan/UBSan/LeakSanitizer report in
any process log. All VM results are copied to `results/vm/` (local only, not in the repo) on the desktop.

### First VM run (2026-12-06, debug + ASan + UBSan, `results/vm/mod1*` (local only, not in the repo), `results/vm/nvmf1*` (local only, not in the repo) on the VM)

Module tests (one `dnv_tgt`, malloc legs under error bdevs), 15/15 PASS:
write failure on one leg, on every leg, read failure, held IO past the
deadline, re-add with map, re-add without map and add, replace (completes,
Y failing rolls back, deadline rolls back), remove, unclean start, orderly
stop and clean start (with the reasons to ignore saved maps), refused and
forced start, freeze, lease loss, scrub, load with random faults (820k IOs,
18 faults, 0 violations, journal verify 8192/8192 ok, legs equal).

NVMe-oF scenarios (3 DN processes, 2 primaries, TCP on loopback), 7/7 PASS:
- primary crash: kill -9 during a load; p2 fences, starts (term 2),
  resync narrowed to 32 regions, waits 10.8 s for the gate; verify 8192
  blocks ok, 0 lost, 0 back in time; legs equal after the resync.
- takeover with a DN down: start refused naming the missing leg UUID;
  passes once the DN is back.
- silent DN (nft drop): leg excluded 3.13 s after the drop (deadline 3 s),
  load went on (546k IOs, 0 violations), RPC latency max 9 ms; catch-up
  after restore; legs equal.
- stuck write: write with a part held on dn2 completed after 2.03 s
  (deadline 2 s); dn2 refused 5 reconnects while the write was held (G2);
  after release + re-add the legs are equal.
- deposed primary: p1 froze 10.24 s after the fence began (lease 10 s);
  p2 started from the newest superblock; verify ok.
- planned handover: clean start on p2, no resync, out leg with 3 missed
  regions from the saved map, catch-up.
- replace across DNs under load: verify ok.
No sanitizer report in any log.

Repeat run of the same build: module tests 45/45 PASS (3 reps), NVMe-oF
21/21 PASS (3 reps).

### Second VM run, after fix round 1 (`results/vm/mod2*` (local only, not in the repo), `results/vm/nvmf2*` (local only, not in the repo))

Module tests 18/18 PASS, including three new ones:
- 16 start superblock failure (F14): the start superblock fails on EE_M1, the
  start fails and registers nothing, EE_M1 keeps its older superblock, a
  second start passes.
- 17 anchor rule (F13): with EE_M0 failing every write, the re-added EE_M1 is
  never promoted, the writer goes stuck and the mirror freezes; a start from
  [EE_M1] alone is refused (EE_M0 missing).
- 18 superblock targets: every change kind read back from every leg with a
  Python superblock decoder (create, exclusion to H − F only, add to H + X,
  start, source change, remove + tombstone, orderly stop).
Load with faults now mixes Write Zeroes and Unmap: 973k IOs (49k WZ, 49k
Unmap), 0 violations, journal verify 8192/8192 ok, 0 journal violations.

NVMe-oF 7/7 PASS. The primary-crash test now reads every block on p2 while
31 of 32 regions are still unverified (equalizes went 1 → 32 on demand), and
again after the resync, recording what it read: 0 lost, 0 back in time, 0
journal violations, both times.

### Mutants (`make mutants`, `mirror/test/harness/run_mutants.py`, `docs/evidence/mirror/vm/mutants1` on the VM)

Each mutant is one `#ifdef DNV_MUTANT_<NAME>` in the module that breaks one
rule (the default build is unchanged); its catcher tests ran twice against
the mutant binary.

| Mutant | Rule it breaks | Result |
|---|---|---|
| no_equalize | reads wait for equalize (8.3) | CAUGHT (unclean_start, primary_crash) |
| early_ack | ack only after the exclusion is durable (5.2) | first MISSED (exclusion lands in µs on malloc legs); CAUGHT by new test 19 (delay bdev under the surviving leg: the mutant acked after 0.404 s < 1.8 × 400 ms) |
| no_anchor | anchor rule (6.4) | CAUGHT (anchor_rule) |
| start_retry | a start is all or nothing (7.2) | CAUGHT (start_superblock_failure) |
| any_start | the start rule (7.2 step 4) | CAUGHT (takeover_dn_down, refused_and_forced_start) |
| no_todo_mark | writes mark out legs' maps (5.2 step 4) | CAUGHT (readd_with_map; load_with_faults saw 8877 violations) |
| no_epoch_drain | epoch drain before a fill (9.2) | MISSED, judged equivalent here (per-region COPY barrier drains writes; todo published before the filling bit) |
| no_freeze_guard | a frozen mirror writes nothing (11.3) | CAUGHT (deposed_primary) |
| no_exclude_sb | exclusion superblock (9.1) | CAUGHT (write_failure_one_leg, superblock_targets) |
| equalize_no_todo | DESIGN_ISSUES 1/13 | first MISSED; CAUGHT by new test 20 (region equalized while a differing leg is out: its missed map stays empty) |
| tombstone_first | DESIGN_ISSUES 11 | CAUGHT (superblock_targets) |

### Speed (DESIGN 17), release build (`build-rel/`, no debug, no sanitizers), VM with 4 vCPU

`mirror/test/harness/test_speed.py --binary build-rel/bin/dnv_tgt --reps 3`
(`docs/evidence/mirror/vm/speed_rel*.out` on the VM). Caveats: one VM, TCP over
loopback, malloc legs; items 1, 2, 4, 6 run in one process with local legs,
so they measure the module's CPU cost, not a network or a drive.

| Item | Result |
|---|---|
| 1 resync compare rate, local legs | 2 legs 13.3 GB/s per leg; 3 legs 8.2 GB/s per leg; 4 mirrors at once 17.3 GB/s aggregate (memory/CPU bound; not measured over NVMe-oF) |
| 2 read of an unverified region | no difference visible: p50 7.98 ms both, which is SPDK's RPC round trip (4 ms RPC poll); the equalize of a 1 MiB local region is below that resolution |
| 3 silent DN to exclusion (deadline 3 s, lease 10 s) | under load 3.08 s median/max; idle (found by the lease probe) 4.1 s median, 5.45 s max; margin to the lease ≥ 4.5 s |
| 4 promotion pause | no write round trip above baseline (max 8.1 ms vs baseline max 8.2 ms, same RPC resolution); re-add to healthy 16 ms |
| 5 replace copy through the primary (NVMe-oF, 256 MiB legs) | 2.1 GB/s from the call to healthy, 2.9 GB/s steady |
| 6 barrier and bookkeeping cost on the IO path (qd 32, 4 KiB) | 1-leg mirror vs malloc: +0.04 to +0.07 µs per IO; 2-leg mirror writes 652 kIOPS vs 996 kIOPS for 1 leg (two leg writes per IO); dnvtest pattern generation caps all IOPS near 1 M |

### Full-stack stand-in, TEST_PLAN 5.8 (`test_nvmf.py --only full_stack_standin`, `results/vm/fs1` (local only, not in the repo))

Stand-in for the parts that are out of scope: a stock SPDK 26.09 lvol store
directly on one mirror (no concat, no gate, no zero-on-allocate, no
used-cluster call, so the agent stand-in gives a data bitmap naming every
region). p1 creates the store (1 MiB clusters = regions) and two thin
lvols, runs a journaled load on one and allocating writes on the other, and
is killed 4.7 ms after sending 8 more allocating writes. p2 fences, starts
the mirror with a slow resync and loads the store with `bdev_examine`
(blobstore recovery): lvols registered 64 ms after the start call, with 508
of 511 regions still unverified and the store's load reads equalized on
demand. lv2 kept its 100 acknowledged allocations (+1 of the 8 in flight).
Both lvols verified (recording reads) during and after the resync: 0 lost,
0 back in time, 0 journal violations; legs equal byte for byte over all 511
regions. Not covered: concat growth, the gate, zero-on-allocate and the
used-cluster bitmap (CONTRACTS 1-2, 6), several mirrors under one store, the
second-write-into-a-new-cluster race of stock SPDK (CONTRACTS 1.3; avoided on
purpose), and an orderly handover with a store (stock SPDK cannot unload a
store without deleting it).

## Environment

- Desktop: Ubuntu 24.04 userspace, gcc 13.3, kernel 7.0; SPDK cloned at tag
  `v26.09` (26.09.0) with submodules into `spdk-26.09/`, configured
  `--enable-debug --enable-asan --enable-ubsan` with vhost, virtio, rdma,
  crypto, fsdev, iscsi initiator, ocf, uring, vfio-user, xnvme, idxd, ublk
  off. Build log `logs/build-spdk.log` (local only, not in the repo).
- VM: Ubuntu 26.04, kernel 7.0, 4 vCPU, 15 GB, sudo works, no gcc (binaries
  are built on the desktop; glibc 2.43 on the VM runs the desktop's 2.39
  binaries). ASan runtime to be copied from the desktop.

## Model

`python3 -B .../model/sbmodel.py --mutants`, 2026-12-06, 13 min 05 s, peak
RSS 1.97 GB (`docs/evidence/mirror/model/mutants.log`):
- design rules: `two-legs-takeovers` ok (1,399,708 states),
  `one-leg-replaced` ok (394,081), `two-legs-one-replaced` ok (7,105,758);
  `two-legs`, `three-legs`, `three-legs-two-takeovers` reached the default
  20 M state limit with no violation (their full runs are in
  mirror/design/model/README.md).
- every safety mutant caught at the same state counts as mirror/design/model/README.md
  (any-start 408/772, quorum-start 408/4419, single-swap 3780/23612,
  early-ack 2014/15071, no-equalize 58823/177467, no-fence 396/1705,
  copy-during-write 151058/739958, no-anchor 1066593/27251, start-retry
  584790); `remove-no-tombstone` passes as expected.

## Open problems and what was not tested

- **Not tested:** a multipath leg (TEST_PLAN 5.7; needs a namespace shared
  by two DNs); the production concat, gate, agents and blobstore changes
  (out of scope; only the stand-ins above); real NVMe drives and a real
  network (everything ran on one VM over TCP loopback with malloc legs);
  speed on real hardware (DESIGN 17 numbers above are from the VM).
- **Equivalent mutant:** removing the epoch drain before a fill
  (`no_epoch_drain`) is not caught, and is judged harmless in this
  implementation: the fill's per-region COPY barrier drains every write of a
  region before it is copied, and the todo bitmap is published before the
  filling bit. The drain stays, as designed.
- **Relies on bdev_nvme:** a leg reset that never completes would hold a
  probe, a tombstone write, teardown or shutdown; the lease now freezes a
  mirror whose superblock write hangs (DESIGN_ISSUES 17), but the process
  cannot finish tearing that leg down until bdev_nvme ends the reset
  (`ctrlr_loss_timeout_sec`, CONTRACTS 4).
- **Accepted, as designed:** a write that failed on every healthy leg may be
  seen by a concurrent read and later lost by the equalize (DESIGN_ISSUES 8).
- **Timing resolution:** the read-of-unverified-region cost and the
  promotion pause were measured through SPDK's RPC round trip (~8 ms), so
  they only show "below 8 ms"; an in-process timer would be needed for finer
  numbers.
- **Design documents to update (read-only here):** CONTRACTS 5 / DESIGN 7.4
  should say a forced start takes a fresh term (DESIGN_ISSUES 15); DESIGN
  6.3 / 9.5 should say the removed leg's own copy is written after the
  remove superblock is durable (DESIGN_ISSUES 11); the other readings are in
  `DESIGN_ISSUES.md` 1-18.

## How to build and run

Superseded by README.md (this section describes the layout before the repackaging).

Desktop (`<mirror-worktree>`): `make -j8` (module, `dnv_tgt`,
unit tests; debug + ASan + UBSan against `spdk-26.09/`), `make unit-run`,
`make check-app`, `make mutants`, release build
`make SPDK_DIR=spdk-26.09-rel BUILD_DIR=build-rel module app`. Then
`mirror/test/harness/vm_setup.sh` (and rsync `build-rel/bin` if needed).
VM (`mirror/test/harness`):
`python3 -B test_module.py`, `python3 -B test_nvmf.py`,
`python3 -B run_mutants.py`, `python3 -B test_speed.py --binary
build-rel/bin/dnv_tgt`, or `run_all.sh`.
Results land in `results/vm/` (local only, not in the repo) on the VM. `.gitignore` keeps the SPDK clones,
build folders, results and logs out of git; nothing was committed.
