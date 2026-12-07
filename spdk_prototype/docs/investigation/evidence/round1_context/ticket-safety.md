# The ticket design: safety in the multi-active layout

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 1: context and design analysis |
| Produced | 2026-12-03, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-context-wf_949e6d11-227.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |
| Note | This is about serving one volume from several controller nodes at once. The author set that aside on 2026-12-04; the analysis is kept for when it is taken up again. |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The reader's summary

Inside its own four-node model the ticket argument (spec 5.1) holds. I re-derived it and tried the listed edge cases; I found no schedule that breaks it when the rules are followed. The defects there are at the edges: the 32-bit counter rebuild combined with locally made completions, the starting floor of admission state created after process start, the epoch source, and the fixed host ID that SPDK lacks.

The plan's topology breaks four assumptions of that model: one admission node per namespace, named by a process epoch; one association from it to one disk; a relay that forwards the raw command; admission inside the NVMe-oF target. The ticket idea survives as one ticket per owner in each slot, but only with an epoch that names the slice's ownership term and a takeover rule.

The larger risks sit below and around the tickets, and tickets do not help with them: two owners admitting for one slice after a promotion; SPDK raid1 acknowledging a write before a member's failure is recorded, and with one member; no resync after an owner crash; reads from a failing member; Flush that never passes an lvol; snapshots without a barrier across owners. Several allow silent corruption.

Section 13's implementation route does not fit: passthrough needs bdev_nvme namespaces, the ticket must travel through bdev core, raid0, bdev_nvme and the NVMe driver, and the refusal status and counter are lost in raid0 on the way back.

Claims: 1 holds, 2 partly, 3 refuted, 4 refuted, 5 partly.

## Issues

### owner-change-epoch. A process-scoped epoch and floor 0 let pre-takeover tickets pass at a new owner

**Severity:** critical. **Kind:** safety. **Basis:** `inferred_from_source`.

**Analysis.** The spec picks the epoch at each start of the B process and starts a new index with floor 0. In the plan the owner role of a slice moves between processes that keep running. Case 1: a standby that already runs takes a slice. Relay slots hold that node's component with its unchanged epoch. A write the host gave up before the takeover, still held on a relay, reaches the new owner: the epoch matches, the index is empty, the floor is 0, so it is accepted over newer data that the old owner had acknowledged. Case 2: a slice returns to a node that owned it before, without a restart: the same. This is a silent stale write. It follows from the spec text and the reviewer's reading; no SPDK fact is involved.

**Fix, rule or lesson.** Make the epoch the slice's ownership term, issued by etcd in the promotion transaction (unique across nodes and terms) and carried per owner component. On every creation of a slice's admission state set floor = ++counter: never 0, and not just the current counter, because an idle standby's counter can sit at one value for weeks.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 142

  ~~~
  32-bit value chosen at each start of the B process.
  ~~~

- `new-repo/ticket-admission-spec.md` lines 350

  ~~~
  B starts with a new epoch, counter 0, empty index, floor 0.
  ~~~

- `new-repo/ticket-admission-spec.md` lines 143

  ~~~
  One counter for the whole B process, shared by all namespaces.
  ~~~


### two-admitting-owners. After a promotion two owners can admit for one slice; tickets do not cover that

**Severity:** critical. **Kind:** safety. **Basis:** `inferred_from_source`.

**Analysis.** The argument needs one admission point per slice. A deposed owner that still runs keeps admitting writes from relays that have not switched, with its own counter. Only the state of the legs can stop its writes. SPDK raid1 completes a write as success when any one member took it, and stays up with one member. So an old owner that still reaches one leg not yet cut acknowledges writes the new owner never sees: an acknowledged write is lost, and reads through the two owners differ. dnv documents the same class of loss today for md (scope 5.1). Tickets order writes at one node; they say nothing here.

**Fix, rule or lesson.** Keep each slice's in-sync leg set in etcd, changed only by a compare-and-swap that names the ownership term. Acknowledge a write only when every leg of the recorded set took it. A new owner must cut the old owner at the disk node of each leg, with a drain, and needs a quorum of such legs before it serves.

**Evidence.**

- `spdk-26.09/module/bdev/raid/raid1.c` lines 622

  ~~~
  .base_bdevs_constraint = {CONSTRAINT_MIN_BASE_BDEVS_OPERATIONAL, 1},
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 708-710

  ~~~
  if (status != raid_io->base_bdev_io_status_default) {
  		raid_io->base_bdev_io_status = status;
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 287-288

  ~~~
  raid_io->base_bdev_io_remaining = raid_bdev->num_base_bdevs;
  		raid_bdev_io_set_default_status(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `dnv/doc/human/scope.md` lines 551-552

  ~~~
  - **A failover while the old primary still serves can lose a write the
    host was told was done, in some cases.** Silent.
  ~~~


### raid1-member-failure. SPDK raid1 acknowledges a write before a failed member is out of the array

**Severity:** critical. **Kind:** safety. **Basis:** `verified_in_source`.

**Analysis.** When one member's write fails, raid1 only posts a message to the app thread to fail that member and completes the host write at once from the other members. The removal (quiesce, superblock write on the others, channel removal) runs later. If that superblock write fails, the removal is abandoned and the member stays configured. Until the removal ends the member keeps its channel, and reads pick any member with a channel, so (my inference) a read can return the data from before an acknowledged write. The failed write may also still land later on that disk node; a re-added member is rebuilt in full at once, so the late write can land on top of rebuilt blocks.

**Fix, rule or lesson.** Rules to build into raid1: (1) a write's result is known only when each member took it or is durably out of the in-sync set, before the acknowledgement; (2) a failing member stops serving reads at once, on the I/O thread; (3) a dropped member rejoins only over a new association that the disk node admitted after the old one's I/O finished, then rebuild or log-based resync.

**Evidence.**

- `spdk-26.09/module/bdev/raid/raid1.c` lines 59-62

  ~~~
  base_info = raid_bdev_channel_get_base_info(raid_io->raid_ch, bdev_io->bdev);
  		if (base_info) {
  			raid_bdev_fail_base_bdev(base_info);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2418

  ~~~
  spdk_thread_exec_msg(spdk_thread_get_app_thread(), _raid_bdev_fail_base_bdev, base_info);
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2390-2391

  ~~~
  SPDK_WARNLOG("Failed to remove base bdev %s\n", base_info->name);
  		base_info->is_failed = false;
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 228-229

  ~~~
  if (raid_bdev_channel_get_base_channel(raid_ch, i) != NULL &&
  		    raid1_ch->read_blocks_outstanding[i] < read_blocks_min) {
  ~~~


### no-resync. No resync after an owner crash: the three legs can differ and reads rotate over them

**Severity:** critical. **Kind:** safety. **Basis:** `verified_in_source`.

**Analysis.** Writes in flight when an owner dies are on some legs and not on others. SPDK raid has one background process, the rebuild of a new member; I found no resync, write-intent bitmap or dirty flag in the raid module. The new owner assembles the array from the superblocks as it is. Reads go to the member with the fewest outstanding read blocks, so the same block can read old, then new, then old. The lvstore's own metadata lies on the same mirror, so the blobstore can load pages that differ per leg. md resyncs after an unclean stop (from memory); this stack does not. Spec rule 10.6 assumed one disk, where this cannot happen.

**Fix, rule or lesson.** Add a persisted dirty-region log (or run a full resync) and copy one chosen leg over the others for those regions before the lvstore is loaded; read from that one leg until the resync is done. While an owner lives, its in-flight set can serve as the log for writes that failed on every leg.

**Evidence.**

- `spdk-26.09/module/bdev/raid/bdev_raid.h` lines 16-19

  ~~~
  enum raid_process_type {
  	RAID_PROCESS_NONE,
  	RAID_PROCESS_REBUILD,
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 228-231

  ~~~
  raid1_ch->read_blocks_outstanding[i] < read_blocks_min) {
  			read_blocks_min = raid1_ch->read_blocks_outstanding[i];
  			idx = i;
  ~~~

- `new-repo/ticket-admission-spec.md` lines 351

  ~~~
  B MUST have its association to D before it serves hosts. Section 10.5 then guarantees that writes of the previous B process are finished or dead.
  ~~~


### leg-single-writer. Rule 10.5 per leg: what SPDK gives and what is missing

**Severity:** major. **Kind:** operations. **Basis:** `verified_in_source`.

**Analysis.** For the same owner reconnecting, a disk node can hold back a new association while the old one exists: dup_host_policy compares host ID and listener, and a controller leaves the list only after its queues drained. But the default policy is 'allow', the initiator's host ID is a random UUID per process start, and the attach RPC cannot set it. So a restarted owner, and any promoted owner, is a different host and is not held back. For an owner change SPDK has two cut-and-drain primitives: the remove-host RPC waits until that host has no controller left, and reservation preempt-and-abort waits for the preempted host's I/O. Both give up after a time limit and return an error.

**Fix, rule or lesson.** Per leg: one listener, restrict_per_listener, and a fixed host ID per owner (new code). At promotion use remove-host or preempt-and-abort on every leg and treat a timeout as 'not fenced': that leg stays out of the array. The spec's d_gen becomes one number per leg, taken from the connection the write really went out on.

**Evidence.**

- `spdk-26.09/lib/nvmf/subsystem.c` lines 3012-3013

  ~~~
  if (tmp_ctrlr->listener == ctrlr->listener &&
  				    spdk_uuid_compare(&tmp_ctrlr->hostid, &ctrlr->hostid) == 0) {
  ~~~

- `spdk-26.09/lib/nvme/nvme.c` lines 575

  ~~~
  spdk_uuid_generate(&g_spdk_nvme_driver->default_extended_host_id);
  ~~~

- `spdk-26.09/lib/nvmf/nvmf.c` lines 525

  ~~~
  .dup_host_policy = SPDK_NVMF_SUBSYSTEM_DUP_HOST_POLICY_ALLOW,
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 1447-1449

  ~~~
  if (spdk_get_ticks() >= ctx->timeout_tsc) {
  		SPDK_ERRLOG("disconnect_host timeout: %lums reached\n",
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 4297

  ~~~
  #define NS_RESERVATION_IO_WAIT_TIMEOUT_S 10
  ~~~


### degraded-start. With one disk node unreachable at promotion, a raid1 assembled from superblocks does not start

**Severity:** major. **Kind:** availability. **Basis:** `verified_in_source`.

**Analysis.** An array built from its superblocks goes online only when every member that the newest visible superblock calls configured has been found. If the old owner died without recording a failure, all three legs are configured, so a new owner that reaches two legs waits without end. I found no RPC that starts such an array with fewer members. A lone stale leg is likewise not started, which is good. So the 3-replica plan survives the loss of a disk node while its owner lives (the member is failed out), but not the loss of an owner and one disk node together, which is one event if a controller node and a disk node share a machine or a rack.

**Fix, rule or lesson.** Let the control plane decide the member set from its in-sync record and give raid1 an explicit 'start with these members' path; require a quorum of fenced in-sync legs; record the excluded leg in etcd so that it is rebuilt before it returns.

**Evidence.**

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3360-3365

  ~~~
  * Configure the raid bdev when the number of discovered base bdevs reaches the number
  	 * of base bdevs we know to be operational members of the array.
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 3709-3711

  ~~~
  if (sb_base_bdev->state == RAID_SB_BASE_BDEV_CONFIGURED) {
  			spdk_uuid_copy(&base_info->uuid, &sb_base_bdev->uuid);
  			raid_bdev->num_base_bdevs_operational++;
  ~~~


### impl-map-mismatch. Section 13's implementation route does not fit the plan

**Severity:** major. **Kind:** effort. **Basis:** `verified_in_source`.

**Analysis.** The passthrough subsystem accepts only bdev_nvme namespaces; a relay exports a raid0. On the owning node a direct host write goes target, raid0, slice lvol and never passes the slice's own namespace, so admission must be a new bdev module on each slice lvol. The ticket must then ride inside bdev I/O: the per-I/O options carry memory domain, metadata, accel sequence, DIF mask, cdw12 and cdw13; raid0 rebuilds them with memory domain and metadata only; unmap and write-zeroes calls take none; the NVMe driver's options have no cdw2, cdw3 or cdw14. On the way back raid0 turns any child failure into plain 'failed', so the refusal status and the owner's counter are lost, and the host sees Internal Device Error, not a path error.

**Fix, rule or lesson.** Budget for changes in bdev core (options, split, write-zeroes emulation), raid0, bdev_nvme, lib/nvme and the target, plus the admission module with a per-slice lock or one admission thread per slice. Carry status, epoch and 64-bit counter back through raid0 and the split parent. Treat it as a maintained fork of the SPDK I/O path.

**Evidence.**

- `spdk-26.09/lib/nvmf/subsystem.c` lines 2636-2637

  ~~~
  if (subsystem->opts.passthrough && ns->passthru_nsid == 0) {
  		SPDK_ERRLOG("Only bdev_nvme namespaces can be added to a passthrough subsystem.\n");
  ~~~

- `spdk-26.09/module/bdev/raid/raid0.c` lines 122-124

  ~~~
  io_opts.memory_domain = raid_io->memory_domain;
  	io_opts.memory_domain_ctx = raid_io->memory_domain_ctx;
  	io_opts.metadata = raid_io->md_buf;
  ~~~

- `spdk-26.09/module/bdev/raid/raid0.c` lines 49-50

  ~~~
  } else {
  		raid_bdev_io_complete(raid_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `spdk-26.09/include/spdk/bdev.h` lines 308-310

  ~~~
  union spdk_bdev_nvme_cdw12 nvme_cdw12;
  	/** defined by \ref spdk_bdev_nvme_cdw13 */
  	union spdk_bdev_nvme_cdw13 nvme_cdw13;
  ~~~

- `spdk-26.09/include/spdk/nvme.h` lines 706-707

  ~~~
  /** Command dword 13 specific field. */
  	uint32_t cdw13;
  ~~~


### split-write. raid0 splits one host write over owners; one part can be accepted and another refused

**Severity:** moderate. **Kind:** spec_gap. **Basis:** `verified_in_source`.

**Analysis.** raid0 makes the bdev layer split at strip boundaries. When a child fails, no further children are made, the outstanding ones finish, and the parent fails. Safety still holds per block: each block is checked by its owner with that owner's ticket. The host must get the retryable refusal status; until its retry the range holds new data in some strips and old data in others. From memory, NVMe promises nothing about the range after a failed write beyond the advertised atomic unit, which SPDK sets to one physical block. The retry then meets its own first attempt: the accepted child raised that owner's index, so the retry passes only with a fresh ticket, that is, on the same slot. 'Refuse as a whole' for a multi-range deallocate cannot be kept across owners.

**Fix, rule or lesson.** State in the spec: a striped write is not atomic; any refused child fails the parent with the refusal status, never a non-retryable one; the completion stores the freshest value of every owner the command touched; deallocate may take partial effect. Require the linux slot key for Linux hosts in this topology.

**Evidence.**

- `spdk-26.09/module/bdev/raid/raid0.c` lines 391-392

  ~~~
  raid_bdev->bdev.optimal_io_boundary = raid_bdev->strip_size;
  		raid_bdev->bdev.split_on_optimal_io_boundary = true;
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 3618-3620

  ~~~
  /* If any child I/O failed, stop further splitting process. */
  		parent_io->internal.split.current_offset_blocks += parent_io->internal.split.remaining_num_blocks;
  		parent_io->internal.split.remaining_num_blocks = 0;
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr_bdev.c` lines 182

  ~~~
  nsdata->nawupf = nsdata->npwg;
  ~~~

- `new-repo/ticket-admission-spec.md` lines 383

  ~~~
  Check all ranges, accept with one seq, or refuse as a whole.
  ~~~


### all-paths-drop. Dropping all host associations at an owner's epoch change takes all active paths down together

**Severity:** major. **Kind:** availability. **Basis:** `inferred_from_source`.

**Analysis.** Spec 10.2 tells a relay that sees a new epoch to drop all associations with the host and clear all slots. In the plan every other active CN is a relay for the changed owner, so at each promotion or owner restart they all drop every host of the pool within the same moment, while the failed CN's path is already gone. A host with no path yet to the promoted standby has no live path. From memory, Linux then queues I/O while a controller is reconnecting; the reconnect comes after the reconnect delay, 10 s by the kernel default per dnv's docs. The drop is not needed for safety: a slot with an old component gets one refusal, and the refusal's completion stores a valid fresh value.

**Fix, rule or lesson.** Do not drop. Mark the changed owner's component unset in every slot and refuse once per slot; never refresh the start ticket of a live queue. This needs the linux slot key, so safety then rests on the host kernel's CID layout: pin and test host kernels. Relays must reach the new owner by bdev_nvme failover inside one bdev, because removing a raid0 member deconfigures the raid0.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 261-262

  ~~~
  if epoch != C.last_seen.epoch:
          drop all associations with A; clear all slot tables
  ~~~

- `dnv/doc/llm/architecture.md` lines 10483

  ~~~
  fail timeout and the kernel's default reconnect delay of 10 s, which the
  ~~~

- `new-repo/ticket-admission-spec.md` lines 460

  ~~~
  Different 16-bit key, old ticket, refused again. After 5 retries A reports an I/O error.
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 2334-2335

  ~~~
  } else if (raid_bdev->min_base_bdevs_operational == raid_bdev->num_base_bdevs) {
  		/* This raid bdev does not tolerate removing a base bdev. */
  ~~~


### flush-stops-at-lvol. A host Flush never reaches a disk: it ends at the first lvol

**Severity:** major. **Kind:** safety. **Basis:** `verified_in_source`.

**Analysis.** The lvol bdev does not support the flush I/O type (its list is write, unmap, write zeroes, reset, read, seek), and I found no flush call in the blobstore. A raid bdev reports flush only if every member supports it, and the target answers Flush with success at once for a bdev without it. bdev_nvme also completes flush locally unless enable_flush is set. In the plan the host-facing raid0 contains an lvol, the owner's slice is an lvol, and the side on the disk node is an lvol, so Flush is a no-op three times over. Spec section 17 (set enable_flush on B, C and D) is not enough. Nothing in SPDK's own stack waits for a flush to commit, so what is at risk is the SSD's own volatile cache.

**Fix, rule or lesson.** Either implement flush through lvol and blobstore (the bs_dev flush op is declared but unused), raid and bdev_nvme on every hop, or require power-loss-protected SSDs on disk nodes and write that down as a limit. Without one of the two, an fsync that returned success is not durable across a disk node's power loss.

**Evidence.**

- `spdk-26.09/module/bdev/lvol/vbdev_lvol.c` lines 848-850

  ~~~
  case SPDK_BDEV_IO_TYPE_WRITE:
  	case SPDK_BDEV_IO_TYPE_UNMAP:
  	case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr_bdev.c` lines 709-711

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH)) {
  		response->status.sct = SPDK_NVME_SCT_GENERIC;
  		response->status.sc = SPDK_NVME_SC_SUCCESS;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 1033-1034

  ~~~
  if (spdk_bdev_io_type_supported(spdk_bdev_desc_get_bdev(base_info->desc), io_type) == false) {
  			return false;
  ~~~

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 3441-3443

  ~~~
  /* No need to send flush if Volatile Write Cache is disabled */
  		if (!bdev->write_cache || !g_opts.enable_flush) {
  			bdev_nvme_io_complete(nbdev_io, 0);
  ~~~


### reads-stale. Reads are outside the ticket design; in the plan a read can be older than an acknowledged write

**Severity:** major. **Kind:** safety. **Basis:** `inferred_from_source`.

**Analysis.** In the four-node model the answer is no: nothing is cached and an acknowledged write is on the one disk. In the plan a read through a relay goes to the owner and then to one raid1 member. Three windows give old data, and reads carry no ticket (the spec names reads a non-goal): a member whose write just failed still serves reads until its removal ends; legs that were not resynced after an owner change; and a deposed owner that a relay still uses and that still reaches a leg that was not cut. The first two are the raid1 items above; the third needs its own rule.

**Fix, rule or lesson.** Reads from relays carry the slice's ownership term; an owner serves a read only while its term is current (a lease renewed through the control plane, or a check of the fence state). Fix the raid1 read policy as in the member-failure item.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 72

  ~~~
  **Non-goals.** Protecting reads.
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 228-229

  ~~~
  if (raid_bdev_channel_get_base_channel(raid_ch, i) != NULL &&
  		    raid1_ch->read_blocks_outstanding[i] < read_blocks_min) {
  ~~~


### snapshot-barrier. A snapshot of a striped volume needs a write barrier across all owners

**Severity:** major. **Kind:** safety. **Basis:** `inferred_from_source`.

**Analysis.** Today one primary quiesces the volume's raid0 around the per-slice snapshot sequence, so that no host write lands between two slices. In the plan there is a raid0 on every active CN and one owner per slice. Per-slice snapshots taken at different moments can hold a later write on one slice without the earlier write it depended on on another slice: a state the volume never had, and nothing reports it. SPDK's snapshot freezes only its own blob, by a flag and a channel sync, and does not wait for I/O already in flight. Writes still held on relays need no extra rule: they are not acknowledged, and they arrive after the barrier.

**Fix, rule or lesson.** Three steps driven by the control plane: every owner stops admitting writes for the volume's slice lvol and waits until its in-flight set is empty; all owners take the snapshot; all release. If an owner does not answer in time, release and fail the snapshot. The admission module is the place for the hold.

**Evidence.**

- `dnv/doc/llm/architecture.md` lines 3812-3814

  ~~~
  capture one instant. The primary therefore quiesces the origin td's raid0
  (`CnRaid0Name`) around the whole per-slice sequence, so that no host write
  lands between two slices' messages;
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 544-547

  ~~~
  /* Freeze I/O on blob */
  	blob->frozen_refcnt++;
  	spdk_for_each_channel(blob->bs, blob_io_sync, ctx, blob_io_cpl);
  ~~~


### counter-rebuild. The 32-bit counter rebuild can give the relay a value the admission node has not reached

**Severity:** moderate. **Kind:** safety. **Basis:** `inferred_from_source`.

**Analysis.** Spec section 9 lets C rebuild the 64-bit counter from DW0, and the pseudo-code of 10.2 applies max() before it tests for a local failure. Completions that SPDK makes locally (link reset, queue deletion) have cdw0 = 0. With the rebuild formula a zero yields the next multiple of 2^32 above last_seen whenever the low word is above 2^31, that is half of the time. Then every ticket from C is refused as impossible until B's counter catches up, and after that such tickets pass although they do not predate the host's send. The rebuild is also wrong for a completion older than 2^31 accepted writes. This defect is inside the four-node model.

**Fix, rule or lesson.** Carry the epoch and all 64 bits in every wire completion (extend the bdev completion API, which returns cdw0 only). Update last_seen only from completions that came off the wire on the current association, and change epoch and counter as one unit. Drop the rebuild.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 206

  ~~~
  let C rebuild the 64-bit counter from `DW0`: `full = last_seen + (int32)(dw0 − (u32)last_seen)`
  ~~~

- `new-repo/ticket-admission-spec.md` lines 253-255

  ~~~
  C.last_seen.counter = max(C.last_seen.counter, cpl.counter)
  ~~~

- `spdk-26.09/lib/nvme/nvme_qpair.c` lines 632-634

  ~~~
  memset(&cpl, 0, sizeof(cpl));
  	cpl.sqid = qpair->id;
  	cpl.status.sct = sct;
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 8359

  ~~~
  *cdw0 = bdev_io->internal.error.nvme.cdw0;
  ~~~


### epoch-source. The epoch source is not guaranteed unique

**Severity:** moderate. **Kind:** spec_gap. **Basis:** `inferred_from_source`.

**Analysis.** The spec allows 'start time in seconds' as the epoch. A clock stepped back, or two starts within one second, repeat an epoch; in the plan two nodes started in the same second also share one. With a repeated epoch the check 'ticket counter greater than my counter' protects only until the new counter passes the old values; after that an old ticket is taken as current. The whole restart case (10.6) rests on the epoch being new.

**Fix, rule or lesson.** Take the epoch from the control plane: the etcd revision of the promotion or start record. One number then serves the ticket epoch, the leg fence and the in-sync record.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 142

  ~~~
  MUST differ from every epoch B used before (persisted boot counter, or start time in seconds).
  ~~~

- `new-repo/ticket-admission-spec.md` lines 277

  ~~~
  elif w.ticket.counter >  B.counter:          r = REJECT_EPOCH      # impossible value
  ~~~


### rewrite-refusals. With round robin, back-to-back rewrites of the same blocks are refused once each time

**Severity:** moderate. **Kind:** performance. **Basis:** `inferred_from_source`.

**Analysis.** The spec's example E4 is the normal case for a writer at queue depth 1 that rewrites the same blocks: write n goes to the next path; that path's slot was stored when write n-3 completed; the writes in between were accepted later through other paths; so write n is refused and then retried. Every such write costs two round trips. It is not a safety problem. Further cost on each write: the admission step under one lock per slice from every core, and for a first write to a thin cluster the per-channel allocation queue and the metadata thread, all inside the time a write counts as in flight and blocks overlapping writes.

**Fix, rule or lesson.** Measure the spec's test T8 on the real topology before committing: refusal rate and latency for sync-heavy single-writer loads (journals, database logs). Consider a path policy that keeps a volume's writes on one CN while it is healthy instead of round robin.

**Evidence.**

- `new-repo/ticket-admission-spec.md` lines 457

  ~~~
  A sends W2 on AC1. C's ticket for that slot is 7:99 (no completion on it since before W1). B: `newest = 101 > 99`. Refuse.
  ~~~

- `new-repo/ticket-admission-spec.md` lines 549

  ~~~
  B does extra work per write under a per-namespace lock. Measure it.
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2896-2899

  ~~~
  if (!TAILQ_EMPTY(&ch->need_cluster_alloc)) {
  		/* There are already operations pending. Queue this user op
  		 * and return because it will be re-executed when the outstanding
  ~~~


### abort-and-bypass. Abort, transport-level completions and bypass paths around the hooks

**Severity:** minor. **Kind:** spec_gap. **Basis:** `verified_in_source`.

**Analysis.** Abort is safe for the slot rule: the target completes the aborted command before the Abort command in both paths I read. But some completions never pass _nvmf_request_complete, where the spec puts the slot update (an abort before execution, transport-level errors); the slot then keeps an older value, which is still valid. A write aborted after it was sent on must count as unknown, which by 10.3 resets the link below: a host can trigger resets by sending Abort. Fused commands return before the opcode switch and the zero-copy path skips it, so both must be closed in code. The target has no check for a reused outstanding CID, as the spec says.

**Fix, rule or lesson.** Answer Abort for write-type commands with 'not aborted'. Put the slot update where the transport hands out every completion, or accept the older value knowingly. Refuse fused and zero-copy writes on ticketed namespaces.

**Evidence.**

- `spdk-26.09/lib/nvmf/tcp.c` lines 3609-3611

  ~~~
  case TCP_REQUEST_STATE_NEED_BUFFER:
  		nvmf_tcp_request_get_buffers_abort(tcp_req_to_abort);
  		nvmf_tcp_req_set_abort_status(req, tcp_req_to_abort);
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5264-5265

  ~~~
  if (spdk_unlikely(cmd->fuse & SPDK_NVME_CMD_FUSE_MASK)) {
  		return nvmf_ctrlr_process_io_fused_cmd(req, bdev, desc, ch);
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5767-5768

  ~~~
  /* Place the request on the outstanding list so we can keep track of it */
  	TAILQ_INSERT_TAIL(&qpair->outstanding, req, link);
  ~~~


## Claim checks

- **Claim:** The spec's correctness argument (section 5.1) is sound in the four-node model, given its assumptions.
  **Verdict:** holds.
  **Reasoning.** I re-derived it: seq(Y) is strictly above ticket(X); a late X is refused by the index or the floor (a ticket equal to the floor is rightly accepted); an early X is ordered before Y by the in-flight rule and rule 10.5; a restart is covered by the epoch check. I tried Abort, teardown, new queues, a completion the host never got, the sample order, relay crash, eviction, restart, unknown results and Write Zeroes, and found no breaking schedule when the rules are followed. The holes are in what feeds the premises, not in the argument: the 32-bit rebuild with locally made completions, the starting floor of admission state created after process start, the epoch source, and the fixed host ID that SPDK lacks today (the spec lists that one itself, line 421).

- **Claim:** With several owners, per-owner tickets kept as a vector in each slot keep the safety property.
  **Verdict:** partly.
  **Reasoning.** Per component, yes: each stored value is one that owner's counter had reached before the completion was sent, and each block has one owner, so 5.1 applies per block. But the property also needs what the model had for free: one admission point per slice at any time, and an epoch that names it. With the spec's process-scoped epoch and floor 0, a running standby that takes a slice accepts tickets from before the takeover (issue owner-change-epoch). And nothing in the vector stops a deposed owner from admitting (issue two-admitting-owners). With an epoch per ownership term, a floor bump at takeover and a fence at the legs, it holds.

- **Claim:** A relay may safely retry a refused write itself with a fresher ticket that it learned from the refusal.
  **Verdict:** refuted.
  **Reasoning.** The value in the refusal was reached after the host sent the write, so it is not a valid ticket for that write; it can already include the write that supersedes it. Example with the spec's numbers: X stalls on C with ticket 99; the host gives up and writes a copy (seq 101) and Y (seq 102) through B; C forwards X, B refuses and reports 102; C retries X with ticket 102; newest is 102, not greater than 102, so X is accepted and old data lands over Y. Only the host's own retry is a new send. A relay may resend with the same ticket: that is safe, and it is refused whenever the first copy was accepted.

- **Claim:** The spec's section 13 implementation route for the relay (the subsystem passthrough option) can be used unchanged in the plan.
  **Verdict:** refuted.
  **Reasoning.** SPDK refuses it: a namespace of a passthrough subsystem must have a non-zero NVMe namespace ID (lib/nvmf/subsystem.c:2635-2638), and only bdev_nvme sets one (module/bdev/nvme/bdev_nvme.c:4736). The relay in the plan exports a raid0. Passthrough also forwards the raw command (lib/nvmf/ctrlr.c:5280-5283), which cannot be split over strips or sent to several owners. So the relay must use the normal bdev write path, the ticket has to be added to the bdev I/O options, the split code, raid0, bdev_nvme and the NVMe driver, and the owner's status and counter must be carried back through raid0, which today reduces every child failure to plain 'failed'.

- **Claim:** A stale write is only possible because several controller nodes are active for the same volume; with one active controller node and a fence at failover, the design would not need tickets.
  **Verdict:** partly.
  **Reasoning.** The cause is stated too narrowly. With one active CN a stale write still has two routes: the host times out, reconnects to the same CN and rewrites while its old write is still inside that CN (SPDK lets the I/O of a disconnected host finish and by default admits the new association at once: lib/nvmf/nvmf.c:1732-1742 and 525); and the old primary after a failover. The conclusion is right: both close without tickets. The first by refusing a host's new association until its old one has drained (dup_host_policy, with the host's stable host ID); the second by the disk-node fence dnv has today ('a single leg never has two writers', architecture.md:6953). Tickets are the price of sending one volume's writes through several nodes at once.

## Recommendations (reader's list)

- Treat the ticket spec as one of four safety mechanisms the plan needs. The other three are not written yet: an ownership term with a takeover rule; a per-leg fence with drain, plus an in-sync leg set in etcd and an acknowledgement rule; a mirror resync. Ask for these as specs before any code.
- Tickets: one component per owner node in every slot; epoch = the slice's ownership term from etcd; floor = ++counter whenever a slice's admission state is created; epoch and the full 64-bit counter in every wire completion; never update from locally made completions; no relay retry with a fresher ticket.
- Do not drop host associations at an owner change; invalidate per slot. Accept that this requires the linux slot key and so pins the host kernel's CID layout: list the supported host kernels and test each one.
- Build admission as a bdev module under raid0 and budget for changes in bdev core, raid0, bdev_nvme, the NVMe driver and the target. The passthrough route of section 13 is out.
- raid1 must change before it can stand in for the spec's 'D': record a member's failure before the acknowledgement, stop reads from a failing member at once, new association with drain before a member rejoins, resync after an owner change, start with a member set chosen by the control plane.
- Flush: implement it through lvol and blobstore, or require power-loss-protected SSDs on disk nodes and document the limit.
- Snapshots: add the three-step barrier across owners (hold, snapshot all, release) in the admission module.
- Before choosing round robin over all CNs, run the spec's test T8 on the real stack. Compare with one active CN per volume, where a drain-before-readmit rule on the host-facing target and today's disk-node fence replace tickets.
- Add fault-injection tests the spec's plan lacks: owner killed with writes in flight on three legs, then compare the legs block by block; one leg write delayed past its timeout and released after a rebuild; old owner kept alive with one leg not cut; promotion with one disk node down; relay-owner link reset while the counter's low 32 bits are above 2^31.

## Questions the reader could not settle

- Is the ticket epoch meant per node or per ownership term of a slice, and who issues it? The spec only knows a process start.
- Do hosts hold a connection to the standby cntlr before its promotion? If not, the all-paths-down moment at a promotion is certain under spec rule 10.2.
- How do the other CNs reach a slice after its owner changed: bdev_nvme failover inside one bdev (same subsystem NQN on owner and standby), or a new bdev? Stock raid0 cannot replace a member.
- Which acknowledgement rule is intended for the 3-leg raid1: any one leg (SPDK today), two of three, or all legs of an in-sync set kept in etcd?
- Do the disk nodes' SSDs have power-loss protection? If not, Flush must be built end to end.
- Which host kernels, and which I/O scheduler on the path devices? The linux slot key assumes the kernel's CID layout and that a retry keeps its tag. I could not check either here: no kernel tree was in the given paths.
- Is one refusal per back-to-back rewrite acceptable for the target workloads (database logs, journals)?
- Does hiding a namespace from one host (per-host visibility) drain that host's I/O the way the remove-host RPC does? Not checked.
- When all three legs of a slice fail at once under a live owner, who rebuilds the chain (raid1, lvstore, exports, every CN's raid0), in which order, and with which epoch?
- What NVMe says about the content of a range after a failed write, and what Linux does when all paths are down, are stated here from memory; both should be checked against the NVMe base specification and the host kernel in use.
