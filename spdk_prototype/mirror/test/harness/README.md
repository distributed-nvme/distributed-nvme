# dnv_mirror VM test harness

Python 3 (standard library only) and bash scripts that run the module tests
([`TEST_PLAN.md`](../../design/TEST_PLAN.md) section 4), the NVMe-oF/TCP
scenarios (`TEST_PLAN.md` section 5), the module mutants and the speed
measurements against real `dnv_tgt` processes on a test VM.

SPDK runs only on a dedicated test VM reached by ssh, never on a build host.
Everything is built on the build host, assembled into a **dnv stage** (a
directory shaped like an SPDK tree, with this harness under `dnv/`) and
copied to the VM; the harness runs there from the stage. Every entry point
that starts `dnv_tgt` (`run_all.sh`, the four Python programs through
`common.ensure_root()`, and `spdk_proc.SpdkProc.start()`) refuses to run
unless the marker file `/etc/dnv-test-vm` exists. The marker is written by
[`scripts/vm-setup.sh`](../../../scripts/vm-setup.sh) when it prepares a VM.

## Files

| File | What it is |
|---|---|
| `run_all.sh` | Run **on the VM**: module tests, then NVMe-oF scenarios; prints where the results go (`<results>/<timestamp>/`) and a summary table at the end. |
| `test_module.py` | Module tests 1-20 in one `dnv_tgt` (malloc legs under error bdevs; test 19 puts one leg under a delay bdev): 1-15 are `TEST_PLAN.md` 4; 16-18 were added after the design review; 19-20 catch two mutants that 1-18 missed (below). |
| `test_nvmf.py` | NVMe-oF scenarios 1-8 with DN target processes and two primaries (8 = full-stack stand-in: an lvol store on one mirror, options `--fs-*`; see "Known limits"). |
| `test_speed.py` | Speed measurements of [`DESIGN.md`](../../design/DESIGN.md) 17 (`TEST_PLAN.md` 5.9), items 1-6 (below); numbers in `<results>/speed_<timestamp>/speed.json`. Not part of `run_all.sh`. |
| `run_mutants.py` | Runs each module mutant (`make mutants`: `dnv_tgt_<name>` in the mutants folder) against its catcher tests, one fresh suite process per run; verdict CAUGHT / MISSED / ERROR per mutant; a mutant marked expected-equivalent (`no_epoch_drain`) may be MISSED without failing the run. `--list` shows the catchers and the predictions. |
| `spdk_proc.py` | Starts/stops `dnv_tgt` (core mask, socket `/var/tmp/dnv_<name>.sock`, hugepage MB, `--wait-for-rpc`, log file, ASan/UBSan environment), kill -9 or SIGTERM, scans logs for sanitizer reports. |
| `agent.py` | Stand-in for the contracts ([`CONTRACTS.md`](../../design/CONTRACTS.md) 3-5): DN setup and fence, primary bdev_nvme settings, start with refusal parsing, gate wait, data bitmap answers, re-add. |
| `checker.py` | Data checks with dnv_tgt's `dnvtest_*` RPCs: pattern writes/reads, leg comparison, loads with a journal (reads, writes, Write Zeroes, Unmap), journal verify. |
| `sbdecode.py` | Decodes a superblock slot (`DESIGN.md` 3.2, CRC32C in pure Python) and picks a leg's superblock from its first 8 KiB, read with `dnvtest_read_raw`; `python3 -B sbdecode.py --selftest`, or `sbdecode.py FILE` to decode a dump. |
| `common.py` | Paths (below), the test-VM marker check, logging, waits with timeouts, PASS/FAIL records, status helpers; `python3 -B common.py summarize <dir>` prints a results table, `python3 -B common.py paths` prints the derived paths. |

The JSON-RPC client the harness uses is `python/dnv_rpc.py`
([`python/README.md`](../../../python/README.md)). The harness never calls
SPDK's `rpc.py`.

## Paths

Every path is derived from the harness's own location. The same code runs
in two layouts; a stage is recognized by the file `DNV_SOURCE` in the
directory above the dnv root. Environment variables override the pieces
that live elsewhere in a stage, and win over both layouts. The VM-side
wrapper that `scripts/vm-run.sh` goes through sets them when it runs the
harness from a stage.

`<root>` is the repository folder (the one with the top-level `README.md`),
`<stage>` a stage directory on the VM.

| Piece | Repository layout | Stage layout | Override |
|---|---|---|---|
| harness | `<root>/mirror/test/harness/` | `<stage>/dnv/mirror/test/harness/` | - |
| dnv root | `<root>` | `<stage>/dnv` | - |
| `dnv_rpc.py` | `<root>/python/` | `<stage>/dnv/python/` | - |
| `dnv_tgt` | `<root>/build/bin/dnv_tgt` | `<stage>/build/bin/dnv_tgt` | `DNV_TGT` |
| mutants (`dnv_tgt_<name>`) | `<root>/build/mutants/` | `<stage>/dnv/build/mutants/` | `DNV_MUTANTS_DIR` |
| prepended to `LD_LIBRARY_PATH` of every `dnv_tgt` | nothing | `<stage>/build/lib` (the build host's sanitizer runtimes), then `<stage>/dnv/extra-lib` when it exists (libraries the VM lacked, copied by `scripts/vm-run.sh --copy-missing-libs`; the next deploy removes them) | `DNV_LIB_DIR` (a `:` list is allowed) |
| SPDK's `setup.sh` (named in the hint when no hugepages are free) | `<root>/spdk-26.09/scripts/setup.sh` | `<stage>/scripts/setup.sh` | `DNV_SPDK_SETUP` |
| results (run folders are created here) | `<root>/results/vm/` | `<stage>/dnv/results/vm/` | `DNV_RESULTS_DIR` |

- An empty variable counts as unset; a relative value is made absolute
  against the current directory.
- The suites and `run_all.sh` re-execute themselves under `sudo` when not
  run as root (a stage deployed by `scripts/vm-run.sh` belongs to root, so
  the login user cannot write the default results folder in it). Ubuntu
  26.04's `sudo` ignores `-E`, so the `DNV_*` variables are passed on
  explicitly (`sudo -E env DNV_...=...`).
  `LD_LIBRARY_PATH` is built by `spdk_proc.py` after that, from the library
  folder above.
- `python3 -B common.py paths` prints what the harness derived, as shell
  assignments; it starts nothing and needs no marker. `run_all.sh` reads its
  paths from it, so the bash and the Python side cannot disagree.
- A redeploy of a stage (`rsync --delete`) removes everything inside the
  stage that the build host does not have, the default results folder
  included: collect results first, or set `DNV_RESULTS_DIR` outside the
  stage.

## Running

### From the build host

The usual way: [`scripts/vm-setup.sh`](../../../scripts/vm-setup.sh)
prepares the VM (packages, hugepages, the marker), and the mirror suites of
[`scripts/vm-run.sh`](../../../scripts/vm-run.sh) run this harness on the
VM from a deployed dnv stage, with the variables above set, and bring the
run folder back to the build host. The VM is `DNV_TEST_VM_MIRROR` from
`local.env` if it is set, else `DNV_TEST_VM`. The suite names and what each
one runs are listed by `scripts/vm-run.sh` itself and in the top-level
[`README.md`](../../../README.md). The three mirror suites, from the
top-level folder, with the recorded results they must reproduce:

```
scripts/vm-run.sh mirror --repeat 2                  # module 40 of 40, NVMe-oF 16 of 16 (56 passed), no sanitizer report
scripts/vm-run.sh mutants --repeat 20 --timeout 300  # 10 CAUGHT, no_epoch_drain MISSED (judged equivalent);
                                                     # no_freeze_guard needs many repetitions (below)
scripts/vm-run.sh --variant release speed --reps 3   # completes (a measurement, not a gate; item 5: see below)
```

### Directly on the VM, from a stage

On the VM, from a deployed dnv stage (`<stage>` is
`<DNV_VM_DIR>/stages/<name>`, with the default `DNV_VM_DIR` for example
`/var/tmp/dnv-spdk-prototype/stages/dnv-debug` or `.../stages/dnv-release`).

Run directly only while no `scripts/vm-run.sh` suite uses the VM, and hold
the VM's lock (`<DNV_VM_DIR>/vm.lock`, the one `vm-run.sh` takes) for the
whole run, so that none starts meanwhile: every suite kills the leftover
`dnv_tgt` processes of its own stage when it starts
(`spdk_proc.cleanup_stale()`), those of a `vm-run.sh` suite running from
the same stage included, and `vm-run.sh` cleans the VM before and after
each run. With `flock -n` the command gives up at once if the lock is
held, for example
`sudo flock -n /var/tmp/dnv-spdk-prototype/vm.lock ./run_all.sh --repeat 2`
(`sudo` drops the environment: put `DNV_*` settings after it, as
`... vm.lock env DNV_RESULTS_DIR=DIR ./run_all.sh`).

That cleanup knows only its own stage's binaries: `dnv_tgt` processes left
by a run from another stage (an interrupted speed run of the release stage,
for example) keep their sockets, ports and hugepages, and the next start
fails with "socket ... is in use by another process". Clean the VM first:
`scripts/vm-run.sh --vm mirror clean` on the build host, or on the VM
`sudo bash <stage>/dnv/scripts/vm/clean.sh --vm-dir /var/tmp/dnv-spdk-prototype`
(it kills every process whose executable lies below that folder).

The commands (`run_all.sh` re-executes itself with `sudo` when not run as
root):

```
cd <stage>/dnv/mirror/test/harness
./run_all.sh --repeat 2
./run_all.sh --module-only --module-args "--only 1,4,13"
./run_all.sh --nvmf-only --nvmf-args "--only primary_crash --lease-ms 5000"
python3 -B run_mutants.py --list
python3 -B run_mutants.py
python3 -B test_speed.py --list
python3 -B test_speed.py --reps 3          # from the release dnv stage
```

or one suite directly (it re-executes itself with `sudo`; SPDK needs root
for hugepages, the firewall needs root):

```
python3 -B test_module.py --list
python3 -B test_module.py --only 5 --repeat 3
python3 -B test_nvmf.py --list
python3 -B test_nvmf.py --only stuck_write,deposed_primary
```

`--list` (all four programs) only prints and needs neither root nor the
marker. Speed is measured on a release build: run `test_speed.py` from the
release dnv stage, whose `<stage>/build/bin/dnv_tgt` is the release binary, or pass
`--binary <release stage>/build/bin/dnv_tgt` (or set `DNV_TGT`) from the
debug one. A debug stage's `dnv_tgt` is built with ASan and UBSan and needs
the library folder of its own stage.

The commands of the recorded runs (before the repackaging, from the mirror
worktree; evidence in
[`docs/evidence/mirror/vm/`](../../../docs/evidence/mirror/vm/)):
`run_all.sh --repeat 2` (module 40 of 40, NVMe-oF 16 of 16, exit 0, no
sanitizer report; recorded as `test_module.py --repeat 2` and
`test_nvmf.py --repeat 2`); `run_mutants.py --repeat 2 --timeout 300` with
the 11 binaries (`mutants1`: 8 CAUGHT; `early_ack` and `equalize_no_todo`
were MISSED then, tests 19 and 20 were added for them, and
`run_mutants.py --only early_ack,equalize_no_todo --repeat 2 --timeout 300`
caught both in `mutants2`: 10 CAUGHT in all, `no_epoch_drain` MISSED, judged
equivalent); `test_speed.py --binary <release dnv_tgt> --reps 3`
(`speed_rel.out`; item 5 ended with "Cannot allocate memory" on the 2048
hugepages of a mirror VM, and `test_speed.py` exits 1 when an item does not
end `ok`) and
`test_speed.py --binary <release dnv_tgt> --reps 3 --only 5
--replace-leg-mb 256` (`speed_rel5.out`).

`no_freeze_guard` is caught only by a timing window of `deposed_primary`
(writes parked as the lease freezes the mirror), about one run in seven: the
recorded `mutants1` caught it in 1 of 2 runs, the re-verification missed it
with `--repeat 2` and caught it with `--repeat 20`
([`docs/evidence/reverification/`](../../../docs/evidence/reverification/README.md)).
Run the mutants with `--repeat 20`.

Common options: `--run-dir DIR`, `--repeat K`, `--stop-on-fail`,
`--log-flag dnv_mirror` (SPDK `-L`, debug build only; verbose),
`--binary PATH` (another `dnv_tgt` for every process, for example a mutant).
Module tests: `--cores`, `--mem-mb`, `--leg-mb`, `--duration` and `--seed`
(test 15). NVMe-oF: `--lease-ms` (10000), `--deadline-ms` (3000),
`--load-regions`, `--load-seconds`, `--hold-seconds`, `--dn-mem-mb`,
`--p-mem-mb`, `--dn-down-mode auto|restart|pause`.

## Results

`<results>` is the results folder of the table above.

- `run_all.sh`: `<results>/<timestamp>/` with `info.txt` (the `DNV_SOURCE`
  line of the stage, kernel, vCPUs, `dnv_tgt` path, size and time, free
  hugepages, arguments), `module/` and `nvmf/` (the suites' run folders),
  `module.out`, `nvmf.out` and `summary.txt` (the table). It prints the
  folder at the start and at the end.
- `run_mutants.py`: `<results>/mutants_<timestamp>/summary.json` and one
  folder per run. `test_speed.py`: `<results>/speed_<timestamp>/speed.json`
  and one folder per item.
- Each test prints `RESULT <suite>.<test> rep <k> PASS|FAIL (<s>) [: reason]`
  and appends to `<run_dir>/<suite>_results.json`. Every test folder holds
  `test.log` and one `<process>.log` per `dnv_tgt` (stdout and stderr, so
  sanitizer reports are there). A sanitizer report or an unclean exit of any
  process fails the test. The exit status is 0 only if every test passed.
- What a results file records so that a summary can be committed: no host
  name (`info.txt` and `speed.json` record the kernel release and the vCPU
  count instead, `summary.json` the kernel release; all three the stage's
  `DNV_SOURCE` line);
  binary paths (`summary.json`: `binary`; `speed.json`: `meta.binary.path`,
  `meta.args.binary`) and the run folders in `summary.json` are relative to
  the stage (to `<root>` in the repository layout) when they lie inside it,
  absolute otherwise. Logs (`*.out`, `test.log`, process logs) and failure
  reasons keep absolute paths on the VM; under `DNV_VM_DIR` they carry no
  login name.
- Nothing in the harness reads source file names or paths out of SPDK's log
  lines: it looks for message texts (`Host ID is already attached`,
  `Performing recovery on blobstore`) and for sanitizer markers
  (`spdk_proc.SANITIZER_MARKERS`). How the build spells `__FILE__` in log
  lines does not matter to it.

## Processes and resources

- Module tests: one process `mod`, cores `0x3`, 1536 MB, a fresh process per
  test.
- NVMe-oF: `dn1`, `dn2`, `dn3` on cores 1, 2, 3 (ports 4421-4423), 640 MB
  each; primaries `p1` (term 1) and `p2` (term 2) share core 0, 768 MB each.
  All traffic is over 127.0.0.1.
- Every process runs with `--disable-cpumask-locks` (primaries share a
  core), `--huge-unlink` (hugepages come back after kill -9) and `--no-pci`.
- Environment: `LD_LIBRARY_PATH` starts with the library folder of "Paths"
  (if any), `ASAN_OPTIONS=abort_on_error=1:detect_leaks=1`,
  `UBSAN_OPTIONS=halt_on_error=1:print_stacktrace=1`.
- Before a suite runs, leftover `dnv_tgt` processes, stale sockets and
  hugepage files are cleaned up; firewall rules live in the nft table
  `inet dnvtest` (or iptables rules) and are removed in `finally` blocks.

## What the stand-ins do

- DN (CONTRACTS 3): `nvmf_set_config` with `dup_host_policy`
  `restrict_per_listener` before `framework_start_init`; TCP transport; per
  leg a malloc (or aio file) bdev, optionally under an error bdev
  (`EE_<base>`), a subsystem with `allow_any_host` false, its namespace and a
  listener. A fence stores the term in `<dn>.dn_state.json`, adds the new
  host, removes old hosts with `nvmf_subsystem_remove_host` and confirms only
  when `nvmf_subsystem_get_controllers` lists no controller of an old host
  (after a removal timeout it keeps polling). A restarted DN allows only the
  host of its stored term.
- Primary (CONTRACTS 4): `bdev_set_options` auto-examine off at start-up,
  `bdev_nvme_set_options` (`timeout_us` 0, `action_on_timeout` none,
  `bdev_retry_count` 0) before any attach; controllers attached with its own
  host NQN, `ctrlr_loss_timeout_sec` 30, `reconnect_delay_sec` 1,
  `fast_io_fail_timeout_sec` 0, `127.0.0.1`.
- CN agent (CONTRACTS 5): fence, attach, start (a refusal is parsed for the
  UUIDs after `healthy legs missing:`), token-0 data bitmap after a start,
  gate one lease + 1 s after the last fence confirmation, a background
  thread that answers every `data_bitmap.wanted` with "the regions the test
  wrote" (or all regions), re-add of failed legs.

## Data checking

- A load journals `I` before each write, Write Zeroes or Unmap, `W`/`Z`/`U`/`F`
  after it, `R` for each block it read (`app/dnv_tgt/dnvtest.h` has the
  format and the rules). Its journal is fresh at every start (`dnvtest_load_start` truncates
  it unless `append`, and `checker.Load` removes it first), because seeds
  restart in each harness run.
- Loads on a fresh mirror pass `assume_zero` (fresh malloc legs read zeros),
  so a block never written must read zeros. Module test 15 and the NVMe-oF
  `replace_across_dns` load also send 5 % Write Zeroes and 5 % Unmap (the
  mirror cuts those at region boundaries itself, DESIGN 5.1, 5.4).
- `dnvtest_verify` reads every block of the range and checks it against the
  journal. Every verify must also report `journal_violations == 0`: the
  load's own `R` lines checked offline, so a stale read seen by a load whose
  process was killed still fails the test.
- `record=True` makes a verify append a `V <lba> <seed>` line per block it
  read; a later verify of the same journal then fails a block that reads
  older than it did (P2, "no read goes back in time"). `primary_crash` starts
  p2 with a 1 MiB/s resync, verifies (recording) while regions are still
  unverified, checks every load region was equalized by those reads, then
  lets the resync finish and verifies again. `deposed_primary` verifies
  (recording) after the gate and again after the resync.
- A SIGKILL can cut the journal's last line short; `dnvtest_verify` ignores
  it (`journal_partial_tail`) and a recording verify closes it before it
  appends, so the next verify skips it too.

## Superblocks read from the legs

Tests read each leg's two superblock slots with `dnvtest_read_raw` and
decode them (`sbdecode.py`), to check what the mirror wrote rather than what
its status says:

- 1 and 4: right after the write that failed (or was held) on one leg is
  acknowledged, the surviving leg already holds the exclusion superblock
  (the next RPC on the app thread reads it), and the failed leg does not.
- 8: the remaining legs' remove superblock marks the slot empty; the removed
  leg's own copy marks its own slot removed.
- 9: the recorded resync source is the start's (lowest healthy slot), then
  the new source after the old one failed, on the healthy legs only.
- 16 (F14): the start superblock fails on one leg: the start fails, no `m0`
  bdev exists, the leg keeps its older superblock, the whole start retried
  passes (generation S + 1).
- 17 (F13, anchor rule): the add superblock of a returning leg fails on the
  only healthy leg: the leg never becomes healthy, the mirror freezes (short
  lease), no slot on the returning leg names it as the only healthy leg; a
  start from it alone is refused naming the other leg, a start with both
  makes S's healthy set healthy.
- 18 (DESIGN 6.3 "written to"): create, exclusion (H - F), add (H + X),
  start (S's healthy set, with the source), resync-source change (H), remove
  (H - X; the removed leg's own copy only after that is durable, checked by
  holding one remove-superblock write with the error bdev), orderly stop (H,
  `ORDERLY_STOP|SAVED_MAPS`, saved-map record = its own key), and a clean
  start that leaves the out leg untouched. Every superblock sits in slot
  generation mod 2.

- 19: as 1, with the surviving leg slow (below).

Other checks added after the review: in 11 a forced start that reuses the
legs' term is refused (DESIGN_ISSUES 15) and the forced start uses term 2;
in 13, after the lease-loss freeze (stuck superblock writer), no write
reaches any leg of the group and no superblock write starts (`sb_writes`).

## Mutant catchers (tests 19-20)

Added for the two module mutants that tests 1-18 missed on the VM
(`run_mutants.py`):

- 19 `ack_waits_for_exclusion` (mutant `early_ack`, DESIGN 5.2 step 7): leg
  A is a delay bdev (`DL_M0`, `bdev_delay_create`, latencies in us) over
  malloc, leg B an error bdev; deadline 5000 ms. After some writes at
  latency 0, A's average and p99 write latency become 400 ms (both, so
  every write pays it, superblock writes included), B gets one write
  failure, and one synchronous 1-block write through the mirror is timed.
  This implementation reports the failed leg only once every leg IO of the
  write has ended, so the exclusion superblock write to A follows the data
  write to A: the write must take at least 1.8 x 400 ms (the mutant takes
  about 400 ms), succeed, leave B out, and A's newest superblock (read right
  after) must name B out. The latency goes back to 0 before cleanup.
- 20 `equalize_marks_out_leg` (mutant `equalize_no_todo`, DESIGN_ISSUES 1
  and 13): region R (near 40, with R mod 4 = B's slot, so single reads of R
  go to B) is written through the mirror, the mirror deleted, and R written
  directly on B with another seed (`lba_offset` = data offset, so it reads
  as that seed). Start with `rate_mib_s` 1 (the resync stays far from R), fail
  B (empty known missed map), read R (equalized from A alone): B's missed map
  must no longer be empty. Then rate 0, resync to the end, re-add B (must be
  a catch-up: no data bitmap request), compare the legs over every written
  region and read R 24 times through the mirror: everything must hold the
  seed written through the mirror.

## Speed measurements (test_speed.py)

`DESIGN.md` 17's items, measured in fresh `dnv_tgt` processes with the
conventions above: local items in one process `speed` (`--cores`, default
`0x3`; legs are malloc under error bdevs, `--leg-kind malloc` for plain
malloc), NVMe-oF items with `dn1`-`dn3` and `p1` as in `test_nvmf.py`.
Region size 1 MiB (`--region-kib`). Each measurement is repeated `--reps`
times (default 3) and the summary takes the median.

| Item | What is measured | How |
|---|---|---|
| 1 `resync_rate` | Compare rate of the resync after an unclean start | Mirror with every block written (sync 4 MiB `dnvtest_io`), `dnv_mirror_delete`, start with `rate_mib_s` 0, token-0 data bitmap of every region, poll until `resync.active` is false. MiB/s per leg (each leg is read in full), with and without the start RPC, and a steady rate from the `unverified` samples between 10 % and 90 %. Variants (`--resync-variants`): `2` (2 legs of `--leg-mb`, default 1024), `3` (3 legs), `pool` (`--pool-mirrors` 4 mirrors of 2 legs, started at once from one RPC connection each; aggregate MiB/s from the first start to the last end, and over the window where all were resyncing). Starts use `rate_mib_s` 0 directly: a rate lowered later takes effect only when the resync's rate timer fires (up to 1 s). |
| 2 `unverified_read` | Cost of a 4 KiB read of a region not yet equalized | Unclean start with `rate_mib_s` 1; `--unverified-reads` (200) reads of random regions far ahead of the resync, each followed by a read of a region equalized earlier (not one of the last five); median/p99 of the `dnvtest_io` round trips and their differences. Every read is checked against the fill's seed. |
| 3 `silent_dn` | Time from a silent DN to its leg's exclusion, against the lease | 2 DNs, mirror with `--lease-ms` 10000, `--deadline-ms` 3000; nft drops dn2's port; time until the leg is `failing` and `out` (exclusion superblock durable); restore, re-attach, re-add; K = `--reps`. Modes (`--silent-modes`): `load` (a dnvtest load, so the deadline fires) and `idle` (no IO: the quarter-lease probe and its deadline; a random wait before each drop samples where in the probe cycle the DN goes silent; `ms_since_contact_at_drop` is recorded). |
| 4 `promotion_pause` | Write pause of a promotion (9.3) | 2 legs (at most 256 MiB), a dnvtest load (qd 8) on 8 regions, a thread doing sync 4 KiB `dnvtest_io` writes on 8 other regions; baseline, then per rep: fail leg 1, 1 s out (missed map at most 16 regions), re-add, poll every 5 ms until healthy. Round trips (p50/p99/max) for the baseline, the out phase, the re-add window and the writes overlapping the promotion, the five slowest with their offset from the promotion, the counters (`parked_barrier`, `parked_durable`, `copied_regions`, `sb_writes`) and the load's IOPS. Raw round trips in `writer_samples.csv`. |
| 5 `replace_copy` | Copy rate of a replace through the primary | `--replace-mirror-legs` (2) legs plus a spare, one per DN, `--replace-leg-mb` (512) each, every block written; a data bitmap responder (10 ms poll) gives every region; `dnv_mirror_replace_leg` with `rate_mib_s` 0; MiB/s until the new leg is healthy, from the call and from the bitmap answer, and a steady rate from the fill progress. The legs then alternate (the removed leg's superblock slots are overwritten so it can be added again). A data check reads three regions and compares the legs at the end. |
| 6 `barrier_cost` | Cost of the mirror's counts on the write path | One process: a malloc bdev, an error bdev over malloc, a 1-leg mirror and a 2-leg mirror (legs of `--leg-kind`), all prefilled; a 4 KiB dnvtest load without journal on each (`--qd`, default 32, comma list; `--workloads` write, read, mixed 70 %), `--warmup-s` 1 then `--load-seconds` 5, targets in alternating order per rep. Median IOPS, ratios to the direct legs, and the extra CPU time per IO (1/IOPS difference: the load and the bdev stack share the app thread). |

```
cd <stage>/dnv/mirror/test/harness
python3 -B test_speed.py --list
python3 -B test_speed.py                                  # all items, the stage's dnv_tgt
python3 -B test_speed.py --binary <release stage>/build/bin/dnv_tgt --reps 5
python3 -B test_speed.py --only 1,5 --leg-mb 512
python3 -B test_speed.py --only replace_copy --replace-mirror-legs 1 --replace-leg-mb 1024
```

Output: a `SPEED <item> <key>=<value>` line per summary number at the end;
`speed.json` holds `meta` (binary path, size, mtime, whether it is an ASan
build, the stage's `DNV_SOURCE` line, kernel, vCPUs, hugepages, the
arguments; no host name) and per item its status, every
repetition and a `summary`; it is rewritten after every step, so an
interrupted run keeps what it measured. Each item folder holds `test.log`,
every process log and the raw samples (`resync_samples.json`,
`reads.json`, `fill_samples.json`, `writer_samples.csv`). The exit status
is 1 if an item failed to produce its numbers, a data check or a load's
checker failed, or a process reported a sanitizer finding or exited
uncleanly.

Memory (4 GB of hugepages on the VM): local legs are cut so that the legs
in use at once stay within `--malloc-budget-mb` (3072); the process gets
its legs plus `--mem-extra-mb` (512), so items 1 `3` and `pool` use 3584
MB. Item 5 needs (legs + 1) x (`--replace-leg-mb` + `--dn-extra-mb` 384) +
`--p-mem-mb` 768 MB (3456 by default) and refuses to start above
`--hugemem-mb` - 128; `--replace-mirror-legs 1 --replace-leg-mb 1024` copies
1 GiB with two DNs (3584 MB). The copy source is always the lowest healthy
slot, so 1 or 2 legs before the replace move the same data path.

Reading the numbers:
- A debug build (ASan, UBSan, `-O0`) is several times slower than a
  release build; `meta.binary.asan` says which was measured.
- Malloc legs make IO nearly free, so items 1, 2, 4 and 6 show the mirror's
  own cost (CPU, barriers, messages, the 128 KiB piece loop); item 5 adds
  TCP over loopback. Real drives add their latency to every superblock
  write (item 4's pause) and every piece (items 1, 5).
- Round trips in items 2 and 4 include the Python client and the JSON-RPC
  server (about 100-300 us); item 2 subtracts the verified-read baseline,
  item 4 compares with its own baseline under the same status polling.
- dnvtest generates and checks a pattern for every block on the app thread,
  which caps item 6's IOPS; the difference between targets is what counts.

## Known limits

- Leg comparison reads each leg with `dnvtest_io` and needs dnvtest to
  decode a leg block as the mirror block it holds (`lba_offset`, see
  `checker.py`). Without it, comparisons fall back to the mirror's own scrub
  (healthy legs only) and single-leg checks are skipped with a WARNING.
- The superblock reads of tests 1 and 4 follow the acknowledgement by one
  RPC; with malloc legs the exclusion superblock is durable within
  microseconds, so a mirror that acknowledged slightly early could still
  pass. Test 19 puts a delay bdev under the surviving leg to make the
  window observable; its timing bound relies on this implementation
  starting the exclusion superblock only after the write's last leg IO
  ended (a mirror that started it as soon as the first leg failed could
  acknowledge after one leg latency and still be correct).
- The SPDK 26.09 error bdev writes a `corrupt_data` write at byte 0 of its
  base (`spdk-26.09/module/bdev/error/vbdev_error.c:398-400`), so the tests make legs
  differ by writing a leg directly while no mirror holds it.
- TEST_PLAN 4.15 names bdevperf or the fio plugin; the harness uses
  dnvtest's load and journal verify instead. TEST_PLAN 5.7's multipath leg
  is not covered. 5.8 (full stack) is covered only by a stand-in
  (scenario 8, `full_stack_standin`): an SPDK lvol store directly on one
  mirror, no concat, no gate, no zero-on-allocate, no used-cluster bitmap
  (the data bitmap names every region), and no orderly variant (stock SPDK
  cannot unload a store without deleting it). It also records the takeover
  time including the store's load. 5.9 (speed) is measured by
  `test_speed.py`.
- Scenario 8 and its comments were written against stock SPDK 26.09's lvol
  and use none of the blobstore fork's additions. In the default `dnv_tgt`,
  linked with the fork (`blobstore/`), the store on the mirror is the
  fork's: the first full-stack test of the two prototypes together. A
  `dnv_tgt` built with `WITH_FORK=0` (stock lvol) gives the configuration of
  the recorded runs.
