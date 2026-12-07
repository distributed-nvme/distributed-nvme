# What a custom mirror must cope with between an lvol store above and bdev_nvme legs below

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 3: the custom mirror and suspend-module proposal (single active cntlr) |
| Produced | 2026-12-04, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-custom-modules-review-wf_3aa065fe-365.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The reader's summary

Read now: lib/blob, blob_bdev, vbdev_lvol, lib/bdev, bdev_nvme, lib/nvme, lib/nvmf, bdev_aio in SPDK 26.09, plus block/fops.c, dm-raid1.c and md-llbitmap.c in the local linux-7.3 tree. Nothing was built or run; all costs are computed.

A custom mirror between an lvstore and bdev_nvme legs can be written against public headers, and dm-raid1 is a sound model: its two rules (record a failed leg before the write ends; read only the default leg in an unsynced region) are what the blobstore needs. The layers around it set hard terms. Above: the blobstore turns every error into EIO, never retries, reads back its own metadata, and needs a defined result for unmap. Below: abort cancels nothing on an lvol target; the only forced completion is a controller reset, which fails every leg on that disk node; bdev_nvme's own IO timeout can stall a reactor for 30 s; leg status separates 'unknown' from 'namespace gone' but hides media errors; no event says a leg is back.

So: wait for all legs with a hard per-leg deadline, a persistent dirty-region log from the first version, native write zeroes, hold instead of fail. The mirror can suspend itself; the second module is most useful on the disk node as the per-CN fence. A custom branch is still needed, but in lib/blob, not for the mirror.

## Findings

### Q1-io-types. Which IO types does the blobstore send to its base bdev, how large and small, and does it need unmap or write zeroes there?

**Answer.** Read, write (plain and vectored), write zeroes, unmap, and copy only when the base advertises COPY. It never flushes. Unmap is optional: without it the request completes as success with nothing done. Write zeroes is used for the metadata region at creation and for freed metadata pages; without native support the bdev layer writes a 1 MiB zero buffer instead. Sizes: the smallest IO is one logical block; a metadata page is one write; data IO stays inside one cluster; one copy-on-write is a single cluster-sized write (4 MiB by default); creation sends one write-zeroes for the whole metadata region and one unmap for the rest of the device.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** The mirror must accept unmap and write zeroes of any length, up to the whole device, or set max_unmap and max_write_zeroes so the bdev layer cuts them. It should advertise UNMAP and WRITE_ZEROES and give both a defined result on all legs; if it does not advertise UNMAP, freed clusters keep their old bytes. Do not advertise COPY. No flush support is needed under the author's no-cache assumption.

**Evidence.**

- `module/blob/bdev/blob_bdev.c` lines 258-260

  ~~~
  * If the device doesn't support unmap, immediately complete
  * the request. Blobstore does not rely on unmap zeroing
  * data.
  ~~~

- `module/blob/bdev/blob_bdev.c` lines 509-510

  ~~~
  if (spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_COPY)) {
  b->bs_dev.copy = bdev_blob_copy;
  ~~~

- `lib/blob/blobstore.c` lines 5790

  ~~~
  bs_batch_write_zeroes_dev(batch, 0, num_md_lba);
  ~~~

- `lib/bdev/bdev.c` lines 4138

  ~~~
  /* The bdev layer will emulate write zeroes as long as write is supported. */
  ~~~

- `lib/blob/blobstore.c` lines 2849-2851

  ~~~
  /* Write whole cluster */
  bs_sequence_write_dev(seq, ctx->buf,
  bs_cluster_to_lba(ctx->blob->bs, ctx->new_cluster),
  ~~~


### Q1-md-page. How are metadata pages written, can a layer below split one, and what are the block size rules?

**Answer.** Each metadata page, and the super block, is one write of md_page_size bytes, where md_page_size = max(physical block size of the base, 4096, option). On 512-byte blocks that is one 8-block write. Nothing below splits it while the page stays 4 KiB-aligned on the leg: the bdev layer splits only on limits the mirror sets itself; the CN's NVMe driver splits at 128 KiB and at the boundary the disk node reports (min of its lvol cluster and 128 KiB); the disk node's lvol splits at its cluster boundary. Rules: physical block size a multiple of the logical one; cluster a multiple of 4 KiB; the logical block size is saved at creation and I found no check against the device at load; a base smaller than the saved size fails the load.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** If the mirror keeps a header or a dirty log on each leg, the data area must start at a multiple of 4 KiB, better of 128 KiB; otherwise a metadata page can go out as two commands and every aligned host IO is cut in two on each leg. All legs of a mirror need one logical block size for life: a leg with 4 KiB blocks cannot replace one with 512-byte blocks. The size the mirror shows must never shrink.

**Evidence.**

- `lib/blob/blobstore.c` lines 9054-9055

  ~~~
  bs_sequence_write_dev(seq, ctx->page, bs_md_page_to_lba(ctx->bs, ctx->extent),
  bs_byte_to_lba(ctx->bs, ctx->bs->md_page_size),
  ~~~

- `lib/blob/blobstore.c` lines 4004-4005

  ~~~
  md_page_size = spdk_max(spdk_max(dev->phys_blocklen, SPDK_BS_PAGE_SIZE),
  opts->md_page_size);
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 215

  ~~~
  nsdata->noiob = spdk_min(spdk_bdev_get_optimal_io_boundary(bdev), max_num_blocks);
  ~~~

- `lib/nvme/nvme_ns_cmd.c` lines 773-774

  ~~~
  if (sectors_per_stripe > 0 &&
  (((lba & (sectors_per_stripe - 1)) + lba_count) > sectors_per_stripe)) {
  ~~~

- `lib/blob/blobstore.c` lines 5029

  ~~~
  ctx->bs->io_unit_size = ctx->super->io_unit_size;
  ~~~

- `lib/blob/blobstore.c` lines 1871

  ~~~
  if (super->size > bs->dev->blockcnt * bs->dev->blocklen) {
  ~~~


### Q1-errors. What does the blobstore do on a base error, on ENOMEM, on base removal and on base resize?

**Answer.** Error: any failed base IO becomes -EIO. The NVMe status the mirror set is dropped, the lvol completes FAILED, and a host sees Internal Device Error. The blobstore never retries. ENOMEM from the submit call is queued and re-sent; a mirror completion with NOMEM status is retried by the bdev layer and never reaches the blobstore. Removal: only the REMOVE event is handled; every lvol bdev is unregistered and the store is unloaded, left unclean. Resize: the event is only logged; growth happens when bdev_lvol_grow_lvstore is called.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Failing an IO upward has one meaning only: a hard error for the tenant, and for a metadata write a loaded store that can no longer be trusted (established fact 3). A mirror that answers with a path status so the host switches CN would need patches in lib/blob, blob_bdev and vbdev_lvol: core code. Without that fork the mirror should hold IO when it cannot meet its write rule, never unregister itself on leg loss, and leave the decision to the control plane.

**Evidence.**

- `module/blob/bdev/blob_bdev.c` lines 61-62

  ~~~
  } else {
  bserrno = -EIO;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 871-872

  ~~~
  } else {
  status = SPDK_BDEV_IO_STATUS_FAILED;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 164-165

  ~~~
  default:
  SPDK_NOTICELOG("Unsupported bdev event: type %d\n", type);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 152

  ~~~
  vbdev_lvs_unload(lvs_bdev->lvs, NULL, NULL);
  ~~~


### Q2-set-timeout. What are the semantics and granularity of spdk_bdev_set_timeout()?

**Answer.** It is per descriptor and counts whole seconds. A poller on the descriptor's thread runs once a second and walks each channel's list of submitted IO, oldest first. For every IO of that descriptor older than the limit it calls cb(cb_arg, bdev_io) on the thread that submitted the IO. The call repeats every second while the IO is outstanding, skips children made by splitting, and does nothing else: the callback must act. So an overdue IO is reported between T and about T + 1 s, and T is at least 1 s. IO parked by a quiesce is not in that list and is never reported.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Usable as a coarse backstop only. For a deadline below one second, or one tied to the mirror's own request, the mirror should keep its own per-thread list of leg IO and a poller. Either way, detection completes nothing; see the abort and reset findings.

**Evidence.**

- `lib/bdev/bdev.c` lines 4534

  ~~~
  desc->io_timeout_poller = SPDK_POLLER_REGISTER(bdev_poll_timeout_io, desc, SPDK_SEC_TO_USEC);
  ~~~

- `lib/bdev/bdev.c` lines 4485-4486

  ~~~
  if (bdev_io->internal.desc == desc) {
  ctx->cb_fn(ctx->cb_arg, bdev_io);
  ~~~

- `lib/bdev/bdev.c` lines 4472

  ~~~
  /* Exclude any I/O that are generated via splitting. */
  ~~~

- `lib/bdev/bdev.c` lines 3865

  ~~~
  TAILQ_INSERT_TAIL(&ch->io_locked, bdev_io, internal.ch_link);
  ~~~


### Q2-abort. What does spdk_bdev_abort() do for a write in flight to a remote SPDK target whose namespace is an lvol?

**Answer.** Nothing useful. bdev_nvme first cancels the IO if it is still queued locally. For a command already on the wire it sends an NVMe Abort on the admin queue. On the disk node an executing command is aborted through spdk_bdev_abort(), which returns ENOTSUP because the lvol bdev has no ABORT, so the answer is 'not aborted' and the abort completes as failed. The original write completes only when the disk node answers it or the queue pair is torn down; the abort guarantees neither. Against a silent node the Abort command itself waits. The header calls it a best effort command.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Do not build the mirror's deadline on abort, and do not set action_on_timeout to abort: against an lvol side it always ends in a reset anyway.

**Evidence.**

- `lib/bdev/bdev.c` lines 7832-7833

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_ABORT)) {
  return -ENOTSUP;
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 1058

  ~~~
  rc = spdk_bdev_abort(desc, ch, req_to_abort, nvmf_bdev_ctrlr_complete_abort_cmd, req);
  ~~~

- `lib/nvmf/ctrlr.c` lines 4169

  ~~~
  rsp->cdw0 = 1U; /* Command not aborted */
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 8431-8432

  ~~~
  } else {
  __bdev_nvme_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED, NULL);
  ~~~

- `include/spdk/bdev.h` lines 2058-2059

  ~~~
  * I/Os which have bio_cb_arg as their callback context if they exist. This is a best
  * effort command. Upon completion of this, the status SPDK_BDEV_IO_STATUS_SUCCESS
  ~~~


### Q2-reset. What does spdk_bdev_reset() on a bdev_nvme leg do, and what happens to the other namespaces on that controller?

**Answer.** It is the one public call that forces completion. The bdev layer marks the leg's channels (new IO to that leg completes ABORTED until the reset ends) and bdev_nvme resets the controller: on every thread the controller's queue pair is closed locally, without waiting for the peer, and each outstanding or queued request completes with Aborted - SQ Deletion and do-not-retry. Queue pairs belong to the controller, not to the namespace, so in-flight IO of every other leg on that controller, on all threads, fails the same way, and their new IO finds no path until the reconnect ends. The reset IO itself completes after the reconnect attempt, which is bounded only if tcp_connect_timeout_ms is set.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** One stuck leg IO, once forced, costs a burst of leg errors on every mirror with a leg on that disk node. A mirror that drops a leg on its first error, as stock raid1 does, would then rebuild many legs. The custom mirror needs a persistent dirty-region log so that a leg which failed for seconds is caught up by region, and it should read SQ Deletion as 'unknown for this range', not as 'leg dead'.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 2652-2653

  ~~~
  nvme_ctrlr_for_each_channel(nvme_ctrlr,
  bdev_nvme_reset_destroy_qpair,
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 2708-2709

  ~~~
  nvme_ctrlr->resetting = true;
  nvme_ctrlr->dont_retry = true;
  ~~~

- `lib/nvme/nvme_tcp.c` lines 475

  ~~~
  nvme_tcp_qpair_abort_reqs(qpair, qpair->abort_dnr);
  ~~~

- `lib/bdev/bdev.c` lines 3745-3746

  ~~~
  if (bdev_ch->flags & BDEV_CH_RESET_IN_PROGRESS) {
  _bdev_io_complete_in_submit(bdev_ch, bdev_io, SPDK_BDEV_IO_STATUS_ABORTED);
  ~~~


### Q2-settings. Which bdev_nvme settings give a guaranteed completion of every leg IO within a deadline, given that they are process-wide?

**Answer.** With bdev_retry_count 0 nothing is held or re-sent, so the bound is the detector. transport_ack_timeout N closes a socket whose sent data stays unacknowledged for 2^N ms; it does not see a hung target process. timeout_us does, but its callback first reads CSTS with a synchronous admin command on the IO thread: against a target that answers nothing, that thread spins for up to admin_timeout_ms, 30 s by default, and no bdev_nvme RPC sets it. Neither covers IO not yet on the wire (the bdev no-memory queue, a queue pair still connecting). Resets run on the app thread. ctrlr_loss_timeout_sec -1 with reconnect_delay_sec > 0 (per controller) keeps the leg bdev; the other options are process-wide.

**Basis:** `verified_in_source`. **Confidence:** medium.

**What it means for the design.** With multi-active dropped, every bdev_nvme controller on a CN is a leg, so process-wide options no longer need a patch. This corrects the first review's plain 'set timeout_us with action reset': it carries a reactor stall. Two ways to a real deadline without touching SPDK, both to be tested: (a) leave timeout_us at 0 and let the mirror's own poller call spdk_bdev_reset() on a late leg; (b) attach legs from the project's own code through spdk_bdev_nvme_create(), which keeps a caller-set admin_timeout_ms and Host ID. Set transport_ack_timeout and tcp_connect_timeout_ms in both.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 4984-4985

  ~~~
  if (nvme_ctrlr->active_path_id->trid.trtype == SPDK_NVME_TRANSPORT_PCIE || qpair != NULL) {
  csts = spdk_nvme_ctrlr_get_regs_csts(ctrlr);
  ~~~

- `lib/nvme/nvme.c` lines 314-316

  ~~~
  do {
  rc = nvme_wait_for_completion_poll(ctrlr->adminq, status);
  } while (rc == -EAGAIN);
  ~~~

- `lib/nvme/nvme_internal.h` lines 190

  ~~~
  #define NVME_MAX_ADMIN_TIMEOUT_IN_SECS	(30)
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 7010-7011

  ~~~
  ctx->drv_opts.transport_ack_timeout = g_opts.transport_ack_timeout;
  ctx->drv_opts.keep_alive_timeout_ms = g_opts.keep_alive_timeout_ms;
  ~~~

- `lib/nvme/nvme_tcp.c` lines 2350

  ~~~
  TAILQ_FOREACH_SAFE(tcp_req, &tqpair->outstanding_reqs, link, tmp) {
  ~~~

- `include/spdk/nvme.h` lines 227

  ~~~
  uint32_t admin_timeout_ms;
  ~~~


### Q3-status. What bdev status and NVMe status does the mirror see for each kind of failed leg IO, with bdev_retry_count 0?

**Answer.** Connection lost with IO in flight: NVMe error, Generic 08h (Aborted - SQ Deletion); the same code when bdev_nvme reset the controller itself. IO submitted while the controller is down or reconnecting: plain FAILED, nothing was sent. IO submitted while the mirror's own reset of that leg runs: ABORTED. Namespace hidden from this host (nvmf_ns_remove_host): Generic 0Bh (Invalid Namespace or Format) with do-not-retry; the namespace-changed event then makes bdev_nvme unregister the leg bdev, so the mirror gets a REMOVE event. Host removed (nvmf_subsystem_remove_host): the target closes the connections, which looks exactly like a lost connection, and reconnects are refused. Error inside the disk node (media error, lvol failure): Generic 06h (Internal Device Error).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** The mirror needs handlers for five outcomes, not one: SQ Deletion, FAILED, ABORTED, Invalid Namespace, Internal Device Error, plus the REMOVE event on a leg descriptor (it must release the leg channels on every thread and close the descriptor, or the unregister never ends). Stock raid1 folds all of them into 'member failed'.

**Evidence.**

- `lib/nvme/nvme_tcp.c` lines 1275-1277

  ~~~
  cpl.status.sc = SPDK_NVME_SC_ABORTED_SQ_DELETION;
  cpl.status.sct = SPDK_NVME_SCT_GENERIC;
  cpl.status.dnr = dnr;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3548-3550

  ~~~
  if (spdk_unlikely(!nbdev_io->io_path)) {
  if (!bdev_nvme_io_type_is_admin(bdev_io->type)) {
  bdev_nvme_io_complete(nbdev_io, -ENXIO);
  ~~~

- `lib/nvmf/ctrlr.c` lines 5236-5237

  ~~~
  response->status.sc = SPDK_NVME_SC_INVALID_NAMESPACE_OR_FORMAT;
  response->status.dnr = 1;
  ~~~

- `lib/nvmf/subsystem.c` lines 1156

  ~~~
  send_async_event_ns_notice(ctrlr);
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5325-5327

  ~~~
  } else if (depopulate_inactive) {
  /* Namespace was removed */
  nvme_ctrlr_depopulate_namespace(nvme_ctrlr, nvme_ns);
  ~~~


### Q3-tell-apart. Can the mirror tell 'unreachable' from 'fenced' from 'media error'?

**Answer.** Only partly. (1) The disk node's lvol turns every failure of its own base into FAILED, so a media error arrives as Internal Device Error like any other disk-node fault; an aio disk's errno is lost the same way. (2) The public getter maps a plain FAILED (never sent) to the same Generic 06h, so 'not sent' and 'the disk node failed it' look equal unless the module reads bdev_io->internal.status, which the header forbids. (3) The do-not-retry bit is not kept in the bdev IO. (4) A fence by host removal cannot be told from a network cut; a fence by namespace masking can (0Bh, then the bdev goes away). What holds for 08h, FAILED and ABORTED alike: this leg may or may not have the write.

**Basis:** `inferred_from_source`. **Confidence:** high.

**What it means for the design.** One rule covers all cases: the leg is out of date for that range until caught up; who is fenced must come from the control plane, not from IO status. If a clear 'fenced' answer is wanted, the author's second module can give it: placed above each side on the disk node, in a closed state it completes IO with an NVMe status of its own choice, which the target passes on unchanged. That is the SPDK form of today's per-CN dm-error fence. Media-error detail would need a small lvol and blob_bdev patch on the disk node.

**Evidence.**

- `lib/bdev/bdev.c` lines 8354-8356

  ~~~
  } else {
  *sct = SPDK_NVME_SCT_GENERIC;
  *sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  ~~~

- `lib/bdev/bdev.c` lines 8309-8311

  ~~~
  bdev_io->internal.error.nvme.cdw0 = cdw0;
  bdev_io->internal.error.nvme.sct = sct;
  bdev_io->internal.error.nvme.sc = sc;
  ~~~

- `include/spdk/bdev_module.h` lines 987-988

  ~~~
  *  Fields that are used internally by the bdev subsystem.  Bdev modules
  *  must not read or write to these fields.
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 99-100

  ~~~
  response->status.sc = sc;
  response->status.sct = sct;
  ~~~

- `doc/llm/dnagent.md` lines 855-856

  ~~~
  That is deliberate. On the dn, a reload that moves a per-CN dm-linear onto
  its dm-error is a fence — the old primary's linear on a primary flip
  ~~~


### Q4-leg-return. How does the mirror learn that a leg is reachable again: does the leg bdev stay registered, is there an event, or must it probe?

**Answer.** The leg bdev stays registered through an outage when ctrlr_loss_timeout_sec is -1 (needs reconnect_delay_sec > 0) or 0; with a positive value the controller is deleted after that time and the mirror gets a REMOVE event. After a reconnect, namespaces are rescanned without removing missing ones, so the bdev survives even if the side is gone; IO to it then fails for ever. There is no 'reconnected' event: bdev events are REMOVE, RESIZE and MEDIA_MANAGEMENT only. So either the mirror probes with a small read, or the agent polls bdev_nvme_get_controllers and tells the mirror by RPC. With bdev_retry_count 0 a thread cannot create a leg channel while the controller is down.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Leg return should be an explicit step ordered by the agent ('leg X is back, catch up'), as dnv does today, not an automatic re-add. The mirror's channel creation must succeed with any leg channel missing and fetch it later; otherwise a takeover while one disk node is down fails, because the target opens a channel on every poll-group thread. Catch-up is safe only once the old association is gone at the disk node (dup_host_policy plus a fixed Host ID), or a late write can land after the catch-up.

**Evidence.**

- `module/bdev/nvme/bdev_nvme.c` lines 2232-2234

  ~~~
  if (nvme_ctrlr->opts.ctrlr_loss_timeout_sec == 0 ||
  nvme_ctrlr->opts.ctrlr_loss_timeout_sec == -1) {
  return false;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 5427-5428

  ~~~
  /* After a controller reconnect, inactive namespaces may soon become
  * active again. Do not depopulate inactive namespaces during this
  ~~~

- `include/spdk/bdev.h` lines 42-44

  ~~~
  SPDK_BDEV_EVENT_REMOVE,
  SPDK_BDEV_EVENT_RESIZE,
  SPDK_BDEV_EVENT_MEDIA_MANAGEMENT,
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3728-3730

  ~~~
  if (nvme_ctrlr->opts.reconnect_delay_sec == 0 || g_opts.bdev_retry_count == 0) {
  nvme_qpair_delete(nvme_qpair);
  return rc;
  ~~~


### Q5-unmap. Unmap from the mirror to a side that is a thick lvol: what is on the wire, what the disk node does, what reaches the disk, what a read returns, and the limits.

**Answer.** Wire: Dataset Management (deallocate), one range per command, at most 2,097,152 blocks by default (1 GiB at 512 bytes); the CN bdev layer cuts larger requests and runs 8 at a time. The target silently shortens a longer range and still answers success. Disk node: a thick lvol releases nothing; the blobstore walks the range one cluster at a time, in series, and passes an unmap for each to its disk if the disk supports unmap; otherwise it does nothing and answers success. Disk: an NVMe SSD gets a deallocate, and what it reads afterwards depends on the drive (SPDK never checks). An aio bdev has no unmap unless created with fallocate=true (not the default), so old bytes stay; with it, a synchronous fallocate punch-hole runs on the reactor and, on a block device, zeroes or fails.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** After an unmap the three legs may read old data, zeros or anything, and differ from each other. A mirror that passes unmap through hands the lvstore undefined and unequal free clusters. Inside the out-of-tree mirror the fix is to turn unmap into write zeroes on the legs, or to keep an 'unwritten' state per region (as md's llbitmap does) and answer such reads with zeros itself. An unmap error from one leg must not count as a leg failure.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 302-303

  ~~~
  /* 1 GiB in logical blocks (512B): 1 GiB / 512 = 2097152 */
  SET_FIELD(dmrsl, 2097152);
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 847

  ~~~
  lba_count = dmrsl;
  ~~~

- `lib/blob/blobstore.c` lines 3346-3347

  ~~~
  if (is_allocated) {
  bs_batch_unmap_dev(batch, lba, lba_count);
  ~~~

- `lib/blob/blobstore.c` lines 3065-3066

  ~~~
  op_length = spdk_min(length, bs_num_io_units_to_cluster_boundary(blob,
  offset));
  ~~~

- `module/bdev/aio/bdev_aio.c` lines 789-791

  ~~~
  case SPDK_BDEV_IO_TYPE_UNMAP:
  case SPDK_BDEV_IO_TYPE_WRITE_ZEROES:
  return fdisk->fallocate;
  ~~~

- `linux-7.3: block/fops.c` lines 897-898

  ~~~
  case FALLOC_FL_PUNCH_HOLE | FALLOC_FL_KEEP_SIZE:
  flags = BLKDEV_ZERO_NOFALLBACK;
  ~~~


### Q5-write-zeroes. Write zeroes from the mirror to a side that is a thick lvol: what is on the wire, what the disk node does, what reaches the disk, what a read returns, and the limits.

**Answer.** Wire: an NVMe Write Zeroes command with no payload, at most 16 MiB per command by default; the deallocate bit is rejected. This happens only if the mirror advertises WRITE_ZEROES; otherwise the bdev layer above the mirror sends ordinary 1 MiB writes of zeros, which go to every leg as data. Disk node: the lvol's blobstore handles one cluster at a time, in series, with a write-zeroes on its disk. Disk: an NVMe SSD gets a native Write Zeroes if it has one, else 1 MiB zero writes; an aio bdev gets zero writes by default, or with fallocate=true a synchronous fallocate(ZERO_RANGE) on the reactor, which the kernel may carry out as real writes. A read afterwards returns zeros in every case.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Write zeroes is the only range operation with the same defined result on every leg, and it is cheap on the wire only when the mirror implements it natively. So WRITE_ZEROES should be a first-class leg command in the mirror, with max_write_zeroes set. On aio disk nodes (the lab) each command blocks a reactor for the length of the syscall; keep ranges small there.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 304-305

  ~~~
  /* 2^12 pages * 4 KiB/page = 16 MiB */
  SET_FIELD(wzsl, 12);
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 676-677

  ~~~
  if (spdk_unlikely(cmd->cdw12_bits.write_zeroes.deac)) {
  SPDK_ERRLOG("Write Zeroes Deallocate is not supported\n");
  ~~~

- `lib/bdev/bdev_internal.h` lines 11

  ~~~
  #define ZERO_BUFFER_SIZE	0x100000
  ~~~

- `module/bdev/aio/bdev_aio.c` lines 355

  ~~~
  int mode = FALLOC_FL_ZERO_RANGE;
  ~~~

- `linux-7.3: block/fops.c` lines 893-895

  ~~~
  case FALLOC_FL_ZERO_RANGE:
  case FALLOC_FL_ZERO_RANGE | FALLOC_FL_KEEP_SIZE:
  flags = BLKDEV_ZERO_NOUNMAP;
  ~~~


### Q5-cost. What does it cost to zero one 1 MiB cluster on three legs, and to zero a whole 1 TiB leg?

**Answer.** Computed from the limits above; nothing measured. One 1 MiB cluster, native path: three payload-free commands, one per leg in parallel, so about one extra network round trip plus the drive's own write-zeroes time. Emulated path: 3 MiB of zeros in 24 commands of 128 KiB; at 10 GbE at least 2.5 ms on the wire before disk time. Whole 1 TiB leg, native: 65,536 commands of 16 MiB, each done as four 4 MiB steps on the disk node; the time is the drive's (seconds if it deallocates, about 10 to 20 minutes at 1 to 2 GB/s). Emulated: 1 TiB of zeros over the wire per leg, at least 15 minutes at 10 GbE and 45 for three legs through one CN port. Unmap: 1,024 commands, fast, with no defined result.

**Basis:** `inferred_from_source`. **Confidence:** low.

**What it means for the design.** Zeroing a new cluster with native write zeroes costs about one more round trip, the same order as the lvol's own metadata write. With emulated zeros it caps fresh-space writes at a few hundred MiB/s per IO thread on 10 GbE, because allocations are serial per thread. Whole-leg zeroing belongs on the disk node as a local job when a side is created or recycled, as dnv does today, not on the CN. Both need measuring on the real drives. Zero-on-allocate itself is a lib/blob change.

**Evidence.**

- `lib/nvmf/tcp.c` lines 45

  ~~~
  #define SPDK_NVMF_TCP_DEFAULT_MAX_IO_SIZE 131072
  ~~~

- `lib/bdev/bdev.c` lines 61

  ~~~
  #define SPDK_BDEV_MAX_CHILDREN_UNMAP_WRITE_ZEROES_REQS (8)
  ~~~

- `lib/blob/blobstore.c` lines 2896-2897

  ~~~
  if (!TAILQ_EMPTY(&ch->need_cluster_alloc)) {
  /* There are already operations pending. Queue this user op
  ~~~

- `doc/llm/dnagent.md` lines 208-210

  ~~~
  side provisioning knobs ([D15], DN9): the background zeroing goroutine
    zeroes the first `zero_bytes` bytes of a side, at most
    `DnZeroBatchMaxBytes` per `blkdiscard --zeroout` command, through the
  ~~~


### Q6-threads. On which threads does the blobstore submit base IO, and what follows for the mirror's channels, the TCP connections per leg controller and a background copy thread?

**Answer.** Data IO is submitted on the thread that received it, the NVMe-oF poll-group thread, through that thread's blobstore channel. All metadata IO goes through one channel on the thread that loaded the store, in practice the app thread, which also serves every other lvstore, all RPCs, all admin queues and all controller resets. The target opens a channel to every namespace on every poll-group thread, used or not. So a mirror has a channel, and each leg controller one TCP connection, on every poll-group thread plus the app thread, plus one admin connection, plus one per background copy thread. Copy-on-write of a cluster runs on the IO thread. Stock raid rebuilds on a thread of its own and takes a bdev-layer range lock per 1 MiB window.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Per-thread channels make the write fast path lock-free by construction, which suits the 'lockless' wish. What is shared (region state, the dirty log, leg health) needs atomics or thread messages, and a log update must reach the legs before the data write goes out. Keep resync off the app thread. Use one controller per disk node with many namespaces, or connections multiply by legs; the price is the reset blast radius above.

**Evidence.**

- `lib/blob/blobstore.c` lines 3688

  ~~~
  channel->dev_channel = dev->create_channel(dev);
  ~~~

- `lib/blob/blobstore.c` lines 4040

  ~~~
  bs->md_thread = spdk_get_thread();
  ~~~

- `lib/blob/blobstore.c` lines 9081

  ~~~
  seq = bs_sequence_start_bs(blob->bs->md_channel, &cpl);
  ~~~

- `lib/nvmf/nvmf.c` lines 1838-1840

  ~~~
  ch = spdk_bdev_get_io_channel(ns->desc);
  if (ch == NULL) {
  SPDK_ERRLOG("Could not allocate I/O channel.\n");
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3146

  ~~~
  thread = spdk_thread_create(thread_name, NULL);
  ~~~


### Q7-sizes. What is the largest IO between two SPDK nodes over NVMe/TCP with defaults, how is larger IO split, and what limits resync or rebuild throughput?

**Answer.** 128 KiB per command (target max_io_size 131072, reported as MDTS; in-capsule data 4 KiB). The CN's NVMe driver cuts a larger request into 128 KiB children, also at each 128 KiB boundary of the namespace, and sends them together; if one fails, others may still have been written. A queue pair is 128 deep and the driver holds up to 512 requests, so one leg IO must stay well under 64 MiB. Resync limits, by my reading and not measured: one TCP connection per copy thread per controller; data crosses the CN twice (read from one disk node, write to another); the stock rebuild copies one 1 MiB window at a time under a range lock; without a dirty log it copies the whole leg.

**Basis:** `verified_in_source`. **Confidence:** medium.

**What it means for the design.** A failed leg write above 128 KiB is not all-or-nothing; the mirror's dirty unit must cover the whole request. A full copy of a 1 TiB leg takes at best about 15 minutes on 10 GbE and in practice much longer, so a dirty-region log, with an 'unwritten' state to skip space never written, is needed from the first version. The target's max_io_size is a knob to measure.

**Evidence.**

- `lib/nvmf/tcp.c` lines 44-45

  ~~~
  #define SPDK_NVMF_TCP_DEFAULT_IN_CAPSULE_DATA_SIZE 4096
  #define SPDK_NVMF_TCP_DEFAULT_MAX_IO_SIZE 131072
  ~~~

- `lib/nvmf/ctrlr.c` lines 3424

  ~~~
  cdata->mdts = spdk_u32log2(transport->opts.max_io_size / 4096);
  ~~~

- `lib/nvme/nvme_qpair.c` lines 1097-1099

  ~~~
  /* part of children requests have been submitted,
  * return success since we must wait for those children to complete,
  * but set the parent request to failure.
  ~~~

- `lib/nvme/nvme_internal.h` lines 206

  ~~~
  #define DEFAULT_IO_QUEUE_REQUESTS	(512)
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 21

  ~~~
  #define RAID_BDEV_PROCESS_WINDOW_SIZE_KB_DEFAULT	1024
  ~~~


### Q8-read-after-partial-failure. After a write failed on one leg and succeeded on the others, can that leg still be read through stock code paths before the mirror stops using it?

**Answer.** Yes, so the mirror must stop reads itself, before it completes the write. In stock raid1 the failing completion only posts a message to the app thread and completes the write in the same function; the read path looks only at whether a leg channel exists, so until the removal has gone round every thread, any thread can read the stale leg. The blobstore reads back what it wrote: a blob open reads metadata and extent pages and checks their CRC, the first metadata change reads the super block before rewriting it, and a host read can follow its own acknowledged write at once. The blobstore does not retry a failed read. dm-raid1 has both rules already: reads go to the default leg unless the region is in sync, and a failed write is marked before the bio ends.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** In the mirror: a shared flag per leg, and per region while a region is out of sync, set before the write is acknowledged and checked at every read submission on every thread; reads of an out-of-sync region go to one fixed good leg; a failed read is retried on another leg inside the mirror. The same fact must be durable before the acknowledgement, or a takeover reads the stale leg. Taking dm-raid1 as the reference is right on this point.

**Evidence.**

- `module/bdev/raid/bdev_raid.c` lines 2418

  ~~~
  spdk_thread_exec_msg(spdk_thread_get_app_thread(), _raid_bdev_fail_base_bdev, base_info);
  ~~~

- `module/bdev/raid/raid1.c` lines 228-229

  ~~~
  if (raid_bdev_channel_get_base_channel(raid_ch, i) != NULL &&
  raid1_ch->read_blocks_outstanding[i] < read_blocks_min) {
  ~~~

- `lib/blob/blobstore.c` lines 1608-1609

  ~~~
  if (crc != page->crc) {
  blob_load_final(ctx, -EINVAL);
  ~~~

- `lib/blob/blobstore.c` lines 2621

  ~~~
  bs_sequence_read_dev(seq, ctx->super, bs_page_to_lba(bs, 0),
  ~~~

- `linux-7.3: drivers/md/dm-raid1.c` lines 579

  ~~~
  * We can only read balance if the region is in sync.
  ~~~


### Q9-early-ack-and-hold. Can the mirror acknowledge a write while a slow leg write is still in flight, and what happens to IO it holds?

**Answer.** It cannot acknowledge early. The leg IO points at the caller's data buffers, and the NVMe-oF target frees a request's buffers when the request completes; an early acknowledgement would let the still-running leg write send reused memory. So the latency a host sees is the slowest leg's completion, and the only way to end a stuck leg IO is the controller reset. In the other direction, IO that the mirror holds, or that a quiesce parks in the bdev layer, cannot be cancelled by the target: a disconnecting host queue waits for it without limit (established fact 4), and parked IO has no timeout.

**Basis:** `inferred_from_source`. **Confidence:** high.

**What it means for the design.** 'Write to all current legs, wait for all' with a hard per-leg deadline is the workable rule; acknowledging at a quorum needs a copy of the data. For the suspend module: a suspend parks IO with no timeout and cannot finish while one leg IO is stuck, so the leg deadline is a precondition for suspend; and a suspend must stay well under the host's 30 s IO timeout or be paired with a fence.

**Evidence.**

- `lib/nvmf/tcp.c` lines 3299-3300

  ~~~
  if (tcp_req->req.data_from_pool) {
  spdk_nvmf_request_free_buffers(&tcp_req->req, group, transport);
  ~~~

- `lib/bdev/bdev.c` lines 3863-3865

  ~~~
  TAILQ_FOREACH(range, &ch->locked_ranges, tailq) {
  if (bdev_io_range_is_locked(bdev_io, range)) {
  TAILQ_INSERT_TAIL(&ch->io_locked, bdev_io, internal.ch_link);
  ~~~


### Q9-bdev-layer-rules. Which bdev-layer rules must the mirror author know (supported types, splitting, per-IO context, quiesce, memory domains)?

**Answer.** (1) Supported IO types are asked once at registration and cached; the answer cannot change when legs change. (2) The bdev layer splits reads and writes for the mirror only on limits the mirror sets (optimal_io_boundary with split_on_optimal_io_boundary, max_rw_size, segment limits); children are not atomic; unmap and write zeroes are split only by max_unmap and max_write_zeroes. (3) Every bdev IO in the process is sized for the largest per-IO context of any module. (4) spdk_bdev_quiesce() works only for the module that registered the bdev. (5) A module without get_memory_domains gets plain buffers. (6) A mirror write takes one bdev IO per leg from a per-thread cache of 256; on -ENOMEM use spdk_bdev_queue_io_wait().

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Setting the mirror's optimal_io_boundary to its region size makes every read and write touch one region, which simplifies a region log. The mirror can suspend itself with the public quiesce call to swap a leg, so the separate suspend module is not needed for mirror leg replacement, contrary to the author's example; it is needed only above bdevs owned by other modules (an lvol bdev under a namespace, or between lvstore and mirror to keep the lvstore loaded while the mirror is rebuilt).

**Evidence.**

- `lib/bdev/bdev.c` lines 8540-8541

  ~~~
  if (bdev_module_io_type_supported(bdev, io_type)) {
  bdev->io_type_supported |= (1u << (uint32_t)io_type);
  ~~~

- `lib/bdev/bdev.c` lines 3105-3106

  ~~~
  if (spdk_likely(!io_boundary && !max_segs && !max_segment_size && !max_size)) {
  return false;
  ~~~

- `lib/bdev/bdev.c` lines 2083-2084

  ~~~
  if (bdev_module->get_ctx_size && bdev_module->get_ctx_size() > max_bdev_module_size) {
  max_bdev_module_size = bdev_module->get_ctx_size();
  ~~~

- `lib/bdev/bdev.c` lines 11189-11190

  ~~~
  if (module != bdev->module) {
  SPDK_ERRLOG("Bdev does not belong to specified module.\n");
  ~~~

- `lib/bdev/bdev.c` lines 43

  ~~~
  #define SPDK_BDEV_IO_CACHE_SIZE			256
  ~~~


### Q9-lba0-and-identity. What follows from the lvstore keeping its super block at LBA 0 and its identity inside the store, for leg layout and for a clone made in the mirror?

**Answer.** The blobstore puts its super block at LBA 0 of its base, and the lvstore's name and UUID and each lvol's UUID live inside the store. Two consequences. If the mirror maps its LBA 0 straight to leg LBA 0, every single leg looks like a valid lvstore to lvol examine. And a block-level copy of a slice made under the lvstore (a dm-clone style clone inside the mirror) carries the same lvstore name and UUID and the same lvol UUIDs as its source: loading it in an SPDK process that has the source loaded fails with EEXIST, and that failure path then unloads the copy, which writes its masks and a clean flag.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** Give the mirror a header on each leg so the lvstore starts at an aligned offset; a bare leg is then never taken for a store. The mirror's one-way copy fits leg migration, where identity must stay. For a cross-pool clone of a volume it does not fit as it stands: do that above the lvstore (stock external-snapshot clone and inflate, or a copy between lvol bdevs), or plan a core lvol change that re-identifies a copied store before load. Under CSI, source and clone pools can share a CN.

**Evidence.**

- `lib/blob/blobstore.c` lines 5181-5182

  ~~~
  /* Read the super block */
  bs_sequence_read_dev(ctx->seq, ctx->super, bs_page_to_lba(bs, 0),
  ~~~

- `lib/lvol/lvol.c` lines 363-365

  ~~~
  rc = add_lvs_to_list(lvs);
  if (rc) {
  SPDK_INFOLOG(lvol, "lvolstore with name %s already exists\n", lvs->name);
  ~~~

- `lib/lvol/lvol.c` lines 317

  ~~~
  spdk_bs_unload(bs, bs_unload_with_error_cb, req);
  ~~~

- `lib/lvol/lvol.c` lines 252

  ~~~
  rc = spdk_blob_get_xattr_value(blob, "uuid", (const void **)&attr, &value_len);
  ~~~


## Advice (reader's list)

- Mirror write rule that fits these layers: send to all current legs and wait for all; on any leg error mark the range out of date for that leg, stop reads from it, make that durable, and only then acknowledge. Read out-of-sync regions from one fixed good leg and retry failed reads inside the mirror. This is dm-raid1's behaviour, so the author's reference is right.
- Build the persistent dirty-region log into the first version, with an 'unwritten' state. Three facts force it: a controller reset fails every leg on that disk node at once, a leg write above 128 KiB can land in part, and a full 1 TiB leg copy is 15 minutes at best.
- Per-leg deadline: do not use spdk_bdev_abort. Either keep bdev_nvme timeout_us at 0 and let the mirror's own poller call spdk_bdev_reset() on a late leg, or attach legs from the project's own code with spdk_bdev_nvme_create() and a short admin_timeout_ms. In both cases set transport_ack_timeout, tcp_connect_timeout_ms, bdev_retry_count 0, ctrlr_loss_timeout_sec -1 and reconnect_delay_sec of 1 or more. Test with a stopped (SIGSTOP) disk-node process, not only with a cut link.
- Attach legs through spdk_bdev_nvme_create() in the out-of-tree code anyway: it is the stock way to give the CN a fixed Host ID, which dup_host_policy on the disk node needs. No SPDK patch is required for this.
- Implement WRITE_ZEROES natively in the mirror and give UNMAP a defined result (write zeroes on the legs, or an 'unwritten' region state). Set max_unmap and max_write_zeroes. Do not advertise COPY.
- Leg layout: a mirror header on every leg, data area starting at a multiple of 128 KiB, one logical block size per mirror for life, visible size never shrinking.
- Channels: the mirror's channel creation must succeed with any leg channel missing and fetch it later; run resync on its own SPDK thread, never on the app thread; one bdev_nvme controller per disk node.
- When the mirror cannot meet its write rule, hold IO and report to the agent; do not return errors into the blobstore and do not unregister the mirror bdev. Add an explicit RPC to fail held IO once the control plane has fenced this CN.
- Put the second module to work on the disk node first: above each side, with states open, suspended and closed (closed answers with a chosen NVMe status). That replaces today's per-CN dm-linear and dm-error, gives the mirror an unambiguous 'fenced' answer, and is the natural home for a local zero-range job (today's blkdiscard --zeroout). On the CN the mirror can quiesce itself.
- Be plain with the author about the fork: the mirror and the pass-through can live out of tree, but an lvstore on top of the mirror still needs lib/blob and lvol patches for strict behaviour (status pass-through or fail-stop on a metadata write error, zero-on-allocate and the delete crash gap, a chunked recovery scan, and store re-identification if clones are made under the lvstore). 'Out-of-tree mirror, so no custom branch' does not hold as a whole.

## Risks (reader's list)

- Reactor stall: with timeout_us set and legs attached by RPC, one timed-out IO against a disk node that answers nothing spins the IO thread for up to 30 s (synchronous CSTS read), stalling every pool on that core.
- Reset blast radius: the only forced completion is controller-wide. A mirror that evicts a leg on its first error turns one slow disk node into rebuilds on every pool that uses it.
- Unmap leaves legs undefined and unequal; with an lvstore above, a partial first write to a reused cluster then returns old or leg-dependent bytes.
- Any error the mirror returns for a metadata write leaves the loaded lvstore inconsistent in memory with no fail-stop; but IO that is held has no timeout and the target cannot cancel it.
- Media errors on a disk node are invisible to the mirror (the lvol flattens them to Internal Device Error), and 'never sent' looks the same as 'disk node failed it' through the public status getter.
- Late writes: without dup_host_policy and a fixed Host ID, a write of the old association can land on a leg after the mirror has caught that leg up.
- The app thread carries all lvstore metadata IO, all RPCs, all admin queues and all controller resets; a stall there delays both first writes and deadline enforcement.
- aio disk nodes (the lab): unmap is a silent no-op by default, and with fallocate=true every unmap or write zeroes is a synchronous syscall on a reactor. Lab results will not match NVMe-backed nodes.
- A leg with a different logical block size is not rejected at lvstore load.
- A slice copied under the lvstore has its source's identity; a failed load of the copy on the same CN writes masks and a clean flag to it.

## Questions the reader could not settle

- Not measured, and decisive: write-zeroes time on the target SSDs for 1 MiB and 16 MiB; reset plus reconnect time to a healthy disk node; the reactor stall with a stopped disk-node process; how TCP_USER_TIMEOUT behaves on the lab kernel.
- Do the disk-node drives read zeros after deallocate and write 4 KiB atomically? SPDK checks neither.
- Which write rule does the author want: all in-sync legs, or a quorum? And below two in-sync legs: hold or fail?
- Where does the dirty log live (in each leg's header, or elsewhere) and what region size, given lvstore clusters of 1 to 4 MiB and 128 KiB commands?
- Is reading bdev_io->internal.status acceptable in the out-of-tree module, or should the fork add a public accessor (and one for the do-not-retry bit)?
- Is the cross-pool clone meant to copy a volume (above the lvstore) or whole slices (under it)? The answer decides whether the mirror needs clone features at all beyond leg migration.
- I read the reset and disconnect paths and found no synchronous wait on the peer, but I did not trace every step of the reconnect state machine; option (a) for the deadline needs a fault-injection test before it is relied on.
- The local kernel tree is linux-7.3, not 7.0; I used it for block/fops.c, dm-raid1.c and md-llbitmap.c only.
