# Prior art: Mayastor, Longhorn v2, the Ceph gateway, NVMe ghost writes

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 1: context and design analysis |
| Produced | 2026-12-03, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-context-wf_949e6d11-227.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |
| Note | Web sources were read by the reader on 2026-12-03/04; URLs are in the evidence lines. |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The reader's summary

Web search and fetch were available; web facts carry URLs (text as returned by the fetch tool; the SNIA slides were read page by page), local facts carry paths.

1. No comparable SPDK-based system serves a volume through several active controllers. Mayastor (one nexus, reservations), Longhorn v2 (one raid1 engine), Ceph's gateway (active/standby per namespace, blocklist before take-over) and simplyblock keep one active path and fence the old writer at the storage. Active/active with pass-through exists in closed arrays (Pure), and array vendors are the ones who reported NVMe "ghost write" corruption. The hazard the ticket spec targets is real, written into NVMe 2.1, and unsolved in mainline Linux, which still retries at once. The ticket scheme itself has no precedent that I found.

2. SPDK raid1 as shipped is not a three-replica store. Ceph and Mayastor rest on an authority outside the replicas, a failure record written before the acknowledgement, a crash rule and incremental recovery. raid1 in 26.09 has none of these, and less than the md RAID1 dnv uses today. Mayastor wrote its own mirror; Longhorn uses raid1 only through a fork whose bitmap and grow patches are not upstream.

3. Peers put the lvstore under the mirror. The plan's lvstore on raid1 is thinly used upstream, blobstore snapshot deletion has an open corruption report, and an unclean blobstore load scans all metadata, at every failover.

What matches practice: the DN half (one lvstore per disk, lvols over NVMe/TCP), and shipping a patched SPDK, which both peers do at a standing cost.

## Issues

### a1. Mayastor and Longhorn put the lvstore under the mirror; the plan puts one on top

**Severity:** moderate. **Kind:** spec_gap. **Basis:** `verified_in_source`.

**Analysis.** In Mayastor a pool is one SPDK lvstore on one disk, a replica is an lvol in it, and the nexus mirrors over replicas. Thin provisioning and snapshots are lvol features of each replica; a volume snapshot is taken on every replica with nexus IO paused. Longhorn v2 has the same shape: 'aio bdev + a lvstore' per disk, raid1 over replica lvols. The plan's DN half (one lvstore per disk, thick lvols exported over NVMe/TCP) matches this practice. Its CN half does not: a second lvstore on top of raid1 over NVMe/TCP, which keeps dnv's present shape (thin pool above the mirror). I found no peer that keeps blobstore metadata on a network mirror, and upstream SPDK's lvol-on-raid1 path is thinly used (see f1).

**Fix, rule or lesson.** Say in the plan that the layering is a choice, and why (one thin map per slice, snapshots equal on all legs by construction). Then own its risks: test lvstore-on-raid1 under member loss, owner crash and rebuild, or compare it honestly with the peers' layering.

**Evidence.**

- `https://gallant-pasteur-5e438c.netlify.app/docs/user-guides/replicated-storage-user-guide/replicated-pv-mayastor/additional-information/io-path-description` lines definitions of pool and replica

  ~~~
  each pool can "contain" a single base block device as a member.
  ~~~

- `https://gallant-pasteur-5e438c.netlify.app/docs/user-guides/replicated-storage-user-guide/replicated-pv-mayastor/additional-information/io-path-description` lines definition of replica

  ~~~
  An lvol bdev (a "logical volume", created within a pool and consuming pool capacity).
  ~~~

- `https://raw.githubusercontent.com/longhorn/longhorn/master/enhancements/20230619-spdk-engine.md` lines design section

  ~~~
  An engine backend is actually a SPDK RAID1 bdev, which may consist of multiple attached replica NVMe-oF subsystems and local lvol.
  ~~~

- `https://raw.githubusercontent.com/openebs/mayastor/develop/io-engine/src/bdev/nexus/nexus_bdev_snapshot.rs` lines create_snapshot

  ~~~
  // Step 1: Pause I/O subsystem for nexus.
  // Step 2: Create snapshots on all replicas.
  ~~~


### a2. Mayastor wrote its own mirror (the nexus) and never used SPDK raid1

**Severity:** major. **Kind:** effort. **Basis:** `inferred_from_source`.

**Analysis.** Mayastor's SPDK fork starts at v19.07 (2019). SPDK's raid1.c carries a 2022 copyright and got rebuild in v24.01, so the nexus predates it; I found no Mayastor text that gives a reason. What keeps the nexus separate is what it does and raid1 does not: it writes each child's health to etcd, and 'this must be done before disconnecting the device from the I/O channels and acknowledging the I/O to the client'; it shuts itself down when that write fails; it never records the last healthy child as failed; it keeps an I/O log for partial rebuild; it installs reservations; it pauses the subsystem for snapshots. raid1.c in 26.09 is 634 lines, and the raid module has one background process type, rebuild.

**Fix, rule or lesson.** Read 'we may modify raid1' as 'we will write a nexus'. Turn the list above into requirements with an estimate each, and compare with Mayastor's nexus_bdev_children.rs and nexus_persistence.rs before sizing the project.

**Evidence.**

- `https://raw.githubusercontent.com/openebs/mayastor/develop/io-engine/src/bdev/nexus/nexus_bdev_children.rs` lines do_child_retire (comment, lines joined)

  ~~~
  Update persistent store. To prevent data inconsistency across replicas, this must be done before disconnecting the device from the I/O channels and acknowledging the I/O to the client.
  ~~~

- `https://raw.githubusercontent.com/openebs/mayastor/develop/io-engine/src/bdev/nexus/nexus_bdev_children.rs` lines child_retire_persist (comment, lines joined)

  ~~~
  Do not persist child state in case it's the last healthy child of the nexus: let Control Plane reconstruct the nexus using this device as the replica with the most recent user data.
  ~~~

- `https://api.github.com/repos/openebs/spdk` lines description; branch list

  ~~~
  SPDK fork with Mayastor patches (branches v19.07.x-mayastor ... v25.05.x-mayastor, review-v26.05.x-mayastor)
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 2

  ~~~
   *   Copyright (C) 2022 Intel Corporation.
  ~~~

- `spdk-26.09/CHANGELOG.md` lines 1160-1162 (v24.01)

  ~~~
  Added support for rebuild in raid1 and raid5f levels.
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.h` lines 16-20

  ~~~
  enum raid_process_type {
  	RAID_PROCESS_NONE,
  	RAID_PROCESS_REBUILD,
  ~~~


### a3. Mayastor HA: one nexus, on-demand switch-over, old nexus fenced by NVMe reservations

**Severity:** major. **Kind:** safety. **Basis:** `verified_in_source`.

**Analysis.** A Mayastor volume has one nexus; before v2.0.0 it 'had been a single point of failure'. Now an HA agent on the host watches NVMe path state, a cluster agent shuts the old nexus down and creates a new one 'with exactly the same NQN and same set of replica devices', and the host's native multipath takes the new controller. The design doc calls this 'a different approach to an "active-active" high availability'. Fencing is by reservations: 'the new nexus always reinstalls its own reservation keys on all replicas' (default ExclusiveAccess, preempt the holder), so late writes of the old nexus are refused at the replicas. Two nexuses never serve one volume. Mayastor does not flip ANA states, which I had expected.

**Fix, rule or lesson.** The take-over of a slice by a standby needs the same thing: a fence at the DNs that works without the old owner's help and is confirmed by each DN before the new owner assembles the raid1. Spec section 10.5 only covers the same node reconnecting under one host NQN.

**Evidence.**

- `https://raw.githubusercontent.com/openebs/mayastor/develop/doc/design/ha-failover.md` lines ## Target/Nexus failover

  ~~~
  This is a different approach to an "active-active" high availability.
  ~~~

- `https://raw.githubusercontent.com/openebs/mayastor/develop/doc/design/ha-failover.md` lines ### Nexus I/O Fencing

  ~~~
  In order to guarantee exclusive access to replicas and prohibit I/O from old nexus instance, NVMe reservation keys are used:
  ~~~

- `https://github.com/openebs/mayastor/releases/tag/v2.0.0` lines release notes

  ~~~
  Added persistent NVMe reservations on replicas to prevent split-brain scenarios.
  ~~~

- `https://raw.githubusercontent.com/openebs/mayastor-control-plane/develop/control-plane/stor-port/src/types/v0/transport/nexus.rs` lines impl Default for NexusNvmfConfig

  ~~~
  reservation_type: NvmeReservation::ExclusiveAccess,
  preempt_policy: NexusNvmePreemption::Holder,
  ~~~

- `new-repo/ticket-admission-spec.md` lines 341-346 (10.5)

  ~~~
  D MUST NOT accept a new association from B while an older association from B still exists.
  ~~~


### a4. After a nexus crash Mayastor trusts one replica and rebuilds the rest; SPDK raid1 has no rule

**Severity:** critical. **Kind:** safety. **Basis:** `inferred_from_source`.

**Analysis.** Mayastor's control plane reads the nexus record in etcd: 'If the nexus is shutdown uncleanly, only one child/replica may be used and it must be healthy', 'to avoid inconsistent data between the healthy replicas'. The other replicas are rebuilt in full. Longhorn v2 is weaker: its salvage keeps the largest head lvol and states 'We assume that all remaining replicas' lvols are identical'. SPDK 26.09 raid1 has no array dirty flag, no resync and no bitmap, and reads go to the least busy member. So after an owner CN dies with writes in flight the legs can differ, for blobstore metadata pages too, and a block can read differently from one read to the next. Nothing reports it.

**Fix, rule or lesson.** Add a crash rule for each slice's raid1 before anything else: a persistent write-intent bitmap with resync (what md gives dnv today), or trust one leg and rebuild the others as Mayastor does. Decide where the trusted leg is recorded (etcd).

**Evidence.**

- `https://raw.githubusercontent.com/openebs/mayastor-control-plane/develop/control-plane/agents/src/bin/core/controller/scheduling/resources/mod.rs` lines doc comment of HealthyChildItems

  ~~~
  If the nexus is shutdown uncleanly, only one child/replica may be used and it must be healthy
  This is to avoid inconsistent data between the healthy replicas.
  ~~~

- `https://raw.githubusercontent.com/longhorn/longhorn/master/enhancements/20241028-auto-salvage-support-for-v2-volumes.md` lines proposal

  ~~~
  We assume that all remaining replicas' lvols are identical and their lvol heads contain that latest data.
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.h` lines 449-454

  ~~~
  RAID_SB_BASE_BDEV_MISSING	= 0,
  RAID_SB_BASE_BDEV_CONFIGURED	= 1,
  RAID_SB_BASE_BDEV_FAILED	= 2,
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 220-236

  ~~~
  if (raid_bdev_channel_get_base_channel(raid_ch, i) != NULL &&
      raid1_ch->read_blocks_outstanding[i] < read_blocks_min) {
  ~~~

- `spdk-26.09/module/bdev/raid/` lines whole directory

  ~~~
  grep -i for bitmap, write.intent, delta, dirty: no match
  ~~~


### a5. Mayastor rebuild: full copy by default; the partial-rebuild log lives only in the nexus's memory

**Severity:** moderate. **Kind:** availability. **Basis:** `verified_in_source`.

**Analysis.** When a child faults, the nexus starts an I/O log of the segments written while it is away. If the replica returns within a wait window (default 10 minutes) it gets a partial rebuild from that log; otherwise the control plane retires it and a new replica gets 'a full copy of all data from a healthy replica' while the volume keeps serving. The log is a per-core map in the nexus's memory: when the target is re-created, 'previous rebuild records will be lost'. Longhorn's fork bitmap is likewise kept only 'for a defined amout of time'. The md bitmap dnv uses today is an internal one, kept with the array, and a new primary can use it.

**Fix, rule or lesson.** If the raid1 gets a bitmap, store it on the legs or in the slice's own metadata so that it survives an owner take-over. An in-memory log turns every owner failure during a leg outage into a full rebuild of a whole leg.

**Evidence.**

- `https://gallant-pasteur-5e438c.netlify.app/docs/user-guides/replicated-storage-user-guide/replicated-pv-mayastor/advanced-operations/replica-operations` lines rebuild section

  ~~~
  performing a full copy of all data from a healthy replica `Online`, i.e. the source.
  ~~~

- `https://docs.datacore.com/Puls8/Puls8-WebHelp/Rebuilds.htm` lines partial rebuild; rebuild history

  ~~~
  Starts logging writes to keep track of all changes made while the replica is offline.
  ~~~

- `https://docs.datacore.com/Puls8/Puls8-WebHelp/Rebuilds.htm` lines rebuild history

  ~~~
  previous rebuild records will be lost
  ~~~

- `https://raw.githubusercontent.com/openebs/mayastor/develop/io-engine/src/bdev/nexus/nexus_io_log.rs` lines IOLogChannelInner, IOLog::finalize

  ~~~
  Per-core I/O log channel.
  Consumes an I/O log instance and returns the corresponding rebuild map.
  ~~~

- `dnv/doc/llm/cnagent.md` lines 1697-1700

  ~~~
  `RedundMdRaid1`: an md-raid1 array under `CnMdDevName` (the version-1.2
  superblock format, The superblock format, below; `--name` is
  `CnMdArrayName`, an internal bitmap with its chunk from
  ~~~


### b1. Longhorn v2 uses SPDK raid1 only through a fork; its fast-rebuild bitmap is not upstream

**Severity:** major. **Kind:** effort. **Basis:** `verified_in_source`.

**Analysis.** Longhorn's engine is 'a SPDK RAID1 bdev' over replica lvols. Longhorn ships longhorn/spdk, a fork rebased per SPDK release (branches longhorn-v24.01 to longhorn-v26.05, last push 2026-11-19). Fork-only raid changes: a delta bitmap for fast rebuild (commit 9f80d862, 2024-05, with three RPCs), growing a raid by a base bdev, raid1 on a single base bdev, explicit resize. None is in the 26.09 tree; the upstream request to grow a raid1 (#3349) has been open since 2024-04. Its documented rebuild runs on snapshots, shallow copy and checksums rather than on raid1's rebuild process. The fork also carries a steady stream of blob, lvol and NVMe/TCP fixes. Mayastor ships a fork too.

**Fix, rule or lesson.** The plan's main benefit is real and is how both peers work, but it is a standing cost: budget a fork, a rebase and a full fault-injection run per SPDK release, and decide what to upstream. Read Longhorn's bitmap and grow patches before writing new ones.

**Evidence.**

- `https://api.github.com/repos/longhorn/spdk` lines fork, parent.full_name, default_branch, pushed_at

  ~~~
  fork: true; parent spdk/spdk; default_branch longhorn-v26.05; pushed_at 2026-11-19T16:51:48Z
  ~~~

- `https://github.com/longhorn/spdk/commit/9f80d862b5df3b802b9c277b10a894e231494cef` lines commit message of 'raid: add delta bitmap implementation'

  ~~~
  created and updated for a defined amout of time when the bdev of a base bdev is deleted or when it gets write I/O error.
  ~~~

- `https://api.github.com/search/issues?q=repo:spdk/spdk+raid1+in:title` lines issue 3349, open, created 2024-04-22

  ~~~
  feature request: Allow to grow the number of replicas in a raid1
  ~~~

- `https://longhorn.io/docs/1.11.0/advanced-resources/rebuilding/` lines V2 workflow, step 4

  ~~~
  Expose the source and target replicas and prepare shallow copy with the SPDK engine.
  ~~~

- `spdk-26.09/` lines module/, lib/, python/, schema/, doc/

  ~~~
  grep for grow_base_bdev, delta_bitmap, disable_auto_resize, bdev_raid_resize: no match
  ~~~


### b2. Longhorn v2's known limits: years to GA, one process per node, a salvage that assumes

**Severity:** moderate. **Kind:** operations. **Basis:** `verified_in_source`.

**Analysis.** The first Longhorn design note for an SPDK engine is dated 2022-12. The 1.11 docs (2026-01) still title it 'V2 Data Engine (Technical Preview)'; it 'became generally available in Longhorn v1.12.0'. Limits it still lists: 'V2 live upgrade to v1.13.0 is not supported'; release 1.12.2 'Fixes several critical issues in which spdk_tgt aborted and brought down the V2 instance-manager pod' (the search snippet of that note adds: 'taking every V2 volume on the node offline'); after all replicas fail, the salvage rule is a size heuristic (a4). Its erasure-coded 'sharding' is a new bdev module in the fork, marked 'not recommended for production use'.

**Fix, rule or lesson.** Use the calendar as a reference: a funded team that contributes to SPDK needed about three and a half years for raid1 plus lvol plus NVMe-oF, without multi-active. Design for one SPDK abort taking every pool of a CN down at once.

**Evidence.**

- `https://api.github.com/repos/longhorn/longhorn/contents/enhancements?ref=master` lines file names

  ~~~
  20221213-reimplement-longhorn-engine-with-SPDK.md
  ~~~

- `https://longhorn.io/docs/1.11.0/v2-data-engine/` lines page title

  ~~~
  V2 Data Engine (Technical Preview)
  ~~~

- `https://longhorn.io/docs/1.13.0/important-notes/` lines V2 Data Engine notes

  ~~~
  The V2 Data Engine became generally available in Longhorn v1.12.0.
  ~~~

- `https://longhorn.io/docs/1.13.0/important-notes/` lines V2 Data Engine notes

  ~~~
  V2 live upgrade to v1.13.0 is not supported.
  ~~~

- `https://documentation.suse.com/cloudnative/storage/1.12/en/important-notes.html` lines Changes in v1.12.2: V2 Instance Manager Pod Crashes

  ~~~
  Fixes several critical issues in which `spdk_tgt` aborted and brought down the V2 instance-manager pod
  ~~~


### c1. Ceph's NVMe-oF gateway: one active gateway per namespace, take-over only behind a confirmed blocklist

**Severity:** major. **Kind:** safety. **Basis:** `verified_in_source`.

**Analysis.** Ceph's gateway is an SPDK NVMe-oF target over RBD. Its docs: 'The HA feature uses the Active/Standby approach for each namespace' and 'only one of the NVMe-oF gateways in the group serve I/O from the host to a specific namespace'. Load is spread by giving each gateway its own ANA group and assigning namespaces to groups, not by sharing a namespace. On a failure the monitor blocklists the failed gateway's RADOS clients in the OSD map, holds the group in GW_WAIT_BLOCKLIST_CMPL, and lets another gateway go active only when that gateway has reached the OSD epoch that carries the blocklist. So the storage refuses the old gateway's late writes before the new one serves. The docs state the rule; I found no text that gives the reason.

**Fix, rule or lesson.** Promote a standby cntlr only behind a barrier the storage has acknowledged, never behind a timer alone. Note Ceph's cheap way to use several nodes: different namespaces active on different gateways, so one gateway's failure touches only its own namespaces. In the plan a volume striped over slices of three CNs pauses when any one fails.

**Evidence.**

- `https://docs.ceph.com/en/latest/rbd/nvmeof-overview/` lines High Availability

  ~~~
  The HA feature uses the Active/Standby approach for each namespace.
  ~~~

- `https://docs.ceph.com/en/latest/rbd/nvmeof-overview/` lines High Availability

  ~~~
  only one of the NVMe-oF gateways in the group serve I/O from the host to a specific namespace.
  ~~~

- `https://raw.githubusercontent.com/ceph/ceph/main/src/mon/NVMeofGwMap.cc` lines blocklist_gw

  ~~~
  epoch = mon->osdmon()->blocklist(addr_vect, expires);
  ~~~

- `https://raw.githubusercontent.com/ceph/ceph/main/src/mon/NVMeofGwMap.cc` lines fsm_handle_gw_alive

  ~~~
  if (gw_map.blocklist_data[grpid].osd_epoch <= last_osd_epoch) {
  ~~~


### d1. The stale write is a named, documented NVMe problem, and Linux still retries at once

**Severity:** major. **Kind:** safety. **Basis:** `verified_in_source`.

**Analysis.** NVMe Base 2.1 (section 9.6.3.2, from TP4129) covers it. A Pure Storage talk at SNIA SDC 2024 draws the same timeline as the ticket spec's section 3: 'Bad Example 1: Ghost Write -> Corruption', 'Problem: Host did not wait for Controller 1 to stop processing command'. On linux-nvme (2025-02) Red Hat reported vendors' corruption from 'ghost writes inside the storage array following a command that was replayed by the host during a KATO event' and that Linux 'assumed it was safe to replay IOs immediately'. Mainline today still requeues at once: nvme_failover_req() has no hold, and multipath.c has no CQT or fence code. The fix series (TP8028 cross-controller reset, TP4129 hold as fallback) reached v5 on 2026-07-11; I found no merge. One maintainer called TP4129 'broken'. The spec's premise holds.

**Fix, rule or lesson.** Keep a target-side defence; hosts will not save the plan soon. Track the Linux series, and when hosts start to hold requests, advertise a Command Quiesce Time that the data plane can really honour.

**Evidence.**

- `https://www.snia.org/sites/default/files/2025-05/SNIA-SDC2024-Jennings-Recovering-from-Loss-of-Communication.pdf` lines slide 5

  ~~~
  Problem: Host did not wait for Controller 1 to stop processing command
  LBA 100 is X not Y!
  ~~~

- `https://lists.infradead.org/pipermail/linux-nvme/2025-February/053786.html` lines John Meneghini, 2025-02-04

  ~~~
  ghost writes inside the storage array following a command that was replayed by the host during a KATO event.
  ~~~

- `https://github.com/torvalds/linux/blob/master/drivers/nvme/host/multipath.c` lines nvme_failover_req(), read 2026-12-03

  ~~~
  blk_steal_bios(&ns->head->requeue_list, req);
  ...
  kblockd_schedule_work(&ns->head->requeue_work);
  ~~~

- `https://lwn.net/Articles/1065123/` lines [PATCH v4 00/15] TP8028 Rapid Path Failure Recovery, 2026-03-27

  ~~~
  Inflight IOs on impacted nvme controller need to be terminated first before they can be retried on another path.
  Otherwise data corruption may happen.
  ~~~

- `https://lkml.iu.edu/2607.1/08694.html` lines [PATCH v5 00/16], Mohamed Khalfella, 2026-07-11

  ~~~
  In case CCR is not possible, inflight requests are held for a duration defined by TP4129 KATO
  ~~~

- `new-repo/ticket-admission-spec.md` lines 56

  ~~~
  - Linux fails over to the other path immediately. It does not wait for the first path to quiesce (verified).
  ~~~


### d2. The standard's cure needs the subsystem to stop a command in bounded time; the ticket scheme is unproven

**Severity:** major. **Kind:** safety. **Basis:** `inferred_from_source`.

**Analysis.** NVMe 2.1's rule is 'Time before Host can recover = Time for Controller to detect + Time for Controller to stop processing'; the talk's example gives 35 to 45 s (keep-alive 10 s, quiesce 15 s). The second term is a promise of the subsystem. In the plan a write taken by relay C lives on in C's initiator and on the C-B link; the spec records that SPDK's target 'does not cancel in-flight I/O when a host disconnects', and bdev_nvme resends by default (retry count 3 in 26.09). So even a future compliant host is safe only if dnv bounds the life of a relayed write. The ticket scheme removes the timers, but it is new: I found no system that admits writes by a per-queue CID proof, and the spec says 'Nothing here has been built or tested'.

**Fix, rule or lesson.** Treat the ticket scheme as research until proven: model-check the correctness argument, build the data oracle and tests T1 to T10 first, and run count_only mode on real workloads. Define and enforce a bound on a relayed write's life in any case.

**Evidence.**

- `https://www.snia.org/sites/default/files/2025-05/SNIA-SDC2024-Jennings-Recovering-from-Loss-of-Communication.pdf` lines slide 10

  ~~~
  Time before Host can recover =
  Time for Controller to detect + Time for Controller to stop processing
  ~~~

- `https://www.snia.org/sites/default/files/2025-05/SNIA-SDC2024-Jennings-Recovering-from-Loss-of-Communication.pdf` lines slide 17

  ~~~
  2 * KATT + CQT = 2 * 10 + 15 = 35 seconds
  3 * KATT + CQT = 3 * 10 + 15 = 45 second
  ~~~

- `new-repo/ticket-admission-spec.md` lines 57

  ~~~
  - SPDK's target does not cancel in-flight I/O when a host disconnects. It lets the I/O finish (verified).
  ~~~

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 285

  ~~~
  .bdev_retry_count = 3,
  ~~~

- `new-repo/ticket-admission-spec.md` lines 7

  ~~~
  | Status | Design only. Nothing here has been built or tested. |
  ~~~


### d3. Active/active with pass-through exists only in closed arrays; with round robin the defence sits on every write

**Severity:** major. **Kind:** safety. **Basis:** `inferred_from_source`.

**Analysis.** Pure's FlashArray takes IO on both controllers while 'only one controller is processing I/O from the SSDs'; the other 'acts as an IO passthrough'. That is the plan's relay, in a closed array whose vendor owns every layer, and the NVMe ghost-write work is led by engineers of that vendor. Every open SPDK-based peer avoids the pattern (a3, c1; simplyblock: 'Only the primary path carries I/O, so there is no load balancing'). The exposure also changes in kind. With one optimized path a ghost write needs a failover. With round robin over relays, any path hiccup on any CN while IO flows is a chance, so the defence sits on the path of every write, and by the spec's own summary a refused write 'can end as an I/O error'.

**Fix, rule or lesson.** Weigh the gain first: dnv scales today by spreading pools over CNs. If multi-active stays, make it the last stage, after a single-active SPDK data plane has reached parity with today's dnv, and measure refusal rates before enforcing.

**Evidence.**

- `https://blog.everpuredata.com/purely-technical/pure-storage-101-ensuring-100-performance/` lines article of 2014-04-11 (purestorage.com blog redirects here)

  ~~~
  The controller not accessing the SSDs acts as an IO passthrough for the FC and iSCSI IO ports it owns.
  ~~~

- `https://docs.simplyblock.io/architecture/high-availability-fault-tolerance` lines failover paths

  ~~~
  Only the primary path carries I/O, so there is no load balancing
  ~~~

- `dnv/doc/human/scope.md` lines 2771-2774

  ~~~
  node, never across nodes. To scale out, spread the pools across
  controller nodes. State: accepted; more than one primary is not yet.
  ~~~

- `new-repo/ticket-admission-spec.md` lines 25

  ~~~
  - **Cost:** B may refuse a good write whose ticket is old. The host must then resend it. With an unknown host this can end as an I/O error. It never ends as wrong data.
  ~~~


### e1. What 'similar to Ceph or Mayastor three replica' demands that SPDK raid1 does not have

**Severity:** critical. **Kind:** safety. **Basis:** `verified_in_source`.

**Analysis.** Ceph: no write is acknowledged 'until it has been persisted' by all members of the acting set; one primary orders a PG's writes; after a failure, peering and the PG log fix the authoritative history and discard unacknowledged divergent writes; min_size 2 stops writes on a single copy ('min_size to 1 in production risks data loss'); deep scrub 'is usually done weekly'; 'BlueStore checksums all metadata and all data'. Mayastor: replica state in etcd written before the ack, one trusted replica after a crash, reservations. SPDK 26.09 raid1: member state at best in superblocks on the members (an option, off by default), written after the failing write was acknowledged; no crash resync; keeps writing on one member of three; full rebuild only; no scrub, no data checksum, no fence.

**Fix, rule or lesson.** Write a durability spec before code: (1) leg state in etcd, updated before a degraded write is acknowledged; (2) the crash rule of a4; (3) refuse writes below two legs, or justify not doing so; (4) bitmap rebuild; (5) scrub; (6) fence. Each is a raid1 change or a control-plane change.

**Evidence.**

- `https://docs.ceph.com/en/latest/dev/peering/` lines the Golden Rule

  ~~~
  no write operation to any PG is acknowledged to a client until it has been persisted
  ~~~

- `https://docs.ceph.com/en/latest/rados/operations/pools/` lines size and min_size

  ~~~
  setting `size` to `2` or `min_size` to `1` in production risks data loss.
  ~~~

- `https://docs.ceph.com/en/latest/rados/configuration/osd-config-ref/` lines Scrubbing

  ~~~
  Deep scrubbing reads the data and uses checksums to ensure data integrity, and is usually done weekly.
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 622

  ~~~
  .base_bdevs_constraint = {CONSTRAINT_MIN_BASE_BDEVS_OPERATIONAL, 1},
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2416-2419 (called from raid1.c:53-70; superblock written in the quiesce callback, 2155-2191)

  ~~~
  spdk_thread_exec_msg(spdk_thread_get_app_thread(), _raid_bdev_fail_base_bdev, base_info);
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 10830-10833

  ~~~
  range.  But we need to wait until any outstanding IO overlapping with this range
   * are completed.
  ~~~

- `spdk-26.09/doc/bdev.md` lines 491-494

  ~~~
  on member disks if enabled when creating the RAID bdev, so user does not have to
  recreate the RAID volume when restarting application. It is not enabled by
  default for backward compatibility.
  ~~~


### e2. dnv's present md RAID1 already has three things SPDK raid1 lacks

**Severity:** major. **Kind:** safety. **Basis:** `verified_in_source`.

**Analysis.** dnv creates each md array with 'an internal bitmap', puts a returned leg back so that 'md resyncs only the regions its write-intent bitmap marks', and runs 'md's check', which 'reads every member and rewrites from another member a sector one member cannot read'. SPDK 26.09 raid1 has none of the three: a leg that was away for seconds is rebuilt in full, and nothing reads the legs against each other. dnv's scope page already accepts a lost-write case in which md could not record a leg's failure in time; in SPDK raid1 that record always comes after the acknowledgement (e1). So for redundancy the swap is a step back from dnv's own baseline until these parts are written, and a third leg does not make up for it.

**Fix, rule or lesson.** Make parity with md as dnv uses it the acceptance bar of the raid1 work: bitmap resync, crash resync, a check pass, and the failure record before the ack. Add the third leg after that.

**Evidence.**

- `dnv/doc/llm/cnagent.md` lines 1697-1700

  ~~~
  `CnMdArrayName`, an internal bitmap with its chunk from
  ~~~

- `dnv/doc/llm/cnagent.md` lines 2269-2270

  ~~~
  copied whole (the take-back check, below) — and md resyncs only the
    regions its write-intent bitmap marks, since
  ~~~

- `dnv/doc/llm/cnagent.md` lines 3176-3177

  ~~~
  md's check reads every member and rewrites from another member a sector one
  member cannot read; a read error in a check does not fail a failfast
  ~~~

- `dnv/doc/human/scope.md` lines 74

  ~~~
  | RAID1 with three legs | not yet |
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.h` lines 16-20

  ~~~
  RAID_PROCESS_NONE,
  	RAID_PROCESS_REBUILD,
  	RAID_PROCESS_MAX
  ~~~


### f1. Public reports: an interrupted lvol snapshot delete can corrupt data; lvol on raid1 has hung upstream

**Severity:** major. **Kind:** safety. **Basis:** `verified_in_source`.

**Analysis.** Longhorn issue 14474 (open since 2026-11-03): an interrupted v2 snapshot deletion 'can corrupt data, crash spdk_tgt, or leave a disk unloadable'; 'the affected code comes from upstream SPDK'; after one bad end 'every later load of that disk aborts the same way'. The 26.09 tree has that code path; I did not check which of the bugs it has. Longhorn 1.12.2 also fixed lvol metadata 'that SPDK fails to load', an extent-page race assertion and a double free in rebuild. Upstream, the plan's own stacking is thinly used: a title search of SPDK's issues for raid1 returns eight, among them #3710 (deleting a thin lvol on raid1 hung, fixed 2025-09) and #3940 (creating an lvstore on raid1 hangs now and then, open, fix in review). In the plan a CN crash during a snapshot delete is an ordinary failover.

**Fix, rule or lesson.** Before relying on lvol snapshots, run power-cut and error injection at every step of snapshot create and delete on the 26.09 tree, and follow longhorn/spdk PR 89. Check that the fix of #3940 is in the tree that ships.

**Evidence.**

- `https://github.com/longhorn/longhorn/issues/14474` lines title; state open; created 2026-11-03; milestone v1.14.0

  ~~~
  [BUG] snapshot deletion failure/interrupt can corrupt data, crash `spdk_tgt`, or leave a disk unloadable
  ~~~

- `https://github.com/longhorn/longhorn/issues/14474` lines description

  ~~~
  The marker is still on disk at that point, so every later load of that disk aborts the same way.
  ~~~

- `https://documentation.suse.com/cloudnative/storage/1.12/en/important-notes.html` lines Periodic Backups Recommended for V2 Volumes

  ~~~
  inconsistent blobstore metadata can cause V2 volume data corruption, `spdk_tgt` crashes, or a disk lvstore load failure.
  ~~~

- `https://github.com/spdk/spdk/issues/3710` lines title; closed 2025-09-04 by commit d9ff1b5

  ~~~
  Hang when deleting thin lvol on top of raid1 bdev due to bdev I/O resource exhaustion
  ~~~

- `https://github.com/spdk/spdk/issues/3940` lines title; open since 2026-09-29; fix proposed 2026-11-27

  ~~~
  [raid_io_resource_dependence] bdev_lvol_create_lvstore hangs on raid1 over AIO, job hits 1h timeout
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 8420-8476 (delete path), 4314-4370 (recovery at load)

  ~~~
  ctx->bserrno = blob_set_xattr(ctx->snapshot, SNAPSHOT_PENDING_REMOVAL, &ctx->clone->id,
  ~~~


### f2. A blobstore load after an unclean stop scans every metadata page, and the plan pays it at each failover

**Severity:** major. **Kind:** availability. **Basis:** `inferred_from_source`.

**Analysis.** Mayastor's docs advise 16 or 32 MiB clusters for large pools because they 'speed up pool creation and imports'; at 32 MiB on 20 TiB 'the pool import takes about three minutes'. The 26.09 code shows why: a superblock not marked clean runs bs_recover, which reads the metadata region one page per read, and the lvol default is one metadata page per 4 MiB cluster. Mayastor pays this at pool import, on a local disk. In the plan a standby pays it at each take-over, through raid1 and NVMe/TCP, for each slice it takes. My estimate, at 0.2 to 0.3 ms a read: 50 to 80 s for a 1 TiB slice. dnv's measured failover pause today is 'about 2 s at one slice'.

**Fix, rule or lesson.** Measure dirty-load time at the planned slice sizes before committing. Derive cluster size and metadata ratio from a failover-time budget, and note that the cluster is also the thin and snapshot grain (dnv's data block today is 64 KiB to 4 MiB).

**Evidence.**

- `https://gallant-pasteur-5e438c.netlify.app/docs/user-guides/replicated-storage-user-guide/replicated-pv-mayastor/additional-information/spdk-blobstore` lines cluster size guidance

  ~~~
  Larger cluster sizes (for example, 16 MiB or 32 MiB) reduce metadata, speed up pool creation and imports
  ~~~

- `https://gallant-pasteur-5e438c.netlify.app/docs/user-guides/replicated-storage-user-guide/replicated-pv-mayastor/additional-information/spdk-blobstore` lines 32 MiB, devices up to 20 TiB

  ~~~
  the pool import takes about three minutes
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 5074-5075

  ~~~
  if (ctx->super->used_blobid_mask_len == 0 || ctx->super->clean == 0 || ctx->force_recover) {
  		bs_recover(ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 4956-4965 (loop at 4817-4832)

  ~~~
  bs_sequence_read_dev(ctx->seq, ctx->page, lba,
  			     bs_byte_to_lba(ctx->bs, ctx->super->md_page_size),
  			     bs_load_replay_md_cpl, ctx);
  ~~~

- `spdk-26.09/include/spdk/lvol.h` lines 56

  ~~~
  /** num_md_pages_per_cluster_ratio = 100 means 1 page per cluster */
  ~~~

- `dnv/doc/human/introduction.md` lines 621-624

  ~~~
  flush to the raw device of a host under nvme-stas, the pause was about 2 s
  at one slice (commit 1b1cba4), and, on builds of ed69649 with uncommitted
  changes, about 2 s at one slice, 3 s at four slices and, in the one run at
  ~~~


### g1. No peer uses raid1 as a copy engine; SPDK's nearest thing to dm-clone is the esnap clone

**Severity:** moderate. **Kind:** effort. **Basis:** `inferred_from_source`.

**Analysis.** For copying while serving, peers work at the lvol level. Longhorn rebuilds with snapshots, shallow copy and set-parent, RPCs that entered SPDK in v24.05, and clones with snapshot, clone and decouple-parent; Mayastor rebuilds inside its nexus. SPDK 26.09 already holds the nearest thing to dm-clone: an esnap clone, a thin lvol whose unwritten clusters read from any external bdev ('clones can be made of any bdev'), plus bdev_lvol_inflate to copy the rest, with its state in blobstore metadata. raid1 as shipped only fills an empty slot ('no empty slot found') and not while a rebuild runs; replacing a member without running degraded needs a grow or replace feature that exists only in Longhorn's fork (upstream request #3349).

**Fix, rule or lesson.** Split 'raid1 replaces dm-clone' in two: clone, transfer and side migration with esnap clone plus inflate (upstream today; check restart behaviour and whether unwritten ranges can be skipped as dnv's bitmap does); member replacement as the one raid1 change.

**Evidence.**

- `spdk-26.09/doc/lvol.md` lines 79-81

  ~~~
  With the external snapshots feature, clones can be made of any bdev. These clones are commonly called *esnap clones*.
  ~~~

- `spdk-26.09/module/bdev/lvol/vbdev_lvol_rpc.c` lines 444, 560

  ~~~
  SPDK_RPC_REGISTER("bdev_lvol_clone_bdev", rpc_bdev_lvol_clone_bdev, SPDK_RPC_RUNTIME)
  SPDK_RPC_REGISTER("bdev_lvol_inflate", rpc_bdev_lvol_inflate, SPDK_RPC_RUNTIME)
  ~~~

- `spdk-26.09/CHANGELOG.md` lines 1080-1085 (v24.05)

  ~~~
  Added `bdev_lvol_start_shallow_copy` RPC to start a shallow copy of an lvol over a given bdev and
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3656-3658

  ~~~
  SPDK_ERRLOG("no empty slot found in raid bdev '%s' for new base bdev '%s'\n",
  ~~~

- `https://raw.githubusercontent.com/longhorn/longhorn/master/enhancements/20250508-v2-volume-cloning.md` lines design

  ~~~
  `bdev_lvol_start_deep_copy` will transfer the clusters which are either owned by the target snapshot or its parent.
  ~~~


## Claim checks

- **Claim:** Comparable SPDK-based systems expose one active controller per volume and use ANA plus fencing rather than active/active.
  **Verdict:** holds.
  **Reasoning.** Mayastor: one nexus per volume; its switch-over is described as 'a different approach to an "active-active" high availability', and the old nexus is fenced by reservations. Longhorn v2: one raid1 engine per volume. Ceph gateway: 'Active/Standby approach for each namespace'; the failed gateway is blocklisted and the OSD epoch awaited before take-over. simplyblock: 'Only the primary path carries I/O'. Two nuances. Mayastor adds a controller under the same NQN instead of flipping ANA states, so 'ANA' fits Ceph and simplyblock better than Mayastor. And active/active with pass-through does exist, in closed arrays (Pure FlashArray); array vendors are the ones who reported ghost-write corruption.

- **Claim:** SPDK raid1 as shipped gives durability similar to Ceph or Mayastor three-replica without added mechanisms.
  **Verdict:** refuted.
  **Reasoning.** Read in the 26.09 tree: no bitmap, resync or scrub (the only background process is rebuild); member state at best in superblocks on the members, written after the failing write was acknowledged; reads from any member; writes continue on one member of three; no fence. Ceph has the PG log, peering, min_size, scrub and checksums. Mayastor has replica state in etcd written before the ack and a one-trusted-replica rule after a crash. Both peers that mirror on SPDK added mechanisms: Mayastor wrote its own nexus; Longhorn carries raid1 patches in a fork and rebuilds outside raid1. It is also less than the md RAID1 dnv uses today (bitmap, resync, check).

- **Claim:** The stale write hazard on NVMe-oF path failover is a known problem that hosts do not yet solve.
  **Verdict:** holds.
  **Reasoning.** Known: NVMe Base 2.1 section 9.6.3.2 (TP4129); a SNIA SDC 2024 talk names it 'Ghost Write -> Corruption'; a 2025 linux-nvme mail reports vendors' corruption from it. Not solved in Linux: nvme_failover_req() in mainline (read 2026-12-03) requeues at once and multipath.c has no CQT or fence code; the TP8028/TP4129 series is at v5 (2026-07-11) with no merge found, and a maintainer called TP4129 'broken'. I checked Linux only; other hosts are not covered. Note that the standard's cure also needs the subsystem to stop a command in bounded time, which a relay CN on stock SPDK does not do.

## Recommendations (reader's list)

- Stage the plan. Stage 1: a single-active SPDK data plane at parity with today's dnv (one owner per pool, fence, failover). Stage 2: three legs, behind a written durability spec. Stage 3: multi-active with tickets. No peer runs stage 3, so do it last and only if the gain over spreading pools across CNs is shown.
- Before stage 1, write the raid1 work as a 'nexus' requirement list: failure record before the ack, leg state in etcd, crash rule (bitmap resync or trust-one-rebuild-two), persistent bitmap, scrub, fence, member replacement. Check each against Mayastor's nexus code and Longhorn's fork patches. Acceptance bar: parity with md as dnv uses it.
- Decide the layering on purpose. If the lvstore stays above raid1, test that stack under owner crash, member loss and rebuild, and measure unclean blobstore load time through raid1 and NVMe/TCP at real slice and cluster sizes before committing.
- For standby promotion, copy Ceph and Mayastor: shut the old owner out at the DNs, wait for each DN's confirmation, then assemble. Do not rely on timers or on the old owner's cooperation.
- Prove the ticket scheme before building on it: model-check the argument, build the data oracle and the spec's T1 to T10 first, run count_only in the field. Also define a bound on a relayed write's life so a Command Quiesce Time can be advertised to hosts that learn to wait.
- Use esnap clone plus inflate for clone, transfer and side migration, and keep raid1 changes to member handling. Check restart behaviour and skipping of unwritten ranges first.
- Budget the fork as a product: a rebase and full fault-injection run per SPDK release, a watch on longhorn/spdk and openebs/spdk for blob, lvol and raid fixes (for example the fixes for Longhorn issue 14474), and a policy to upstream.
- Design for one SPDK process abort taking every pool of a node down at once; Longhorn's release notes show this happens.

## Questions the reader could not settle

- Which leg is trusted after an owner CN dies with writes in flight? The plan has no rule, and SPDK raid1 has none.
- Should writes stop when only one of three legs is left (Ceph's min_size 2), or continue as SPDK raid1 and Mayastor do?
- Does the plan use lvol snapshots and clones for dnv's snapshots? That is the code area of Longhorn issue 14474; I did not check which of its bugs are present in the 26.09 tree.
- What is the unclean-load time of a slice's lvstore through raid1 over NVMe/TCP at the planned slice and cluster sizes? My 50 to 80 s for 1 TiB is an estimate, not a measurement.
- What refusal and IO-error rate does the ticket scheme give with Linux hosts in the 'standard' profile? The spec expects errors there; no data exists.
- Has the Linux TP8028/TP4129 series merged since v5 (2026-07-11)? I found no sign of it, but list archives can lag.
- Does Mayastor's rebuild skip unallocated clusters, and does Mayastor have any scrub? Not found.
- Why does Ceph keep one active gateway per namespace? Its docs give the rule only; my reading (the blocklist must shut the old writer out first) is an inference.
- Is serving one volume through several CNs worth its cost, when dnv already scales by spreading pools over CNs and a striped volume would then depend on every owner CN?
