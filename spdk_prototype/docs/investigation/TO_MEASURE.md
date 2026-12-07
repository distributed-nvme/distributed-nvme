# What must be measured or tested

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](README.md).

Nothing in this investigation was built or run. Every time, rate and size in this folder is
computed from code; only the figures quoted from dnv's own documents and from other projects'
pages were measured, by them, earlier. This file lists what the readers said must be measured
or tested, and which decision each result feeds. When one is done, write the result here with the date and the setup, and
fix the estimate in the brief that carries it.

The gate is the author's second custom module; the evidence also calls it the suspend module,
the switch, the pass-through and `dnv_switch`. Item numbers are stable: a new item gets the
next free number, in the section where it fits.

Status of every item on 2026-12-04: **not done**.

Results added on 2026-12-06 (VM-only, prototype): items 2, 4, 5, 14, 16 and 19 have partial
results from the tests of the blobstore prototype, and items 6 and 17 from its measurements M3
and M2 (VM-only, emulated devices, prototype), each in a block "Results added on 2026-12-06"
directly below the table of its section.

## First: the tests the two opinions put first

| # | Test | Why | Feeds |
|---|---|---|---|
| 1 | Kill the primary's data-plane process under write load on the real stack (mirror over NVMe/TCP legs, with whatever sits above). Then read every leg and compare them block by block. | Stock SPDK raid1 leaves legs different after such a stop and nothing repairs them. The custom mirror must not. Upstream has no such test. | The mirror's rules (`topics/08`) |
| 2 | Tear down a deposed primary while faults are injected under the lvol store (during first writes and during a snapshot), with and without a held gate. Require that the stack comes apart without restarting the process and without one write reaching a leg. | A dirty blob over a failing base keeps the store loaded until the process restarts (read in code). | `DECISIONS.md` O13; the patch list |
| 3 | Time a whole-node takeover: the unclean load of every slice's lvol store through the mirror, on the one app thread. Measure total time, RPC latency, and the first-write latency of healthy pools meanwhile. Do it for the chosen cluster size, metadata ratio and slice size, at 256 volumes. | Every store loads on the one app thread: the reads of different stores overlap, but the work per page adds up over all stores (`CORRECTIONS.md` B1). The time per page rests on three assumptions that nothing settles: 0.2 to 0.3 ms per read, 100 microseconds per read, or 2 to 5 microseconds of thread work per page. The estimates run from under a second for one small store to minutes for a whole node. dnv measured today's failover pause at about 2 s at one slice. | `DECISIONS.md` O1, O5, O6 |

Results added on 2026-12-06 (VM-only, prototype):

Setup for the bullets below: the blobstore prototype's VM (Ubuntu 26.04.1, kernel
7.0.0-44-generic, 8 vCPU, 30 GiB). It has no emulated NVMe disks, so every base is an aio file
on the VM's virtual disk or a malloc bdev. Where a test has a disk node, a DN `spdk_tgt`
exports its aio base over NVMe/TCP loopback to the one CN `spdk_tgt`; the host is the VM's own
kernel NVMe/TCP host. Stock is SPDK v26.09 (0bbb7fe4dccf), run on 2026-12-05. The stock runs
whose folders are named `stock-final` used the test scripts of the test-only commit fb2ae0a83;
the earlier stock runs of that day used drafts of the same scripts, whose checks differ in
places, on the same v26.09 code. Patched is the branch `dnv/blobstore-prototype` at 6b7449242
(fb2ae0a83 and 29 patch commits on v26.09), run on 2026-12-06. Debug build unless a bullet says
release. No real drive, mirror or gate was involved. Folders are under
`results/` (local only, not in the repo). The prototype's plan is
`blobstore/docs/blobstore_prototype_plan.md` (its section 5 describes the tests F0 to F13) and its status file
is `blobstore/docs/PROGRESS.md`, both in `spdk_prototype/`.

- Item 2 (tear down a deposed primary under faults), answered in part. F4
  `failing_base_teardown.sh` runs in the CN process alone, with the store on an error bdev that
  fails every IO. Case `resize_dirty`: a malloc base of 256 MiB, a thick lvol of 32 MiB, and a
  resize to 64 MiB that fails at its extent-page write and leaves the blob dirty. Case
  `takeover_dirty`: an aio base of 1 GiB, a clean stop and a clean load, then a rename that
  fails at the store's mark-dirty step. Then `bdev_error_delete`, a hot-remove of the base.
  Stock, 5 of 5 runs: both cases hung. No answer came within 60 s, the store was still listed,
  the base still claimed, the log said "Could not close blob on lvol", and the process stayed
  alive. In that state `bdev_lvol_get_lvols` with no arguments crashed the process
  (segmentation fault in both cases of the one run that had this opt-in probe). Patched, debug
  and release: the delete answered in 0 s, no store and no lvol were left, the base could be
  deleted, and the process stayed up. F10 `load_unload_rpc.sh` ran on the patched builds only,
  because its RPCs are new, with a DN aio base of 4 GiB. `bdev_lvol_unload_lvstore --abandon`
  ran while the host wrote 4 KiB blocks at random (fio, queue depth 16). The base's write,
  unmap and copy counts were the same right after the answer and 2 s later (debug 7,967/0/0,
  release 8,446/0/0), the base was released, and the next load ran recovery and read back what
  was written before. With no host IO the abandon wrote nothing and left the on-disk clean flag
  at 0, where a plain unload at the same point made 4 writes and set it to 1 (the red check).
  An unload of a store whose base fails every IO answered -5 (EIO) in 0 s and released the
  base. Not answered: there is no mirror, gate or fence, so neither the held gate nor "no write
  reaches a leg" was tested beyond one base; the faults hit a resize and a rename, not first
  writes or a snapshot; the abandon ran on a healthy base; iostat does not count Write Zeroes,
  so the abandon check cannot see them. Folders: stock
  `20261205-203523-B-stock-final-failing_base_teardown`, `20261205-202051-B-f4-review`,
  `20261205-201238-B-f4-teardown`, `20261205-200825-B-f4-teardown` (the crash probe),
  `20261205-200452-B-f4-teardown`; patched `20261206-074117-B-r3fix-failing_base_teardown`,
  `20261206-080529-C-p16rel-failing_base_teardown`, `20261206-080539-B-r3fix-load_unload_rpc`,
  `20261206-080832-C-p16rel-load_unload_rpc`, and the red check
  `20261206-080659-B-r3fix-red-f10q-load_unload_rpc`. VM-only, prototype.

## The promise that a volume never shows old bytes

| # | Test | Why | Feeds |
|---|---|---|---|
| 4 | Port the cn agent suite's isolation case: write part of a new cluster on legs that held old bytes, then read the rest of the cluster through the volume and on each leg. Run it with a base whose unmap leaves the data in place. | A thin lvol does not zero a new cluster. SPDK's own unit-test device zeroes on unmap, so upstream tests cannot see the problem. | Zero-on-allocate patch |
| 5 | On the drives that will be used: does a read after deallocate return zeros; is a 4 KiB write atomic, also through the mirror and NVMe-oF onto drives with 512-byte blocks; is Write Zeroes a native command on every hop (mirror, bdev_nvme, the disk node's lvol, the drive)? | "No cache" covers none of these three. The blobstore needs 4 KiB atomic writes for its metadata pages. | `DECISIONS.md` decision 2; drive requirements |
| 6 | Time a Write Zeroes of 1 MiB and of 16 MiB on those drives. | With zero-on-allocate every first write into a cluster costs one. If any hop turns it into real writes of zeros, fresh-space writes are capped at a few hundred MiB/s per IO thread on 10 GbE (computed). | `DECISIONS.md` O5 |

Results added on 2026-12-06 (VM-only, prototype):

Setup and paths as in the block under the first table of this file: the blobstore prototype's
VM, aio or malloc bases, no real drive, mirror or gate; stock SPDK v26.09 (0bbb7fe4dccf), run
on 2026-12-05 (the `stock-final` runs with the scripts of the test commit fb2ae0a83, the
earlier ones with drafts of them); patched `dnv/blobstore-prototype` at 6b7449242, run on
2026-12-06; debug build unless a bullet says release; folders under
`results/` (local only, not in the repo).

- Item 4 (old bytes in a new cluster), answered in part. F1 `zero_on_alloc.sh`, case
  `old_bytes`, runs in the CN process alone, on a CN-local aio base of 256 MiB (`--fallocate`)
  with 1 MiB clusters and clear method none. A thick lvol fills every free cluster with 0xA5
  and is deleted with clear method none, so the old bytes stay on the base; this stands in for
  a base whose unmap leaves the data. Then a thin lvol of 64 MiB takes a 4 KiB write at offset
  0 from the host, and the rest of that cluster is read through the host. Stock, 4 of 4 runs:
  all 1,044,480 bytes read 0xA5. Patched, with `bdev_lvol_set_options --zero-on-allocate`
  before init: all zero, debug and release. The same through Write Zeroes: a 4 KiB Write Zeroes
  into a never-written cluster left 1,044,480 bytes of 0xA5 visible on stock, and allocated
  nothing and read zeros on the patched build (item 5). F11 `options_config.sh` (patched, debug
  and release) ran the same case on a CN whose switch was set only by a config saved with
  `save_config` and replayed at start, and on a store loaded by examine: all zero in both. Not
  answered: one base, no mirror and no legs, so "on each leg" was not read; this is not the cn
  agent suite's case itself; thick lvols are not zeroed (by design of the patch). Folders:
  stock `20261205-203451-B-stock-final-zero_on_alloc`, `20261205-201448-B-f1-zoa-review`,
  `20261205-200814-B-f1-zoa`, `20261205-200549-B-f1-zoa`; patched
  `20261206-073701-B-r3fix-zero_on_alloc`, `20261206-074159-C-p16rel-zero_on_alloc`,
  `20261206-080618-B-r3fix-options_config`, `20261206-081152-C-p16rel-options_config`. VM-only,
  prototype.
- Item 5 (deallocate, 4 KiB atomic writes, native Write Zeroes), answered in part: Write Zeroes
  only, and only on a path the item does not list, from the kernel host over NVMe/TCP to an
  SPDK target and an lvol in the same process. There was no mirror, no bdev_nvme, no disk node
  and no drive. F1 `zero_on_alloc.sh`, cases `wz_noop` and `wz_allocated`, runs in the CN
  process alone: a CN-local aio base of 256 MiB (`--fallocate`) on the VM's virtual disk, 1 MiB
  clusters, and a thin lvol of 64 MiB exported over NVMe/TCP to the VM's kernel host (Linux
  7.0.0-44, nvme-cli 2.16). On that path, on both builds, Write Zeroes is a native command. The
  controller advertises it (ONCS 0x12D, bit 3), the host allows 16 MiB per command, and the
  lvol bdev reports it as supported. The lvol's write count stayed 0 across `nvme write-zeroes`
  and across the kernel's own zero-out (`blkdiscard -z`), so neither the host nor the target
  turned them into writes. The target reports DLFEAT=0; by the kernel's rule the host then
  never sets the deallocate bit (a reading of the kernel, not observed). Stock, 4 of 4 runs: a
  Write Zeroes to never-written space allocates a cluster (a whole cluster: free clusters 253
  to 252; 4 KiB: 252 to 251), and the 4 KiB one leaves the other 1,044,480 bytes of its new
  cluster holding old bytes (0xA5). Patched with zero-on-allocate on (the shortcut needs the
  switch): no cluster allocated, and both ranges read zeros. Inside an allocated cluster a
  4 KiB Write Zeroes zeroed only that block, on both builds. Not answered: what a read after
  deallocate returns (not tested); 4 KiB write atomicity (not tested); whether the lvol's
  zeroing reaches the aio base as a native command (not observed in F1); bdev_nvme (not on F1's
  path); the mirror, a DN's lvol, real drives and 512-byte blocks (none in the VM). Later, in
  the same VM, M3 and M2 (items 6 and 17) saw bdev_nvme carry Write Zeroes over NVMe/TCP
  loopback without data, and the zeroing of a CN lvol reach a DN's aio base (`--fallocate`)
  through bdev_nvme without zero data, the DN file growing in unwritten blocks
  (VM-only, emulated devices, prototype). Folders: stock
  `20261205-203451-B-stock-final-zero_on_alloc`, `20261205-201448-B-f1-zoa-review`,
  `20261205-200814-B-f1-zoa`, `20261205-200549-B-f1-zoa`; patched
  `20261206-073701-B-r3fix-zero_on_alloc`, `20261206-074159-C-p16rel-zero_on_alloc`. VM-only,
  prototype.
- Item 6 (time of a Write Zeroes of 1 MiB and of 16 MiB), answered only for this VM's emulated
  devices, not for drives. M3 (plan 8.2) times Write Zeroes in bdevperf at queue depth 1, 15 s
  per cell, at 1, 4 and 16 MiB, in 3 runs; values are median [min-max] over the runs. Release
  build at 6b7449242, run on 2026-12-06. The VM has no NVMe: its only disk is an emulated IDE
  disk (PIIX3, queue depth 1), and every base is an aio bdev on an ext4 file on it. Four bases:
  aio with `--fallocate` in the bdevperf process; the same in a DN process, exported over
  NVMe/TCP loopback and attached with bdev_nvme; aio without `--fallocate`, local (through a
  passthru bdev) and on a DN over NVMe/TCP. Native: with `--fallocate` the aio module carries
  out Write Zeroes as ext4 `fallocate(FALLOC_FL_ZERO_RANGE)`, which changes metadata only, so
  the time did not depend on the size. 1 MiB and 16 MiB both took 0.6 µs at p50 locally
  (medians 1.46 to 1.54 million per second) and 4.3 µs at p50 over NVMe/TCP loopback (p99
  19 µs; about 212,000 to 214,000 per second). No data byte reached the wire or the base. This
  says nothing about drives. Emulated: aio without `--fallocate` has no Write Zeroes, so the
  bdev layer writes zeros (9, 33 and 129 base writes per 1, 4 and 16 MiB; one data byte per
  byte zeroed). The bdev still reports Write Zeroes as supported, and the nvmf target still
  advertises it (ONCS 0x129, against 0x12D with `--fallocate`: only the Dataset Management bit
  differs). So neither `supported_io_types` nor ONCS tells native from emulated. Over NVMe/TCP
  the command crossed without data and the DN wrote the zeros. At p50, 1 MiB took 1,543 µs
  [1,215-1,576] locally and 1,215 µs [1,215-1,220] over NVMe/TCP; 16 MiB took 22,149 µs
  [16,721-22,236] and 16,721 µs [16,634-16,809]. That is 1.04 to 1.58 ms per MiB at p50 over
  all runs and sizes. The emulated cells zeroed 397 to 548 MiB/s (medians; single runs 327 to
  593), and every one had multi-second stalls of the virtual disk (max 2.7 to 8.7 s). Compared
  with the item's estimate, as an observation in this VM only: the emulated cells also zeroed a
  few hundred MiB/s, and M2's first writes with emulated zeroing (item 17) took fresh clusters
  at 528 MiB/s (1 MiB clusters) and 764 MiB/s (4 MiB) at queue depth 1, computed as cluster
  size times first writes per second. But the limit was not the one the estimate assumes (zeros
  sent over 10 GbE): it was the virtual disk; the zeros were written on the DN, and none
  crossed the wire. Not answered: any drive (there is no NVMe in the VM, so not even an
  emulated NVMe disk was timed); whether a drive deallocates or writes for a Write Zeroes; a
  Write Zeroes through an lvol or a mirror. Folder `20261206-0752-m2m3` (`summary.md`,
  `tables.md`), runs `20261206-091103-C-m2m3v2-m3-r1`, `20261206-092120-C-m2m3v2-m3-r2` and
  `20261206-093054-C-m2m3v2-m3-r3` in its `runs/`. VM-only, emulated devices, prototype.

## Leg failure handling

| # | Test | Why | Feeds |
|---|---|---|---|
| 7 | Bound a leg's IO: stop the disk node's process with SIGSTOP (not only a cut link) and measure when the mirror gets its IO back, with (a) `transport_ack_timeout` plus the mirror's own deadline and `spdk_bdev_reset()`, and (b) legs attached through the C API with a short admin timeout. | The obvious setting (`timeout_us` with reset) can stall an SPDK thread for up to 30 s against a silent target (read in code, `CORRECTIONS.md` B4). The reconnect path was not traced to the end. | Mirror deadline design |
| 8 | Measure the time of a controller reset plus reconnect to a healthy disk node, and the error burst it causes on every other leg of that disk node. | A reset is the only way to end a stuck leg IO and it is controller-wide. | One controller per CN–DN pair or per leg (`DECISIONS.md` O4) |
| 9 | How `TCP_USER_TIMEOUT` behaves on the lab kernel, and when kernel TCP gives up without it. | With defaults nothing in SPDK notices a silent target. | bdev_nvme settings |
| 10 | Rebuild and resync throughput over NVMe/TCP, with the copy passing through the CN. | A full copy of a 1 TiB leg is at best about 15 minutes on 10 GbE (computed). | Region size; migration budget |
| 27 | Delay one leg write past its deadline, let the mirror reset the controller and catch the leg up, then release the delayed write: the legs must not differ. Also: a deposed primary kept alive with one leg not fenced, and a promotion with one disk node down. | A late write of the earlier association can land after the catch-up (`attack_mirror-protocol-breaker.md` schedule 4; `facts_mirror-needs.md` Q4-leg-return, risks). The mirror must open its channels while a leg is missing, or a takeover with one DN down fails (Q4-leg-return). Round 1 asked for these fault cases (`ticket-safety` recommendations). | The mirror's rules; the fence (`topics/08`) |
| 28 | A DN restart under writes: what each mirror with a leg on that DN does, and how long until every leg is back in sync. | The operations reader asked for it before any commitment (`ops-engineering` recommendations). Every mirror with a leg there must take its leg back: 256 mirrors on the example node with 12 DNs (computed, `attack_layering-and-shape-skeptic.md` L8). | Membership change in one step; DN upgrade |
| 29 | For the chosen region and map-block sizes: the time of a first write into a map block that is not yet dirty, over NVMe/TCP, and the amount resynced after a failover (measure or model). | The map block must be durable on every in-sync leg before the data, which is one more network round (`facts_kernel-raid-designs.md` Q2-format-durability). With whole-block marking one touched 512-byte map block can mean 32 MiB or more to resync (computed, Q2-fastpath-clean; questions). | Region size (`DECISIONS.md` O5) |
| 30 | The cost of the lease's leg probes at 256 pools times their slices times three legs, and a lease length that fits it. | The lease needs a probe of every leg on a timer (`attack_mirror-protocol-breaker.md` O7, questions). | Lease design (`topics/08`) |

## Holds and hosts

| # | Test | Why | Feeds |
|---|---|---|---|
| 11 | Holds against real Linux hosts, on each host kernel that will be supported: a hold that reaches its deadline; an ANA flip during a hold; the host's 30 s IO timeout followed by a reconnect with the duplicate-host policy on; what a held busy volume does to the bdev IO pool and the buffer pools of other volumes. | A quiesce has no timeout. IO that a host gave up can run at resume. Held IO pins shared pool entries. | Gate module design |
| 12 | A planned handover seen by a host on Linux 7.0 (or 7.3) and on a kernel with the 7.4-rc5 multipath rule: all paths inaccessible, all controllers live. | 7.0 queues without limit, and 7.3 has the same rule (spot check S3); mainline at 7.4-rc5, read on 2026-12-04, fails the IO at once (read in source). Which release first carries the new rule is not known. | `DECISIONS.md` O10; a possible target patch for ANA "change" |
| 13 | The duplicate-host policy on the host-facing target: a host that times out and reconnects while its old writes are still held. Record what the host does with the refused Connect. | The reviewer's reasoning says this closes the stale-write route with one active CN; it was not tested. Spot check S2 read that the refusal carries Internal Device Error with the do-not-retry bit clear over NVMe/TCP, so a Linux host should retry after each reconnect delay; that was not run either. | Single-active stale-write protection |
| 31 | On the lab hosts: the IO scheduler of each path device (`nvmeXcYnZ`), and every host rule the design relies on, on the distribution kernel itself. | The lab's Ubuntu kernel carries patches that nobody could read; only three functions were compared, by disassembly (`linux-host-multipath.md`, other findings). A path device with one IO queue gets mq-deadline (`linux-host-mechanics.md` H6). | Host requirements (`DECISIONS.md` O10) |
| 32 | Does a Linux host keep its device when a namespace is removed and added again, with the same NSID and identifiers, under one subsystem pause? | The target side reads as possible, so dnv could re-back a namespace without a module (`facts_module-api-and-suspend.md` Q7-existing-tools, questions). The host side was not checked. | The hold on top of a volume |
| 33 | The Identify data that a host sees from the primary and from each standby: the write-cache bit, the firmware revision during a rolling upgrade, the size during a resize. | The write-cache bit depends on the order of attach, the firmware revision differs during a rolling upgrade, and sizes differ during a resize (`nvmf-target`, questions). A path whose size differs from the multipath node is switched off (`linux-host-multipath.md`, other findings). | What a standby shows (`DECISIONS.md` O16) |
| 34 | The race between an IO-queue Connect and host removal: it should end in an RPC timeout, never in a false success. | That is the reader's reading of the code; not tested (`nvmf-target`, questions). | The fence on a DN |
| 35 | The app thread's load with thousands of bdev_nvme controllers and admin queues, and the cost of frequent subsystem pauses and ANA log builds with many namespaces and hosts. | All admin queues are polled every 10 ms on the app thread, which also runs the RPCs, the lvol store metadata and the resets (`bdev-nvme` Q6-queues; `facts_mirror-needs.md` Q6-threads). Not quantified (`bdev-nvme`, `nvmf-target`, questions). | Controller granularity (`DECISIONS.md` O4); node sizing |

## The lvol store

| # | Test | Why | Feeds |
|---|---|---|---|
| 14 | Snapshot, and snapshot delete, of a volume that already has a snapshot, under random writes, on a debug build. Then the same with a full drain of every writer before the snapshot. | Two readers traced a race that can overwrite metadata page 0. A snapshot delete rewrites the clone's extent pages outside the per-page queue, so it needs the same drain (read in code). The upstream guard (review 29555) was open when read on 2026-12-04. | Snapshot procedure; patch list |
| 15 | Power-cut injection at every step of snapshot create and snapshot delete. | Longhorn reports that an interrupted snapshot delete can corrupt (web, issue 14474). It was not checked which of those bugs the 26.09 tree has. | Whether snapshots can be used in the first release |
| 16 | Crash injection inside an allocation, with a second write into the same new cluster in flight. | The allocation window: such a write can be acknowledged before its mapping is durable (read in code; upstream review 29556 open). | `DECISIONS.md` O12 |
| 17 | The first-write rate and latency with zero-on-allocate at the chosen cluster size, and the write rate right after a snapshot (every first write copies a whole cluster through the CN). | Three to four serial network rounds per first write; one allocation at a time per IO thread per store (read in code; rates computed). | `DECISIONS.md` O1, O5 |
| 18 | The fill rate of a volume that grows as it fills. | Under CSI a volume starts at one eighth; today each grow takes about 4 s. | `DECISIONS.md` O7 |
| 19 | A base failure during a metadata change, followed by teardown. | The store's in-memory state is inconsistent after a metadata write error and there is no fail-stop (read in code). | The rule that the layer below latches |
| 36 | Only if external-snapshot clones are used: can a source bdev that went away while a clone held it be attached again without restarting the application? | Not tested; the lvol module only logs the removal (`lvol-features` Q3b, questions). | Clone design |

Results added on 2026-12-06 (VM-only, prototype):

Setup and paths as in the block under the first table of this file: the blobstore prototype's
VM, aio or malloc bases, no real drive, mirror or gate; stock SPDK v26.09 (0bbb7fe4dccf), run
on 2026-12-05 (the `stock-final` runs with the scripts of the test commit fb2ae0a83, the
earlier ones with drafts of them); patched `dnv/blobstore-prototype` at 6b7449242, run on
2026-12-06; debug build unless a bullet says release; folders under
`results/` (local only, not in the repo).

- Item 14 (snapshot race under random writes, debug build), answered in part. F3
  `snapshot_md0_race.sh` wraps the reproducer posted on SPDK issue 3113: one bdevperf process
  on its own sparse 32 GiB aio file (no NVMe-oF), a thin 256 MiB lvol with 32 KiB clusters, and
  4 KiB random writes at queue depth 32 on four cores. A snapshot is taken every 0.2 s for 20 s
  per round, so every snapshot after the first is of a volume that already has one. After each
  round md page 0 is checked and the store is reloaded in `spdk_tgt`. Stock: every full run
  reproduced the race in round 1. Debug, 5 of 5, within 9 to 11 s of the start of the run:
  bdevperf aborted on `assert(ctx->extent_page != 0)` in `blob_insert_cluster_msg`. Release,
  4 of 4: after the round, md page 0 held a page of the lvol with a valid CRC (blob
  0x100000001; by the race's mechanism, its extent page), and the store did not load after a
  restart. Patched: not reproduced in 5 rounds (debug, 54 to 59 snapshots per round), in 10
  rounds (debug, 37 to 65 per round, 427 s) or in 30 rounds (release, 57 to 64 per round,
  1,345 s). Not answered: snapshot delete was not tested; the variant with a full drain of
  every writer before each snapshot was not run; no mirror. Folders: stock debug
  `20261205-203512-B-stock-final-snapshot_md0_race`, `20261205-201637-B-f3rev-full`,
  `20261205-200547-B-f3-md0race-3`, `20261205-200423-B-f3-md0race-2`,
  `20261205-200259-B-f3-md0race`; stock release `20261205-201755-C-f3rev-full`,
  `20261205-200737-C-f3-md0race-3`, `20261205-200435-C-f3-md0race-2`,
  `20261205-200327-C-f3-md0race`; patched `20261206-073730-B-r3fix-snapshot_md0_race`,
  `20261206-081325-B-p16-f3x10-snapshot_md0_race`,
  `20261206-074255-C-p16rel-snapshot_md0_race`. VM-only, prototype.
- Item 16 (crash inside an allocation with a second write in flight), answered in part. F2
  `alloc_window.sh`: a DN aio base of 4 GiB exported over NVMe/TCP to the CN, an error bdev on
  it in the CN, 1 MiB clusters, and a thin 1 GiB lvol exported to the host. After a first write
  to cluster 0, the error bdev holds the next base write. Write A goes to cluster 1 (its
  extent-page write is the held IO), then write B 4 KiB further into cluster 1; then `kill -9`
  of the CN, a restart and an unclean load. Stock, 5 of 5 runs: B was acknowledged (status 0,
  within 5 to 6 ms) while A was still held, and after the unclean load B read back as zeros;
  cluster 0 kept its data. In the 4 runs that traced the base's IO, the held IO was A's
  extent-page write and B's data had reached the base. A and B ran on two cores in two runs and
  on one core in one (not recorded in the other two). Patched, debug and release: B was not
  acknowledged before the kill (its dd failed when the host lost the controller), and every
  acknowledged write read back. Not answered: the crash is a kill of the CN process only, while
  the DN process and its file live on; no power cut and no node reset (the plan's guest-reset
  crash model was skipped: the VM has no emulated NVMe disks and sysrq is not enabled); no
  mirror; stock ran on the debug build only. Folders: stock
  `20261205-203459-B-stock-final-alloc_window`, `20261205-201725-B-f2-review`,
  `20261205-200958-B-f2-alloc-window`, `20261205-200823-B-f2-alloc-window`,
  `20261205-200656-B-f2-alloc-window` (the one run without a trace of the base's IO); patched
  `20261206-073712-B-r3fix-alloc_window`, `20261206-074219-C-p16rel-alloc_window`. VM-only,
  prototype.
- Item 17 (first writes with zero-on-allocate), answered in part, at 1 MiB and 4 MiB clusters
  (`DECISIONS.md` O5 leaves the size open). The write rate right after a snapshot was **not**
  measured. M2 (plan 8.2): the VM's kernel host writes 4 KiB blocks over NVMe/TCP loopback to a
  thin lvol on the CN, whose base is a DN's aio bdev attached over NVMe/TCP. Release build at
  6b7449242, run on 2026-12-06; clear method none; `bdev_lvol_set_options --zero-on-allocate`
  on or off; 3 rounds with fresh processes and files, on and off paired in each round. Three DN
  bases, ext4 files on the VM's emulated IDE disk: aio with `--fallocate` on a sparse file
  (native Write Zeroes, that is ext4 ZERO_RANGE as in item 6), the same on a preallocated file
  (a control), and aio without `--fallocate` (the DN writes the zeros). fio writes once into
  each never-written cluster (2,048 clusters per pass native, 512 emulated) at queue depth 1
  and 32, then overwrites the same blocks. It runs on one core, so there is one host queue and
  one CN channel. Unless a sentence says otherwise, a range spans the configurations, each
  value a median of the 3 rounds. Zeroing off, queue depth 1: a first write took 538 to 546 µs
  at p50 and an overwrite 273 to 282 µs; the gap was 242 to 274 µs per round. The CN sent the
  DN about 8 KiB per first write (the data and one 4 KiB metadata write), so the gap fits one
  more serial write; that attribution is inferred, as no trace splits the time. Native zeroing,
  queue depth 1: +10.8 µs at p50 (median of 12 pairs: two cluster sizes, sparse and
  preallocated, three rounds; range -14 to +27 µs). That is about 2% of a first write, within
  the 5 to 26 µs by which the off baseline moved between rounds. First writes per second were
  1,785 to 1,807 on, against 1,812 to 1,846 off. The DN file grew by the zeroed size in
  unwritten blocks, and no zero data reached the DN's base. At queue depth 32 native zeroing
  added 0.73 to 1.34 ms at p50 on about 15 ms and cost 4 to 7% of first writes per second.
  Emulated zeroing added 1.31 ms at p50 at 1 MiB clusters and 4.65 ms at 4 MiB (p50 1,862 and
  5,189 µs; 528 and 191 first writes per second). The DN's base wrote 1,032 KiB and 4,104 KiB
  per first write while the CN sent about 8 KiB, so no zeros crossed the wire. At queue depth
  32 it did not scale: 570 and 193 per second, p50 56 and 165 ms. Queue depth 32 barely helped
  even with zeroing off: 2,106 to 2,160 first writes per second, 1.15 to 1.19 times queue depth
  1 (with native zeroing 2,000 to 2,035, 1.12 to 1.14 times), while overwrites, in every
  configuration, gained only 1.3 to 1.4 times (4,530 to 4,982 per second) on this disk of queue
  depth 1. One allocation at a time per channel and the disk both limit, and the runs do not
  separate them. Fill: fio wrote 4 KiB blocks at random into a fresh 2 GiB thin lvol until
  every cluster was allocated. Most writes landed in clusters already allocated: in every run
  15,905 to 16,003 writes (about 62 MiB of data) allocated the 2,048 clusters of 1 MiB, and
  2,771 to 2,833 (about 11 MiB) the 512 clusters of 4 MiB. With zeroing off or native every
  cluster was allocated in 5.43 to 5.50 s (1 MiB clusters) and 0.95 to 0.96 s (4 MiB) at queue
  depth 1, and in 3.98 to 4.03 s and 0.74 to 0.75 s at 32; with emulated zeroing in 10.00 s and
  3.42 s at queue depth 1, and 8.52 s and 3.16 s at 32. The MiB/s that `tables.md` gives for
  the fill is fio's 4 KiB data rate over that time, not an allocation rate: 11.25 to
  11.43 MiB/s at queue depth 1 and 14.54 to 15.60 MiB/s at 32 with zeroing off or native, and
  with emulated zeroing 6.22 and 3.17 MiB/s at queue depth 1 and 7.32 and 3.49 MiB/s at 32.
  Compared with the item's premise, as an observation in this VM only: with zeroing off a first
  write made two serial writes to the DN, and with zeroing on the Write Zeroes made a third
  (the order is read in code), which cost about 11 µs here when native. There was no mirror, so
  no fourth round, and every hop was loopback, so no round over a real network was timed. Not
  answered: the write rate right after a snapshot (every first write copying a whole cluster),
  as M2 took no snapshot; first writes that cover a whole cluster; more than one CN channel; a
  mirror, legs, a real network and drives. Folder `20261206-0752-m2m3` (`summary.md`,
  `tables.md`), runs `20261206-091601-C-m2m3v2-m2-r1`, `20261206-092536-C-m2m3v2-m2-r2` and
  `20261206-093516-C-m2m3v2-m2-r3` in its `runs/`. VM-only, emulated devices, prototype.
- Item 19 (a base failure during a metadata change, then teardown), answered in part. F4
  `failing_base_teardown.sh` runs in the CN process alone, with the store on an error bdev set
  to fail every IO. Case `resize_dirty`: a malloc base of 256 MiB and a thick lvol of 32 MiB;
  `bdev_lvol_resize` to 64 MiB fails at its extent-page write. Afterwards the lvol reports 64
  allocated clusters while its bdev stays at 32 MiB (8,192 blocks of 4 KiB), on both builds:
  the patched series does not change this inconsistency, it only makes the teardown answer.
  Case `takeover_dirty`: an aio base of 1 GiB, a clean stop and a clean load, then
  `bdev_lvol_rename` fails at the store's mark-dirty step. Teardown: `bdev_error_delete`, a
  hot-remove of the base. Stock, 5 of 5 runs: in both cases no answer came within 60 s, the
  store was still listed, the base still claimed, the log said "Could not close blob on lvol",
  and the process stayed alive. `bdev_lvol_get_lvols` with no arguments then crashed the
  process (segmentation fault in both cases of the one run that had this opt-in probe; the
  crash site was not checked, as the VM has no debugger), which fits the use-after-free in
  `CORRECTIONS.md` H2. Patched, debug and release: the delete answered in 0 s, no store and no
  lvol were left, and the base could be deleted. Not answered: two metadata changes only (no
  first write into a fresh range, no snapshot, no delete); every IO failing on one base, not
  partial or slow failures and not a mirror; what the store does with further IO after the
  error, and the rule that the layer below latches its first error, were not tested. Folders:
  stock `20261205-203523-B-stock-final-failing_base_teardown`, `20261205-202051-B-f4-review`,
  `20261205-201238-B-f4-teardown`, `20261205-200825-B-f4-teardown` (the crash probe),
  `20261205-200452-B-f4-teardown`; patched `20261206-074117-B-r3fix-failing_base_teardown`,
  `20261206-080529-C-p16rel-failing_base_teardown`. VM-only, prototype.

## The stripe (only if stock raid0 is used)

| # | Test | Why | Feeds |
|---|---|---|---|
| 37 | Write a valid SPDK raid superblock at block 0 of a volume, then create that volume's raid0 again. | Creating a stock raid reads block 0 of every new member for a raid superblock, whatever the superblock option says, and a valid superblock of another raid makes the create fail (`raid0-shared` X1-lba0-probe; spot check S1). Two readers read it; the tenant case was not run. | The stripe (`DECISIONS.md` O16) |

## The node

| # | Test | Why | Feeds |
|---|---|---|---|
| 20 | Idle and loaded CPU, and hugepage memory, at dnv's limits (1024 sides on a disk node, 256 cntlrs on a controller node), with the pool sizes set on purpose. Also: can the lab desktop give each CN guest a busy core and each data-plane guest 0.5 to 1 GiB of hugepages? | Estimates: about 0.5 to 1 GiB per process; 0.65 to 0.9 MiB per TCP queue pair (`CORRECTIONS.md` B10); about 0.8 to 0.85 GiB of channel memory for the example node; one busy core at least on each CN. Nobody measured the desktop. | Node sizing; the lab |
| 21 | IOPS per core with three extra bdev layers between the target and the legs. | One host write takes 8 bdev IO structures in the drafted stack against 5 in a stock one (counted in code); the CPU cost was not measured. | Layering |
| 22 | Does the whole stack work with `--no-huge`? | No SPDK test was found for it. | The lab and the tutorials |
| 23 | Does the 26.09 out-of-tree passthru example build against an installed SPDK? | It includes a generated internal header (read in code); the reader expects it not to build. | Build setup |
| 24 | Is `spdk_bdev_unquiesce()` safe from a thread other than the one that quiesced? | The code has no check and no test covers it. | Module design |

## The mirror's rules

| # | Work | Why |
|---|---|---|
| 25 | Write the mirror's rules as a state machine and check them with a model that also covers the region map, timing, imperfect fencing and the lease. | The small model in `raw/mirror_label_model/` covers the label and in-sync-set rules only. The draft rules were broken twelve ways before the corrections. One bounded run of that model (`grant_not_renewed`, `results.txt` line 28: depth 9, four terms, without the rule against one-leg labels and without re-creation) found no loss when the one-leg grant is not renewed at each term, while the protocol skeptic's rules ask for renewal. The full check should settle whether renewal is needed. |
| 26 | Randomized crash-and-compare runs for the region map: kill and power-cut with a checker that reads every leg; a leg failure together with a failover. | Each bug the kernel's lockless bitmap had after its release was an ordering mistake between the map, the copy and the writers. |
| 38 | A fault-injection suite for the exact nesting of the chosen shape, with a checker that reads every leg. | Upstream barely tests either nesting: an lvol store on a mirror has one test, on SPDK's raid1 over two local files; shallow copy and set-parent have one short test (`attack_layering-and-shape-skeptic.md` L15). |

## Web facts to read again before relying on them

They were read on 2026-12-03 and 2026-12-04, some through a tool that summarises pages.

- The state of SPDK upstream reviews 29524, 29525 (batched recovery), 29555 (snapshot race)
  and 29556 (allocation window). All four were open.
- Whether the fix for SPDK issue 3940 (creating an lvol store on raid1 hangs) is in the tree
  that ships.
- The Linux patch series for the ghost-write problem (TP8028 cross-controller reset, and the
  TP4129 hold). Version 7 was posted on 2026-11-13; nothing was merged.
- Which released Linux kernel first carries the 7.4-rc5 rule for IO when no path is usable.
  It came after 7.3 (spot check S3).
- NVMe Base Specification 2.4, ratified 2026-07-31, was not read: does it change the TP4129
  or TP8028 text (`prior-art-recheck.md`, other findings)?
- Longhorn issue 14474 (interrupted snapshot delete) and the fixes in its SPDK fork.
- What Mayastor does for snapshots when a replica is rebuilt.
- Which Mayastor release first carries its rule for an unclean nexus that was recorded as
  shared; it was read in the develop branch only (`prior-art-recheck.md` P3, other findings).

## Only if multi-active is taken up again

- A host test of the ticket assumptions: trace the tag walk at queue depth 1; inject the two
  refusal statuses and record the retry's path, queue, tag, count and the final error.
- Independent targets with one subsystem NQN, all optimized, under Linux round robin, on
  every supported kernel. No upstream test covers it.
- The refusal rate in the spec's count-only mode on real commit workloads.
- Model-check the ticket argument, build the data oracle and run the spec's tests T1 to T10
  first (`prior-art` recommendations); run the spec's test T8 on the real stack, and a
  relay-to-owner link reset while the counter's low 32 bits are above 2^31 (`ticket-safety`
  recommendations).
- Whether an NVMe/TCP loopback inside one SPDK process works reliably, and its cost per IO
  (`raid0-shared`, questions).
