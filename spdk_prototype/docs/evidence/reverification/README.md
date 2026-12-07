# Re-verification of the repackaged folder (2026-12-07)

The eleven checks below were run after this folder was assembled, on the code that is committed here.
They repeat the two prototypes' earlier results (the summaries in [../blobstore/](../blobstore/) and
[../mirror/](../mirror/)) from a fresh clone, plus new configurations: one `dnv_tgt` that holds both the
forked lvol stack and `dnv_mirror`, sanitizers on the blobstore functional suite, one configure flag set
for both SPDK trees, and the `x86-64-v3` CPU baseline. Small text only; the bulk logs stayed on the
build host.

## What was verified

- The functional checks (5-8) ran from stages built in a fresh clone at the commit whose
  `spdk_prototype` tree is `c357a650b9b4b43058e73b793c803f910a739de1` (the commit "background digest of
  main" on this branch; each `summary.txt` names that tree). The commits after it add documentation
  only: `README.md`, `blobstore/README.md`, `mirror/README.md`, `docs/HISTORY.md` and this folder.
- The branch tip that the whole matrix verified has the repository tree
  `a63a916eca64e0a1747296ca5aa0fd9f73d63e3e`; folding the fix-up commits kept that tree and kept the 31
  import and replay commits unchanged (check 3 was run again on the folded branch).
- Build host: an x86-64 desktop with an Ubuntu 24.04 userland, kernel 7.0, gcc 13.3, GNU Make 4.3,
  Python 3.12. Containers: `ubuntu:24.04` (gcc 13.3, make 4.3) and `ubuntu:26.04` (gcc 15.2, make 4.4.1).
- Test VMs (reached by ssh; no SPDK program ran anywhere else): both Ubuntu 26.04.1, kernel 7.0.0, glibc
  2.43, GNU coreutils `dd`. The blobstore VM: 8 vCPUs, 30 GiB, 4096 hugepages of 2 MiB (checks 5-7, 10).
  The mirror VM: 4 vCPUs, 15 GiB, 2048 hugepages (checks 8, 10).

## Results

| # | Check | Result | Summary |
|---|---|---|---|
| 1 | Fresh clone: bootstrap both SPDK trees from github.com, `make` debug and release | PASS: both builds without a warning, guard and nm audit clean | [c01-c04-build-host.md](c01-c04-build-host.md) |
| 2 | Unit tests (debug, ASan + UBSan) | PASS: `blob_ut` 805, `lvol_ut` 55, `vbdev_lvol_ut` 58, the mirror's six programs (13 / 12 / 22 / 16 tests, two "all ok"), 0 sanitizer reports | [c01-c04-build-host.md](c01-c04-build-host.md) |
| 3 | Identity: import = v26.09, each replayed commit = its source (tree, author, date, message, trailer), 65 files / 17 executable, the fork unchanged since the replay, every verbatim import = its source by blob id and mode | PASS | [c03-identity.txt](c03-identity.txt) |
| 4 | `make check`, `make lint-rpc`, the mirror's model checker with its mutants | PASS: 0 portability findings, 130 of 130 citations, header checksum equal, guard and audit with their negative controls; SPDK's RPC lints pass; model output identical to the recorded one | [c01-c04-build-host.md](c01-c04-build-host.md) |
| 5 | F-suite on `dnv_tgt` (dnv stage), debug with sanitizers (`ROUNDS=5`) and release (`ROUNDS=30`) | PASS: 37 of 37 cases PASS on each, 0 sanitizer report lines | [debug](vm/c05-fsuite-debug.summary.txt), [release](vm/c05-fsuite-release.summary.txt) |
| 6 | Stock baseline: the phase-1 tests on stock binaries (debug, sanitizers) | PASS: the 14 cases recorded as FAIL fail and the 9 recorded as PASS pass, by name | [summary](vm/c06-stock-baseline.summary.txt) |
| 7 | SPDK's own four suites with the fork-linked programs, debug and release | PASS: each exits 0; `END TEST` lines 70, 0, 0, 2 | [debug](vm/c07-spdk-suites-debug.summary.txt), [release](vm/c07-spdk-suites-release.summary.txt) |
| 8 | Mirror on `dnv_tgt` (fork lvol inside): `run_all.sh --repeat 2`, the mutants, speed (release) | PASS, with one deviation (below): module 40 of 40, NVMe-oF 16 of 16 (with the fork's lvol store on a mirror), 0 sanitizer reports; mutants 10 CAUGHT and `no_epoch_drain` MISSED over 20 repetitions; speed completes, numbers next to the recorded ones | [mirror](vm/c08-mirror.summary.txt), [mutants x2](vm/c08-mutants-repeat2.summary.txt), [mutants x20](vm/c08-mutants-repeat20.summary.txt), [speed](vm/c08-speed-release.summary.txt), [speed item 5](vm/c08-speed-release-item5.summary.txt) |
| 9 | Clean containers `ubuntu:24.04` and `ubuntu:26.04`: clone, documented dependencies, bootstrap, `make`, `make unit-run`, `make check` | PASS in both | [c09-containers.md](c09-containers.md) |
| 10 | The containers' stages on the VMs: preflight, `smoke`, `bsinspect_selftest`, mirror module test 1, NVMe-oF `primary_crash` | PASS for both container builds; `ldd` on the VMs found every library (gcc 13 and gcc 15 sanitizer runtimes shipped in the stages) | `vm/c10-*.summary.txt` |
| 11 | Fresh eyes: an agent with only a clone answers the ten questions of the folder's purpose and follows the quick start | PASS: 10 of 10 answers correct, the quick start worked in a clean container; the 9 real stumbles were fixed in the documents and re-asked (all correct) | [c11-fresh-eyes.md](c11-fresh-eyes.md) |

## The deviation in check 8: how often the mutants ran

The mutant `no_freeze_guard` (a frozen mirror still writes to its legs) is caught only by a timing
window in the NVMe-oF scenario `deposed_primary`: the test fails when writes are parked at the moment
the lease freezes the mirror. Its own prediction says "deposed_primary may catch it". The recorded run
(`run_mutants.py --repeat 2`) caught it in 1 of 2 runs. In the trials before the re-verification it was
missed in 8 of 8 runs, also with the mirror worktree's own old binary (so the repackaging is not the
cause); a run of 20 repetitions caught it 3 times, with the same failure as recorded ("the load did
not stop: IO stuck in flight"). It is caught in roughly one run in seven.

The plan gave no repetition count. The re-verification therefore ran both: the recorded options
(`--repeat 2 --timeout 300`: 9 caught, `no_freeze_guard` missed, VERDICT FAIL) and 20 repetitions
(`--repeat 20 --timeout 300`: all 10 caught, `no_freeze_guard` by `deposed_primary` in repetition 5,
and `no_epoch_drain`, the mutant judged equivalent, missed in all 20). More repetitions can only make a
mutant easier to catch, and they make the expectation for `no_epoch_drain` stricter. Check 8 is judged
on the 20-repetition run; the owner may decide otherwise.

## Speed (release build, mirror VM; a measurement, not a gate)

| Item | Recorded | Now |
|---|---|---|
| 1 resync compare, 2 legs / 3 legs per leg, 4 mirrors aggregate | 13.3 / 8.2 / 17.3 GB/s | 13263 / 8166 / 17301 MiB/s |
| 2 read of an unverified region, p50 | 7.98 ms (RPC resolution) | 7.98 ms |
| 3 silent DN to exclusion: under load; idle median / max | 3.08 s; 4.1 / 5.45 s | 3.08 s; 3.98 / 5.44 s |
| 4 promotion: re-add to healthy | 16 ms | 16.1 ms |
| 5 replace copy through the primary (256 MiB legs) | 2.1 GB/s, steady 2.9 GB/s | 2424 MiB/s, steady 2831 MiB/s |
| 6 qd32 writes: 1-leg mirror / 2-leg mirror | 996 / 652 kIOPS | 1014 / 695 kIOPS |

Item 5 with the default leg size ends "Cannot allocate memory" on a VM with 2048 hugepages, as in the
recorded run, so that run exits 1; the item was measured with `--only 5 --replace-leg-mb 256`, as the
recorded run was. No item is more than twice as slow as recorded.
