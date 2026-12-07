# Attack on the draft's fit with SPDK 26.09: bring-up, teardown, holds, patches, costs

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 3: the custom mirror and suspend-module proposal (single active cntlr) |
| Produced | 2026-12-04, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-custom-modules-review-wf_3aa065fe-365.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |
| Note | The item numbers R1 to R10 refer to `draft_recommendation_R_as_attacked.md` in this folder. |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The skeptic's overall verdict

R's shape survives: two out-of-tree modules, dnv's own application, a small fork confined to blobstore and lvol. Several parts do not work in SPDK 26.09 as written. Nothing was built or run; times and sizes are computed.

Demotion: error mode in the top switch stops neither the lvstore unload nor the mirror's own writes, and a dirty blob makes the teardown hang until the process is restarted.

The switch: built on spdk_bdev_quiesce it cannot bound or fail what it holds, and cannot hold IO that already failed below. The top one needs its own queue and an automatic rule for failures from below. The lower one should have no hold RPC.

Bring-up: loading through bdev_examine couples all slices of a node. Takeover time is the sum of all scans on the one app thread, and R8's reserve multiplies that scan in stock code.

R6's whole-cluster skip breaks the tenant promise in a crash window.

"ANA inaccessible so that the host queues" is false for the newest host kernels; the cure may be a target patch.

Costs not admitted: 8 bdev_io per write, about 0.85 GiB of channel memory for the example node, 30,720 TCP connections if the term stays in a per-slice host NQN.

R7's patch list misses three items. The corrected list and the three first tests close the recommended changes.

## Objections

### load-via-examine (major)

**Target:** R1 process model; the lvstore load step of R5/R7

**Objection.** The only stock way to load an lvstore is the bdev_examine RPC on the lower switch. It returns before the load ends and reports no result, works once per registration, passes no options, and opens every lvol, snapshots included. Its in-progress state is process-wide: while any load runs, every bdev registered meanwhile keeps a hidden descriptor and cannot finish unregistering, the stock bdev_nvme_attach_controller RPC does not answer, and shutdown waits. An unclean scan lasts seconds to minutes, so slices are not independent during a takeover, and 'destroy the object and create its successor' stalls for anything created in that window.

**Proposed change.** Add a load RPC (and an unload RPC) to the lvol module that runs outside the examine path, returns the result, can be retried and takes options. Until then: successors get new names, a module releases its base claims in its delete RPC and not in destruct, legs are attached through own code. Link only the bdev modules needed: every linked module with an examine callback (raid, gpt, ftl, ocf) also reads an allowlisted bdev.

**Basis:** `verified_in_source`.

**Evidence.**

- `lib/bdev/bdev.c` lines 9468-9485

  ~~~
  /* A descriptor is opened to prevent bdev deletion during examination */ ... rc = spdk_bdev_wait_for_examine(bdev_register_finished, desc);
  ~~~

- `module/bdev/nvme/bdev_nvme_rpc.c` lines 189-190

  ~~~
  spdk_bdev_wait_for_examine(rpc_bdev_nvme_attach_controller_examined, ereq);
  ~~~

- `lib/bdev/bdev.c` lines 2298-2302

  ~~~
  if (m->internal.action_in_progress > 0) {
  	return false;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1718-1721

  ~~~
  /* Open all lvols */
  TAILQ_FOREACH_SAFE(lvol, &lvol_store->lvols, link, tmp) {
  	spdk_lvol_open(lvol, _vbdev_lvs_examine_finish, ori_req);
  ~~~


### teardown-dirty-blob (major)

**Target:** R3 demotion and teardown; R7 patch list

**Objection.** Unload with a failing base is fine by itself: -EIO is tolerated, the store is freed and nothing is written. But if a blob is dirty (a first write into a fresh 512-cluster range, a snapshot or a resize that failed after the base began to fail), its close reports -EIO, lib/lvol keeps the lvol counted as open, the lvstore is never unloaded and keeps its descriptor, so the switch, the mirror and the legs are never released. Only a process restart clears it, which fails over every pool on that node. A cut-off primary that hosts still write to gets there easily. R7's fail-stop flag does not change this.

**Proposed change.** Put 'tolerant close and abandon-unload' (lib/lvol and the lvol module, about 60 to 100 lines by the earlier estimate) on the unavoidable list and test it with fault injection. dnv_stripe and both switches must release their base on a REMOVE event, or the chain stops even earlier.

**Basis:** `verified_in_source`.

**Evidence.**

- `lib/lvol/lvol.c` lines 989-994

  ~~~
  SPDK_ERRLOG("Could not close blob on lvol\n");
  goto end;
  ...
  lvol->ref_count--;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 430-433

  ~~~
  /* Lvol store can be unloaded once all lvols are closed. */
  if (_vbdev_lvs_are_lvols_closed(lvs)) {
  ~~~

- `lib/blob/blobstore.c` lines 8993-8995

  ~~~
  *extent_page = ctx->extent_page;
  ctx->blob->state = SPDK_BLOB_STATE_DIRTY;
  blob_sync_md(ctx->blob, blob_op_cluster_msg_cb, ctx);
  ~~~

- `lib/blob/blobstore.c` lines 5895-5899

  ~~~
  Exception for EIO is made for hot-remove cases where the underlying
  block device is no longer available.
  ~~~


### demotion-still-writes (major)

**Target:** R3: 'error mode first and teardown after, so a deposed primary never writes'

**Objection.** Error mode in the top switch stops host IO, nothing else. The lvstore unload below it still writes three bitmaps and the super block with clean=1, also at an orderly process stop. The mirror keeps writing by itself: a new label when a leg fails, lazy bitmap clears, resync, rebuild, scrub; none of it passes a switch. As the disk nodes fence one after another, the deposed mirror answers the first fenced leg with a label write to the others. So 'a deposed primary never writes while it dismantles its stack' is false as written; only the fence at the disk nodes makes it true.

**Proposed change.** Give the mirror a 'frozen' state that stops every leg write, its own metadata included, and fails IO at once. Demote bottom-up: freeze the mirror, then tear down. Keep a separate planned-handover procedure that unloads cleanly before the fence, where those writes are wanted.

**Basis:** `inferred_from_source`.

**Evidence.**

- `lib/blob/blobstore.c` lines 5937-5939

  ~~~
  ctx->super->clean = 1;
  
  bs_write_super(seq, ctx->bs, ctx->super, bs_unload_write_super_cpl, ctx);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 150-152

  ~~~
  SPDK_NOTICELOG("bdev %s being removed: closing lvstore %s\n", ...
  vbdev_lvs_unload(lvs_bdev->lvs, NULL, NULL);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 605-606

  ~~~
  if (g_shutdown_started && _vbdev_lvs_are_lvols_closed(lvs_bdev->lvs)) {
  	spdk_lvs_unload(lvs_bdev->lvs, _vbdev_lvol_unregister_unload_lvs, lvol_bdev);
  ~~~


### quiesce-top-switch (major)

**Target:** R3: 'Built on spdk_bdev_quiesce() of its own bdev'; R7: 'so the switch can hold IO while the slice grows'

**Objection.** A quiesce parks IO above the module. The module cannot fail it, count it, time it out, or withdraw a quiesce that is still draining, and a quiesced bdev cannot be deleted. R7 also wants the switch to hold writes that the lvol has already failed with no-space: a quiesce cannot hold those, they were submitted and completed below. So the top switch needs a queue of its own in any case, and then the quiesce adds nothing there. R3's RPC set (hold, attach, resume, set error) carries no deadline: an agent that dies between hold and resume leaves IO held for ever.

**Proposed change.** Build the top switch on a module-owned queue with in-flight counts per channel. Every hold takes a deadline and an action at the deadline (resume, or fail with a chosen status). Its reset and abort handlers fail what is queued. Keep spdk_bdev_quiesce for short internal steps of the mirror only.

**Basis:** `verified_in_source`.

**Evidence.**

- `lib/bdev/bdev.c` lines 11220-11222

  ~~~
  SPDK_ERRLOG("The range to unquiesce was not found.\n");
  return -EINVAL;
  ~~~

- `lib/bdev/bdev.c` lines 8766-8767

  ~~~
  if (!TAILQ_EMPTY(&bdev->internal.locked_ranges)) {
  	/* Unregister will be continued after all ranges are unlocked. */
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 869-873

  ~~~
  if (bserrno == -ENOMEM) {
  	status = SPDK_BDEV_IO_STATUS_NOMEM;
  } else {
  	status = SPDK_BDEV_IO_STATUS_FAILED;
  ~~~


### lower-hold (major)

**Target:** R3: the switch between a slice's lvstore and its mirror

**Objection.** Under an lvstore a hold can only wait: the blobstore has no timeout and turns any error into EIO, so the switch may neither fail nor abort what it holds, and every lvol RPC on that store hangs meanwhile. The length of the hold is not the switch's to bound either: it contains the stop of the old mirror and the start of the new one, with label IO to three legs and their deadlines. R3 exposes this as separate control-plane RPCs, and nothing in R says that the volume must be held at the top first.

**Proposed change.** No hold RPC below an lvstore. One 'swap base' RPC that runs inside SPDK: allowed only while the volume is held at the top (store idle), checks the new base (size not smaller, same block size, same IO types), swaps, and returns to the old base on any failure or at its deadline.

**Basis:** `inferred_from_source`.

**Evidence.**

- `module/blob/bdev/blob_bdev.c` lines 58-62

  ~~~
  if (success) {
  	bserrno = 0;
  } else {
  	bserrno = -EIO;
  ~~~


### auto-park (major)

**Target:** R3 error state together with R7 fail-stop and R4 'after a bound IO fails'

**Objection.** Failures from below are not announced by an RPC. When the mirror's bound expires, when the store is fail-stopped or full, the lvol completes with a plain failure; the host sees Internal Device Error and Linux gives up after five retries on the same path, with default settings within milliseconds. R3's error mode is set by the agent, which is far too late, and with a path status but an optimized ANA state the host re-sends at once without limit. R does not say what the top switch does with a failed completion from below.

**Proposed change.** Rule inside the top switch, with no RPC involved: on any failed completion from below, park that IO and all later IO, report, and wait with a deadline for the control plane to resume or demote. Set the target's retry delay (nvmf_set_crdt) so that host retries are spaced.

**Basis:** `inferred_from_source`.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol.c` lines 868-876

  ~~~
  if (bserrno != 0) {
  	if (bserrno == -ENOMEM) {
  		status = SPDK_BDEV_IO_STATUS_NOMEM;
  ~~~

- `scratchpad/digest/verify2.txt` lines 70-71

  ~~~
  A non-path status without DNR is retried on the same path up to 5 times and then reported; it is never moved to another path.
  ~~~


### ana-kernel-dependent (major)

**Target:** R3: 'for long work the namespace goes ANA inaccessible so that the host queues'; R7: 'No patch to the NVMe-oF target'

**Objection.** Whether a host queues while every path is inaccessible depends on its kernel. Linux 7.0 queues without limit. Mainline 7.4-rc5 counts a live controller only if its ANA state is optimized, non-optimized or change, and otherwise fails the IO at once. A planned handover, or R3's 'long work', produces exactly that: all controllers live, all inaccessible. The state that makes such a host wait is ANA change, and SPDK's target refuses to set it. Also, ANA is checked only when a command enters the target, so IO already parked in a hold gains nothing from the flip.

**Proposed change.** Fix the list of supported host kernels and test this window on each. For hosts with the 7.4 rule either carry a few-line target patch that accepts the change state (the target reports a fixed transition time of 10 s), or cut the hosts on the demoting cntlr (nvmf_subsystem_remove_host) so their controllers are reconnecting. For a long hold: flip ANA first, then flush the parked IO with a path status.

**Basis:** `verified_in_source`.

**Evidence.**

- `scratchpad/review/verify-mpath-master/drivers_nvme_host_multipath.c` lines 535-538

  ~~~
  case NVME_CTRL_LIVE:
  	if (!nvme_state_is_live(ns->ana_state) &&
  	    ns->ana_state != NVME_ANA_CHANGE)
  ~~~

- `scratchpad/review/verify-mpath-master/drivers_nvme_host_multipath.c` lines 603-606

  ~~~
  dev_warn_ratelimited(dev, "no available path - failing I/O\n");
  
  bio_io_error(bio);
  ~~~

- `lib/nvmf/subsystem.c` lines 4574-4581

  ~~~
  /* ANA Change state is not used, ANA Persistent Loss state
   * is not supported yet.
   */
  ~~~

- `lib/nvmf/ctrlr.c` lines 5241-5248

  ~~~
  response->status.sct = SPDK_NVME_SCT_PATH;
  response->status.sc = _nvme_ana_state_to_path_status(ana_state);
  ~~~


### standby-geometry (moderate)

**Target:** R3 states and RPCs; R2 'Standbys hold no mirror and no lvstore'

**Objection.** A namespace needs a bdev. If standbys are to show the namespace (as inaccessible), the top switch must exist there without a base, so its size, block size, UUID and IO-type set must come from its create RPC, not from a base. Its size is not immutable: a resize must reach the switch on every cntlr, and each must announce it; the block count may only change while the switch is not quiesced. Under an lvstore the block size must be checked at each attach: the blobstore takes its IO unit from the super block and never compares it with the device.

**Proposed change.** Add a 'no base' state and creation-time geometry to dnv_switch, and a resize RPC that the control plane applies on every cntlr. Refuse a base whose block size, metadata format or IO types differ from what the switch registered with.

**Basis:** `verified_in_source`.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2591

  ~~~
  rc = spdk_bdev_open_ext_v2(bdev_name, true, nvmf_ns_event, ns, &open_opts, &ns->desc);
  ~~~

- `lib/blob/blobstore.c` lines 5029

  ~~~
  ctx->bs->io_unit_size = ctx->super->io_unit_size;
  ~~~

- `lib/bdev/bdev.c` lines 5800-5803

  ~~~
  if (!TAILQ_EMPTY(&bdev->internal.open_descs) &&
      bdev->blockcnt > size) {
  	ret = -EBUSY;
  ~~~


### zero-skip-unsafe (major)

**Target:** R6: 'skipped when the first write covers the whole cluster'

**Objection.** The skip breaks the promise the patch exists for. The blobstore persists the mapping first and only then runs the write that caused it. With the zero step skipped, a crash between the two leaves a mapped cluster that still holds whatever the legs held, another pool's bytes included. dm-thin can skip because it writes the data before it inserts the mapping. At 1 MiB clusters the skip never triggers (the target's largest IO is 128 KiB by default); at dnv's small block sizes of 64 or 128 KiB it does, and the hole is live.

**Proposed change.** Drop the skip from R6. If clone fill later needs it, do it the dm-thin way: send the data through the slot the copy-on-write copy uses, then insert the mapping. That is a larger change than the 30 lines assumed.

**Basis:** `verified_in_source`.

**Evidence.**

- `lib/blob/blobstore.c` lines 2988-2991

  ~~~
  } else {
  	blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster,
  ~~~

- `lib/blob/blobstore.c` lines 2696-2697

  ~~~
  if (bserrno == 0) {
  	bs_user_op_execute(op);
  ~~~

- `lib/nvmf/tcp.c` lines 45

  ~~~
  #define SPDK_NVMF_TCP_DEFAULT_MAX_IO_SIZE 131072
  ~~~


### zero-cost (moderate)

**Target:** R6 cost and containment of the patch

**Objection.** Cost of a first write at 1 MiB clusters: three to four serial round trips to three legs (dirty mark if the region is clean, Write Zeroes, extent page, data) against one for an allocated cluster. Only one allocation runs per IO thread per lvstore, which caps fresh-space writes per thread and slice. A 4 KiB first write zeroes 1 MiB on each leg: cheap only if the drive has a cheap Write Zeroes; the lab's aio disks write real zeros. A host Write Zeroes on an unallocated cluster allocates it, so it is zeroed twice. Thick allocation bypasses the patched path, and the examine load passes no per-store option.

**Proposed change.** Make zero-on-allocate a process-wide switch in the fork. Require a native Write Zeroes on disk-node drives and measure a 1 MiB Write Zeroes on them before fixing the cluster size. Zero thick lvols explicitly. Optional: complete a whole-cluster Write Zeroes on an unallocated cluster without allocating.

**Basis:** `inferred_from_source`.

**Evidence.**

- `lib/blob/blobstore.c` lines 2896-2901

  ~~~
  /* There are already operations pending. Queue this user op
   * and return because it will be re-executed when the outstanding
   * cluster allocation completes. */
  ~~~

- `lib/blob/blobstore.c` lines 3262-3271

  ~~~
  /* Queue this operation and allocate the cluster */ ... bs_allocate_and_copy_cluster(blob, _ch, offset, op);
  ~~~

- `lib/blob/blobstore.c` lines 2356-2359

  ~~~
  if (spdk_blob_is_thin_provisioned(blob) == false) { ... bs_allocate_cluster(blob, i, &cluster, &lfmd, true);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1772-1774

  ~~~
  spdk_lvs_opts_init(&lvs_opts);
  lvs_opts.esnap_bs_dev_create = vbdev_lvol_esnap_dev_create;
  spdk_lvs_load_ext(bs_dev, &lvs_opts, cb_fn, cb_arg);
  ~~~


### scan-sum-on-app-thread (major)

**Target:** R7 unclean-load patch; R8 'metadata reserve chosen at creation'; the metadata thread

**Objection.** All lvstores of a node load on the app thread, so the scans of a takeover overlap in IO but queue in CPU: the time is the sum over slices, not the largest one (this corrects the earlier note that small slices cost the time of the largest). Example: 1,024 slices of 32 GiB with 1 MiB clusters and ratio 100 are 33.5 million page reads on one thread; at an assumed 2 to 5 microseconds each that is one to three minutes, with all RPCs and the first writes of healthy pools behind it. R8's reserve is that same ratio in stock code: eightfold growth needs ratio 800 and an eightfold scan. Large reads save round trips, not the per-page checksum.

**Proposed change.** Add the growth-reserve option (growth independent of the ratio) to the patch list and keep the ratio near 10. Take the batched scan if measurements still demand it. Unload cleanly on planned handover. Limit parallel loads. Keep the app thread's core free of poll groups, and let the agent never send unfiltered list RPCs (6,656 bdevs in the example node).

**Basis:** `inferred_from_source`.

**Evidence.**

- `lib/blob/blobstore.c` lines 4040

  ~~~
  bs->md_thread = spdk_get_thread();
  ~~~

- `lib/bdev/bdev.c` lines 843

  ~~~
  assert(spdk_thread_is_app_thread(NULL));
  ~~~

- `lib/blob/blobstore.c` lines 4961-4963

  ~~~
  bs_sequence_read_dev(ctx->seq, ctx->page, lba,
  		     bs_byte_to_lba(ctx->bs, ctx->super->md_page_size),
  		     bs_load_replay_md_cpl, ctx);
  ~~~

- `lib/blob/blobstore.c` lines 5726-5728

  ~~~
  max_used_cluster_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
  			    spdk_divide_round_up(bs->md_len, 8),
  ~~~

- `lib/lvol/lvol.c` lines 670

  ~~~
  bs_opts->num_md_pages = (o->num_md_pages_per_cluster_ratio * total_clusters) / 100;
  ~~~


### patch-list-incomplete (major)

**Target:** R7 list of core patches

**Objection.** R7's list is incomplete. Missing: (a) the allocation window: a second write to a new cluster can be acknowledged before the mapping is durable, and hosts never flush; (b) a growth reserve independent of the metadata ratio; (c) the close and unload fix; (d) a guard for the snapshot race, whose miss overwrites metadata page 0. The fail-stop flag is the least needed item: if the layer under the lvstore fails everything after its first error, the store can do no further harm, and the flag does not help the teardown.

**Proposed change.** Replace R7's list with the corrected list at the end of the recommended changes. Check the state of the three upstream changes before picking them; their status was read on the web by the earlier reviewer, not by me.

**Basis:** `inferred_from_source`.

**Evidence.**

- `lib/blob/blobstore.c` lines 9109

  ~~~
  rc = blob_insert_cluster(ctx->blob, ctx->cluster_num, ctx->cluster);
  ~~~

- `lib/blob/blobstore.c` lines 9143-9144

  ~~~
  blob_write_extent_page(ctx->blob, *extent_page, ctx->cluster_num, ctx->page,
  		       blob_op_cluster_msg_cb, ctx);
  ~~~

- `scratchpad/review2/blobstore-patches-notes/answers.txt` lines 12

  ~~~
  An open change, Gerrit 29556 (about 190 lines in blobstore.c plus tests), maps the cluster only after the page is persisted.
  ~~~


### snapshot-vs-clone-writer (critical)

**Target:** R7: 'avoided by holding and draining the volume at its top switch'; R9 dnv_clone

**Objection.** The top hold drains only IO that passes the top switch. dnv_clone's background fill writes into the thin lvol from below that switch and allocates clusters, so a snapshot taken under the top hold can still meet an allocation in flight: a debug build aborts, a release build writes an extent page over metadata page 0 and the slice no longer loads, on all three legs. Any later internal writer has the same problem.

**Proposed change.** The volume hold must also pause and drain dnv_clone's copier (an RPC that answers when its IO has ended). Carry the upstream guard (Gerrit 29555) in the fork, so that a missed drain fails an RPC instead of destroying a store.

**Basis:** `inferred_from_source`.

**Evidence.**

- `lib/blob/blobstore.c` lines 9123-9129

  ~~~
  if (*extent_page == 0) {
  	/* Extent page requires allocation.
  	 ... assert(ctx->extent_page != 0);
  ~~~


### growth-needs-no-hold (moderate)

**Target:** R8 growth

**Objection.** R8 re-creates the mirror under a hold at every growth step, at the moment the store is full and writers wait. SPDK's resize path needs no hold: a bdev may grow while open, the lvstore ignores the event, and bdev_lvol_grow_lvstore works with IO running. Missing in R8: the mirror's region map lies at the head of each leg, so its space must be reserved for the largest size at creation; a leg's new size reaches the controller node through an asynchronous namespace event, which the agent must wait for; free space is only polled, so hold-while-full lasts a whole control loop.

**Proposed change.** Let the mirror grow in place: when all legs have grown, append regions as unwritten, raise the mirror's and the switch's block count, then call bdev_lvol_grow_lvstore. No hold. Grow early on a threshold and keep hold-while-full, with a deadline, as the safety net.

**Basis:** `inferred_from_source`.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol.c` lines 164-166

  ~~~
  default:
  	SPDK_NOTICELOG("Unsupported bdev event: type %d\n", type);
  ~~~

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 1011-1012

  ~~~
  spdk_bdev_update_bs_blockcnt(lvs->bs_dev);
  spdk_lvs_grow_live(lvs, rpc_bdev_lvol_grow_lvstore_cb, request);
  ~~~

- `lib/bdev/bdev.c` lines 5805-5809

  ~~~
  spdk_notify_send("bdev_resize", spdk_bdev_get_name(bdev));
  bdev->blockcnt = size;
  ~~~


### clone-costs (moderate)

**Target:** R9 clone and migration

**Objection.** Clone fill through a thin lvol writes every cluster twice (zero-on-allocate, then the data), with allocations serial per thread and store. The region map 'in a small lvol' has to be thick and written in full before use: a thin map can meet no-space exactly when progress must be recorded, and thick clusters are not zeroed by R6's patch. Each map update is one more durable write before the acknowledgement that depends on it. Leg migration as a mirror rebuild moves the data from the old disk node through the controller node to the new one; today dm-clone pulls it from disk node to disk node.

**Proposed change.** State these costs in R9. Make the map lvol thick and zero it at creation. Throttle rebuild against host IO on the same reactors and network port. Decide whether clone fill gets the data-first allocation path, which would remove the double write.

**Basis:** `inferred_from_source`.

**Evidence.**

- `lib/blob/blobstore.c` lines 2356-2359

  ~~~
  if (spdk_blob_is_thin_provisioned(blob) == false) { ... bs_allocate_cluster(blob, i, &cluster, &lfmd, true);
  ~~~

- `scratchpad/digest/dnv-arch.txt` lines 60

  ~~~
  The destination builds a dm-clone (source: the old side over NVMe-oF; destination: the new side), serves at once, pulls on demand and copies in the background.
  ~~~


### io-path-and-pools (moderate)

**Target:** R2 path length as it bears on R3 holds and on startup sizing in R1

**Objection.** One host write takes 8 bdev_io structures in R2 (top switch, stripe, lvol, lower switch, mirror, three legs) against 5 for nvmf, lvol, raid1, bdev_nvme; a read 6 against 3; more when an IO crosses a cluster or stripe boundary. The default pool of 65,535 is used up by about 8,000 writes in flight on the node, the per-thread cache of 256 by 32. Every parked write also pins its data buffer, in a bdev hold and in a target pause alike; the large iobuf pool has 1,024 buffers by default, so one held busy volume can starve the rest. The CPU cost of three more layers is not measured.

**Proposed change.** At startup set bdev_io_pool_size to at least 8 times the in-flight host IO plus 256 per SPDK thread, raise bdev_io_cache_size, and size the iobuf pools for held IO. Measure IOPS per core with a three-deep passthru stack before the layering is fixed.

**Basis:** `inferred_from_source`.

**Evidence.**

- `lib/bdev/bdev.c` lines 42-43

  ~~~
  #define SPDK_BDEV_IO_POOL_SIZE			(64 * 1024 - 1)
  #define SPDK_BDEV_IO_CACHE_SIZE			256
  ~~~

- `lib/thread/iobuf.c` lines 14-15

  ~~~
  #define IOBUF_DEFAULT_SMALL_POOL_SIZE	8192
  #define IOBUF_DEFAULT_LARGE_POOL_SIZE	1024
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1196-1197

  ~~~
  bdev->split_on_optimal_io_boundary = true;
  bdev->optimal_io_boundary = spdk_bs_get_cluster_size(lvol->lvol_store->blobstore) / bdev->blocklen;
  ~~~


### channels-and-connections (major)

**Target:** Per-thread channels in R2, with R4's 'one mirror thread' and R5's term in the host NQN

**Objection.** For 8 reactors, 256 volumes, 4 slices and 3 legs: 6,656 bdevs, about 58,000 bdev channels and 9,216 blobstore channels of about 96 KiB each (512 request sets, two DMA pages), about 0.85 GiB. With one controller per disk node: 10 TCP connections per disk node (admin, eight poll-group threads, app thread), one more per extra thread that does leg IO. But a host NQN that carries a per-slice term cannot be shared between slices, so R5 as written means one controller per leg: 3,072 controllers, 30,720 connections (my estimate: 9 GiB here, 27 GiB on disk nodes), 3,072 admin queues polled every 10 ms on the app thread. A thread per mirror is out too: every SPDK thread pre-takes 256 bdev_io and an iobuf cache.

**Proposed change.** One controller per pair of controller node and disk node, with a host NQN that names the node's data-plane incarnation. Fence per side with namespace masking (nvmf_ns_add_host, nvmf_ns_remove_host). Run all mirror state machines on a small fixed set of threads.

**Basis:** `inferred_from_source`.

**Evidence.**

- `lib/blob/blobstore.c` lines 3675

  ~~~
  channel->req_mem = calloc(max_ops, sizeof(struct spdk_bs_request_set));
  ~~~

- `lib/lvol/lvol.c` lines 16

  ~~~
  #define SPDK_LVOL_BLOB_OPTS_CHANNEL_OPS 512
  ~~~

- `lib/bdev/bdev.c` lines 2239-2245

  ~~~
  /* Pre-populate bdev_io cache to ensure this thread cannot be starved. */
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 6951-6953

  ~~~
  if (nvme_ctrlr_get(trid, drv_opts->hostnqn) != NULL) {
  	SPDK_ERRLOG("A controller with the provided trid (traddr: %s, hostnqn: %s) "
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 282

  ~~~
  .nvme_adminq_poll_period_us = 10000ULL,
  ~~~


### lts-pin (moderate)

**Target:** R1: 'a pinned SPDK LTS release'

**Objection.** 26.09, on which every fact was established, is not an LTS release: only January releases are, and the others are supported until the next release, here about two months. The last LTS, 26.01, lacks two things the fence in R relies on: an nvmf_subsystem_remove_host that waits until the controllers are gone, and dup_host_policy. Both arrived in 26.05.

**Proposed change.** Develop on 26.09, plan to pin 27.01 LTS when it appears and re-check the established facts there. Budget a rebuild and a full re-test of both modules at every SPDK release.

**Basis:** `verified_in_source`.

**Evidence.**

- `doc/releases.md` lines 9-11

  ~~~
  January is a Long Term Support (LTS) release, which is supported until the next LTS.
  Other releases are supported until the following release.
  ~~~

- `CHANGELOG.md` lines 392-394 (under '## v26.05', line 208)

  ~~~
  Added target option Duplicate Host Policy (`dup_host_policy`).
  ~~~

- `CHANGELOG.md` lines 359-362 (under '## v26.05')

  ~~~
  the function will invoke the callback only after all disconnect operations have completed or the
  provided timeout has been exceeded.
  ~~~


### module-limits (moderate)

**Target:** What an out-of-tree module cannot do that R assumes (R1, R3, R5)

**Objection.** Further limits R should state. A bdev module cannot see which host sent an IO, so a per-CN gate on a disk node must be the target's host list or namespace masking, not dnv_switch. It cannot pass an NVMe status up through an lvol, so a configured status is useful only in the top switch. It cannot set the do-not-retry bit, change its IO-type set or shrink after registration, load or unload an lvstore, give a store options or a metadata thread, or set ANA change. And 'nothing assembles by itself' stops at bdev_nvme and lvol, which create bdevs on their own.

**Proposed change.** Write these limits into R3 and R5 so that no feature is planned on them. Where one is needed after all, name the core patch next to it.

**Basis:** `inferred_from_source`.

**Evidence.**

- `module/blob/bdev/blob_bdev.c` lines 60-62

  ~~~
  } else {
  	bserrno = -EIO;
  }
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 26-36

  ~~~
  static void vbdev_lvs_examine_config(struct spdk_bdev *bdev);
  static void vbdev_lvs_examine_disk(struct spdk_bdev *bdev);
  ~~~

- `lib/nvmf/subsystem.c` lines 4580-4581

  ~~~
  SPDK_ERRLOG("ANA state %d is not supported\n", ana_state);
  cb_fn(cb_arg, -ENOTSUP);
  ~~~


## Schedules that break the draft

### Demotion with a dirty blob: the slice can never be released (confidence high)

**Steps.** 1. Primary P serves slice S. A host write needs a cluster in a 512-cluster range that has no extent page yet. 2. P is cut off and fenced at the disk nodes (or its lower layer is set to fail IO). The write of the new extent page fails; blob_insert_new_ep_cb ignores the error, marks the blob dirty, and the metadata sync that follows fails too. 3. The agent tears down: the lower switch is deleted, the lvol module gets REMOVE, unregisters the lvol bdev and closes the lvol. 4. spdk_blob_close tries to persist the dirty blob, fails and reports -EIO; lvol_close_blob_cb leaves ref_count at 1. 5. _vbdev_lvs_are_lvols_closed is false, spdk_lvs_unload is never called, and the blobstore keeps its descriptor on the switch.

**Outcome.** The switch's unregister never completes; the mirror and the legs stay claimed; the delete RPC hangs. Only a restart of the SPDK process frees them, and that fails over every other pool this node serves.

**Missing rule.** A close during removal must count as closed even on -EIO, and the store must then be abandoned without writes (patch in lib/lvol and the lvol module). Otherwise the demotion of one slice has to be defined as a process exit.

### Re-creating a mirror while another slice loads (confidence medium)

**Steps.** 1. The node takes over slice A: bdev_examine on A's switch starts an unclean scan that runs for T seconds; the lvol module's action count stays above zero. 2. Meanwhile the agent creates mirror M2 for slice B. spdk_bdev_register opens a descriptor on M2 that is closed only when no examine is in progress anywhere in the process. 3. M2 has to be replaced at once (a wrong label was found, the second step of a migration, a rollback): the agent holds B's switch and deletes M2. 4. spdk_bdev_unregister finds the open descriptor; M2's destruct, which would release the legs, is put off until A's load ends. 5. The successor mirror cannot claim the legs, and cannot reuse the name.

**Outcome.** B's lvstore IO stays held for the rest of A's scan; if that passes the host timeout, B's hosts reset their controllers. A stock bdev_nvme_attach_controller RPC sent in the same window does not answer either.

**Missing rule.** Do not load lvstores through examine (load RPC in the lvol module). Or: successors get new names, a module releases its base claims in its delete RPC and not in destruct, and no object change starts on a node while a load runs.

### Planned handover seen by a host with the 7.4 multipath rule (confidence high)

**Steps.** 1. Planned handover of a pool: the old primary sets its listener ANA inaccessible, the standbys are inaccessible, the new primary has not finished its start. All controllers are live on the host. 2. The host submits IO; no path is usable. 3. nvme_available_path() in 7.4-rc5 skips every live controller whose ANA state is not optimized, non-optimized or change, and returns false. 4. nvme_ns_head_submit_bio() takes the branch 'no available path - failing I/O'.

**Outcome.** Applications get IO errors for the length of the handover instead of a pause. On 7.0 the same schedule queues without limit. The same happens during R3's 'long work' with the namespace set inaccessible.

**Missing rule.** A defined way to make hosts wait that does not rest on 'inaccessible': ANA change (SPDK answers ENOTSUP today, so a small target patch) or cutting the hosts so that their controllers are reconnecting. Fixed per supported kernel and tested there.

### A hold that overruns, then the ANA flip (confidence medium)

**Steps.** 1. The agent holds a busy volume at its top switch (quiesce); N host commands are parked in the bdev layer. 2. The work overruns. The agent sets the listener inaccessible 'so that the host queues'. New commands bounce with an ANA status; the N parked ones stay parked, because ANA is checked only at entry. 3. At 30 s the host times the parked commands out, closes its connections and reconnects 10 s later. 4. The old controller still has commands outstanding, so its queue pairs are not destroyed; with dup_host_policy the reconnect is refused. 5. Resume: the parked commands run, after the host has given them up.

**Outcome.** The host has no path for the rest of the hold plus a reconnect period. Writes the host already abandoned are applied at resume; without dup_host_policy they can land after newer writes to the same blocks (inferred).

**Missing rule.** Every hold has a deadline and an action at the deadline. Before a long hold: flip ANA first, then fail the parked IO with a path status, so that nothing stays inside the target.

## What the skeptic tried to break and could not

- Both modules and dnv's own application need only public SPDK API for what R1 to R3 describe (read, not built).
- The bring-up order works: legs, mirror, lower switch, bdev_examine on the lower switch, stripe over the lvol bdevs, top switch, namespace. With auto-examine off nothing else is examined: the allowlist is by name (lib/bdev/bdev.c:715-728) and an entry is dropped when its bdev is unregistered (8716-8719).
- Swapping the base under a registered switch is invisible to the lvstore: blob_bdev caches only block count, block size, physical block size and COPY support of the switch bdev itself (module/blob/bdev/blob_bdev.c:495-513). A switch that keeps its geometry and IO-type set can change what is under it.
- Unload with a base that fails every IO writes nothing and releases the base, as long as no blob is dirty: -EIO is tolerated (lib/blob/blobstore.c:5895-5913).
- The hook point of zero-on-allocate is right: thin first writes, inflate of holes and clone writes to never-written clusters all pass the else-branch at blobstore.c:2988; copy-on-write already writes the whole cluster. Without the skip, every byte the CN stack reads from a leg was written by it first.
- A distinct no-space status survives the lvol's own splitting at cluster boundaries: in 26.09 a failed child's status and NVMe error are copied to the parent (lib/bdev/bdev.c:3615-3617).
- A status chosen by the top switch reaches the host unchanged in type and code (lib/nvmf/ctrlr_bdev.c:95-100).
- A top hold does drain every allocation caused by host IO: the write that triggered it runs only after the insert has completed (blobstore.c:2693-2701). For host IO the snapshot race is avoided.
- The growth chain works online: a switch may raise its block count while open (bdev.c:5800-5810), and bdev_lvol_grow_lvstore re-reads the size and grows with IO running (module/bdev/lvol/vbdev_lvol_rpc.c:1011-1012).
- A namespace resize under a bdev-level hold does not hang: the target pauses only the admin queues for it (lib/nvmf/subsystem.c:2354-2357).
- No bdev_nvme patch is forced by R: by the established facts a fixed Host ID and a short admin timeout are reachable through the C attach call, and process-wide options are acceptable once every controller is a leg.

## Changes the skeptic recommends

- R3: build the top switch on a module-owned queue. Every hold takes a deadline and an action at the deadline. Add the in-process rule 'on a failed completion from below: park and report'. Add a no-base state with geometry from the create RPC, and a resize RPC applied on every cntlr.
- R3: remove the hold RPC from the lower switch. One in-process 'swap base' RPC with checks and rollback, allowed only while the volume is held at the top.
- R3 and R4: demote bottom-up. A 'frozen' state in the mirror stops all leg writes. Separate procedures for a planned handover (clean unload before the fence) and for a deposed primary (freeze, then tear down).
- R6: drop the whole-cluster skip, make the option process-wide, require and measure a native Write Zeroes on disk-node drives.
- R1: load lvstores through an own RPC in the lvol module, not through examine. Link only the bdev modules needed. Attach legs through own code. State the release policy: develop on 26.09, pin 27.01 LTS.
- R7 and R8: add the growth-reserve option and keep the metadata ratio near 10. Grow the mirror in place instead of re-creating it. Reserve the mirror's map area for the largest size at creation.
- R5, for the connection count: one controller per pair of controller node and disk node, a host NQN per data-plane incarnation, the per-side fence by namespace masking. No SPDK thread per mirror.
- R9: the volume hold must also pause and drain dnv_clone's copier. The map lvol is thick and zeroed at creation.
- Startup sizing: bdev_io_pool_size at least 8 times the in-flight host IO plus 256 per SPDK thread, a larger bdev_io_cache_size, iobuf pools sized for held IO, poll_groups_mask to keep the app thread's core free. The agent uses filtered RPCs only.
- Write the timeout ladder into R: transport ack timeout < leg deadline < mirror hold bound < switch hold deadline < host IO timeout (30 s), and say what the target's 10 s reset path does at each level.
- Corrected list of unavoidable SPDK patches, all in lib/blob, lib/lvol and module/bdev/lvol: (1) zero-on-allocate without the skip; (2) the allocation-window fix (upstream change 29556), since acknowledged must mean durable; (3) a growth reserve independent of the metadata ratio; (4) a distinct no-space status in the lvol bdev; (5) tolerant close and abandon-unload. Strongly advised: the snapshot-race guard (29555); an lvstore load and unload RPC outside examine; the batched unclean scan (29524, 29525) if measured takeover needs it. Conditional: the NVMe-oF target accepts ANA change (only for hosts with the 7.4 rule, if cutting hosts is not wanted); the two bdev-layer quiesce fixes (only if quiesce is used under live IO). Not needed: a blobstore fail-stop flag when the layer below latches, metadata-thread placement, any bdev_nvme patch.
- The three integration risks to test first: (1) demotion and teardown under failure: inject errors under an lvstore during first writes and snapshots, with and without a held switch, and require that the stack comes apart without a process restart and without one write to a leg; (2) whole-node takeover: unclean load of all slices through the mirror on the one app thread, measuring total time, RPC latency and the first-write latency of healthy pools; (3) holds against real Linux hosts on each supported kernel: deadline expiry, ANA flips, the 30 s timeout with reconnect and dup_host_policy, and what a held busy volume does to the bdev_io and iobuf pools of the other volumes.

## Questions the skeptic could not settle

- Which host kernels must be supported? The 7.0 and the 7.4-rc5 multipath code differ in what happens when all paths are inaccessible.
- Is the term per slice or per data-plane process? It decides between one controller per leg and one per disk node.
- Does a standby export the namespace before promotion, and which bdev is under it?
- Do the disk-node drives have a cheap native Write Zeroes and 4 KiB atomic writes? What does a 1 MiB Write Zeroes take on them?
- With the real cluster size, metadata ratio and slice sizes, how long does a whole-node takeover take when measured? My figures are computed with an assumed cost per page.
- Is hold-while-full needed in the first version, or are early growth plus a no-space error enough?
- How much CPU per IO do three more bdev layers cost? Not measured here.
- Is a process restart an acceptable way to drop one slice whose teardown is stuck? If not, the lvol close fix must exist before the first failover test.
