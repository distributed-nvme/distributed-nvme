# ops-engineering: working notes

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Area: what it means in engineering and operations to ship an SPDK application as
dnv's data plane and to carry changes to SPDK's source.

Trees read (read-only; nothing built or run):

- SPDK: `spdk-26.09` (VERSION says 26.09.0). Paths below are relative to it unless they start with `dnv:`.
- dnv: `<main-checkout>` (written as `dnv:`).
- Spec: `docs/investigation/context/ticket-admission-spec.md` (written as `spec`).

Basis marks: [V] verified in source, [I] inferred from source, [M] from memory, not checked here, [NF] not found.

Other analysts' notes sit in the same folder. I did not read them.

---

## 0. Short answer

Shipping SPDK as the data plane is possible, and it gives dnv control it lacks today.
It is not "easy". It turns dnv from a Go control plane over a stock kernel into the
owner of a C data plane of about 150k lines on the IO path, with a fork to carry,
a process whose restart stops IO, node requirements (hugepages, a busy core), and
several features the kernel gives today that stock SPDK does not (flush through the
volume layer, mirror resync after a short outage, discard and zeroing on a kernel
block device, an online leg replace).

---

## 1. What a node needs

### Hugepages and memory

- [V] `doc/getting_started.md:73-74` "Before running an SPDK application, some hugepages must be allocated and any NVMe and I/OAT devices must be unbound from the native kernel drivers."
- [V] `doc/getting_started.md:89` "By default, the script allocates 2048MB of hugepages."; `scripts/setup.sh:54`, `:941` (`: ${HUGEMEM:=2048}`).
- [V] `doc/applications.md:40` `-s --mem-size` default "all hugepage memory"; `:113-116` hugepages can be reserved at runtime ("SPDK application can be started with 0 pre-reserved memory").
- [V] Why pinned memory: `doc/memory.md:85-90` ("SPDK relies on DPDK to allocate pinned memory. On Linux, DPDK does this by allocating `hugepages`").
- [V] Fixed pools at defaults:
  - iobuf: `lib/thread/iobuf.c:14-24`: small 8192 x 8 KiB = 64 MiB, large 1024 x 132 KiB = 132 MiB.
  - bdev_io pool: `lib/bdev/bdev.c:42` `SPDK_BDEV_IO_POOL_SIZE (64 * 1024 - 1)`.
  - message pool: `include/spdk/thread.h:180` `SPDK_DEFAULT_MSG_MEMPOOL_SIZE (262144 - 1)`.
- [V] Per NVMe-oF TCP target queue pair, allocated at connection time: `lib/nvmf/tcp.c:1362-1382`:
  `resource_count = opts->max_queue_depth` (default 128, `tcp.c:41`), `bufs = spdk_zmalloc(resource_count * in_capsule_data_size ...)` (default 4096, `tcp.c:44`) = 512 KiB of pinned memory, plus `(2 * resource_count + 1)` PDUs (`struct nvme_tcp_pdu`, `include/spdk_internal/nvme_tcp.h:84-132`, roughly 1 KiB each [I]). So roughly 0.75 to 0.9 MiB per target queue pair at defaults [I]; 512 KiB of it is exact [V].
  - A leg connection (admin queue + one IO queue) therefore pins about 1.5 MiB or more on the disk node [I]. Today: `dnv:doc/human/introduction.md:738-739` "The controller node used about 4 MiB of memory a cntlr, and the disk node about 0.4 MiB a side."
  - At dnv's limit of 1024 sides per disk node (`dnv:doc/human/introduction.md:718`), with each side connected by 3 active cntlrs and one IO queue each: 1024 x 3 x 2 x ~0.8 MiB = about 5 GiB of pinned memory at defaults [I]. `max_queue_depth` and `in_capsule_data_size` are per transport, so they can be cut for all connections at once (`nvmf_create_transport`).
- [V] What SPDK's own tests give a target: grep of `test/` for target apps with `-s N`: `-s 512` 8 times, `-s 1024` once, `-s 2048` once. `test/json_config/json_config.sh:33` uses `-m 0x1 -s 1024`. No-hugepage CI mode: `test/common/autotest_common.sh:315-318` `NO_HUGE=(--no-huge -s 1024)`.
- [I] Smallest practical footprint of an NVMe-oF TCP target with raid and lvol: one reactor core and about 0.5 to 1 GiB of hugepages with default pool sizes. Less (perhaps 128 to 256 MiB) needs smaller pools (`iobuf_set_options`, `bdev_set_options bdev_io_pool_size`, `--msg-mempool-size`, lower `max_queue_depth`). Not measured: I was not allowed to run anything. `scripts/calc-iobuf.py` exists to size iobuf pools.
- [V] Lvols are all opened when the lvstore loads (`module/bdev/lvol/vbdev_lvol.c:1609`, `:1720` `spdk_lvol_open(...)` in the examine path), so their cluster maps are held in normal heap memory for every lvol, not on demand [I].

### Cores and busy polling

- [V] `doc/interrupt_mode.md:5-7` "every core runs a tight loop that continuously checks for work without ever blocking. This gives the lowest latency but burns 100% CPU."
- [V] Default core mask is one core: `doc/applications.md:36` `-m --cpumask ... 0x1`.
- [V] `doc/spdk_top.md`: plain `top` "just reports that they are using 100% of the CPU resources assigned to them".
- [V] SPDK's docker example: `docker/README.md:124` "Each SPDK app inside the containers is limited to single, separate CPU."
- Lab: `dnv:doc/human/introduction.md:717-718`: the controller node guest has 8 CPUs and 3.3 GiB, the disk node guest 2 CPUs and 7.2 GiB. One polling reactor takes one of those vCPUs whole, all the time. Ten VMs on one desktop: each VM with a polling SPDK process keeps one host core busy [I].
- [I] In overcommitted VMs a descheduled polling thread also stops sending NVMe keep-alives and stops serving every pool for that time.

### Privileges and kernel modules

- [V] `doc/applications.md:118-122` "If SPDK is run with PCI access disabled it won't detect any PCI devices... Also, the VFIO and UIO kernel modules are not required in this mode." So NVMe/TCP + aio needs no vfio-pci and no uio.
- [V] Userspace NVMe driver needs vfio-pci (IOMMU) or uio_pci_generic or igb_uio: `doc/system_configuration.md:7-22`.
- [V] Non-root is possible: `doc/system_configuration.md:24-45` (hugetlbfs mount owned by the user, `--huge-dir`), device access by chown of the vfio group (`:47-87`), memlock limit (`:89-135`).
- [V] `scripts/setup.sh` hazard: its help text (`scripts/setup.sh:33-36`) "Helper script for allocating hugepages and binding NVMe, I/OAT, VMD and Virtio devices to a generic VFIO kernel driver... NVMe and Virtio devices with active mountpoints will be ignored." Its "in use" test is holders, mounts, or a partition table that blkid knows (`scripts/setup.sh:262-281`, `scripts/common.sh:380-408`). A dnv disk has dnv's own header and no partition table (`dnv:doc/human/operations.md:2038-2043` "the agent formats the disk unless its first 8 bytes read `DNVDISK1`"), so with the agent's devices down setup.sh would take such a disk away from the kernel [I]. Use `sysctl vm.nr_hugepages` or `PCI_ALLOWED`/`PCI_BLOCKED`, never a bare `setup.sh`, on dnv nodes.

### VMs and containers

- [V] `doc/vagrant.md:35-36` SPDK's own test VM: "2 vCPUs", "4G of RAM".
- [V] Containers: `doc/containers.md:51-61`: `--privileged`, `-v /dev/hugepages:/dev/hugepages`, `-v /dev/shm:/dev/shm` with the app framework, `--network host` for an NVMF target. `docker/docker-compose.yaml` uses `privileged: true` for every service.
- [V] README AWS note: `README.md` "Before running `setup.sh`, run `modprobe vfio-pci`".
- [V] vfio without IOMMU (the VM case): `lib/env_dpdk/init.c:582-586` ("When using vfio with enable_unsafe_noiommu_mode=Y, we need iova-mode=pa").

### Without hugepages

- [V] `CHANGELOG.md:1181` (v24.01) "Added SPDK command line parameter `--no-huge`, which enables SPDK to run without hugepages."
- [V] `lib/env_dpdk/init.c:455-481`: needs `-s`, refuses `iova-mode=pa`, adds `--no-huge --legacy-mem --iova-mode=va`.
- [V] CI coverage is narrow: `autotest.sh:136-140` skips env, event and thread tests when `SPDK_TEST_NO_HUGE`; `test/common/skipped_tests.txt:201-202` "# Temporarily disabled as part of no-huge rafactor / nvmf_bdevio_no_huge"; `test/nvmf/nvmf_host.sh:29-30` "fio plugin does not support the no-huge mode".
- [NF] No raid or lvol test under no-huge found.
- [I] No-huge cannot serve the userspace NVMe driver (no physical addresses). Fine for TCP + aio. Useful for dnv's CI and tutorials, second class for production.

---

## 2. Interrupt mode

- [V] Support table, `doc/interrupt_mode.md:464-477`:
  - "NVMe bdev (PCIe) | Yes"
  - "NVMe bdev (fabrics) | No | TCP, RDMA, etc. return `-ENOTSUP`"
  - "bdev_aio | Yes"
  - "NVMe-oF target (TCP) | Yes"
  - "sock (posix) | Yes"; "sock (uring) | No"
- [V] Code: `module/bdev/nvme/bdev_nvme.c:7017-7025` in `spdk_bdev_nvme_create()`:
  `SPDK_ERRLOG("Interrupt mode is only supported with PCIe and RDMA transports\n"); ... return -ENOTSUP;`
  So `bdev_nvme_attach_controller` over TCP fails in an app started with `--interrupt-mode`.
  (The doc table is stale for RDMA: `doc/nvme_interrupt_mode.md:11-12` and `CHANGELOG.md:108` say the RDMA initiator supports it since v26.09. For TCP all three agree: no.)
- [V] raid and lvol/blob register no steady pollers (grep of `SPDK_POLLER_REGISTER` in `module/bdev/raid`, `module/bdev/lvol`, `lib/blob`, `lib/lvol`: only `bdev_raid.c:3088`, a rebuild throttle poller). They neither block nor help.
- [V] bdev_uring registers a period-0 poller with no interrupt registration: `module/bdev/uring/bdev_uring.c:841`. `doc/interrupt_mode.md:488-491`: such a poller "effectively still polls".
- [V] bdev_aio: `module/bdev/aio/bdev_aio.c:937-982` registers an eventfd.
- [V] Tested shape: `test/nvmf/target/interrupt.sh` runs nvmf_tgt + AIO bdev over TCP and checks reactors idle. That is the disk node's shape minus lvol.
- [V] Timeline in `CHANGELOG.md`: `--interrupt-mode` flag v24.01 (`:1185-1186`, "Effective only if all components used in the application, support interrupt mode"); NVMe-oF TCP target v24.09 (`:963`); NVMe PCIe v25.05 (`:793`); RDMA target v26.01 (`:546`); RDMA initiator and software accel v26.09 (`:13`, `:108`).
- [V] "Experimental" wording: none in `doc/interrupt_mode.md`, `doc/nvmf_interrupt_mode.md`, `doc/nvme_interrupt_mode.md`. `doc/scheduler.md:9` says of the scheduler framework: "This feature should be considered experimental and is disabled by default." `doc/nvmf_interrupt_mode.md:56` "Expect slightly higher wake latency than pure polling".
- Result: a disk node (NVMe-oF TCP target + lvol + aio) can sleep when idle. A controller node cannot: it attaches legs and other CNs' lvols with bdev_nvme over TCP, so it must run in poll mode, one core at 100% at least. Changing that means writing interrupt support for the NVMe/TCP initiator in `lib/nvme` (a patch to SPDK).

---

## 3. How a disk node reaches its disk

Today: `dnv:doc/human/introduction.md:435` "Disks: the disk of a disk node, a whole disk or a partition, has 512-byte logical blocks." Loop devices in the tutorials (`:392-393`, `:438-441`).

IO types by bdev module [V]:

| bdev | READ/WRITE | FLUSH | UNMAP | WRITE_ZEROES | RESET | source |
|---|---|---|---|---|---|---|
| nvme (userspace driver, or NVMe-oF attach) | yes | accepted; sent only with `enable_flush` and a volatile cache | if controller has DSM | if controller has it | yes | `module/bdev/nvme/bdev_nvme.c:3624-3648`, `:3440-3445`, `:299` |
| aio | yes | yes, a synchronous `fsync()` | only with `fallocate` option | only with `fallocate` option | yes | `module/bdev/aio/bdev_aio.c:778-796`, `:309-318`, `:322-341` |
| uring | yes | no | no | no | no | `module/bdev/uring/bdev_uring.c:733-746` |
| xnvme | yes | no | only `io_uring_cmd` on an NVMe char device | same | no | `module/bdev/xnvme/bdev_xnvme.c:99-115` |
| virtio-blk (userspace, in a guest) | yes | if negotiated | if negotiated | no | yes | `module/bdev/virtio/bdev_virtio_blk.c:237-254` |
| lvol | yes | **no** | yes | yes | yes | `module/bdev/lvol/vbdev_lvol.c:843-860` |
| raid 0/1/concat | yes | only if every base bdev has it | only if every base bdev has it | no (bdev layer emulates with writes) | same | `module/bdev/raid/bdev_raid.c:1016-1070` |

aio details [V]:

- `schema/schema.yaml:1847` fallocate: "Enable UNMAP and WRITE ZEROES support. Intended only for testing purposes due to synchronous syscall."
- `schema/schema.yaml:1853` nowait: "Note that this feature is not advertised by the kernel to userspace. Use with caution, and only if the device is known to work correctly with your kernel."
- `module/bdev/aio/bdev_aio.c:190-193` "Some aio operations can block, for example if number outstanding I/O exceeds number of block layer tags."
- `CHANGELOG.md` v26.01 bdev_aio: "Disabled `RWF_NOWAIT` default flag usage - user needs to explicitly request to enable it".
- `module/bdev/aio/bdev_aio.c:175-184`: opens with `O_DIRECT`, and falls back to buffered IO "for non-disk files".
- fsync and fallocate run inline in `_bdev_aio_submit_request` (`:746-761`), on the reactor thread. While they block, everything on that core waits: every pool, keep-alives.

uring [V]: `CONFIG` has `CONFIG_URING=n` (not built by default). `MAINTAINERS` "IO_URING BDEV MODULE / F: module/bdev/uring/" has no M: and no S: line. Comment at `bdev_uring.c:834-835` "Do not use IORING_SETUP_IOPOLL until the Linux kernel can support not only local devices but also devices attached from remote target".

Userspace NVMe driver [V/I]: takes the whole PCI device from the kernel (`doc/getting_started.md:73-83`, setup.sh). No kernel partition, no loop file, not the boot disk. Full IO types. In a VM it needs an emulated NVMe controller plus vfio no-IOMMU or uio.

So no stock module keeps dnv's "whole disk, partition or loop file" model and also gives production discard, write zeroes and a non-blocking flush. The choice is: (a) userspace NVMe driver in production and aio in the lab and tutorials (two different data paths under test), or (b) aio everywhere, without discard, with a blocking fsync, or (c) dnv writes its own io_uring bdev with fsync and discard.

### Flush does not travel through an lvol [V]

- `module/bdev/lvol/vbdev_lvol.c:843-860`: no `SPDK_BDEV_IO_TYPE_FLUSH`.
- Blobstore never flushes its device: `include/spdk/blob.h:227` declares `(*flush)` in `struct spdk_bs_dev`, but grep finds no caller in `lib/blob` and no implementation in `module/blob/bdev/blob_bdev.c` (`:505-510` sets read, write, write_zeroes, unmap, copy).
- lvol bdev never sets `write_cache` (grep of `write_cache` in `module/bdev`: aio 1, malloc 1, raid 0, uring 0; lvol absent). raid sets 0: `module/bdev/raid/bdev_raid.c:1634`.
- NVMe-oF target: `lib/nvmf/ctrlr_bdev.c:705-713` "As for NVMeoF controller, SPDK always set volatile write cache bit to 1, return success for those block devices which can't support FLUSH command."
- v26.09: `CHANGELOG.md` nvmf "Added per-subsystem Volatile Write Cache reporting based on backing bdevs." (`lib/nvmf/subsystem.c:2217-2236`). A namespace on an lvol or raid therefore reports no volatile cache, and a Linux host then sends no flush [I].
- bdev_nvme: `module/bdev/nvme/bdev_nvme.c:3440-3445` "No need to send flush if Volatile Write Cache is disabled ... if (!bdev->write_cache || !g_opts.enable_flush) { bdev_nvme_io_complete(nbdev_io, 0);" and `:299` `.enable_flush = false`.
- In the plan's stack (host -> raid0 -> thin lvol -> lvstore -> raid1 -> NVMe/TCP -> thick lvol -> lvstore -> disk) there are two lvol layers, so a host's flush cannot reach the disk, and nothing below issues one. Durability across power loss then rests on drives with power-loss protection or with the write cache off. The plan compares itself with Ceph; that comparison needs this closed.
- dnv today cares about this: `dnv:doc/human/introduction.md:601-613`, `dnv:doc/human/scope.md` section 5.1 (hosts, flushes and snapshots).

### Zeros in a thin lvol rest on unmap [V]

- A new cluster of a thin lvol is not zeroed when it is allocated: `lib/blob/blobstore.c:2927-2989` (`is_zeroes` true: no buffer, no copy, straight to `blob_insert_cluster_on_md_thread`). `doc/blob.md:345-350` "1. Allocate a cluster. 2. Update blob metadata. 3. Perform the write."
- The invariant is "free clusters read zero", kept by clearing on release: `lib/blob/blobstore.c:2777-2783` "We must ensure that we clear the data on this cluster... When reading from this thick-provisioned blob before writing data, we should read zeroes."
- Default clear method is unmap: `lib/blob/blobstore.c:1809-1812`, `:3905`; `doc/lvol.md:16-17`, `:39-40`.
- Where the base device has no unmap: `module/blob/bdev/blob_bdev.c:257-262` "If the device doesn't support unmap, immediately complete the request. Blobstore does not rely on unmap zeroing data."
- So with aio without fallocate, uring, or a drive whose deallocated blocks do not read zero, a write that covers part of a new cluster leaves the old bytes of the rest readable. dnv's promise is `dnv:doc/human/introduction.md:566` "Every other block reads as zeros, whatever the disk holds there." It needs `clear_method=write_zeroes` (slow: the whole lvstore at creation, each lvol at delete) or a proven zeroing unmap on every path.

---

## 4. The process model

Today [V]:

- `dnv:doc/human/operations.md:1740-1741` "While the agent is stopped, what it built in the kernel goes on serving. Hosts keep reading and writing through the node."
- `dnv:doc/human/operations.md:7279-7282` "A stopped node plugin, and a stopped agent, leave the devices, the connections and the mounts of their node in place, so the hosts' IO goes on while every program is stopped".
- `dnv:doc/human/scope.md:1052` "An agent restarts | ... The kernel keeps the devices."
- `dnv:doc/human/scope.md:82` "Rolling upgrades | not yet; every program is upgraded at once".
- `dnv:doc/human/operations.md:2029-2032` one dn agent per disk ("`dnv-agent-dn@.service` for the disk node agents, one instance for each disk"); the lab ran "180 dn agents on four guests" (`dnv:doc/human/introduction.md:712`).

With SPDK:

- One process holds every bdev, every lvstore and every NVMe-oF connection of the node. When it stops, every TCP connection closes.
- [NF] No live upgrade or state handover for the NVMe-oF target in `doc/` or `CHANGELOG.md` (grep for hot/live upgrade, hitless, seamless: only vhost "live recovery").
- [V] SIGTERM and SIGINT give a clean stop: `lib/event/app.c:295-300`, `:401-416`. A clean stop unloads lvstores and writes the clean flag (`lib/blob/blobstore.c:5937-5939`).
- A lockstep upgrade as dnv does today would stop every pool. The data plane needs a rolling upgrade, which dnv does not have.
- 45 dn agents on one guest cannot each have an SPDK process (one busy core each). Either one SPDK process per machine shared by many agents (who owns which bdev and subsystem becomes a rule to write), or one agent per machine.

What comes back by itself [V]:

- lvstore and its lvols: by examine, once the base bdev is registered. `module/bdev/lvol/vbdev_lvol.c:829-832` "Nothing to dump as lvol configuration is saved on physical device."
- raid with superblock: by examine. `module/bdev/raid/bdev_raid.c:1182-1185` "raid bdev configuration is stored in the superblock"; `doc/bdev.md:492-494` "so user does not have to recreate the RAID volume when restarting application. It is not enabled by default for backward compatibility."

What the agent must replay over JSON-RPC [V/I]:

- startup-only options before `framework_start_init` (needs `--wait-for-rpc`): `bdev_set_options` (`lib/bdev/bdev_rpc.c:78` `SPDK_RPC_STARTUP`), `nvmf_set_config`, `nvmf_set_crdt`, `nvmf_set_max_subsystems` (`module/event/subsystems/nvmf/nvmf_rpc.c:42-43`, `:180`, `:208`), `iobuf_set_options` (`module/event/subsystems/iobuf/iobuf_rpc.c:58`), `sock_impl_set_options`. These cannot change without a restart of the process.
- `nvmf_create_transport`, every `bdev_aio_create`, every `bdev_nvme_attach_controller`, every raid without a superblock (the per-volume raid0 over lvols shared by several CNs must have none), every subsystem, namespace, listener, allowed host and ANA state.
- `save_config` is not a server RPC (absent from `schema/schema.yaml`); it is client-side Python (`python/spdk/rpc/config.py:11-33`).

What drives restart and takeover time [V unless marked]:

- RPC replay: the server polls every 4 ms (`lib/init/rpc.c:14` `#define RPC_SELECT_INTERVAL 4000 /* 4ms */`), so one connection sending one request at a time gets about 250 RPCs a second [I]; up to 64 connections (`lib/jsonrpc/jsonrpc_internal.h:20`). SPDK's Go client has no batching.
- Blobstore after an unclean stop: `doc/blob.md:216-219` "an improper shutdown is only a performance penalty on the next startup as the global metadata will need to be rebuilt based on a parsing of the per blob metadata." Code: `lib/blob/blobstore.c:5074-5075` (`clean == 0` -> `bs_recover`), `:4826-4832` and `:4956-4965`: one metadata page per read, one read at a time, for every page up to `md_len`. lvstore default is one metadata page per cluster (`lib/lvol/lvol.c:621` ratio 100) and 4 MiB clusters (`include/spdk_internal/lvolstore.h:17`). So 262,144 serial reads per TiB of lvstore [I]. At 0.2 ms a read over NVMe/TCP that is about 52 s per TiB [I, not measured]. A thin lvstore is dirty as soon as one cluster was allocated since load (`lib/blob/blobstore.c:2592-2602`), so every takeover of a dead CN's slice pays this. Today's measured failover pause: "about 2 s at one slice... 22 s" at 32 slices (`dnv:doc/human/introduction.md:620-624`).
- Recovery also writes: `lib/blob/blobstore.c:4813-4816`, `:4842` (`bs_load_write_used_md`).
- bdev_nvme connects to every leg. Defaults do not reconnect: `module/bdev/nvme/bdev_nvme.c:286-288` (`ctrlr_loss_timeout_sec = 0`, `reconnect_delay_sec = 0`), `schema/schema.yaml:1935` "0 means no reconnect".
- Mirror rebuild: `module/bdev/raid` holds no bitmap, resync or journal (grep for those words: nothing). A member that fails a write is failed out (`module/bdev/raid/raid1.c:56-63`). After a disk node restart each leg on it is either held (writes stall while bdev_nvme reconnects) or failed and then rebuilt in full [I].
- Hosts reconnect on their own timers [M: Linux reconnect delay 10 s by default].
- Process start: DPDK memory setup [M, not measured].

Automatic examine is a hazard [V]:

- `lib/bdev/bdev.c:45` `#define SPDK_BDEV_AUTO_EXAMINE true`; `:715-728` every bdev that can READ is offered to every module's examine.
- Modules with `examine_disk`: gpt, lvol, raid, ftl, ocf (`module/bdev/*/`).
- Any node that attaches a slice's legs then assembles the raid1 from its superblocks and loads the lvstore. A load of a store that another CN has open finds `clean == 0`, runs recovery and writes the masks. A second writer on live metadata.
- A tenant can write a raid superblock (`RAID_BDEV_SB_SIG "SPDKRAID"`, `module/bdev/raid/bdev_raid.h:475`), a blobstore super block or a GPT with SPDK's partition type into its own volume; the next examine of that volume's bdev on a CN would claim it.
- This is the SPDK twin of the md and LVM auto-assembly that dnv masks with udev rules today (`dnv:doc/human/introduction.md:452-457`).
- Fix exists: `bdev_set_options bdev_auto_examine=false` (startup only) and `bdev_examine` per bdev (`schema/schema.yaml:1338-1343`; `lib/bdev/bdev.c:845-848` "Manual examine is not allowed if auto examine is enabled").

Blast radius: a crash in any pool's path, or in dnv's own patch in the nvmf hot path, takes every pool of the node. Release builds have `CONFIG_DEBUG=n`, so asserts are compiled out [I].

Metadata thread [V/I]: blobstore metadata work runs on one thread (`doc/blob.md:111-116`), cluster allocation goes through it (`blob_insert_cluster_on_md_thread`, `lib/blob/blobstore.c:2989`), and examine runs on the app thread (`CHANGELOG.md` v26.05 bdev: "`spdk_bdev_examine()` ... are now enforced on the app thread"), which also serves JSON-RPC. First writes of every thin volume of the node and the agent's RPCs share that thread.

One real gain [V]: a thin lvol updates its metadata before it completes the first write to a cluster (`doc/blob.md:345-350`). dm-thin's commit window is dnv's documented loss case (`dnv:doc/human/introduction.md:601-608`). The gain holds only if writes are durable at all, see flush above.

---

## 5. The control interface

- [V] JSON-RPC 2.0 over a Unix socket, default `/var/tmp/spdk.sock` (`doc/applications.md:39`).
- [V] Go client `go/rpc/client/client.go`: 237 lines. One method: `Call(method string, params any) (*Response, error)` (`:41`). No typed methods, no context or deadline, no batching, no lock around encode and decode (`:51-60`) so it is not safe for concurrent callers [I]. `go/rpc/go.mod` says `go 1.19`, depends on testify only. `CONFIG` has `CONFIG_GOLANG=n`. Not listed in `MAINTAINERS`.
- [V] `schema/schema.yaml` (196 KB, 372 methods) is "the source of truth for most RPC parameter decoders" since v26.05 (`CHANGELOG.md:415-420`); moved from JSON to YAML in v26.09 (`:178-180`). `scripts/genrpc.py` generates C and docs, not Go.
- [V] RPC names and parameters move: v26.09 "Removed ... the matching `bdev_nvme_set_multipath_policy` RPC" (`CHANGELOG.md:22-23`), removed `io_unit_size`, `num_shared_buffers`, `buf_cache_size` of `nvmf_create_transport` (`:126-135`).
- [V] The changelog is not exact: `CHANGELOG.md:243` "Added the `bdev_error_resume_io` RPC", but the code registers `bdev_error_resume_pending` (`module/bdev/error/vbdev_error_rpc.c:159`).
- [V] spdk_tgt is a 106-line `main` (`app/spdk_tgt/spdk_tgt.c`) over `spdk_app_start`, linking `ALL_MODULES_LIST` (`app/spdk_tgt/Makefile`). A custom app costs little. It is needed only to link dnv's own modules or to drop unused ones.
- [V] Out-of-tree build: `doc/pkgconfig.md`, `test/external_code/` (an external passthru bdev module and an external app, against shared or static SPDK libraries). Constructor functions need `-Wl,--whole-archive` or `--no-as-needed` (`doc/pkgconfig.md:23-27`).

What can live outside SPDK's tree [I]:

- the application, new bdev modules (public `include/spdk/bdev_module.h`), their RPCs, a custom admin command (`spdk_nvmf_set_custom_admin_cmd_hdlr`, `include/spdk/nvmf_cmd.h:162`), fault-injection modules, all configuration.

What needs a patch to SPDK's own code (a fork):

- [V] The ticket spec. Its section 13 names `spdk_nvmf_request_exec()`, `_nvmf_request_complete()`, `nvmf_ctrlr_process_io_cmd()`, `nvmf_bdev_ctrlr_*`, `nvmf_tcp_send_r2t_pdu()`. All exist in this tree (`lib/nvmf/ctrlr.c:5749`, `:5449`, `:5205`; `lib/nvmf/ctrlr_bdev.c:482`, `:71`, `:965`; `lib/nvmf/tcp.c:2094`). `_nvmf_request_complete` is `static`; `nvmf_ctrlr_process_io_cmd` is not in `lib/nvmf/spdk_nvmf.map`. The public API has a hook for admin commands only. The spec also lists "Missing in SPDK today, to be written": a fixed host ID for the initiator, a CRD override, `DW1` through the bdev API (`lib/bdev`, `lib/nvme`, `module/bdev/nvme`).
- [V] raid1 changes. `include/spdk/module/bdev/raid.h` exposes two enums only. `struct raid_bdev_module` and `RAID_MODULE_REGISTER` are in `module/bdev/raid/bdev_raid.h:329-338`. `module/bdev/raid/Makefile` has `SPDK_MAP_FILE = $(SPDK_ROOT_DIR)/mk/spdk_blank.map` (no exported symbols). A new raid level cannot plug in from outside. `bdev_raid_add_base_bdev` fills an empty slot only (`module/bdev/raid/bdev_raid.c:3656-3659` "no empty slot found in raid bdev"), so replacing a healthy leg while three copies stay in sync is not there.
- [I] Flush through lvol and blobstore: `lib/blob`, `module/blob/bdev`, `module/bdev/lvol`.
- [I] Interrupt mode for the NVMe/TCP initiator: `lib/nvme`.
- On-disk formats: raid superblock version is 1.0 (`module/bdev/raid/bdev_raid.h:444-445`), blobstore version 3 (`lib/blob/blobstore.h:260`). A dnv change to either format under SPDK's own signature diverges from upstream for good [I].

---

## 6. Releases and stability

- [V] `doc/releases.md:9-11` "There are three releases per year - at the end of January, May and September. January is a Long Term Support (LTS) release, which is supported until the next LTS. Other releases are supported until the following release."
- [V] `doc/releases.md:124-126` "After a release reaches End of Life (EOL), it is no longer maintained. No further patches or security updates will be provided for EOL releases."
- So 26.09 is not an LTS and is supported until 27.01, about two months from today (2026-12-03) [I]. The spec says it was checked at "SPDK commit `5e718ba` (v27.01-pre)" (spec section 13), not at 26.09.
- [V] `doc/libraries.md:134` "There are currently no guarantees in SPDK of ABI compatibility between two major SPDK releases." `:136` "The point releases of an LTS release will be ABI compatible with the corresponding LTS major release."
- [V] `deprecation.md:13` "ABI cannot be removed without providing deprecation notice for at least single SPDK release."
- [V] `doc/libraries.md:97-105` `include/spdk_internal` headers "are *NOT* intended for general consumption"; headers in `lib` and `module` are for their own library only.
- [V] Backports: `doc/releases.md:23-33`, `doc/backporting.md:3-6` (one named backporter).
- [V] Changelog paragraphs per component (second number: paragraphs that remove, deprecate, rename or change behaviour):

| | v26.09 | v26.05 | v26.01 | v25.09 | v25.05 | v24.09 | v24.05 | v24.01 | v23.09 | v23.05 | v23.01 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| nvmf | 16/10 | 12/7 | 7/0 | 6/1 | 4/0 | 7/2 | 4/0 | 5/0 | 5/3 | 8/3 | 2/0 |
| nvme | 15/5 | 8/5 | 1/1 | 1/0 | 10/0 | 1/0 | 2/0 | 2/0 | 4/0 | 2/0 | 4/0 |
| bdev_nvme | 5/2 | 4/1 | - | 2/0 | 5/2 | 2/0 | - | - | 2/0 | - | 9/0 |
| bdev | - | 5/0 | 7/3 | 1/0 | 6/0 | 1/1 | 1/0 | 3/0 | 1/0 | 4/1 | 11/1 |
| sock | 6/5 | 2/1 | 3/0 | 3/2 | 1/0 | 1/0 | - | - | - | 3/0 | - |
| bdev_raid | - | 1/0 | - | - | - | - | 6/3 | 4/0 | 1/1 | - | 1/1 |
| blobstore | - | - | 2/1 | - | 1/0 | - | 2/0 | 1/0 | - | - | - |
| lvol | - | - | - | - | - | - | 2/0 | - | - | 4/0 | - |

  The changelog has no v25.01 section (v24.09 is followed by v25.05).
- nvmf, where the ticket patch goes, is the part that moves most. v26.09 alone: "DIF handling for the RDMA and TCP transports moved into the bdev layer", "Added NVMe-oF Error Information Log Page support", "Added per-subsystem Volatile Write Cache reporting", removal of the old subsystem creation APIs (`CHANGELOG.md:126-175`). The sock layer under the TCP transport was reworked in v26.09 (`:186-205`).
- raid and blobstore are quiet. Patches there are cheap to carry. It also means upstream is not about to add what dnv misses (bitmap, flush).
- Source sizes (wc of `*.c` and `*.h`): `lib/nvmf` 41,423; `lib/nvme` 36,078; `module/bdev/nvme` 14,357; `lib/bdev` 13,954; `lib/blob` 12,428; `module/bdev/raid` 8,217; lvol 6,000; whole `lib+module+app+include` 386,368; `test/` 205,169. DPDK is on top of that and absent from this tree.
- Submodules: `doc/backporting.md:55-58` SPDK uses forks of DPDK and others "to disable components that are unnecessary for SPDK to work" and "to introduce bug fixes and resolve compatibility issues". DPDK was updated to 25.11 in v26.01 (`CHANGELOG.md:523`).

---

## 7. Testing

- [V] Unit tests: `test/unit/unittest.sh`; `test/unit/lib/bdev/raid/raid1.c/raid1_ut.c` 534 lines; `bdev_raid_ut.c` 1845; `test/unit/lib/blob/blob.c/blob_ut.c` 10,680; nvmf `ctrlr.c`, `ctrlr_bdev.c`, `tcp.c`, `subsystem.c` unit tests.
- [V] Functional: `test/bdev/bdev_raid.sh` (1278 lines): state, superblock, read and write error tests for raid1 with 2, 3 and 4 members (`:1224-1231`); rebuild tests for raid1 with 2 and 4 members only (`:1233-1240`). `test/lvol/*.sh` (basic, thin_provisioning, snapshot_clone, hotremove, resize, tasting). `test/nvmf/target/` about 50 scripts, `test/nvmf/host/` 20 (failover, multipath, timeout, target_disconnect).
- [V] The plan's topology has one upstream regression test: `test/bdev/bdev_raid.sh:980-982` "Test for use-after-free crash in RAID1 bdev during NVMe-oF controller failures / Reproduces issue: https://github.com/spdk/spdk/issues/3703". It builds AIO -> lvstore -> lvol -> NVMe-oF -> bdev_nvme -> raid1 -> NVMe-oF -> Linux host in one process and drops listeners under fio. So the shape crashed the whole process before, and is now guarded.
- [NF] No test of raid1 members going away by network partition between machines, and none of a raid1 after an unclean stop.
- Fault tools [V]:
  - error bdev: `include/spdk/module/bdev/error.h` types FAILURE, PENDING, CORRUPT_DATA, NOMEM, NVME_FAILURE; `bdev_error_inject_error` with `io_type`, `num`, `queue_depth` (`schema/schema.yaml:2620-2661`); `bdev_error_resume_pending` releases held IO, which is then submitted to the base bdev (`module/bdev/error/vbdev_error.c:726-742`). Holding a write and letting it go later is exactly the stale-write shape.
  - delay bdev: `schema/schema.yaml:2531-2534` "inserts a delay on the completion path". The base device gets the write at once; only the answer is late. Used by `test/nvmf/target/initiator_timeout.sh` to make the kernel initiator time out.
  - `bdev_nvme_add_error_injection`: `schema/schema.yaml:5332-5365` (`do_not_submit`, `timeout_in_us`, `err_count`, `sct`, `sc`) on an attached controller.
  - The NVMe-oF TCP transport runs on kernel sockets (posix sock module), so tc, netem and iptables work as today [I].
  - A user-space process can be stopped and continued with signals. Spec test T2 ("Stop the C process longer than the host timeout, then continue it") is easy here and impossible with a kernel data plane [I].
  - Build options in `CONFIG`: `CONFIG_ASAN`, `CONFIG_UBSAN`, `CONFIG_TSAN`, `CONFIG_FUZZER`; `test/nvmf/target/fabrics_fuzz.sh`.
- Spec section 15: T1 to T6 and T8 to T10 can be run with these. T7 ("Custom initiator sends a CID that is still outstanding") needs an initiator written for it.
- dnv side: `dnv:Makefile:71-73` "The hosted CI does not run this target: its image has no C compiler". dnv's Go tests run the agents "against a fake machine" (`dnv:doc/human/introduction.md:700-703`); those fakes speak dmsetup, mdadm and nvmet.
- A real gain [I]: with `--no-huge` and malloc or file-backed bdevs the whole data plane could run in an ordinary CI job, which the kernel data plane cannot.

---

## 8. Observability and debugging

- [V] RPCs present in `schema/schema.yaml`: `bdev_get_bdevs`, `bdev_get_iostat`, `bdev_get_histogram`, `bdev_raid_get_bdevs`, `bdev_lvol_get_lvstores`, `bdev_lvol_get_lvols`, `bdev_nvme_get_controllers`, `bdev_nvme_get_io_paths`, `nvmf_get_stats`, `nvmf_get_subsystems`, `nvmf_subsystem_get_controllers`, `nvmf_subsystem_get_qpairs`, `nvmf_subsystem_get_listeners`, `thread_get_stats`, `thread_get_pollers`, `framework_get_reactors`, `env_dpdk_get_mem_stats`, `iobuf_get_stats`, `log_set_flag`, `log_set_level`, `spdk_get_version`, `rpc_get_methods`.
- [V] Tools: `app/spdk_top` (`doc/spdk_top.md`), `scripts/iostat.py`, `scripts/histogram.py`, `scripts/dpdk_mem_info.py`, `scripts/spdkcli.py`, `scripts/rpc_http_proxy.py`, `scripts/gdb_macros.py` (`doc/gdb_macros.md`), `scripts/core-collector.sh`.
- [V] Tracing: `doc/tracing.md` (ring buffer in shared memory, `app/trace`, `app/trace_record`); `doc/applications.md:62` "SPDK has an experimental low overhead tracing framework."
- [V] USDT and bpftrace: `doc/usdt.md` (`./configure --with-usdt`; "We have found issues with the packaged bpftrace on both Ubuntu 20.04 and Fedora 33"); `scripts/bpf/nvmf.bt`, `nvmf_timeout.bt`, `sched.bt`.
- [V] Offline look at an lvstore: `examples/blob/cli/blobcli.c:126-143` ("-D - dump metadata contents of an existing blobstore", "-R - recover the blobstore: like fsck for the blobstore"). It is an example program.
- Lost: the bdevs are not kernel devices. No `dmsetup`, `mdadm`, `/proc/mdstat`, `lsblk`, `iostat`, `blktrace`, `thin_dump`, `thin_check`, no nvmet configfs. dnv's node check and gather (`dnv:doc/human/introduction.md:53-56`) and operations pages such as "Repair a thin pool's metadata" (`dnv:doc/human/operations.md:3328`) have to be written again.
- [V] `doc/applications.md:55-58`: the app sets the core file limit to unlimited by default.

---

## 9. Licences

- [V] `LICENSE`: "The rest of the SPDK repository uses the Open Source BSD-3-Clause license." Exceptions listed there: `include/linux/*` (BSD-3, kept as in Linux), `include/spdk/tree.h` and `queue_extras` (BSD-2), `lib/util/base64_neon.c`, `lib/mlx5/mlx5_ifc.h` (BSD-2).
- [V] SPDX count over the tree: 1746 BSD-3-Clause, 7 Apache-2.0 (all under `docker/`), 2 "(GPL-2.0 WITH Linux-syscall-note) OR BSD" (`include/linux/virtio_fs.h`, `include/linux/fuse_kernel.h`), 2 BSD-2.
- [V] `go/rpc/LICENSE`: BSD 3-Clause.
- [V] `app/fio/bdev/README.md:3-4` "Fio is free software published under version 2 of the GPL license." Only the fio plugin touches it (`CONFIG_FIO_PLUGIN=n`).
- [NF] Bundled parts: `LICENSE` points to `dpdk/license`, `isa-l/LICENSE`, `intel-ipsec-mb/LICENSE`, `libvfio-user/LICENSE`, `ocf/LICENSE`. Those directories are empty in this tree, so I could not read them.
- [M] DPDK libraries BSD-3-Clause, ISA-L BSD-3-Clause, libvfio-user BSD-3-Clause, OCF BSD-3-Clause. System libraries the app links: libaio (LGPL-2.1), libnuma (LGPL-2.1), libfuse3 (LGPL-2.1), liburing (LGPL-2.1 or MIT), OpenSSL 3 (Apache-2.0), libuuid (BSD-3-Clause).
- Against dnv's MIT (`dnv:LICENSE`): compatible. dnv must keep SPDK's notices in source and reproduce the BSD notice with binaries. Link the LGPL libraries dynamically. Patches sent upstream are BSD-3-Clause ("Any new file contributions to SPDK shall adhere to the BSD-3-Clause license", `LICENSE`).

---

## 10. Maturity of raid1 and lvol

raid1:

- [V] `MAINTAINERS`: "RAID BDEV MODULE / M: Artur Paszkiewicz <artur.paszkiewicz@solidigm.com> / S: Supported". One maintainer.
- [V] `module/bdev/raid/raid1.c` is 634 lines, copyright 2022. `CHANGELOG.md` never announces raid1 itself.
- [V] v24.01 (`CHANGELOG.md:1162-1166`): "Added support for rebuild in raid1 and raid5f levels." and "Added `superblock` argument to `bdev_raid_create` RPC".
- [V] v24.05 (`:1025-1029`): "Added RAID1 I/O error handling.", "Re-adding a removed base bdev with superblock will now begin rebuild".
- [V] Since then one raid entry: v26.05 `clear_sb` (`:280-284`).
- [V] The raid module came in as "experimental" in v18.07 (`CHANGELOG.md:4866`); `doc/bdev.md:486-499` does not use the word today.
- [V] No bitmap, resync, journal or dirty tracking anywhere in `module/bdev/raid` (grep).
- [V] Open TODOs: `module/bdev/raid/bdev_raid.c:3107` "/* TODO: update sb */"; `:3343-3344` "/* TODO: defer if rebuild in progress on another base bdev */ assert(raid_bdev->process == NULL);"; `module/bdev/raid/bdev_raid_sb.c:83` "/* TODO: sb->state */".
- [V] One rebuild at a time: `module/bdev/raid/bdev_raid.c:3626-3629` returns `-EPERM` ("raid bdev '%s' is in process"). With three legs and two gone, redundancy comes back by two full copies, one after the other [I].
- [V] Rebuild tests for 2 and 4 members, not 3 (`test/bdev/bdev_raid.sh:1233-1240`).
- [V] `module/bdev/nvme/bdev_nvme.c:3134-3135` "/* TODO: Bug here, cached io_path in bio can be removed from the channel's io_path list during namespace depopulate causing undefined behavior. */" in the reset path, which the spec uses (`spdk_bdev_reset()` on B's NVMe bdev).

lvol and blobstore:

- [V] `MAINTAINERS`: "BLOBSTORE LIBRARY" and "LOGICAL VOLUMES", both "M: Tomasz Zawadzki <tomasz.zawadzki@nutanix.com> / S: Supported". One maintainer.
- [V] Age: blobstore v17.03, logical volumes v17.10, thin provisioning v18.01, snapshot and clone v18.04 (release titles in `CHANGELOG.md:5447`, `:5235`, `:5132`, `:4972`).
- [V] `lib/blob/blobstore.c` has one FIXME (`:4087`).
- [V] `doc/lvol.md:35` still says "block_size of the created bdev is always 4096", while the code takes the base device's block size (`module/bdev/lvol/vbdev_lvol.c:1189`). The doc is stale.

No maintainer line at all for: `lib/env_dpdk` ("DPDK ENVIRONMENT LIBRARY"), the JSON and RPC libraries, `app/spdk_tgt`, the delay and error bdevs, the uring bdev and uring sock.

---

## 11. Build and packaging

- [V] The tree given is a GitHub source archive. `dpdk/`, `isa-l/`, `isa-l-crypto/`, `libvfio-user/`, `xnvme/`, `ocf/`, `intel-ipsec-mb/` are empty (0 entries each); `.gitmodules` lists them. It cannot be built as it stands. Either fetch the submodules, or build against a system DPDK (`./configure --with-dpdk`, `README.md`) and system ISA-L (`--with-isal`, v26.05) or without it.
- [V] `configure:26` "--target-arch=arch Target build architecture. Must be a valid GNU arch. Default: native"; `mk/spdk.common.mk:67` `-march=$(TARGET_ARCHITECTURE)`. A release binary built on the desktop runs only on CPUs like the desktop's unless this is set. Lab VMs with a generic CPU model are a risk [I].
- [V] Build needs: gcc, make, nasm, libnuma, libaio, libssl, uuid, python3 with jinja2, yaml and tabulate (`include/Makefile:28-33` runs `scripts/genrpc.py`; `scripts/pkgdep/debian.sh:13-31`), meson and ninja for DPDK [M], autotools for ISA-L.
- [V] dnv today: `dnv:Makefile` builds six Go binaries; `dnv:doc/human/introduction.md:763-764` the archive holds "the six binaries, the `LICENSE` file and the `deploy/` directory".
- New in a release: a C binary linked against distro libraries, a systemd unit, hugepage setup, a core for it.
- [V] Upstream CI runs on Fedora: `doc/distributions.md:10` "CI pool uses Fedora Linux as primary OS distribution to run SPDK tests." Only Fedora 40 and 39 are listed, with jobs `raid-vm-autotest`, `nvmf-tcp-vm-autotest`, `bdev-vm-autotest` in VMs. dnv is tested on Ubuntu 26.04 with 7.0 kernels (`dnv:doc/human/introduction.md:347-348`). So dnv would be its own first tester of this stack on its distribution and kernel [I].
- [V] Packaging in tree: `rpmbuild/` (`doc/rpm.md`) for RPMs only. No Debian packaging found [NF].

---

## 12. dnv's side of the bill

- [V] Line counts: `agent/` 47,669 lines without tests and 113,848 lines of tests; `integtest/cnagent_test.sh` 15,318; `dnagent_test.sh` 5,827; `e2e_test.sh` 36,096. Docs tied to the kernel pieces: `doc/llm/cnagent.md` 8,515, `dnagent.md` 5,246, `doc/human/operations.md` 9,354, `scope.md` 3,078 lines.
- The agents drive dmsetup, mdadm, nvme-cli and nvmet configfs through `OsClient` (`dnv:doc/llm/osclient.md:26-60`). All of it is replaced.
- On-disk formats differ (dm-thin metadata, md superblocks, dnv's disk header against blobstore and SPDK raid superblocks), so a pool cannot be converted in place [I]. `dnv:doc/human/introduction.md:544` "No production deployment is known."
- The measured facts in the introduction and scope pages (failover pause, disk node death pause, limits run on the lab) are about the kernel and must be measured again.

---

## 13. Where the plan's stated benefit is true

dnv's own docs list things dnv cannot fix in the kernel [V]:

- `dnv:doc/human/introduction.md:606-608` "dnv's own programs cannot fix this: the fix waits for a kernel whose thin pool has an option that holds such a write back until the commit".
- `:352-355`, `:412-417` ending a host's connection needs kernel 6.11 or newer with `CONFIG_NVME_TARGET_DEBUGFS`, which "The kernels of most distributions ... are built without". SPDK: `nvmf_subsystem_remove_host` disconnects the host and waits (`CHANGELOG.md` v26.05 nvmf).
- `:401-403` "a RAID1 array created on a 6.19 or newer kernel is refused by an older one".

With SPDK those become dnv's to decide. The price is the rest of this file. And the app still stands on the kernel for TCP, the block layer (with aio), hugetlbfs and epoll.

---

## 14. Claim checks

1. "Changing SPDK source and shipping it with dnv is easier than depending on kernel features dnv cannot change." Partly. Control: yes (section 13). Ease: no (sections 4 to 6, 10 to 12).
2. "An SPDK data plane keeps today's property that IO continues while dnv's own programs restart." Partly. True for the Go programs if the SPDK process is a separate unit. False for the data plane app, which the plan itself makes a dnv program; no live upgrade exists; today's lockstep upgrade depends on the kernel serving meanwhile.
3. "The plan's changes can be made without forking SPDK." Refuted. The ticket spec hooks internals of `lib/nvmf`; raid internals are private; flush through lvol needs `lib/blob`. A small fork is reachable if the in-tree diff is only hook calls.

---

## 15. Recommendations

1. Before any commitment, a two-week spike on throwaway VMs: stock spdk_tgt, the plan's stack, measure memory per connection, idle CPU, restart and takeover time with a dirty lvstore of real size, and a disk node restart under write.
2. Decide the disk path first (userspace NVMe driver, aio, or an own io_uring bdev) and the flush story with it.
3. Base the fork on the January LTS (27.01), not on 26.09. Rebase once a year. Run SPDK's unit tests and the raid, lvol and nvmf TCP functional tests on every rebase.
4. Keep the in-tree diff to hook calls; put the ticket logic, the mirror or clone logic and all RPCs in out-of-tree modules; offer the hooks upstream. Do not change SPDK's raid or blobstore on-disk formats under their own signatures.
5. Start the process with `--wait-for-rpc`, switch automatic examine off, examine only as the owner. Put it in the node check.
6. Keep the SPDK process and the Go agent as separate units, so that an agent restart stays harmless; design the rolling upgrade of the data plane before the first release.
7. Write dnv's own typed Go client from `schema/schema.yaml`, pinned to the fork; test it against a real spdk_tgt in CI (`--no-huge`).
8. Disk nodes can run `--interrupt-mode`; controller nodes need a core each.

## 16. Open questions

- Which disks in production: dedicated NVMe devices, or partitions and shared disks as today?
- Do the drives have power-loss protection? If not, flush must be built first.
- One SPDK process per machine with many dn agents, or one agent per machine?
- How long may a pool stall when a CN's data plane is upgraded?
- Who in the project maintains C code in SPDK's threading model, and reviews it?
- Is upstreaming part of the plan?
- Is the lab desktop able to give seven VMs a busy core each?
