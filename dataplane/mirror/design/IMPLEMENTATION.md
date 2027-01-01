# The implementation

The design is implemented by the module in `mirror/module/`, the target
program `dnv_tgt` (`app/dnv_tgt/`) with its test RPCs, the JSON-RPC client
`python/dnv_rpc.py`, the unit tests in `mirror/test/unit/` and the VM
harness in `mirror/test/harness/`. This file says what they are, how they
are tested against `CONTRACTS.md`, what the tests expect and measure, what
is not tested, and the SPDK facts a change to them must keep in mind. How
the code is laid out is `mirror/docs/ARCHITECTURE.md`; where it reads the
design in its own way, `mirror/docs/DESIGN_ISSUES.md`.

## 1. What is built

| Part | Size | What it is |
|---|---|---|
| The module (`mirror/module/`) | about 19,300 lines of C | The whole of `DESIGN.md`: on-disk format, start rule, IO path, owner threads, superblock writer, resync, fills, membership, orderly stop, lease and freeze, scrub, the 15 RPCs of section 13, `dnv_mirror_lease_flag` and `dnv_mirror_lease_valid_until` |
| `dnv_tgt` (`app/dnv_tgt/`) | about 3,600 lines | An spdk_tgt-like application with the module, nvmf and bdev_nvme, plus its own RPCs (its identity and build, a probe read of one block of a bdev) and test RPCs: pattern IO, a journaled load, a verify against the journal, raw block reads |
| The RPC client (`python/dnv_rpc.py`) | about 620 lines | One method per `dnv_mirror_*` call (and per call of dnv's other modules), the chunked data bitmap, status helpers |
| Unit tests (`mirror/test/unit/`) | about 12,500 lines | Nine CUnit programs, run on the build host |
| VM test harness (`mirror/test/harness/`) | about 10,400 lines | Python and shell: SPDK processes, stand-ins for the contracts, the data checker, the module tests, the NVMe-oF scenarios, mutant runs, speed measurements |

How it is built:

- SPDK v26.09, cloned and configured by `scripts/bootstrap.sh`, with one
  set of configure flags for a debug tree (ASan and UBSan) and a release
  tree. The tests run the debug build; the speed measurements the release
  build.
- The module is an out-of-tree static library built with SPDK's installed
  headers only, found through pkg-config, with hand-written RPC decoders,
  and linked with `--whole-archive` (`DESIGN.md` 16). It builds with
  `-Werror` and no warnings.
- The module is split by role: the on-disk format and the start rule as
  pure functions (so the start rule is unit-tested from tables); the IO
  path; the owner (leg failure, the leg-set word, the superblock writer,
  barriers, the epoch drain, leg resets); the core (module, owner threads,
  registry, create, start, stop, freeze, delete, registration, probes, the
  lease, status, saved maps); the lease objects, a unit of their own that
  `lease_ut` builds alone; the fills (equalize, resync, fills, promotion,
  membership changes, the data bitmap, scrub, the rate limit); and the RPC
  decoders.
- Threads: the application thread runs the RPC handlers and registers and
  unregisters bdevs; two owner threads run the mirrors' control work and
  open and close their legs; any thread with a mirror channel does host IO.
  The owner holds a mirror channel too and sends its own leg IO through it,
  so owner IO gets the same deadline handling as host IO.

## 2. How it is tested

### Where

- **Build host:** every build and the unit tests. No SPDK program runs
  there.
- **Test VM:** the harness runs from a dnv stage copied to the VM
  (`mirror/test/harness/README.md`); the binaries are built on the build
  host, and a debug stage carries its sanitizer runtimes. Every SPDK
  process runs with `--no-pci`, `--huge-unlink` (hugepages come back after
  a kill -9) and `--disable-cpumask-locks` (two primaries share a core).
  All NVMe-oF traffic goes over TCP on 127.0.0.1. The harness's figures of
  section 3 come from a VM with Ubuntu 26.04, kernel 7.0, 4 vCPUs, 15 GB and 4 GB of
  hugepages, with no PCI device bound.

### Stand-ins for the contracts

- **DN** (`CONTRACTS.md` 3): a target process with `dup_host_policy`
  `restrict_per_listener` set before the framework starts, the TCP
  transport, and per leg a malloc bdev (optionally under an error bdev), a
  subsystem with `allow_any_host` off, its namespace and a listener. A
  fence stores the term, adds the new host, removes the old hosts with
  `nvmf_subsystem_remove_host`, and confirms only when
  `nvmf_subsystem_get_controllers` lists no controller of an old host. A
  restarted DN admits only the host of the term it stored.
- **Primary** (`CONTRACTS.md` 4): auto-examine off at startup; bdev_nvme
  set with `timeout_us` 0, no action on timeout and `bdev_retry_count` 0
  before any attach; controllers attached with the primary's own host NQN,
  `ctrlr_loss_timeout_sec` 30, `reconnect_delay_sec` 1,
  `fast_io_fail_timeout_sec` 0, by IP address.
- **CN agent** (`CONTRACTS.md` 5): fence, attach, start (reading the missing
  leg UUIDs from a refusal), a token-0 data bitmap after a start, a wait of
  one lease plus 1 s after the last fence confirmation before it serves, a
  responder that answers every data bitmap request, and re-adds.
- **Full stack** (`TEST_PLAN.md` 5.8): a stand-in, an lvol store directly
  on one mirror. No concat, no gate, no zero-on-allocate, no used-cluster
  call (the data bitmap names every region), and no orderly handover with
  a store (section 5). The lab tests the full stack
  ([lab/README.md](../../lab/README.md)).

### Faults

- An `error` bdev under each leg fails IO or holds it until a reset.
- SPDK's `delay` bdev slows a leg, so that an acknowledgement that comes too
  early can be seen (with RAM-backed legs an exclusion superblock is
  durable within microseconds).
- A firewall rule that drops a DN's packets makes a silent DN; kill -9
  makes a crash; an error bdev under a namespace on the DN holds a write
  inside the DN.

### Checks

- The data checker of `TEST_PLAN.md` 8: a journaled load, then verifies
  against the journal, live and after crashes.
- Superblocks are read back from every leg and decoded with an independent
  decoder, to check what was written rather than what the status says.
- Every process log is scanned; a sanitizer report or an unclean exit
  fails the test.
- Eleven mutant builds (`TEST_PLAN.md` 6), each run against the tests that
  should catch it.

## 3. Expected results, and measured figures

| What | Expected |
|---|---|
| Model (`model/sbmodel.py --mutants`, default limits) | Matches `model/README.md`; about 13 minutes and at most 2 GB of memory (13 min 05 s and 1.97 GB measured) |
| Unit tests, debug build with ASan and UBSan | 9 programs, all pass with no sanitizer report and no leak: `format_ut` 32 tests, `io_ut` 16, `concurrency_ut` 13 (on SPDK's simulated threads), `dnvtest_ut` 12, `lease_ut` 13, `core_ut` 4 (the create on SPDK's bdev layer), `tgt_probe_ut` 8 (`dnv_tgt`'s probe RPC, on SPDK's simulated threads); `owner_ut` 21 scenario groups (it prints `all ok`), `fill_ut` 42 scenarios (it prints `ALL OK`) |
| Module tests (`test_module.py`) | 37 tests, all pass |
| NVMe-oF scenarios (`test_nvmf.py`) | 8 scenarios, all pass |
| Sanitizers | No ASan, UBSan or leak report in any process log |
| Mutant builds (`run_mutants.py --bdev-module mirror`) | 11 builds: 10 caught; `no_epoch_drain` missed, judged equivalent (`TEST_PLAN.md` 6) |

Figures measured with the harness on the VM of section 2, debug build,
lease 10 s and leg deadline 3 s (the harness's defaults) unless stated:

- **Load with random faults** (module test 15): 973,000 IOs, of them
  49,000 Write Zeroes and 49,000 Unmaps, with faults injected: 0 violations,
  8,192 of 8,192 blocks verified, the legs equal afterwards.
- **Primary crash** (scenario 1): kill -9 during a load; the next primary
  fences and starts (term 2); the data bitmap narrows the resync to 32
  regions; the agent's wait ends after 10.8 s. Every block is read while
  31 of 32 regions are still unverified (each read equalizes its region)
  and again after the resync: 0 lost writes, 0 reads back in time, both
  times.
- **Takeover with a DN down** (scenario 2): refused, naming the missing
  leg's UUID; passes once the DN is back.
- **Silent DN** (scenario 3): the leg excluded 3.13 s after the drop; the
  load goes on with 0 violations; catch-up after the restore.
- **Stuck write** (scenario 4, deadline 2 s): the held write completes
  after 2.03 s; the DN refuses 5 reconnects while the write is held
  (guarantee G2); after the release and a re-add the legs are equal.
- **Deposed primary** (scenario 5): frozen 10.24 s after the fence began;
  the new primary starts from the newest superblock.
- **Planned handover** (scenario 6): a clean start on the second primary, no
  resync, an out leg caught up from its saved map (3 regions).
- **Full-stack stand-in** (scenario 8): the primary killed 4.7 ms after
  sending 8 allocating writes; the next primary loads the store 64 ms after
  the start call, while 508 of 511 regions are still unverified; every
  acknowledged allocation survives; 0 lost, 0 back in time; the legs equal
  over all 511 regions.

Speed, release build, on the VM only (RAM-backed legs, TCP on loopback):
the items of `DESIGN.md` 17, with their figures in
[docs/MEASURED_VALUES.md](../../docs/MEASURED_VALUES.md) section 5.

## 4. Not tested

- A multipath leg (`TEST_PLAN.md` 5.7): out of scope
  ([docs/DECISIONS.md](../../docs/DECISIONS.md) row 86).
- The parts around the mirror, other than through the stand-ins above:
  the lab tests the mirror with dnv's concat and gate, the fork's lvol
  store and dnv's Go agents.
- Real drives and a real network: the harness's figures come from
  RAM-backed legs and TCP on loopback. Whole-stack figures are in
  `docs/MEASURED_VALUES.md`; what no setup measures is
  [open_questions.md](../../open_questions.md) C2.
- A leg reset that never ends. The lease covers held host writes
  (`DESIGN.md` 11.1), but a probe (and so a create, start or re-add), a
  removed leg's own copy, teardown and application shutdown wait for the
  reset; that relies on bdev_nvme (`CONTRACTS.md` 4). No stock bdev gives
  a reset that never ends (`open_questions.md` B18).
- Fine timing: the cost of reading an unverified region and the pause of a
  promotion are measured through RPC round trips, whose resolution is
  about 8 ms; smaller numbers need an in-process timer.
- Interleavings inside one function: the unit tests on SPDK's simulated
  threads run every thread on one OS thread, so they never interleave
  between two atomics of one function. That needs a multi-threaded stress
  test or a model of the atomics; only `lease_ut` runs real threads, for
  the lease objects alone.
- After a promotion is abandoned once its add superblock reached the leg, a
  later re-add of that leg compares instead of catching up: slower, never
  wrong.

## 5. SPDK facts to keep in mind

All in SPDK 26.09:

- **Threads.** `spdk_bdev_register` and `spdk_bdev_unregister` must run on
  the application thread (`spdk-26.09/lib/bdev/bdev.c:9461`,
  `spdk-26.09/lib/bdev/bdev.c:8799`). A descriptor must be closed on the
  thread that opened it (`spdk-26.09/lib/bdev/bdev.c:9419`), and its events,
  REMOVE among them, are sent to that thread
  (`spdk-26.09/lib/bdev/bdev.c:5776`); so the owner thread opens and closes
  the legs (`DESIGN.md` 6.1).
- **Messages do not fail.** `spdk_thread_send_msg` treats every error as
  fatal (`spdk-26.09/include/spdk/thread.h:504`); a fallback for a lost
  message is dead code. A message to a thread that has exited aborts the
  process, so the owner threads must outlive every mirror: the module sets
  `async_fini` (`spdk-26.09/include/spdk/bdev_module.h:136`) and finishes
  only after the last mirror is gone.
- **Teardown.** The bdev layer calls destruct once every descriptor is
  closed; the mirror's own work started by host IO (failure reports,
  equalize requests, parked pieces) may still be running. Teardown must
  wait for it and for the owner's queue to empty.
- **RPCs at shutdown.** SPDK frees its JSON-RPC server when the application
  stops, but module calls such as create, start, stop or a membership
  change may be answered later, during the bdev layer's shutdown. Pending
  calls must be answered with an error before the server goes away: the
  application's shutdown callback calls `dnv_mirror_rpc_shutdown()`
  (`mirror/module/include/dnv_mirror.h`) for that.
- **RPC size limits.** A request must fit SPDK's 256 KiB buffer and 8192
  JSON values (`DESIGN.md` 13).
- **The error bdev's corruption** writes its corrupted buffer at byte 0 of
  its base, not at the IO's offset
  (`spdk-26.09/module/bdev/error/vbdev_error.c:399`). To make legs differ,
  write a leg directly while no mirror holds it
  (`open_questions.md` B7).
- **No stock way to unload a store and keep it.** The lvol RPCs create,
  rename, grow and delete a store (`spdk-26.09/module/bdev/lvol/vbdev_lvol_rpc.c:209`
  registers the delete) but none unloads it; a store is unloaded when its
  base bdev is removed (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:152`)
  or at shutdown. The fork adds `bdev_lvol_unload_lvstore` (`CONTRACTS.md`
  1).
- **bdevperf and fio verify** cannot tell that a read went back in time
  across a crash; the journaled load of `TEST_PLAN.md` 8 can.
- **RAM-backed legs** make superblocks durable within microseconds, which
  hides a too-early acknowledgement; slow one leg with the delay bdev.
- **A failed plain add** leaves the leg open as an out slot that is not a
  member (`DESIGN.md` 9.4); the agent re-adds or removes it.
