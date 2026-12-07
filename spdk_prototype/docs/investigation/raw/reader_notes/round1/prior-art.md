# prior-art: working notes (analyst "prior-art", 2026-12-03)

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Scope: how comparable systems solved the plan's design points. Web tools were
available (WebSearch, WebFetch). Web quotes below were returned by the fetch
tool's text extraction; the SNIA slides were read page by page as images.
Local facts were read in the trees:

- SPDK: spdk-26.09 (VERSION 26.09.0)
- spec: docs/investigation/context/ticket-admission-spec.md
- dnv docs: main:doc

I did not read the other analysts' notes in this folder (independence).

Basis tags: [V] verified in source (text or code read), [I] inferred from
source, [M] from memory, unverified, [NF] not found.

---------------------------------------------------------------------------

## 0. Baseline facts read locally

### dnv today (what the plan replaces)

- scope.md:43 "striping over slices, RAID1 over two legs," ; scope.md:74
  "| RAID1 with three legs | not yet |" ; scope.md:85 "| More than one primary
  per pool | not yet |" ; scope.md:73 "| Redundancy other than RAID1 | for good |" [V]
- scope.md:2771-2774 "One primary per pool bounds a volume's throughput. ...
  To scale out, spread the pools across controller nodes. State: accepted;
  more than one primary is not yet." [V]
- cnagent.md:1697-1701: md-raid1 array created with "an internal bitmap with
  its chunk from `bitmap_chunk_block_cnt`", "every member `--failfast`". [V]
- cnagent.md:2267-2270: on put-back "md resyncs only the regions its
  write-intent bitmap marks". [V]
- cnagent.md:3095 "The md check. The worker asks for md's check of one group at
  a time"; :3176 "md's check reads every member and rewrites from another
  member a sector one member cannot read". [V]
- scope.md:551-623 (5.1) dnv already documents a lost-write case when md
  cannot record a member failure before the other leg is fenced. So the
  author knows this class of hazard. [V]
- introduction.md:620-626: failover pause measured about 2 s at one slice,
  3 s at four slices, 22 s at 32 slices. [V]
- introduction.md:727: data block of a pool 64 KiB to 4 MiB, default 1 MiB. [V]

### SPDK 26.09 raid1 (what the plan builds on)

- module/bdev/raid/raid1.c:2 "Copyright (C) 2022 Intel Corporation." [V]
- CHANGELOG.md:1160-1162 (v24.01) "Added support for rebuild in raid1 and
  raid5f levels."; :1025 (v24.05) "Added RAID1 I/O error handling."; raid
  module first appears in v18.07 (CHANGELOG.md:4864-4867). [V]
- No bitmap / delta / dirty-region / write-intent code: `grep -rn -i
  "bitmap|write.intent|delta|fast.rebuild|dirty" module/bdev/raid/` returns
  nothing. No `grow_base_bdev`, `delta_bitmap`, `disable_auto_resize`,
  `bdev_raid_resize` anywhere under module/ lib/ python/ schema/ doc/. [V]
- bdev_raid.h:16-20: process types are RAID_PROCESS_NONE and
  RAID_PROCESS_REBUILD only (no resync, no check/scrub). [V]
- bdev_raid.h:449-454: superblock member states MISSING / CONFIGURED /
  FAILED / SPARE; superblock (bdev_raid.h:474-514) has seq_number, no
  clean/dirty flag for the array. [V]
- raid1.c:622 `.base_bdevs_constraint = {CONSTRAINT_MIN_BASE_BDEVS_OPERATIONAL, 1}`
  -> a 3-member raid1 keeps taking writes with one member. [V]
- raid1.c:220-236 read goes to the member with the fewest outstanding read
  blocks (any member). [V]
- Write path: raid1.c:288 default status FAILED; bdev_raid.c:708-710 any
  part with another status (success) sets the IO status -> a write is
  acknowledged when at least one member took it. [V]
- Member failure record is written AFTER the write is acknowledged:
  raid1.c:53-70 on a failed member write calls raid_bdev_fail_base_bdev()
  and then completes its part at once; bdev_raid.c:2416-2419 that function
  only sends a message to the app thread; the app thread quiesces the raid
  bdev (bdev_raid.c:2193-2200), and only in the quiesce callback writes the
  superblock (bdev_raid.c:2155-2191). Quiesce waits for outstanding IO:
  lib/bdev/bdev.c:10830-10833 "we need to wait until any outstanding IO
  overlapping with this range are completed". So the acknowledged write is
  always completed before the surviving members' superblock says who is
  stale. [V, ordering = I with a short step]
- bdev_raid.c:3857-3871: a member with a newer superblock arriving when the
  raid bdev "is not in configuring state" gets -EBUSY and a warning. [V]
- doc/bdev.md:488-491 "For RAID levels with redundancy (1 and 5F) degraded
  operation and rebuild are supported." The doc example builds raid over
  lvols (`bdev_raid_create -n Raid0 -z 64 -r 0 -b "lvol0 lvol1 lvol2 lvol3"`). [V]

### SPDK 26.09 blobstore / lvol

- lib/blob/blobstore.c:5074-5075: `if (ctx->super->used_blobid_mask_len == 0
  || ctx->super->clean == 0 || ctx->force_recover) { bs_recover(ctx);` [V]
- blobstore.c:4982-5013 bs_recover -> bs_load_replay_md; blobstore.c:4955-4965
  reads ONE metadata page per read, next read issued from the completion
  (bs_load_replay_md_cpl, 4913-4953). Serial scan of md_len pages. [V]
- include/spdk/lvol.h:56 "num_md_pages_per_cluster_ratio = 100 means 1 page
  per cluster"; lib/lvol/lvol.c:621 default 100;
  include/spdk_internal/lvolstore.h:17 default cluster 4 MiB. [V]
  -> 1 TiB lvstore at 4 MiB clusters = 262,144 md pages; at 1 MiB = 1,048,576. [I]
- Snapshot deletion is a multi-step metadata operation with load-time
  recovery: blobstore.c:8420-8476 (freeze IO, SNAPSHOT_PENDING_REMOVAL
  xattr), :8191-8293, :8297-8402; recovery at load :4220-4370
  (bs_examine_clone, bs_update_corrupted_blob, bs_delete_corrupted_blob). [V]
- bdev_raid.c:739 `raid_io->waitq_entry.dep_unblock = true;` = the fix of
  upstream issue #3710 is in this tree. [V]

### Ticket spec (the stale-write plan)

- Status line: "Design only. Nothing here has been built or tested." (line 7) [V]
- Section 3: "Linux fails over to the other path immediately. It does not
  wait for the first path to quiesce (verified)." "SPDK's target does not
  cancel in-flight I/O when a host disconnects. It lets the I/O finish
  (verified)." [V that the spec says so]
- Section 10.5: single writer at D rests on "D MUST NOT accept a new
  association from B while an older association from B still exists" and
  "B MUST present a stable host NQN and host ID". Nothing about a DIFFERENT
  node (a standby) taking B's role. [V]
- Section 19: "A host that follows NVMe 2.1 communication-loss rules waits
  before it retries and would not create stale writes. Do not rely on hosts
  having this." [V]
- Section 17: "Reservations: SPDK keeps reservation state inside each target
  process, so B and C would disagree." [V]

---------------------------------------------------------------------------

## a. OpenEBS Mayastor (SPDK based)

Sources (all fetched 2026-12-03):

- IO path doc mirror:
  https://gallant-pasteur-5e438c.netlify.app/docs/user-guides/replicated-storage-user-guide/replicated-pv-mayastor/additional-information/io-path-description
  - replica: "An lvol bdev (a "logical volume", created within a pool and
    consuming pool capacity)."
  - pool: "each pool can "contain" a single base block device as a member."
    "an implementation of an SPDK Logical Volume Store."
  - nexus: "which performs I/O operations for a single Replicated PV Mayastor
    volume"; "A nexus has a minimum of one child, which must be local."
  - "remote replicas are exported, and so connected to by the nexus, over
    NVMe-oF"
  - writes acknowledged only "when completion is acknowledged by all";
    reads round-robin over healthy children; "synchronous N-way mirroring".
- README https://raw.githubusercontent.com/openebs/mayastor/develop/README.md
  - "carved out into logical volumes (replicas), which in turn can be shared
    to other i/o engines via NVMe-oF."
  - "The Nexus itself does not store any data and in its most simplistic form
    the Nexus is a proxy towards real storage"
  - "you can leverage features like snapshots, clones, thin provisioning, and
    the likes." ; `io-engine-client replica create tpool replica2 --size=1000 --thin`
- v2.0.0 release notes https://github.com/openebs/mayastor/releases/tag/v2.0.0
  - "Prior to the 2.0.0 version, nexus had been a single point of failure."
  - "Added persistent NVMe reservations on replicas to prevent split-brain scenarios."
  - "Added allowed-hosts control to NVMe targets to prevent access from
    outdated nodes, as part of switchover."
  - "the switch-over will not happen if the node housing the nexus also
    contains the last (or only) healthy replica"
  - "a Mayastor disk pool is limited to a single block device"
  - "the io-engine pod has been observed to restart occasionally."
- HA design https://raw.githubusercontent.com/openebs/mayastor/develop/doc/design/ha-failover.md
  - "## Target/Nexus failover": "This is a different approach to an
    "active-active" high availability." ; "create replacement nexuses and
    reconnect applications to the newly created nexuses "on-demand"."
  - "### Nexus I/O Fencing": "In order to guarantee exclusive access to
    replicas and prohibit I/O from old nexus instance, NVMe reservation keys
    are used:" ; "the new nexus always reinstalls its own reservation keys on
    all replicas when opening them"
  - "#### Nexus Recreation": "The Nexus shall be recreated on target node with
    exactly the same NQN and same set of replica devices."
  - "#### Nexus Shutdown": "pause the NVMe subsystem for nexus but keep nexus published"
  - HA node agent on every application node watches NVMe path state
    (ha-node-agent.md: reads /sys/class/nvme/*/state, detection in [T/2, T]),
    reports to the HA cluster agent over gRPC, which creates the new nexus.
  - reservation conflict errors "only remove replica from nexus I/O path and
    don't change the persisted nexus configuration in `etcd`."
- Control-plane default reservation:
  https://raw.githubusercontent.com/openebs/mayastor-control-plane/develop/control-plane/stor-port/src/types/v0/transport/nexus.rs
  `reservation_type: NvmeReservation::ExclusiveAccess,` /
  `preempt_policy: NexusNvmePreemption::Holder,` ; Holder = "An "automatic"
  preemption where we can preempt whatever is current holder. Useful when we
  just want to boot the existing holder out."
- io-engine reservation code:
  https://raw.githubusercontent.com/openebs/mayastor/develop/io-engine/src/bdev/nexus/nexus_child.rs
  (resv_register with PERSIST_POWER_LOSS, resv_acquire ACQUIRE/PREEMPT,
  reservation_preempt_holder) and nexus_io.rs: "Reservation conflicts should
  trigger shutdown of the nexus but replica should not be retired."
- Child retirement:
  https://raw.githubusercontent.com/openebs/mayastor/develop/io-engine/src/bdev/nexus/nexus_bdev_children.rs
  - do_child_retire: "Update persistent store. To prevent data inconsistency
    across replicas, this must be done before disconnecting the device from
    the I/O channels and acknowledging the I/O to the client."
  - child_retire_persist: "Do not persist child state in case it's the last
    healthy child of the nexus: let Control Plane reconstruct the nexus using
    this device as the replica with the most recent user data."
  - retire_child_device: "We must start I/O log _before_ changing the state of
    the child."
- Persisted nexus info:
  https://raw.githubusercontent.com/openebs/mayastor/develop/io-engine/src/bdev/nexus/nexus_persistence.rs
  - NexusInfo { clean_shutdown ("Nexus destroyed successfully."),
    do_self_shutdown, children: Vec<ChildInfo{uuid, healthy}>, shared }
  - "Saves the nexus info to the store. This is integral to ensuring data
    consistency across restarts of Mayastor. Therefore, keep retrying until
    successful."
  - a failed store update self-shuts the nexus down.
- Which replica is trusted after a nexus crash:
  https://raw.githubusercontent.com/openebs/mayastor-control-plane/develop/control-plane/agents/src/bin/core/controller/scheduling/resources/mod.rs
  - HealthyChildItems: "If the nexus is shutdown uncleanly, only one
    child/replica may be used and it must be healthy" / "This is to avoid
    inconsistent data between the healthy replicas."
  - user doc (replica-operations): "On an unclean restart (i.e. the IO engine
    pod hosting the nexus crashes or is forcefully deleted) only one healthy
    replica will be re-attached." "all other replicas will eventually be rebuilt."
- Rebuild:
  - full: "performing a full copy of all data from a healthy replica
    `Online`, i.e. the source." (replica-operations doc)
  - partial (DataCore Puls8 = Mayastor product docs,
    https://docs.datacore.com/Puls8/Puls8-WebHelp/Rebuilds.htm): "Starts
    logging writes to keep track of all changes made while the replica is
    offline." default wait `--faulted-child-wait-period` 10 minutes; "previous
    rebuild records will be lost" when the target is re-created.
  - the log is in the nexus's memory: nexus_io_log.rs "Per-core I/O log
    channel." "Map of device segments." "Consumes an I/O log instance and
    returns the corresponding rebuild map."
- Snapshots: nexus_bdev_snapshot.rs create_snapshot: "Step 1: Pause I/O
  subsystem for nexus." "Step 2: Create snapshots on all replicas." "Step 3:
  Resume I/O." ; "Replica must be healthy for a snapshot to be taken."
  Docs: "A volume snapshot transcends into taking snapshots on each of the
  volume's replicas".
- SPDK fork: https://api.github.com/repos/openebs/spdk -> fork of spdk/spdk,
  description "SPDK fork with Mayastor patches", pushed 2026-12-03; branches
  v19.07.x-mayastor ... v25.05.x-mayastor, review-v26.05.x-mayastor, also
  v22.05.x-mayastor-bs-ENOSPC, v22.05.x-mayastor-recover.
- Blobstore import time: mirror page .../additional-information/spdk-blobstore
  "Larger cluster sizes (for example, 16 MiB or 32 MiB) reduce metadata,
  speed up pool creation and imports"; at 32 MiB on devices up to 20 TiB
  "the pool import takes about three minutes" on a performant cloud disk;
  default 4 MiB.

Why the nexus is its own code and not SPDK raid1 [I]:
- timing: Mayastor's fork starts at v19.07 (2019); SPDK raid1 is 2022 code
  with rebuild only from v24.01.
- function: the nexus does things raid1 does not: persist child health in
  etcd before acking, self-shutdown when the store cannot be updated,
  reservations, an I/O log for partial rebuild, snapshot fan-out, NVMe
  subsystem pause/resume, per-child fault handling with resubmission.
No Mayastor text was found that says "we rejected SPDK raid1 because ..." [NF].

More than one nexus active for a volume? No: one nexus per volume; a
switch-over shuts the old one down ("pause the NVMe subsystem") and the new
one preempts the reservations. [V]

Mayastor does not steer with ANA states; it adds a new controller under the
same NQN and lets the host's native multipath take the new path
(ha-failover.md: new path "automatically recognised by NVMe ANA subsystem as
a valid path"). [V]

---------------------------------------------------------------------------

## b. Longhorn v2 data engine

- LEP https://raw.githubusercontent.com/longhorn/longhorn/master/enhancements/20230619-spdk-engine.md
  - "A data disk will be abstracted as an aio bdev + a lvstore."
  - "An engine backend is actually a SPDK RAID1 bdev, which may consist of
    multiple attached replica NVMe-oF subsystems and local lvol."
  - "An engine frontend is typically a NVMe-oF initiator plus a NVMe-oF
    subsystem of the RAID bdev."
  - "This is an experimental engine."
- So: lvstore per disk UNDER the raid1; snapshots are lvols per replica. Same
  layering as Mayastor, opposite to the plan (lvstore ABOVE raid1). [V]
- Rebuild (docs 1.11.0, https://longhorn.io/docs/1.11.0/advanced-resources/rebuilding/):
  "Mark the target replica with `WO` (Write-Only) mode." "Create a new
  snapshot ..." "Expose the source and target replicas and prepare shallow
  copy with the SPDK engine." then per snapshot compare timestamp / size /
  checksum, ranged checksums, else copy the whole snapshot. I.e. the rebuild
  is driven by Longhorn with lvol snapshots and shallow copy, not by SPDK
  raid1's rebuild process. [V] "Delta replica rebuilding is only for v1 data
  engine." (same page; the doc and the 1.8 release note disagree on wording)
- Fork: https://api.github.com/repos/longhorn/spdk -> "fork": true, parent
  spdk/spdk, default branch longhorn-v26.05, pushed 2026-11-19. Branches
  longhorn-v24.01, -v24.05, -v24.09, -v25.01-rc1, -v25.05, -v25.09, -v26.05.
- Fork-only raid commits (commits API, path module/bdev/raid):
  - 9f80d862b5df3b802b9c277b10a894e231494cef "raid: add delta bitmap
    implementation" (Damiano Cipriani, 2024-05-09): "A delta bitmap for fast
    rebuild" ... "created and updated for a defined amout of time when the
    bdev of a base bdev is deleted or when it gets write I/O error." RPCs
    bdev_raid_get_base_bdev_delta_bitmap, bdev_raid_stop_base_bdev_delta_bitmap,
    bdev_raid_clear_base_bdev_faulty_state; example region size 4194304.
  - "module/raid: raid grow adding a new base bdev" (4b822898...), "module/raid:
    add bdev_raid_grow_base_bdev rpc", "raid1: allow creation with a single
    base bdev" (2023-04-19),
  - 5cdd51ffb80fcf2d49e1997a3c13e81107c1253a "bdev/raid: add
    disable_auto_resize and the bdev_raid_resize RPC" (2026-11-16).
  None of these is in the 26.09 tree under review (local grep). [V]
  Upstream feature requests still open: spdk/spdk #3349 "Allow to grow the
  number of replicas in a raid1" (2024-04-22), #3341.
- Other fork commits on longhorn-v26.05 (2026): "fix(blob): retry cluster
  insert when a snapshot swaps the extent table", "lib/blob: fix extent page
  handling when deleting snapshot of resized clone", "blob: protect esnap
  channels and parent replacement", "fix(lvol): keep copy status until the
  copy completes", "blob, lvol: allocate per-blob I/O channels to isolate
  lvol I/O", "nvmf/tcp: dedupe flush retries and stop them after qpair
  destroy", "bdev: defer completion of resubmitted nomem I/O", a whole
  "bdev/ec" module, NVMe/TCP interrupt-mode work. [V]
- Trust after total failure (LEP 20241028 auto-salvage for v2):
  "The lvol head with the largest size is assumed to hold the most recent,
  valid data." ; "We assume that all remaining replicas' lvols are identical
  and their lvol heads contain that latest data." = a heuristic, no resync. [V]
- Maturity: docs 1.11.0 title "V2 Data Engine (Technical Preview)"; 1.13.0
  important notes: "The V2 Data Engine became generally available in Longhorn
  v1.12.0." ; "V2 live upgrade to v1.13.0 is not supported." ; storage
  sharding (erasure coding) "is intended for evaluation and testing only".
  First LEP file is dated 2022-12-13 (reimplement-longhorn-engine-with-SPDK)
  -> about 3.5 years from design to GA. [V dates, I duration]

---------------------------------------------------------------------------

## c. Ceph NVMe-oF gateway (SPDK based)

- https://docs.ceph.com/en/latest/rbd/nvmeof-overview/
  - "The HA feature uses the Active/Standby approach for each namespace."
  - "only one of the NVMe-oF gateways in the group serve I/O from the host to
    a specific namespace."
  - "each namespace is assigned to a different load-balancing group." "The
    number of load-balancing groups is equal to the number of NVMe-oF
    gateways in the gateway group."
  - failover when a gateway "cannot be seen by the Ceph NVMe-oF monitor";
    another gateway "will assume responsibility for the load-balancing group
    of the failed gateway(s)."
- Fencing, monitor source
  https://raw.githubusercontent.com/ceph/ceph/main/src/mon/NVMeofGwMap.cc
  - blocklist_gw: "// to make blocklist on all clusters of the failing GW" ;
    `epoch = mon->osdmon()->blocklist(addr_vect, expires);`
  - set_failover_gw_for_ANA_group: state `GW_WAIT_BLOCKLIST_CMPL`,
    `gw_state.blocklist_data[ANA_groupid].osd_epoch = epoch;`
  - fsm_handle_gw_alive: `if (gw_map.blocklist_data[grpid].osd_epoch <=
    last_osd_epoch) {` -> the taking-over gateway becomes active for the
    group only once it has reached the OSD map epoch that carries the
    blocklist. [V code, I reading of the purpose]
- Why not active on several gateways: the docs state the rule, not the
  reason [NF]. Inference: an RBD image has one writer context per gateway;
  the takeover is safe only because the old gateway's RADOS client is
  blocklisted first, so its late writes are refused by the OSDs. Load is
  spread by giving each gateway its own ANA group, not by sharing a
  namespace. [I]

Other one-active systems:
- simplyblock (SPDK based) https://docs.simplyblock.io/architecture/high-availability-fault-tolerance
  "Only the primary path carries I/O, so there is no load balancing";
  secondary path "non-optimized"; two-node clusters: "the hosts of the other
  node are fenced, so a volume never has two writers."
- Lightbits (not SPDK) https://documentation.lightbitslabs.com/lightbits-private-cloud/server-failure-handling
  "The "live optimized" path is the primary replication resided path."
  ""live inaccessible" is the secondary replication resided path."

---------------------------------------------------------------------------

## d. Active/active NVMe-oF and the stale ("ghost") write

- SNIA SDC 2024, Randy Jennings (Pure Storage), "NVMeoF: Recovering from Loss
  of Communication" ("ECN117(ratified), TP4129 (ratified), TP8028, TP8032"),
  https://www.snia.org/sites/default/files/2025-05/SNIA-SDC2024-Jennings-Recovering-from-Loss-of-Communication.pdf
  (read as page images):
  - slide 5 "Bad Example 1: Ghost Write -> Corruption": host writes X at LBA
    100 to controller 1, detects loss of communication, retries X on
    controller 2 (success), writes Y on controller 2 (success), then "Write X
    at Controller 1 takes effect" -> "LBA 100 is X not Y!" ; "Problem: Host
    did not wait for Controller 1 to stop processing command". This is the
    spec's section 3 timeline exactly.
  - slide 7 "Bad Example 3: Idempotent command, but with other hosts".
  - slide 8 "Delayed Retry: An idempotent command that modifies user data or
    NVM subsystem state. Any retry and/or reporting of the result of that
    command is required to be delayed until no further controller processing
    is possible of that command. (NVM Write, maybe)" ; footer "As explained
    in NVMe Base 2.1 section 9.6.3.2".
  - slide 10 "Controller must cleanup processing commands - Command Quiesce
    Time (CQT): Controller specifies how long the Controller needs in order
    to stop processing commands" ; "Time before Host can recover = Time for
    Controller to detect + Time for Controller to stop processing".
  - slide 17 "Given KATT = 10 seconds, CQT = 15 seconds ... Command Based
    Keep Alive: 2 * KATT + CQT = ... 35 seconds ... Traffic Based Keep Alive:
    3 * KATT + CQT = ... 45 second".
  - slides 22-28: Lost Host Communication AEN and Cross-Controller Reset
    (TP8028) "Technical Proposal in progress" (Sept 2024).
- linux-nvme, John Meneghini (Red Hat), 2025-02-04,
  https://lists.infradead.org/pipermail/linux-nvme/2025-February/053786.html
  - storage array vendors reported data corruption traced to "ghost writes
    inside the storage array following a command that was replayed by the
    host during a KATO event."
  - "the linux host code assumed it was safe to replay IOs immediately after
    a keep alive timeout period."
  - calls the missing guidance "a major defect in the NVMe specification."
  - quotes Christoph Hellwig (2025-01-31): "TP4129 is broken and the TWG has
    been told that." -> the fix itself is disputed upstream.
- Linux patches:
  - Daniel Wagner RFC "nvme: add support for command quiesce timeout",
    2025-03-24 (https://lkml.iu.edu/hypermail/linux/kernel/2503.3/00479.html):
    "When commands is failed over to the next path, it delays the requeuing
    on ctrl level."
  - Mohamed Khalfella (Pure Storage) "TP8028 Rapid Path Failure Recovery":
    RFC 2025-11-25 (https://lkml.iu.edu/2511.3/03480.html), v2 2026-01-30,
    v3 2026-02-13, v4 2026-03-27 (https://lwn.net/Articles/1065123/),
    v5 2026-07-11 (https://lkml.iu.edu/2607.1/08694.html):
    "Inflight IOs on the impacted nvme controller need to be terminated first
    before they can be retried on another path." "Otherwise, data corruption
    may happen." "In case CCR is not possible, inflight requests are held for
    a duration defined by TP4129 KATO". v3 patch 17/21 fence timeout:
    `3 * ctrl->kato * 1000 + ctrl->cqt` with TBKAS, else `2 * ...`.
  - Not merged as far as found on 2026-12-03 (no v6, no "applied" mail found).
- Mainline today (fetched 2026-12-03),
  https://github.com/torvalds/linux/blob/master/drivers/nvme/host/multipath.c
  nvme_failover_req(): `blk_steal_bios(&ns->head->requeue_list, req);` ...
  `kblockd_schedule_work(&ns->head->requeue_work);` ; the file contains none
  of "cqt", "quiesce", "fence", "ccr". -> the host retries on another path at
  once. Agrees with the spec's section 18 (checked at v7.4-rc5). [V]
- Active/active front ends exist in closed arrays. Pure FlashArray (search
  result snippets of Pure's blog "Pure Storage 101: Ensuring 100%
  Performance"; the page itself was not opened): both controllers "provide
  symmetric active/active access to hosts", "only one controller is
  processing I/O from the SSDs", the other "acts as an IO passthrough". That
  is the plan's relay pattern, and the ghost-write work is driven by Pure
  engineers (Jennings, Khalfella). [snippet only]
- No source found for a target-side scheme like the spec's tickets (per-queue
  CID slot proof + admission by sequence). It looks new. [NF]
  Related ideas from memory [M]: fencing tokens / sequencers (Chubby,
  Kleppmann); Ceph detects a resent client op by its reqid in the PG log
  (the client carries the same id on resend, which NVMe lacks); Fibre
  Channel hosts wait R_A_TOV before reusing an exchange; DRBD dual-primary
  detects concurrent overlapping writes.

Point for the plan: the standard's remedy has two halves. Host: wait. And
subsystem: stop processing the command within CQT after it detects the loss.
In the plan the relay C forwards to B; SPDK's target lets in-flight IO
finish (spec section 3), and C's bdev_nvme may resend (spec says default
bdev_retry_count 3). So even a 2.1 host is only safe if dnv bounds how long
a relayed write can live after the host's association to C died, and
advertises that as CQT. With tickets the timers are not needed, but then the
whole safety argument rests on new code on the hot path of every write.

---------------------------------------------------------------------------

## e. What gives Ceph and Mayastor three-replica their durability

Ceph (docs.ceph.com):
- https://docs.ceph.com/en/latest/dev/peering/ : Golden Rule "no write
  operation to any PG is acknowledged to a client until it has been
  persisted by all members of the acting set of that PG." ; peering = "the
  process of bringing all of the OSDs that store a Placement Group (PG) into
  agreement" ; authoritative history = "a complete and fully-ordered set of
  operations ..." ; divergent, unacknowledged updates: "they were not
  acknowledged to the client, and there is no harm in discarding them." ;
  up_thru: the primary must "inform a monitor" before going active.
- https://docs.ceph.com/en/latest/dev/osd_internals/log_based_pg/ : writes
  routed "through a single ordering primary"; "an increasing per-PG version
  number" (pg_info_t::last_update); the log is kept because "it's handy for
  quickly performing recovery."
- https://docs.ceph.com/en/latest/rados/operations/pools/ : min_size =
  "minimum number of active replicas (or shards) required for PGs to be
  active"; "setting `size` to `2` or `min_size` to `1` in production risks
  data loss."
- https://docs.ceph.com/en/latest/rados/configuration/osd-config-ref/ :
  "Ceph scrubbing is analogous to `fsck` on the object storage layer."
  "Deep scrubbing reads the data and uses checksums to ensure data
  integrity, and is usually done weekly."
- https://docs.ceph.com/en/latest/rados/configuration/bluestore-config-ref/ :
  "BlueStore checksums all metadata and all data written to disk." "crc32c
  is the default checksum algorithm."

Mayastor: see section a (etcd NexusInfo, persist-before-ack, one trusted
replica after unclean shutdown, reservations, full and partial rebuild,
replicas on different nodes).

Mapping to SPDK 26.09 raid1 (local source, section 0):

| Property | Ceph size=3 | Mayastor 3 replicas | SPDK raid1 as shipped |
|---|---|---|---|
| ack after all current replicas persisted | yes (golden rule) | yes ("acknowledged by all") | yes while all members are present |
| durable record of who is current, before ack of a degraded write | OSDMap + PG info/log, up_thru | etcd NexusInfo, persist before ack | superblock on the members, written after the ack |
| crash with in-flight writes | PG log, divergent entries discarded | one replica trusted, others rebuilt | nothing: no resync, reads from any member |
| refuse writes below N copies | min_size 2 | no (runs degraded on 1) | no (min operational 1) |
| incremental recovery | PG log | in-memory I/O log (lost with the nexus) | no (full rebuild; Longhorn fork has a bitmap) |
| scrub / checksums | deep scrub + crc32c | not found | none (blobstore md pages have crc) |
| fence of an old writer | OSD map epochs, blocklist | reservations + allowed hosts | none in the module |
| membership authority outside the replicas | monitors (Paxos) | etcd | none (superblocks only) |

dnv today (md RAID1) has: internal write-intent bitmap, resync from it on
re-add, md check. So for the redundancy layer the swap to SPDK raid1 is a
step back from dnv's own baseline unless those are written.

---------------------------------------------------------------------------

## f. Public experience reports

- Longhorn #14474 (opened 2026-11-03, OPEN, milestone v1.14.0), "[BUG]
  snapshot deletion failure/interrupt can corrupt data, crash `spdk_tgt`, or
  leave a disk unloadable" https://github.com/longhorn/longhorn/issues/14474
  - "the affected code comes from upstream SPDK" (commits 92cafd158,
    a51221451, a8fe60185)
  - "The marker is still on disk at that point, so every later load of that
    disk aborts the same way."
  - "No failure path after the freeze unfreezes the child, so its I/O on that
    replica never completes."
  - fixes in longhorn/spdk PR #89 (not upstream at the time of the issue).
  - The 26.09 tree has this code path (section 0). Whether each bug is
    present in 26.09 was not checked. In the plan a CN crash in the middle of
    a snapshot delete is an ordinary failover.
- SUSE Storage (Longhorn) 1.12 important notes
  https://documentation.suse.com/cloudnative/storage/1.12/en/important-notes.html
  - "inconsistent blobstore metadata can cause V2 volume data corruption,
    `spdk_tgt` crashes, or a disk lvstore load failure."
  - "Fixes several critical issues in which `spdk_tgt` aborted and brought
    down the V2 instance-manager pod" (search snippet adds: "taking every V2
    volume on the node offline")
  - "could leave lvol metadata that SPDK fails to load, causing the
    instance-manager pod to crash-loop" (#14347, #14344)
  - "`spdk_tgt` could abort with `double free or corruption (fasttop)` during
    replica rebuilds." (#14484, #14482)
  - v1.12.2 release notes: "V2 `spdk_tgt` aborts with assertion in
    blob_insert_cluster_msg due to an extent page race" (#14370/#14353);
    "Concurrent volume attachments can create multiple NVMe-oF transports and
    crash `spdk_tgt`" (#14400).
  - #14451 "acknowledged writes could be silently lost during a replica
    rebuild" names writeInWOMode; the fetched page says it affects V1
    volumes. Not used against SPDK.
- Upstream SPDK, the plan's exact stacking (lvol on raid1):
  - spdk/spdk #3710 "Hang when deleting thin lvol on top of raid1 bdev due to
    bdev I/O resource exhaustion" (2025-08-11, closed 2025-09-04 by d9ff1b5
    "bdev/raid: set dep_unblock for raid sub-io"). In 26.09.
  - spdk/spdk #3940 "[raid_io_resource_dependence] bdev_lvol_create_lvstore
    hangs on raid1 over AIO, job hits 1h timeout" (2026-09-29, OPEN, fix
    proposed 2026-11-27, review.spdk.io change 29821, not merged).
  - spdk/spdk #3343 "raid1: nvme connect on a raid1 with a rebuild process
    will crash spdk_tgt" (2024, closed).
  - Only 8 upstream issues have raid1 in the title: little field use.
- Blobstore import time: Mayastor doc, 20 TiB at 32 MiB clusters, "about
  three minutes". 20 TiB / 32 MiB = 655,360 clusters = 655,360 md pages at
  the default ratio; 180 s / 655,360 = 0.27 ms a page, which fits a serial
  page-by-page read. At the 4 MiB default the same device has 5.2 M pages. [I]
  For the plan: a standby that loads a slice's lvstore after the owner died
  always finds clean == 0 and runs bs_recover, one 4 KiB read at a time,
  through raid1 and NVMe/TCP. 1 TiB slice, 4 MiB clusters: 262,144 reads,
  about 50-80 s at 0.2-0.3 ms each; 1 MiB clusters: four times that. dnv's
  measured failover pause today is about 2 s for one slice. Must be measured;
  it scales with slice size / cluster size, not with data written. [I]
- Not found: a public production report of SPDK raid1's own rebuild at
  scale, or a data-loss report against upstream raid1 itself. [NF]

---------------------------------------------------------------------------

## Claim checks

1. "Comparable SPDK-based systems expose one active controller per volume and
   use ANA plus fencing rather than active/active." HOLDS. Mayastor (one
   nexus, reservations, explicit "different approach to active-active"),
   Longhorn v2 (one raid1 engine), Ceph gateway (active/standby per
   namespace, blocklist), simplyblock (only primary path carries IO).
   Nuance: Mayastor swaps the path rather than flipping ANA states. Active/
   active pass-through exists in closed arrays (Pure), and that is where the
   ghost-write reports come from.
2. "SPDK raid1 as shipped gives durability similar to Ceph or Mayastor
   three-replica without added mechanisms." REFUTED (table in section e).
3. "The stale write hazard on NVMe-oF path failover is a known problem that
   hosts do not yet solve." HOLDS for Linux: NVMe 2.1 / TP4129 name it;
   mainline requeues at once; the fix series is at v5 (2026-07) and unmerged
   as far as found. Other hosts not checked.

## Late additions (checked after the first draft)

- Pure pass-through, page opened after all (the purestorage.com blog
  redirects to blog.everpuredata.com; article "Non-Disruptive Storage for the
  Always-On Era", 2014-04-11,
  https://blog.everpuredata.com/purely-technical/pure-storage-101-ensuring-100-performance/):
  "only one controller is processing I/O from the SSDs" ; "The controller not
  accessing the SSDs acts as an IO passthrough for the FC and iSCSI IO ports
  it owns." ; "Active/Active or Active/Passive may be debatable". [V]
- Blobstore marks the superblock dirty lazily: blobstore.c:2547-2606
  bs_mark_dirty() writes super->clean = 0 at the first metadata persist after
  a load ("Blobstore is already marked dirty" short cut). So a load after an
  owner crash is a dirty load whenever any metadata changed since the last
  load (a thin allocation is enough). [V]
- The replay loop: blobstore.c:4817-4843 bs_load_replay_md_chain_cpl()
  advances page_index over every page of md_len that was not already claimed
  through a chain, and reads each with bs_load_replay_cur_md_page()
  (4956-4965, one page per read). Extent pages of a blob are read in a batch
  (4884-4909). So the count of serial reads is close to md_len whatever the
  fill level. [V]
- SPDK's dm-clone analogue: doc/lvol.md:77-87 "With the external snapshots
  feature, clones can be made of any bdev. These clones are commonly called
  *esnap clones*." "A bdev that is used as an external snapshot cannot be
  opened for writing by anything else so long as an esnap clone exists."
  RPCs bdev_lvol_clone_bdev (vbdev_lvol_rpc.c:444), bdev_lvol_inflate (:560),
  bdev_lvol_decouple_parent, bdev_lvol_set_parent_bdev. CHANGELOG.md:1080-1085
  (v24.05): bdev_lvol_start_shallow_copy, bdev_lvol_set_parent(_bdev). [V]
  Not checked: restart behaviour of an inflate in progress; whether unwritten
  ranges of the external bdev can be skipped (dnv hands dm-clone a bitmap).
- Longhorn v2 clone LEP (20250508-v2-volume-cloning.md): fast clone =
  bdev_lvol_snapshot + bdev_lvol_clone; full clone = new
  "bdev_lvol_start_deep_copy" RPC ("Implement a new SPDK feature/APIs");
  decouple with bdev_lvol_decouple_parent. No raid1 involved. [V]
- raid add_base_bdev limits: bdev_raid.c:3656-3658 "no empty slot found in
  raid bdev '%s' for new base bdev '%s'" -> -EINVAL; :3627 "raid bdev '%s' is
  in process". So upstream raid1 can only fill an empty slot, and not while a
  rebuild runs: a member cannot be replaced without first going degraded. [V]
- Mainline nvme_failover_req() body read on github.com/torvalds/linux
  (2026-12-03): steals the bios to the head's requeue list and schedules the
  requeue work at once. [V]

## Things I could not settle

- Whether Mayastor's rebuild skips unallocated clusters. [NF]
- Whether Mayastor has any scrub. [NF]
- The reason Ceph gives for one active gateway per namespace (docs give the
  rule only). [NF]
- Whether the bugs of Longhorn #14474 are present in 26.09 (same code area).
- Pure's pass-through description: search snippets only.
- Whether the TP8028 series merged after 2026-07 (none found).
