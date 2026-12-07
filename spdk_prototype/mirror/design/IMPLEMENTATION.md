# The first implementation

> Carried 2026-12-06 with `mirror/design/` (see the note atop [README.md](README.md)); only
> references that left that folder were rewritten (mechanically), nothing else changed.

A first implementation of this design was built and tested on 2026-12-06,
by a separate agent session working from this folder alone. This file
keeps what it built, how it tested, what it measured, what it left
untested, and what a next implementation should know. What it found wrong
or unclear in the design is already written into the design
(`DECISIONS.md`, "Found while implementing and testing"; failure cases F15
to F20 in `REQUIREMENTS.md`).

## 1. What was built

| Part | Size | What it is |
|---|---|---|
| The module | about 17,500 lines of C | The whole of `DESIGN.md`: on-disk format, start rule, IO path, owner threads, superblock writer, resync, fills, membership, orderly stop, lease and freeze, scrub, the 14 RPCs of section 13, and `dnv_mirror_lease_flag` |
| A test application | about 3,100 lines | An spdk_tgt-like application with the module, nvmf and bdev_nvme, plus test RPCs: pattern IO, a journaled load, a verify against the journal, raw block reads |
| Python RPC helpers | about 430 lines | One method per `dnv_mirror_*` call, the chunked data bitmap, status helpers |
| Unit tests | about 8,900 lines | Six CUnit programs, run on the workstation |
| VM test harness | about 7,700 lines | Python and shell: SPDK processes, stand-ins for the contracts, the data checker, the module tests, the NVMe-oF scenarios, mutant runs, speed measurements |

How it was put together:

- SPDK v26.09.0, a full clone with its submodules. The tests used a debug
  build with ASan and UBSan; the speed measurements a release build. SPDK
  was configured without vhost, virtio, rdma, crypto, fsdev, the iSCSI
  initiator, ocf, uring, vfio-user, xnvme, idxd and ublk.
- The module is an out-of-tree static library built with SPDK's installed
  headers only, found through pkg-config, with hand-written RPC decoders,
  and linked with `--whole-archive` (`DESIGN.md` 16). It builds with
  `-Werror` and no warnings.
- The module is split by role: the on-disk format and the start rule as
  pure functions (so the start rule is unit-tested from tables); the IO
  path; the owner (leg failure, the leg-set word, the superblock writer,
  barriers, the epoch drain, leg resets); the core (module, owner threads,
  registry, create, start, stop, freeze, delete, registration, probes, the
  lease, status, saved maps); the fills (equalize, resync, fills,
  promotion, membership changes, the data bitmap, scrub, the rate limit);
  and the RPC decoders.
- Threads: the application thread runs the RPC handlers and registers and
  unregisters bdevs; two owner threads run the mirrors' control work and
  open and close their legs; any thread with a mirror channel does host IO.
  The owner holds a mirror channel too and sends its own leg IO through it,
  so owner IO gets the same deadline handling as host IO.

## 2. How it was tested

### Where

- **Workstation:** every build and the unit tests. No SPDK process ran
  there.
- **Test VM:** Ubuntu 26.04, kernel 7.0, 4 vCPUs, 15 GB, no compiler. The
  binaries built on the workstation (glibc 2.39) ran on the VM's glibc 2.43;
  the sanitizer runtimes were copied with them. 4 GB of hugepages, no PCI
  devices bound. Every SPDK process ran with `--no-pci`, `--huge-unlink`
  (hugepages come back after a kill -9) and `--disable-cpumask-locks` (two
  primaries shared a core). All NVMe-oF traffic went over TCP on
  127.0.0.1.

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
  leg UUIDs from a refusal), a token-0 data bitmap after a start, the gate
  opened one lease plus 1 s after the last fence confirmation, a responder
  that answers every data bitmap request, and re-adds.
- **Full stack** (`TEST_PLAN.md` 5.8): a stock SPDK lvol store directly on
  one mirror. No concat, no gate, no zero-on-allocate, no used-cluster call
  (the data bitmap named every region), and no orderly handover with a
  store (section 6).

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
- Superblocks were read back from every leg and decoded with an
  independent decoder, to check what was written rather than what the
  status says.
- Every process log was scanned; a sanitizer report or an unclean exit
  failed the test.
- Eleven mutant builds (`TEST_PLAN.md` 6), each run against the tests that
  should catch it.
- A code review against the design along six dimensions, each finding
  checked by independent verifiers: 28 findings, 27 confirmed, all fixed,
  then every suite was run again.

## 3. Results

| What | Result |
|---|---|
| Model (`model/sbmodel.py --mutants`, default limits) | Matches `model/README.md`; 13 min 05 s, 1.97 GB at most |
| Unit tests, ASan and UBSan, no leaks | 6 programs: format 22 tests (2,913 asserts), IO path 16 (480), concurrency on SPDK's simulated threads 13 (2,037), test RPCs 12 (3,253), owner 19 scenario groups, fills 39 scenarios |
| Module tests, final run, 2 repetitions | 20 tests: 40 of 40 passed |
| NVMe-oF scenarios, final run, 2 repetitions | 8 scenarios: 16 of 16 passed |
| Earlier runs | First build: 15 of 15 module tests and 7 of 7 scenarios, then 45 of 45 and 21 of 21 over 3 repetitions. After the review fixes: 18 of 18 and 7 of 7, then 54 of 54 and 21 of 21 over 3 repetitions |
| Sanitizers | No ASan, UBSan or leak report in any process log |
| Mutant builds | 10 of 11 caught; the epoch drain judged harmless there (`TEST_PLAN.md` 6) |

Some numbers from the runs:

- **Load with random faults** (module test 15): 973,000 IOs, of them
  49,000 Write Zeroes and 49,000 Unmaps, with faults injected: 0 violations,
  8,192 of 8,192 blocks verified, the legs equal afterwards.
- **Primary crash:** kill -9 during a load; the next primary fenced and
  started (term 2); the data bitmap narrowed the resync to 32 regions; the
  gate opened after 10.8 s. Every block was read while 31 of 32 regions
  were still unverified (each read equalized its region) and again after
  the resync: 0 lost writes, 0 reads back in time, both times.
- **Takeover with a DN down:** refused, naming the missing leg's UUID;
  passed once the DN was back.
- **Silent DN:** the leg was excluded 3.13 s after the drop (deadline 3 s);
  the load went on with 0 violations; catch-up after the restore.
- **Stuck write:** the held write completed after 2.03 s (deadline 2 s);
  the DN refused 5 reconnects while the write was held (guarantee G2);
  after the release and a re-add the legs were equal.
- **Deposed primary:** froze 10.24 s after the fence began (lease 10 s);
  the new primary started from the newest superblock.
- **Planned handover:** clean start on the second primary, no resync, an
  out leg caught up from its saved map (3 regions).
- **Full-stack stand-in:** the primary was killed 4.7 ms after sending 8
  allocating writes; the next primary loaded the store 64 ms after the
  start call, while 508 of 511 regions were still unverified; every
  acknowledged allocation survived; 0 lost, 0 back in time; the legs equal
  over all 511 regions.

Speed, release build, on the VM only (RAM-backed legs, TCP on loopback):
see `DESIGN.md` 17, where each number stands next to what it measures.

## 4. Not tested, and open

- A multipath leg (`TEST_PLAN.md` 5.7).
- The production concat, gate, agents and blobstore changes; only the
  stand-ins above.
- Real drives and a real network; speed on real hardware.
- A leg reset that never ends. The lease now covers held host writes
  (`DESIGN.md` 11.1), but a probe (and so a create, start or re-add), a
  removed leg's own copy, teardown and application shutdown still wait for
  the reset; that relies on bdev_nvme (`CONTRACTS.md` 4).
- Fine timing: the cost of reading an unverified region and the pause of a
  promotion were measured through RPC round trips, whose resolution is
  about 8 ms; an in-process timer is needed for smaller numbers.
- Interleavings inside one function: the unit tests on SPDK's simulated
  threads run every thread on one OS thread, so they never interleave
  between two atomics of one function. That needs a multi-threaded stress
  test or a model of the atomics.
- After a promotion is abandoned once its add superblock reached the leg, a
  later re-add of that leg compares instead of catching up: slower, never
  wrong.

## 5. How the work was organized

The implementing session wrote shared headers and an architecture note
first, then had the parts written in parallel (format, IO path, owner,
core, fills, RPC, build and test application, VM harness), then integrated
them and checked every contract between the parts that the compiler
cannot check. Then came the first VM runs, the review and its fixes, the
mutant builds, the speed measurements, the full-stack stand-in, and a final
run of every suite.

## 6. Notes for a next implementation

SPDK facts that cost time, all in SPDK 26.09:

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
  calls must be answered with an error before the server goes away.
- **RPC size limits.** A request must fit SPDK's 256 KiB buffer and 8192
  JSON values (`DESIGN.md` 13).
- **The error bdev's corruption** writes its corrupted buffer at byte 0 of
  its base, not at the IO's offset
  (`spdk-26.09/module/bdev/error/vbdev_error.c:399`). To make legs differ,
  write a leg directly while no mirror holds it.
- **No stock way to unload a store and keep it.** The lvol RPCs create,
  rename, grow and delete a store (`spdk-26.09/module/bdev/lvol/vbdev_lvol_rpc.c:209`
  registers the delete) but none unloads it; a store is unloaded when its
  base bdev is removed (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:152`)
  or at shutdown (`CONTRACTS.md` 1).
- **bdevperf and fio verify** cannot tell that a read went back in time
  across a crash; the journaled load of `TEST_PLAN.md` 8 can.
- **RAM-backed legs** make superblocks durable within microseconds, which
  hides a too-early acknowledgement; slow one leg with the delay bdev.
- **A failed plain add** leaves the leg open as an out slot that is not a
  member (`DESIGN.md` 9.4); the agent re-adds or removes it.
