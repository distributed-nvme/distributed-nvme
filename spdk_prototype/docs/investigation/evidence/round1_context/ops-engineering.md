# Shipping an SPDK application as the data plane: engineering and operations

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 1: context and design analysis |
| Produced | 2026-12-03, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-context-wf_949e6d11-227.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The reader's summary

Shipping an SPDK application as dnv's data plane is feasible, and it gives dnv control it lacks today (ending a host's connection, timeouts, metadata written before a thin write is answered). But "easy" is wrong, and several things the kernel gives today are missing in the 26.09 tree. A flush cannot pass an lvol and blobstore never flushes its device, so a host's fsync reaches no disk. Thin lvols read zeros only where unmap zeroed. No stock bdev keeps dnv's partition and loop-file disks with production discard and a non-blocking flush. One process holds every pool: its restart or crash stops all IO on the node, there is no live upgrade, and dnv's lockstep upgrade rests on the kernel serving meanwhile. A dirty lvstore is recovered with one serial read per metadata page, about 262,144 per TiB at defaults, on every takeover. Automatic examine lets any node, or bytes a tenant wrote, assemble and write shared metadata unless it is switched off. Controller nodes cannot use interrupt mode, so each burns a core; a node needs roughly 0.5 to 1 GiB of hugepages (estimate, not measured). The ticket spec patches internals of lib/nvmf and raid's internals are private, so a fork is certain; 26.09 is not an LTS and SPDK promises no ABI stability. raid1 is young, has no bitmap and one maintainer. The given tree lacks DPDK and cannot be built as is. In the plan's favour: SPDK's fault-injection tools and a stoppable user-space process make the spec's tests easier. dnv's agents and their tests would be rewritten.

## Issues

### OPS-01. A flush cannot pass an lvol, and blobstore never flushes its device

**Severity:** critical. **Kind:** safety. **Basis:** `verified_in_source`.

**Analysis.** The lvol bdev accepts WRITE, UNMAP, WRITE_ZEROES, RESET, READ and the two SEEK types, not FLUSH. Blobstore declares a flush op for its device, but no code calls it and blob_bdev does not set it. raid reports no write cache and passes a flush only if every member takes one. The NVMe-oF target answers success to a flush its bdev cannot take. bdev_nvme completes a flush locally unless enable_flush is set (default false). The plan's stack has two lvol layers, so a host's fsync reaches no disk; I read each hop, the end-to-end result is my inference. After a power cut, completed writes can be gone on all three legs at once, unless every drive has power-loss protection or its cache off. Today's kernel stack passes flushes.

**Fix, rule or lesson.** Choose one and write it in the scope page: (a) a node check that refuses a disk with a volatile write cache and no power-loss protection; or (b) a patch that gives lvol and blobstore a flush (lib/blob, module/blob/bdev, module/bdev/lvol, so a fork) plus enable_flush on every bdev_nvme.

**Evidence.**

- `spdk-26.09/module/bdev/lvol/vbdev_lvol.c` lines 843-860

  ~~~
  case SPDK_BDEV_IO_TYPE_SEEK_HOLE: return true; default: return false;
  ~~~

- `spdk-26.09/include/spdk/blob.h` lines 227

  ~~~
  void (*flush)(struct spdk_bs_dev *dev, struct spdk_io_channel *channel,
  ~~~

- `spdk-26.09/module/blob/bdev/blob_bdev.c` lines 505-510

  ~~~
  b->bs_dev.write_zeroes = bdev_blob_write_zeroes; b->bs_dev.unmap = bdev_blob_unmap;
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr_bdev.c` lines 705-713

  ~~~
  As for NVMeoF controller, SPDK always set volatile write cache bit to 1, return success for those block devices which can't support FLUSH command.
  ~~~

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 3440-3445 and 299

  ~~~
  if (!bdev->write_cache || !g_opts.enable_flush) { bdev_nvme_io_complete(nbdev_io, 0);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 1021-1036 and 1634

  ~~~
  raid_bdev_gen->write_cache = 0;
  ~~~


### OPS-02. One process holds every pool: a restart or a crash of the data plane stops all IO on the node

**Severity:** major. **Kind:** availability. **Basis:** `inferred_from_source`.

**Analysis.** Today the kernel serves while dnv's programs are stopped; the planned agent restart and the lockstep upgrade are built on that. An SPDK application owns every bdev and every NVMe-oF connection of its node; when it stops, all of them close. I found no live upgrade or state handover for the NVMe-oF target in the docs or the changelog. So each data-plane fix costs, node by node, a takeover of the slices the node owns, or a stall or rebuild of the legs it serves, and dnv has no rolling upgrade yet. A crash in any pool's path, or in dnv's own patch in the nvmf IO path, hits every pool of the node. dnv also runs one dn agent per disk (45 per guest in the lab); one polling SPDK process per disk is not affordable.

**Fix, rule or lesson.** Keep the SPDK process and the Go agent as separate units, so an agent restart stays harmless. Design and test a node-by-node upgrade of the data plane (move a CN's slices away first; bound a DN's absence) before the first release. Decide on one SPDK process per machine and on how several dn agents share it.

**Evidence.**

- `dnv/doc/human/operations.md` lines 1740-1741

  ~~~
  While the agent is stopped, what it built in the kernel goes on serving. Hosts keep reading and writing through the node.
  ~~~

- `dnv/doc/human/operations.md` lines 7279-7282

  ~~~
  a stopped agent, leave the devices, the connections and the mounts of their node in place, so the hosts' IO goes on while every program is stopped,
  ~~~

- `dnv/doc/human/scope.md` lines 82

  ~~~
  | Rolling upgrades | not yet; every program is upgraded at once |
  ~~~

- `dnv/doc/human/operations.md` lines 2029-2032

  ~~~
  `dnv-agent-dn@.service` for the disk node agents, one instance for each disk
  ~~~

- `dnv/doc/human/introduction.md` lines 712

  ~~~
  180 dn agents on four guests, at 32 slices
  ~~~


### OPS-03. Restart and takeover time: serial metadata replay of a dirty lvstore, RPC replay, full mirror copies

**Severity:** major. **Kind:** availability. **Basis:** `inferred_from_source`.

**Analysis.** lvstores and raids with a superblock come back by examine. The rest is replayed over JSON-RPC: startup options, aio bdevs, bdev_nvme attachments, raids without superblock, subsystems, namespaces, listeners, hosts, ANA states. The RPC server polls every 4 ms, so one call at a time gives about 250 calls a second. After an unclean stop blobstore reads every metadata page, one read at a time; an lvstore has one page per 4 MiB cluster by default, so 262,144 reads per TiB, about 50 s per TiB at 0.2 ms a read (my estimate, not measured). A thin lvstore is dirty once a cluster was allocated, so every takeover from a dead CN pays this. raid1 has no bitmap, so a leg failed out during a disk node's restart is copied in full; bdev_nvme does not reconnect by default.

**Fix, rule or lesson.** Measure a takeover with a dirty lvstore of production size before committing; today's measured pause is about 2 s at one slice. Choose cluster size and num_md_pages_per_cluster_ratio with that number in hand. Set bdev_nvme's reconnect options on purpose. Batch or parallelise the replay.

**Evidence.**

- `spdk-26.09/doc/blob.md` lines 216-219

  ~~~
  an improper shutdown is only a performance penalty on the next startup as the global metadata will need to be rebuilt based on a parsing of the per blob metadata.
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 4826-4832 and 4956-4965

  ~~~
  bs_sequence_read_dev(ctx->seq, ctx->page, lba, bs_byte_to_lba(ctx->bs, ctx->super->md_page_size), bs_load_replay_md_cpl, ctx);
  ~~~

- `spdk-26.09/lib/lvol/lvol.c` lines 621

  ~~~
  o->num_md_pages_per_cluster_ratio = 100;
  ~~~

- `spdk-26.09/include/spdk_internal/lvolstore.h` lines 17

  ~~~
  #define SPDK_LVS_OPTS_CLUSTER_SZ (4 * 1024 * 1024)
  ~~~

- `spdk-26.09/lib/init/rpc.c` lines 14

  ~~~
  #define RPC_SELECT_INTERVAL 4000 /* 4ms */
  ~~~

- `spdk-26.09/schema/schema.yaml` lines 1933-1935

  ~~~
  Time to wait until ctrlr is reconnected before deleting ctrlr.  -1 means infinite reconnects. 0 means no reconnect.
  ~~~


### OPS-04. The plan needs a fork of SPDK

**Severity:** major. **Kind:** effort. **Basis:** `verified_in_source`.

**Analysis.** The ticket spec's implementation map puts its hooks in spdk_nvmf_request_exec, _nvmf_request_complete and nvmf_ctrlr_process_io_cmd in lib/nvmf/ctrlr.c and in the write handlers of ctrlr_bdev.c. All exist in 26.09; the second is static, the third is not exported. The public API has a custom handler for admin commands only. The spec also lists changes to the bdev API and to the initiator. raid's internals are private: the public header holds two enums, the registration macro sits in the module's own header, the library exports no symbols, and a member can be added only into an empty slot. A flush through lvol means patches in lib/blob. What can stay outside: the application (spdk_tgt's main is 106 lines), new bdev modules and their RPCs, a custom admin command.

**Fix, rule or lesson.** Keep the in-tree diff to hook calls and one small registration API. Put the ticket logic, the mirror or clone logic and all RPCs in out-of-tree modules built with pkg-config. Prefer a new bdev module with its own on-disk signature over editing raid1 and its superblock. Offer the hooks upstream.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 394-396

  ~~~
  `spdk_nvmf_request_exec()` in `lib/nvmf/ctrlr.c`, where the request joins `qpair->outstanding`.
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5448-5449

  ~~~
  static void _nvmf_request_complete(void *ctx)
  ~~~

- `spdk-26.09/include/spdk/nvmf_cmd.h` lines 162

  ~~~
  void spdk_nvmf_set_custom_admin_cmd_hdlr(uint8_t opc, spdk_nvmf_custom_cmd_hdlr hdlr);
  ~~~

- `spdk-26.09/module/bdev/raid/Makefile` lines 21

  ~~~
  SPDK_MAP_FILE = $(SPDK_ROOT_DIR)/mk/spdk_blank.map
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3654-3659

  ~~~
  no empty slot found in raid bdev '%s' for new base bdev '%s'
  ~~~

- `new-repo/ticket-admission-spec.md` lines 417-423

  ~~~
  Missing in SPDK today, to be written:
  ~~~


### OPS-05. Carrying patches: three releases a year, only January is an LTS, no ABI promise, and nvmf moves most

**Severity:** major. **Kind:** effort. **Basis:** `verified_in_source`.

**Analysis.** SPDK releases in January, May and September. Only January is an LTS; other releases are supported until the next one. So 26.09, the tree the plan names, leaves support when 27.01 ships, about two months from today, and the spec says it was checked on v27.01-pre. The docs promise no ABI compatibility between releases, a deprecated API may go after one release, and internal headers carry no promise. In the changelog, nvmf, where the ticket patch goes, has 16 entries in v26.09 (10 remove or change behaviour) and 12 in v26.05; v26.09 moved DIF handling into the bdev layer and reworked the sock API. raid and blobstore are quiet: cheap to patch, and upstream is not adding what dnv misses. The IO path dnv would own is about 150,000 lines of C.

**Fix, rule or lesson.** Base the fork on the January LTS (27.01), not on 26.09, and rebase once a year. On every rebase run SPDK's unit tests and its raid, lvol and NVMe-oF TCP functional tests. Name an owner for the C code.

**Evidence.**

- `spdk-26.09/doc/releases.md` lines 9-11

  ~~~
  January is a Long Term Support (LTS) release, which is supported until the next LTS. Other releases are supported until the following release.
  ~~~

- `spdk-26.09/doc/libraries.md` lines 134

  ~~~
  There are currently no guarantees in SPDK of ABI compatibility between two major SPDK releases.
  ~~~

- `spdk-26.09/deprecation.md` lines 13

  ~~~
  ABI cannot be removed without providing deprecation notice for at least single SPDK release.
  ~~~

- `spdk-26.09/doc/libraries.md` lines 100-101

  ~~~
  These headers are *NOT* intended for general consumption.
  ~~~

- `spdk-26.09/CHANGELOG.md` lines 157

  ~~~
  DIF handling for the RDMA and TCP transports moved into the bdev layer.
  ~~~

- `new-repo/ticket-admission-spec.md` lines 390

  ~~~
  Function names verified at SPDK commit `5e718ba` (v27.01-pre). Re-check them in your tree.
  ~~~


### OPS-06. No stock bdev keeps dnv's disk model (whole disk, partition, loop file) with production discard and a non-blocking flush

**Severity:** major. **Kind:** spec_gap. **Basis:** `verified_in_source`.

**Analysis.** The userspace NVMe driver has every IO type, but takes a whole PCI device from the kernel: no partition, no loop file, and vfio-pci or uio on the node. The aio bdev works on any kernel device or file, but its flush is a synchronous fsync on the reactor thread, and its unmap and write-zeroes exist only behind an option the schema calls "Intended only for testing purposes due to synchronous syscall". A blocked reactor stalls every pool on that core. The uring bdev does READ and WRITE only, is not built by default and has no maintainer line. xnvme discards only through NVMe passthrough. So either production and lab run different disk paths, or dnv gives up discard to the disk, or dnv writes its own bdev.

**Fix, rule or lesson.** Decide the disk path before the design: (a) the userspace NVMe driver in production plus aio in lab and tutorials, both in the test matrix; or (b) dnv's own io_uring bdev with fsync and discard, out of tree. Rule: never run a bare scripts/setup.sh on a dnv node; it unbinds NVMe and virtio disks it judges unused.

**Evidence.**

- `spdk-26.09/schema/schema.yaml` lines 1845-1847

  ~~~
  Enable UNMAP and WRITE ZEROES support. Intended only for testing purposes due to synchronous syscall.
  ~~~

- `spdk-26.09/module/bdev/aio/bdev_aio.c` lines 309-311

  ~~~
  int rc = fsync(fdisk->fd);
  ~~~

- `spdk-26.09/module/bdev/uring/bdev_uring.c` lines 740-745

  ~~~
  case SPDK_BDEV_IO_TYPE_READ: case SPDK_BDEV_IO_TYPE_WRITE: return true; default: return false;
  ~~~

- `spdk-26.09/MAINTAINERS` lines 183-184

  ~~~
  IO_URING BDEV MODULE
  ~~~

- `spdk-26.09/scripts/setup.sh` lines 33-36

  ~~~
  NVMe and Virtio devices with active mountpoints will be ignored.
  ~~~

- `dnv/doc/human/introduction.md` lines 435

  ~~~
  Disks: the disk of a disk node, a whole disk or a partition, has 512-byte
  ~~~


### OPS-07. Interrupt mode works for a disk node's shape, not for a controller node

**Severity:** moderate. **Kind:** operations. **Basis:** `verified_in_source`.

**Analysis.** SPDK's support table lists the NVMe-oF TCP target and bdev_aio as working in interrupt mode, and a regression test runs that pair. raid and lvol register no steady pollers, so they are not in the way. But bdev_nvme refuses to attach a TCP controller when interrupt mode is on. A controller node attaches its legs and the other CNs' lvols over NVMe/TCP, so it must poll: at least one core at 100%, whatever the load, standbys included. The uring bdev and the uring sock have no interrupt support. The interrupt-mode pages do not use the word experimental; the scheduler page, which covers dynamic switching of reactors, does. The flag came in v24.01, the TCP target's support in v24.09.

**Fix, rule or lesson.** Run disk nodes with --interrupt-mode. Give each controller node, standbys too, a dedicated core. If idle CPU on controller nodes matters, interrupt support for the NVMe/TCP initiator is a patch in lib/nvme.

**Evidence.**

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 7017-7025

  ~~~
  Interrupt mode is only supported with PCIe and RDMA transports
  ~~~

- `spdk-26.09/doc/interrupt_mode.md` lines 467-471

  ~~~
  | NVMe bdev (fabrics) | No | TCP, RDMA, etc. return `-ENOTSUP` |
  ~~~

- `spdk-26.09/test/nvmf/target/interrupt.sh` lines 15-16

  ~~~
  nvmfappstart -m 0x3 setup_bdev_aio
  ~~~

- `spdk-26.09/doc/scheduler.md` lines 9

  ~~~
  This feature should be considered experimental and is disabled by default.
  ~~~

- `spdk-26.09/CHANGELOG.md` lines 963

  ~~~
  Added support for interrupt mode in the NVMe-of TCP transport.
  ~~~


### OPS-08. Node footprint: a busy core and about 0.5 to 1 GiB of hugepages per SPDK process; memory grows with connections

**Severity:** major. **Kind:** operations. **Basis:** `inferred_from_source`.

**Analysis.** In poll mode each reactor core runs at 100%. setup.sh reserves 2048 MB of hugepages by default; where SPDK's tests bound an app they mostly use 512 MB, and 1024 MB in the no-hugepage mode. The default iobuf pools alone are 64 MiB plus 132 MiB. Each NVMe-oF TCP queue pair pins 128 x 4096 bytes plus its PDUs on the target when it connects, so roughly 1.5 MiB per leg connection, against 0.4 MiB a side today. My estimate of the smallest practical target with raid and lvol: one core and 0.5 to 1 GiB, less only with smaller pools. Not measured. The lab's controller node guest has 3.3 GiB. --no-huge exists since v24.01 with narrow CI coverage. With TCP and aio no vfio or uio module is needed, and non-root is possible.

**Fix, rule or lesson.** Measure on a throwaway VM before deciding: idle and loaded CPU, and hugepages at dnv's limits (1024 sides, 256 cntlrs). Set max_queue_depth, in-capsule size, iobuf and bdev_io pool sizes on purpose. Add hugepage, core and memlock checks to the node check.

**Evidence.**

- `spdk-26.09/doc/interrupt_mode.md` lines 5-7

  ~~~
  continuously checks for work without ever blocking. This gives the lowest latency but burns 100% CPU.
  ~~~

- `spdk-26.09/lib/nvmf/tcp.c` lines 1362-1373

  ~~~
  tqpair->bufs = spdk_zmalloc(tqpair->resource_count * in_capsule_data_size, 0x1000,
  ~~~

- `spdk-26.09/lib/thread/iobuf.c` lines 14-24

  ~~~
  #define IOBUF_DEFAULT_SMALL_POOL_SIZE 8192
  ~~~

- `spdk-26.09/doc/getting_started.md` lines 89

  ~~~
  By default, the script allocates 2048MB of hugepages.
  ~~~

- `spdk-26.09/test/common/autotest_common.sh` lines 315-318

  ~~~
  NO_HUGE=(--no-huge -s 1024)
  ~~~

- `dnv/doc/human/introduction.md` lines 738-739

  ~~~
  The controller node used about 4 MiB of memory a cntlr, and the disk node about 0.4 MiB a side.
  ~~~

- `spdk-26.09/doc/applications.md` lines 120-122

  ~~~
  Also, the VFIO and UIO kernel modules are not required in this mode.
  ~~~


### OPS-09. Automatic examine: any node, or bytes a tenant wrote, can make SPDK assemble and write shared metadata

**Severity:** major. **Kind:** safety. **Basis:** `inferred_from_source`.

**Analysis.** By default every new bdev that can be read is offered to the gpt, lvol and raid modules. A node that attaches a slice's legs then assembles the raid1 from its superblocks and loads the lvstore. If another CN has that lvstore open it is marked dirty, so the load runs recovery, and recovery writes the used-page, blob-id and cluster masks: a second writer on live metadata. A tenant can also write an SPDK raid superblock, a blobstore super block or a GPT into its own volume; the next examine of that volume's bdev would claim it. This is the class of fault dnv masks today with its udev rules against md and LVM auto-assembly. SPDK has the switch, as a startup-only option.

**Fix, rule or lesson.** Rule: start every SPDK process with --wait-for-rpc, set bdev_set_options bdev_auto_examine=false before framework_start_init, and call bdev_examine only on the leg and raid bdevs of slices this node owns. The node check verifies the setting.

**Evidence.**

- `spdk-26.09/lib/bdev/bdev.c` lines 45 and 715-728

  ~~~
  #define SPDK_BDEV_AUTO_EXAMINE true
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 5074-5075

  ~~~
  if (ctx->super->used_blobid_mask_len == 0 || ctx->super->clean == 0 || ctx->force_recover) { bs_recover(ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 4813-4816 and 4842

  ~~~
  bs_write_used_md(ctx->seq, ctx, bs_load_write_used_pages_cpl);
  ~~~

- `spdk-26.09/schema/schema.yaml` lines 1341-1343

  ~~~
  By default, `auto_examine` is true and bdev examination is automatic.
  ~~~

- `spdk-26.09/lib/bdev/bdev_rpc.c` lines 78

  ~~~
  rpc_bdev_set_options, SPDK_RPC_STARTUP)
  ~~~

- `dnv/doc/human/introduction.md` lines 452-455

  ~~~
  which keep the system's own md assembly, LVM scan and bcache off the devices dnv builds and off what hosts write into them
  ~~~


### OPS-10. A thin lvol reads zeros only if freed clusters were cleared, and the default clearing is unmap

**Severity:** major. **Kind:** safety. **Basis:** `verified_in_source`.

**Analysis.** When a thin lvol first writes into a cluster, blobstore allocates the cluster, updates metadata and writes; it does not zero the rest. The design keeps free clusters zero by clearing them when they are released and when the lvstore is created, with unmap unless told otherwise. Where the device has no unmap, the request is completed at once. So with aio without its test-only option, with uring, or with a drive whose deallocated blocks do not read zero, a partial write to a new cluster leaves old bytes readable through the volume. dnv promises that every unwritten block reads as zeros whatever the disk holds. One gain: metadata is updated before the first write completes, which closes dm-thin's commit window.

**Fix, rule or lesson.** Rule: create lvstores and lvols with clear_method=write_zeroes, or prove for each disk type and each layer that unmap returns zeros. Port the cn agent suite's isolation case to SPDK and run it on a disk that held old bytes.

**Evidence.**

- `spdk-26.09/doc/blob.md` lines 345-350

  ~~~
  1. Allocate a cluster. 2. Update blob metadata. 3. Perform the write.
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2933-2936

  ~~~
  if (blob->parent_id != SPDK_BLOBID_INVALID && !is_zeroes && !can_copy) {
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2777-2783

  ~~~
  The cluster may later be re-allocated by a thick-provisioned blob for example. When reading from this thick-provisioned blob before writing data, we should read zeroes.
  ~~~

- `spdk-26.09/module/blob/bdev/blob_bdev.c` lines 257-262

  ~~~
  If the device doesn't support unmap, immediately complete the request. Blobstore does not rely on unmap zeroing data.
  ~~~

- `dnv/doc/human/introduction.md` lines 566

  ~~~
  Every other block reads as zeros, whatever the disk holds there.
  ~~~


### OPS-11. raid1 is young and thin: rebuild and superblock since v24.01, error handling since v24.05, no bitmap, one maintainer

**Severity:** major. **Kind:** availability. **Basis:** `verified_in_source`.

**Analysis.** raid1.c is 634 lines. The changelog adds rebuild and the superblock in v24.01 and "RAID1 I/O error handling" in v24.05; one raid entry since. The module has no bitmap, resync or journal: any outage of a leg ends in a full copy, and nothing compares the legs after an unclean stop. One rebuild runs at a time; adding a member during one returns -EPERM. TODOs remain in the rebuild and superblock paths. The functional rebuild tests use 2 and 4 members, not 3. Upstream carries a regression test for a use-after-free crash of this very topology: raid1 over NVMe-oF members over lvols. raid has one maintainer; blobstore and lvol, which date from 2017 and 2018, share another.

**Fix, rule or lesson.** Treat the mirror as code dnv must harden itself. Add tests upstream lacks: rebuild and partition cases with three members, and a crash-consistency case. Decide whether a write-intent bitmap is built (in a dnv module with its own superblock) before promising three-replica durability.

**Evidence.**

- `spdk-26.09/CHANGELOG.md` lines 1162

  ~~~
  Added support for rebuild in raid1 and raid5f levels.
  ~~~

- `spdk-26.09/CHANGELOG.md` lines 1025

  ~~~
  Added RAID1 I/O error handling.
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3343-3344

  ~~~
  /* TODO: defer if rebuild in progress on another base bdev */ assert(raid_bdev->process == NULL);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3626-3629

  ~~~
  raid bdev '%s' is in process
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 981-982

  ~~~
  # Test for use-after-free crash in RAID1 bdev during NVMe-oF controller failures
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 1233-1240

  ~~~
  for n in 2 4; do
  ~~~

- `spdk-26.09/MAINTAINERS` lines 370-373

  ~~~
  RAID BDEV MODULE
  ~~~


### OPS-12. Control interface: SPDK's Go client is a bare transport, and RPC names and options move between releases

**Severity:** moderate. **Kind:** effort. **Basis:** `verified_in_source`.

**Analysis.** go/rpc is 237 lines with one method, Call(method, params any): no typed calls, no context or timeout, no batching, no lock around encode and decode. It is off in the default build and has no maintainer line. The schema lists 372 methods and generates C and docs, not Go. v26.09 removed one RPC and several parameters; the changelog names an RPC bdev_error_resume_io that the code registers as bdev_error_resume_pending. Several options are startup-only (automatic examine, dup_host_policy, CRDT, iobuf sizes, max subsystems, default 1024), so changing one means restarting the data plane. save_config is client-side Python. A custom application instead of spdk_tgt is cheap and needed only to link dnv's own modules.

**Fix, rule or lesson.** Write dnv's own typed Go client, generated from the fork's schema.yaml, with contexts and batching. Test it against a real spdk_tgt in CI. Fix every startup-only option in the unit that starts the process.

**Evidence.**

- `spdk-26.09/go/rpc/client/client.go` lines 41

  ~~~
  func (c *Client) Call(method string, params any) (*Response, error) {
  ~~~

- `spdk-26.09/go/rpc/client/client.go` lines 50-57

  ~~~
  encErr := c.codec.encoder.Encode(request)
  ~~~

- `spdk-26.09/CHANGELOG.md` lines 243

  ~~~
  Added the `bdev_error_resume_io` RPC to release IOs queued by the pending error injection mode.
  ~~~

- `spdk-26.09/module/bdev/error/vbdev_error_rpc.c` lines 159

  ~~~
  SPDK_RPC_REGISTER("bdev_error_resume_pending", rpc_bdev_error_resume_pending,
  ~~~

- `spdk-26.09/CHANGELOG.md` lines 22-23

  ~~~
  Removed `spdk_bdev_nvme_set_multipath_policy()` and the matching `bdev_nvme_set_multipath_policy` RPC.
  ~~~

- `spdk-26.09/module/event/subsystems/nvmf/nvmf_rpc.c` lines 180

  ~~~
  SPDK_RPC_REGISTER("nvmf_set_config", rpc_nvmf_set_config, SPDK_RPC_STARTUP)
  ~~~

- `spdk-26.09/lib/nvmf/nvmf.c` lines 24

  ~~~
  #define SPDK_NVMF_DEFAULT_MAX_SUBSYSTEMS 1024
  ~~~


### OPS-13. Build and packaging: the given tree cannot be built as it stands, the default build targets the build machine's CPU, and dnv's CI has no C compiler

**Severity:** moderate. **Kind:** effort. **Basis:** `verified_in_source`.

**Analysis.** The tree is a source archive without its submodules: dpdk, isa-l, isa-l-crypto and the others are empty directories, and DPDK is required. A build needs the submodules (SPDK's own DPDK fork) or a system DPDK. The default target architecture is "native", so a binary built on one machine may not run on another CPU. The build needs Python with jinja2 and yaml (RPC code is generated from the schema), nasm and DPDK's build tools. Upstream CI runs on Fedora; dnv runs Ubuntu 26.04 with 7.0 kernels; the tree packages RPMs only. dnv ships six Go binaries today, and its hosted CI image has no C compiler. A release gains a C binary linked against distribution libraries, a unit file and hugepage setup.

**Fix, rule or lesson.** Vendor SPDK as a git clone with pinned submodules, not as a tarball. Set --target-arch for releases. Add a C build and SPDK's unit tests to CI. Ship a unit file and a hugepage setting in deploy/.

**Evidence.**

- `spdk-26.09/.gitmodules` lines 1-3

  ~~~
  [submodule "dpdk"] path = dpdk url = https://github.com/spdk/dpdk.git
  ~~~

- `spdk-26.09/configure` lines 26

  ~~~
  Target build architecture. Must be a valid GNU arch. Default: native
  ~~~

- `spdk-26.09/include/Makefile` lines 30-33

  ~~~
  ERROR: scripts/genrpc.py failed to generate $@. Run scripts/pkgdep.sh to install dependencies.
  ~~~

- `spdk-26.09/doc/distributions.md` lines 10

  ~~~
  CI pool uses Fedora Linux as primary OS distribution to run SPDK tests.
  ~~~

- `dnv/Makefile` lines 71-72

  ~~~
  # run this target: its image has no C compiler, and the target's memory was
  ~~~

- `dnv/doc/human/introduction.md` lines 347-348

  ~~~
  dnv is tested on Ubuntu 26.04 LTS with the kernels 7.0.0-42-generic and 7.0.0-43-generic,
  ~~~


### OPS-14. Testing: SPDK's tools can run most of the spec's fault plan, and a user-space data plane is easier to torture than the kernel

**Severity:** minor. **Kind:** operations. **Basis:** `verified_in_source`.

**Analysis.** This one favours the plan. The error bdev can fail, corrupt or hold IO and release it later, which is the stale-write shape. The delay bdev delays completions only. bdev_nvme can inject a status or swallow a command for a set time. The TCP transport uses kernel sockets, so tc and iptables still cut and delay links. The process can be stopped and continued by signal, as the spec's T2 needs. Sanitizer and fuzzer builds exist. The spec's T1 to T6 and T8 to T10 look runnable; T7 needs a purpose-built initiator. SPDK's suites cover raid1 with 2 to 4 members and lvol; I found no test of raid1 after an unclean stop or across a partition between machines. dnv's fakes speak dmsetup, mdadm and nvmet and would be rewritten.

**Fix, rule or lesson.** Build the spec's data oracle and fault tests first, in count_only mode, on stock SPDK plus the hooks. Add what upstream lacks: raid1 crash-consistency and partition tests with three members.

**Evidence.**

- `spdk-26.09/module/bdev/error/vbdev_error.c` lines 738-742

  ~~~
  spdk_thread_send_msg(spdk_get_thread(), vbdev_error_resume_io, spdk_bdev_io_from_ctx(pending_io));
  ~~~

- `spdk-26.09/schema/schema.yaml` lines 2533-2534

  ~~~
  inserts a delay on the completion path to create an artificial drive latency.
  ~~~

- `spdk-26.09/schema/schema.yaml` lines 5351-5356

  ~~~
  Set to true if request should not be submitted to the controller (default false)
  ~~~

- `new-repo/ticket-admission-spec.md` lines 482

  ~~~
  Stop the C process longer than the host timeout, then continue it, while the writer rewrites the same blocks
  ~~~

- `new-repo/ticket-admission-spec.md` lines 487

  ~~~
  Custom initiator sends a CID that is still outstanding
  ~~~

- `spdk-26.09/test/bdev/bdev_raid.sh` lines 1224-1231

  ~~~
  for level in raid0 concat raid1; do
  ~~~


### OPS-15. Observability: good tools inside the process, but the node's standard block tooling no longer sees the data plane

**Severity:** moderate. **Kind:** operations. **Basis:** `verified_in_source`.

**Analysis.** SPDK gives statistics over JSON-RPC (bdev iostat and histograms, nvmf stats, raid and lvol listings, reactor, poller and memory stats), spdk_top, a shared-memory trace buffer the docs call experimental, USDT probes with bpftrace scripts as a build option, gdb macros and a core collector. Plain top always shows 100%. What goes away: the bdevs are not kernel devices, so dmsetup, mdadm, /proc/mdstat, lsblk, iostat, blktrace, thin_dump and nvmet's configfs show nothing. Offline inspection of an lvstore is blobcli, an example program with a dump and a forced recovery. dnv's node check, its gather for bug reports and operations pages such as the thin pool metadata repair would be written again.

**Fix, rule or lesson.** Before the switch, list for each page of the operations doc the SPDK command that replaces each kernel command. Build with --with-usdt. Export the RPC statistics through the agent and its gather.

**Evidence.**

- `spdk-26.09/doc/spdk_top.md` lines 10-12

  ~~~
  it just reports that they are using 100% of the
  ~~~

- `spdk-26.09/doc/applications.md` lines 62

  ~~~
  SPDK has an experimental low overhead tracing framework.
  ~~~

- `spdk-26.09/doc/usdt.md` lines 31

  ~~~
  ./configure --with-usdt
  ~~~

- `spdk-26.09/examples/blob/cli/blobcli.c` lines 128 and 137

  ~~~
  -R - recover the blobstore: like fsck for the blobstore
  ~~~

- `dnv/doc/human/operations.md` lines 3328

  ~~~
  ## Repair a thin pool's metadata
  ~~~


### OPS-16. Licences: BSD-3-Clause fits dnv's MIT; the bundled parts' licence files are not in the given tree

**Severity:** minor. **Kind:** operations. **Basis:** `verified_in_source`.

**Analysis.** SPDK's own code is BSD-3-Clause with a few BSD-2-Clause files: 1746 files carry the BSD-3 tag, the seven Apache-2.0 tags are all under docker/, and two headers copied from Linux are dual GPL-2.0-with-syscall-note or BSD. The Go client is BSD-3. The fio plugin touches GPL fio and is off by default. LICENSE points to dpdk/license, isa-l/LICENSE and others, but those directories are empty here, so I could not read them; from memory they are BSD-3-Clause. From memory too, libaio and libnuma are LGPL: link them dynamically. dnv must keep SPDK's notices and reproduce the BSD text with its binaries. Patches offered upstream must be BSD-3-Clause.

**Fix, rule or lesson.** Add a NOTICE file to dnv's release with SPDK's licence text and that of each bundled part, after reading the submodules' licence files in a full clone. Link LGPL system libraries dynamically.

**Evidence.**

- `spdk-26.09/LICENSE` lines 11-12

  ~~~
  The rest of the SPDK repository uses the Open Source BSD-3-Clause license.
  ~~~

- `spdk-26.09/LICENSE` lines 4-9

  ~~~
  dpdk: see dpdk/license
  ~~~

- `spdk-26.09/LICENSE` lines 15-17

  ~~~
  Any new file contributions to SPDK shall adhere to the BSD-3-Clause license and use SPDX identifiers.
  ~~~

- `spdk-26.09/app/fio/bdev/README.md` lines 3-4

  ~~~
  Fio is free software published under version 2 of the GPL license.
  ~~~

- `dnv/LICENSE` lines 1

  ~~~
  MIT License
  ~~~


### OPS-17. dnv's side: the agents, their tests and the measured facts are rewritten, and pools cannot be converted in place

**Severity:** major. **Kind:** effort. **Basis:** `inferred_from_source`.

**Analysis.** The agents drive dmsetup, mdadm, nvme-cli and nvmet's configfs. That is 47,669 lines of agent code and 113,848 lines of agent tests, the cn and dn agent suites (21,145 lines of shell), most of the e2e suite, and the agent, operations and scope documents. All of it describes kernel behaviour. The on-disk formats differ (dm-thin metadata, md superblocks and dnv's disk header against blobstore and SPDK's raid superblock), so an existing pool cannot become an SPDK pool without copying its data; dnv says no production deployment is known, which keeps that cost low now. Every measured figure in the introduction (failover pause, the pause at a disk node's death, limits reached on the lab) would be measured again.

**Fix, rule or lesson.** Plan it as a second data plane behind the agents' existing interface to the control plane, not as an edit of the first. Keep the kernel data plane until the SPDK one passes the same suites.

**Evidence.**

- `dnv/doc/human/introduction.md` lines 15-16

  ~~~
  The data plane is built from stock Linux pieces: device mapper, md RAID1 and the kernel's NVMe target and host drivers.
  ~~~

- `dnv/doc/llm/osclient.md` lines 32-33

  ~~~
  Consumers: `dnv-agent` in both roles, for its dmsetup, mdadm, nvme and nvmet-configfs work,
  ~~~

- `dnv/doc/human/introduction.md` lines 544

  ~~~
  No production deployment is known.
  ~~~


## Claim checks

- **Claim:** Changing SPDK source and shipping it with dnv is easier than depending on kernel features dnv cannot change.
  **Verdict:** partly.
  **Reasoning.** True about control. dnv's docs name limits that only a kernel change lifts: the thin pool's commit window (introduction.md:606-608), ending a host's connection needs kernel 6.11 with a build option most distributions lack (:352-355, :412-417), md arrays of 6.19 are refused by older kernels (:401-403). SPDK answers the first two: a thin lvol updates metadata before the write completes, and nvmf_subsystem_remove_host disconnects the host. Not true about ease. The ticket spec patches internals of lib/nvmf, so dnv carries a fork across three releases a year with no ABI promise. Things the kernel gives today are missing: a flush through the volume layer, a bitmap for the mirror, an online leg replace, discard on a kernel disk. The team takes on about 150,000 lines of C on the IO path and a C build its CI lacks. The app still stands on the kernel for TCP, aio and hugepages.

- **Claim:** An SPDK data plane keeps today's property that IO continues while dnv's own programs restart.
  **Verdict:** partly.
  **Reasoning.** It holds for the Go programs if the SPDK process runs as its own unit: the agent can stop and reconnect to the RPC socket while SPDK serves. It fails for the data plane application, which the plan makes one of dnv's own programs. Its restart closes every connection of the node, and I found no live upgrade for the NVMe-oF target in the docs or changelog. dnv's upgrade is lockstep and rests on the kernel serving while every program is stopped (operations.md:7279-7282); done the same way with SPDK it would stop every pool. Kernel updates still need reboots as today, so SPDK adds a second cause of data-plane restarts, and the more often dnv patches its data plane the more often it restarts.

- **Claim:** The plan's changes can be made without forking SPDK.
  **Verdict:** refuted.
  **Reasoning.** The spec's own implementation map edits spdk_nvmf_request_exec, _nvmf_request_complete (static, ctrlr.c:5448) and nvmf_ctrlr_process_io_cmd (not in spdk_nvmf.map) inside lib/nvmf, and lists changes to the bdev API and the initiator as "to be written". The public API has a custom handler for admin commands only (nvmf_cmd.h:162). raid's module interface is private: its library uses the blank export map and the public raid header holds two enums. A flush through lvol needs lib/blob. The application, new bdev modules, their RPCs and the admin sync command can live outside (test/external_code, doc/pkgconfig.md), so the fork can be small if the in-tree part is only hook calls.

## Recommendations (reader's list)

- Before committing, run a short trial on throwaway VMs with stock SPDK and the plan's full stack. Measure hugepages and CPU at dnv's limits, the takeover time with a dirty lvstore of real size, and a disk node restart under writes. Every number of mine on these is an estimate.
- Settle flush and zeroing first. Either require drives with power-loss protection and a zeroing unmap as checked node rules, or budget the patches to lvol and blobstore.
- Decide the disk path (userspace NVMe driver, aio, or dnv's own io_uring bdev) and say what happens to partitions and loop files.
- Base the fork on the January LTS (27.01), not on 26.09. Rebase once a year. Take SPDK as a git clone with pinned submodules and set --target-arch for releases.
- Keep the in-tree diff to hook calls. Put the ticket logic, the mirror or clone logic and all RPCs in out-of-tree modules with their own on-disk signatures. Offer the hooks upstream.
- Start every SPDK process with --wait-for-rpc and automatic examine off; examine only as the owner of a slice.
- Keep SPDK and the Go agent as separate units, and design the node-by-node upgrade of the data plane before the first release.
- Write dnv's own typed Go client from the fork's schema.yaml, and run the agent tests against a real spdk_tgt started with --no-huge in CI.
- Run disk nodes in interrupt mode; plan one dedicated core for every controller node, standbys included.
- Keep the kernel data plane until the SPDK one passes the same suites.

## Questions the reader could not settle

- Which disks in production: dedicated NVMe devices, or partitions and shared disks as today?
- Do the target drives have power-loss protection? If not, a flush through lvol and blobstore must be built before anything else.
- One SPDK process per machine shared by several dn agents, or one agent per machine?
- How long may a pool stall while a controller node's data plane is upgraded or its slices are taken over?
- Who maintains and reviews C code in SPDK's threading model, and is upstreaming intended?
- Which base: 26.09 as the plan says, or v27.01 as the spec was checked against?
- Does the whole stack (raid, lvol) work with --no-huge? I found no such test in SPDK.
- Can the lab desktop give each controller node VM a busy core and each data-plane VM 0.5 to 1 GiB of hugepages? I did not measure the desktop.
