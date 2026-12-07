# Re-check: lvol and blobstore write path claims

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 2: adversarial re-check of round 1 claims against SPDK 26.09 source |
| Produced | 2026-12-04, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-verify-wf_0ad4a0ba-950.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

Verdict words: `confirmed` = the code establishes the claim as worded; `partly_correct` = true in part, the correction says what is wrong or missing; `refuted` = the code shows otherwise; `cannot_tell` = could not be established either way. A second, independent reader produced each verdict by reading the code again and trying to refute the claim.

## Verdicts

### L1.1: partly_correct (confidence high)

**Claim as tested.** For a write to an unallocated cluster of a thin-provisioned blob/lvol, the user's data write is submitted to the device only after the allocation metadata (the extent page, and where needed the blob's metadata pages) has been written; there is no timer-driven or batched commit of allocations. So the write that triggers an allocation is never acknowledged before its mapping is on the device. Pointers: lib/blob/blobstore.c:2890-3000 (bs_allocate_and_copy_cluster and its completions), 2680-2760 (blob_insert_cluster_cpl and what runs the queued user op), 9080-9180 (blob_insert_cluster_msg and friends).

**Correction or qualification.** True when the metadata writes succeed: the queued write is run only from the completion of the extent-page write (and, for a new extent page, of the blob-metadata sync that follows), and nothing is timer-driven; syncs queued behind a running sync share the next one but still wait for it. 'Never' does not hold on error paths: blob_insert_new_ep_cb ignores a failed write of a new extent page, so if the following sync succeeds the write is executed and acknowledged with no extent page on the device; and a failed sync reports its error only to its first waiter (the callback is hard-coded to 0), so coalesced waiters proceed as if it had succeeded. 'Written' means the write completed; nothing is flushed.

**Evidence.**

- `spdk-26.09/lib/blob/blobstore.c` lines 2974-2975

  ~~~
  /* Queue the user op to block other incoming operations */
  TAILQ_INSERT_TAIL(&ch->need_cluster_alloc, op, link);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 9143-9144

  ~~~
  blob_write_extent_page(ctx->blob, *extent_page, ctx->cluster_num, ctx->page,
  			       blob_op_cluster_msg_cb, ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2696-2698

  ~~~
  if (bserrno == 0) {
  	bs_user_op_execute(op);
  } else {
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 8987

  ~~~
  blob_insert_new_ep_cb(void *arg, int bserrno)
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 8993-8995

  ~~~
  *extent_page = ctx->extent_page;
  ctx->blob->state = SPDK_BLOB_STATE_DIRTY;
  blob_sync_md(ctx->blob, blob_op_cluster_msg_cb, ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 1888-1889

  ~~~
  /* Call user callback */
  ctx->cb_fn(ctx->seq, ctx->cb_arg, 0);
  ~~~

- `spdk-26.09/lib/blob/request.c` lines 61, 68

  ~~~
  int bserrno = set->bserrno;
  bs_call_cpl(&cpl, bserrno);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2652-2654

  ~~~
  if (!TAILQ_EMPTY(&blob->persists_to_complete)) {
  	TAILQ_INSERT_TAIL(&blob->pending_persists, ctx, link);
  	return;
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2896, 2900

  ~~~
  if (!TAILQ_EMPTY(&ch->need_cluster_alloc)) {
  TAILQ_INSERT_TAIL(&ch->need_cluster_alloc, op, link);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 8933-8936

  ~~~
  TAILQ_INSERT_TAIL(&blob->cluster_op_queue, ctx, link);
  if (!queued) {
  	ctx->msg_fn(ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 9171

  ~~~
  spdk_thread_send_msg(blob->bs->md_thread, _blob_cluster_op, ctx);
  ~~~

- `spdk-26.09/test/unit/lib/blob/blob.c/blob_ut.c` lines 4772-4773

  ~~~
  /* The write should have synced the metadata already.  Do another sync here
   * just to confirm.
  ~~~

- `spdk-26.09/doc/blob.md` lines 348-350

  ~~~
  1. Allocate a cluster.
  2. Update blob metadata.
  3. Perform the write.
  ~~~

- `spdk-26.09/lib/blob/ , spdk-26.09/lib/lvol/ , spdk-26.09/module/blob/` lines all files

  ~~~
  (case-insensitive search for poller, timer, timeout, spdk_get_ticks: no match)
  ~~~


### L1.2: confirmed (confidence high)

**Claim as tested.** There is a small window: the metadata thread sets the in-memory cluster mapping before the extent page write completes, and the IO path decides "allocated or not" from that in-memory mapping, so a second write to the same new cluster that arrives in that window is sent straight to the device and can complete before the mapping is persisted. Pointers: lib/blob/blobstore.c:9100-9115, 150-180, 3560-3585; lib/blob/blobstore.h:585-610.

**Correction or qualification.** Holds as stated. The window opens when the metadata thread inserts the mapping and closes only when all metadata writes of that allocation complete: the extent-page write, plus a rewrite of the blob's metadata when the extent page is new, plus a super-block rewrite if the blobstore was clean. It is as long as those writes take, so a slow or timing-out raid1 member stretches it. It applies on every thread, including the one that triggered the allocation, because the pending-allocation queue is consulted only for clusters that still read as unallocated. If the metadata write then fails, the second write stays acknowledged and the mapping stays in memory (see L1.5).

**Evidence.**

- `spdk-26.09/lib/blob/blobstore.c` lines 9109

  ~~~
  rc = blob_insert_cluster(ctx->blob, ctx->cluster_num, ctx->cluster);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 170-171

  ~~~
  *cluster_lba = bs_cluster_to_lba(blob->bs, cluster);
  blob->active.num_allocated_clusters++;
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 9128-9129

  ~~~
  blob_write_extent_page(ctx->blob, ctx->extent_page, ctx->cluster_num, ctx->page,
  			       blob_insert_new_ep_cb, ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 9099

  ~~~
  bs_mark_dirty(seq, blob->bs, blob_write_extent_page_ready, ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.h` lines 597

  ~~~
  lba = blob->active.clusters[io_unit >> shift];
  ~~~

- `spdk-26.09/lib/blob/blobstore.h` lines 648-650

  ~~~
  uint64_t lba = bs_blob_io_unit_to_lba(blob, io_unit);
  
  if (lba == 0) {
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 3549

  ~~~
  is_allocated = blob_calculate_lba_and_lba_count(blob, offset, length, &lba, &lba_count);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 3569, 3580

  ~~~
  if (is_allocated) {
  bs_sequence_writev_dev(seq, iov, iovcnt, lba, lba_count, rw_iov_done, NULL);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2896-2898

  ~~~
  if (!TAILQ_EMPTY(&ch->need_cluster_alloc)) {
  	/* There are already operations pending. Queue this user op
  	 * and return because it will be re-executed when the outstanding
  ~~~


### L1.3: confirmed (confidence high)

**Claim as tested.** A thin blob/lvol with no snapshot parent neither zeroes nor copies anything when it allocates a cluster: blocks of the new cluster that the write does not cover keep whatever bytes the base device holds there. Reading zeros from never-written blocks of an allocated cluster therefore depends on the cluster having been cleared earlier (clear_method unmap or write_zeroes at lvstore creation and when clusters are released) and, for unmap, on the base device returning zeros after unmap. Creating a thick lvol clears nothing. Pointers: lib/blob/blobstore.c:2960-2995, 5780-5810, 1800-1825, 2770-2785, 2350-2370; lib/blob/zeroes.c; module/blob/bdev/blob_bdev.c:250-265; doc/blob.md around 465-480.

**Correction or qualification.** Holds as stated. Limits on the clearing it depends on: (1) a whole-cluster unmap of a thin lvol releases the cluster after a device unmap only, whatever clear_method is; clear_method governs lvstore creation, lvol delete/shrink and the clean-up after a lost allocation race; (2) if the base bdev does not support UNMAP, the unmap 'clear' returns success without doing anything; (3) a failed clear at lvstore creation is not reported, because bs_init_trim_cpl ignores the status; (4) clusters released after a failed allocation are not cleared. With the default 4 MiB cluster one small write can expose almost 4 MiB of old bytes. A clone whose parent range is zeroes-backed is treated the same way.

**Evidence.**

- `spdk-26.09/lib/blob/blobstore.c` lines 2977

  ~~~
  if (blob->parent_id != SPDK_BLOBID_INVALID && !is_zeroes) {
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2988-2990

  ~~~
  } else {
  	blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster,
  					 ctx->new_extent_page, ctx->new_cluster_page, blob_insert_cluster_cpl, ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 3562-3563

  ~~~
  if (is_allocated) {
  	bs_sequence_readv_dev(seq, iov, iovcnt, lba, lba_count, rw_iov_done, NULL);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 5795-5797

  ~~~
  case BS_CLEAR_WITH_UNMAP:
  	/* Trim data clusters */
  	bs_batch_unmap_dev(batch, lba, lba_count);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 1810-1812

  ~~~
  case BLOB_CLEAR_WITH_DEFAULT:
  case BLOB_CLEAR_WITH_UNMAP:
  	bs_batch_unmap_dev(batch, lba, lba_count);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 3346-3348

  ~~~
  if (is_allocated) {
  	bs_batch_unmap_dev(batch, lba, lba_count);
  }
  ~~~

- `spdk-26.09/module/blob/bdev/blob_bdev.c` lines 258-260

  ~~~
  * If the device doesn't support unmap, immediately complete
  * the request. Blobstore does not rely on unmap zeroing
  * data.
  ~~~

- `spdk-26.09/module/blob/bdev/blob_bdev.c` lines 262

  ~~~
  cb_args->cb_fn(cb_args->channel, cb_args->cb_arg, 0);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2358-2359

  ~~~
  for (i = num_clusters; i < sz; i++) {
  	bs_allocate_cluster(blob, i, &cluster, &lfmd, true);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2781-2782

  ~~~
  * The cluster may later be re-allocated by a thick-provisioned blob for example. When
  * reading from this thick-provisioned blob before writing data, we should read zeroes.
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 5591, 5595-5596

  ~~~
  bs_init_trim_cpl(spdk_bs_sequence_t *seq, void *cb_arg, int bserrno)
  /* Write super block */
  bs_sequence_write_dev(seq, ctx->super, bs_page_to_lba(ctx->bs, 0),
  ~~~

- `spdk-26.09/lib/blob/request.c` lines 76

  ~~~
  set->bserrno = bserrno;
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2750

  ~~~
  bs_release_cluster(ctx->blob->bs, ctx->new_cluster);
  ~~~

- `spdk-26.09/doc/blob.md` lines 473

  ~~~
  If the source cluster is backed by a zeroes device, steps 2 through 4 are skipped. Alternatively, if
  ~~~

- `spdk-26.09/doc/lvol.md` lines 39-40

  ~~~
  By default when deleting lvol bdev or resizing down, allocated clusters are unmapped. Optional --clear-method
  parameter can be passed on creation to change that behavior to writing zeroes or performing no operation.
  ~~~

- `spdk-26.09/include/spdk_internal/lvolstore.h` lines 17

  ~~~
  #define SPDK_LVS_OPTS_CLUSTER_SZ (4 * 1024 * 1024)
  ~~~

- `spdk-26.09/app/spdk_nvme_identify/identify.c` lines 1451

  ~~~
  dlfeat_read_value = spdk_nvme_ns_get_dealloc_logical_block_read_value(ns);
  ~~~

- `spdk-26.09/module/bdev/raid/raid1.c` lines 228-230

  ~~~
  if (raid_bdev_channel_get_base_channel(raid_ch, i) != NULL &&
      raid1_ch->read_blocks_outstanding[i] < read_blocks_min) {
  	read_blocks_min = raid1_ch->read_blocks_outstanding[i];
  ~~~

- `spdk-26.09/test/unit/lib/blob/bs_dev_common.c` lines 344

  ~~~
  memset(&g_dev_buffer[offset], 0, length);
  ~~~

- `spdk-26.09/module/bdev/malloc/bdev_malloc.c` lines 619

  ~~~
  /* bdev_malloc_unmap is implemented with a call to mem_cpy_fill which zeroes out all of the requested bytes. */
  ~~~


### L1.4: confirmed (confidence high)

**Claim as tested.** The blobstore never issues a flush to its base device; the lvol bdev does not support the FLUSH IO type; and the NVMe-oF target completes a host Flush command with success when the namespace bdev does not support flush. Pointers: include/spdk/blob.h:220-230 (search all of lib/ and module/ for users of the flush callback); module/bdev/lvol/vbdev_lvol.c:840-862; lib/nvmf/ctrlr_bdev.c:700-715.

**Correction or qualification.** Holds as stated. Two facts sharpen it. This version advertises a volatile write cache only if some namespace bdev has write_cache set; lvol bdevs never set it and raid bdevs set 0, so a subsystem exporting lvols or a raid0 tells hosts there is no volatile cache and they normally send no Flush at all. And bdev_nvme completes a FLUSH without sending it unless enable_flush is set (default false) and the namespace reports a cache. So in the planned stack no Flush ever reaches the media. The comment 'SPDK always set volatile write cache bit to 1' above the nvmf flush handler is stale.

**Evidence.**

- `spdk-26.09/include/spdk/blob.h` lines 227-228

  ~~~
  void (*flush)(struct spdk_bs_dev *dev, struct spdk_io_channel *channel,
  	      struct spdk_bs_dev_cb_args *cb_args);
  ~~~

- `spdk-26.09/lib/blob/ , spdk-26.09/module/blob/ , spdk-26.09/lib/lvol/ , spdk-26.09/module/bdev/lvol/` lines all files

  ~~~
  (case-insensitive search for 'flush': no match; no caller of the bs_dev flush callback anywhere in lib/ or module/)
  ~~~

- `spdk-26.09/module/blob/bdev/blob_bdev.c` lines 507-508

  ~~~
  b->bs_dev.write_zeroes = bdev_blob_write_zeroes;
  b->bs_dev.unmap = bdev_blob_unmap;
  ~~~

- `spdk-26.09/test/unit/lib/blob/bs_dev_common.c` lines 420

  ~~~
  dev->flush = dev_flush;
  ~~~

- `spdk-26.09/module/bdev/lvol/vbdev_lvol.c` lines 855-858

  ~~~
  case SPDK_BDEV_IO_TYPE_SEEK_HOLE:
  	return true;
  default:
  	return false;
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr_bdev.c` lines 709-711

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH)) {
  	response->status.sct = SPDK_NVME_SCT_GENERIC;
  	response->status.sc = SPDK_NVME_SC_SUCCESS;
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 5303-5304

  ~~~
  case SPDK_NVME_OPC_FLUSH:
  	return nvmf_bdev_ctrlr_flush_cmd(bdev, desc, ch, req);
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 2228-2229, 2236

  ~~~
  if (spdk_bdev_has_write_cache(ns->bdev)) {
  	present = true;
  subsystem->vwc_present = !any_ns || present;
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr.c` lines 3487

  ~~~
  cdata->vwc.present = subsystem->vwc_present ? 1 : 0;
  ~~~

- `spdk-26.09/module/bdev/raid/bdev_raid.c` lines 1634

  ~~~
  raid_bdev_gen->write_cache = 0;
  ~~~

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 3441-3443

  ~~~
  /* No need to send flush if Volatile Write Cache is disabled */
  if (!bdev->write_cache || !g_opts.enable_flush) {
  	bdev_nvme_io_complete(nbdev_io, 0);
  ~~~

- `spdk-26.09/module/bdev/nvme/bdev_nvme.c` lines 299

  ~~~
  .enable_flush = false,
  ~~~

- `spdk-26.09/lib/nvmf/ctrlr_bdev.c` lines 705-707

  ~~~
  /* As for NVMeoF controller, SPDK always set volatile write
   * cache bit to 1, return success for those block devices
   * which can't support FLUSH command.
  ~~~


### L1.5: confirmed (confidence high)

**Claim as tested.** When a metadata write fails in the allocation path, the in-memory state is not rolled back fully (the in-memory mapping stays while the cluster bit is released), an error from writing a new extent page is ignored by the next step, and there is no fail-stop or read-only mode for the blobstore after metadata write errors. Pointers: lib/blob/blobstore.c:2740-2760, 8980-9000, 9020-9032.

**Correction or qualification.** Holds as stated. Consequences: any retry or later write to that cluster goes straight to a cluster the allocator now treats as free and may give to another blob (-ENOMEM is passed up as NOMEM, which the bdev layer retries by itself); the next successful write of that extent page serializes the stale mapping from memory; every write queued behind the failed allocation on that channel is failed too. If a new extent page fails to write and the following sync succeeds, blob metadata points at an unwritten page: opening the blob then fails with -EINVAL, and after a dirty shutdown the whole blobstore load fails with -EILSEQ. The unmap path likewise releases the cluster bit even when its extent-page write failed.

**Evidence.**

- `spdk-26.09/lib/blob/blobstore.c` lines 2750-2752

  ~~~
  bs_release_cluster(ctx->blob->bs, ctx->new_cluster);
  if (ctx->new_extent_page != 0) {
  	bs_release_md_page(ctx->blob->bs, ctx->new_extent_page);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2814, 2817

  ~~~
  blob_insert_cluster_revert(ctx);
  bs_sequence_finish(ctx->seq, bserrno);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 170, 9188

  ~~~
  *cluster_lba = bs_cluster_to_lba(blob->bs, cluster);
  ctx->blob->active.clusters[ctx->cluster_num] = 0;   (the only reset on the I/O path, in the unmap handler blob_free_cluster_msg)
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 8987, 8993, 8995

  ~~~
  blob_insert_new_ep_cb(void *arg, int bserrno)
  *extent_page = ctx->extent_page;
  blob_sync_md(ctx->blob, blob_op_cluster_msg_cb, ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 1283-1285

  ~~~
  for (i = start_cluster_idx; i < blob->active.num_clusters; i++) {
  	lba = blob->active.clusters[i];
  	desc_extent->cluster_idx[extent_idx++] = lba / lba_per_cluster;
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2691, 2699

  ~~~
  TAILQ_SWAP(&set->channel->need_cluster_alloc, &requests, spdk_bs_request_set, link);
  bs_user_op_abort(op, bserrno);
  ~~~

- `spdk-26.09/module/bdev/lvol/vbdev_lvol.c` lines 868-870

  ~~~
  if (bserrno != 0) {
  	if (bserrno == -ENOMEM) {
  		status = SPDK_BDEV_IO_STATUS_NOMEM;
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 1607-1609

  ~~~
  crc = blob_md_page_calc_crc(page);
  if (crc != page->crc) {
  	blob_load_final(ctx, -EINVAL);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 4862-4864

  ~~~
  if (bs_load_cur_extent_page_valid(&ctx->extent_pages[i]) != true) {
  	spdk_free(ctx->extent_pages);
  	bs_load_ctx_fail(ctx, -EILSEQ);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 9027-9028, 9011

  ~~~
  if (bserrno != 0 || ctx->blob->bs->clean == 0) {
  	blob_free_cluster_msg_cb(ctx, bserrno);
  bs_release_cluster(ctx->blob->bs, ctx->cluster);
  ~~~

- `spdk-26.09/lib/blob/blobstore.h` lines 196

  ~~~
  bool				clean;   (the only state flag in struct spdk_blob_store, lines 158-208; no error, failed or read-only field)
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 1888-1889

  ~~~
  /* Call user callback */
  ctx->cb_fn(ctx->seq, ctx->cb_arg, 0);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2424-2427

  ~~~
  page_num = spdk_bit_array_find_first_clear(bs->used_md_pages, page_num);
  if (page_num == UINT32_MAX) {
  	blob_persist_complete(seq, ctx, -ENOMEM);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2449-2450

  ~~~
  blob->state = SPDK_BLOB_STATE_CLEAN;
  blob_persist_write_page_chain(seq, ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2635-2636

  ~~~
  if (blob->state == SPDK_BLOB_STATE_CLEAN && TAILQ_EMPTY(&blob->persists_to_complete)) {
  	cb_fn(seq, cb_arg, 0);
  ~~~

- `spdk-26.09/lib/blob/request.c` lines 326-328

  ~~~
  if (set->u.batch.cb_fn) {
  	set->cb_args.cb_fn = bs_sequence_completion;
  	set->u.batch.cb_fn((spdk_bs_sequence_t *)set, set->u.batch.cb_arg, bserrno);
  ~~~

- `spdk-26.09/test/unit/lib/blob/blob.c/blob_ut.c` lines 2882, 3433, 3675, 7032, 7107, 7214

  ~~~
  dev_set_power_failure_thresholds(thresholds);   (all failure injections: load, unload/close, destroy, md sync, snapshot delete/create; none in a cluster-allocation test)
  ~~~


## Other findings of this reader

- No layer of the planned stack ever sends Flush to the media, and hosts are told there is no volatile write cache: the NVMe-oF target sets VWC only when a namespace bdev has write_cache, lvol bdevs never set it, raid bdevs set 0, and bdev_nvme drops FLUSH unless enable_flush is turned on (default off). Durability of acknowledged data and of lvol allocation metadata therefore rests entirely on power-loss protection in the physical drives. (Code: L1.4 evidence.)
- Blobstore error reporting for metadata writes is weaker than L1.5 says: blob_persist_complete_cb always calls back with 0 and the error travels only in the first waiter's request set, so syncs coalesced behind it, and non-I/O failures such as 'no free metadata page', report success; bs_batch_completion passes on only the last operation's status and the next sequence operation overwrites the saved error, so a failed metadata chain-page write can be hidden by a successful root-page write; after a failed chain write the blob stays CLEAN, so a repeated sync writes nothing. (Code: L1.5 evidence.)
- Thin allocation is synchronous and serialized: one allocation in flight per I/O thread per lvstore, with every other first-touch write on that thread (any lvol) queued behind it; all allocations go through the lvstore's single metadata thread, one at a time per extent page. Each costs at least one metadata-page write (4 KiB by default) to the base device, and the first cluster in each 512-cluster range (2 GiB at the default 4 MiB cluster) also rewrites the blob's metadata. Over a raid1 of remote members that is at least one network round trip per newly touched cluster. (Code: L1.1 evidence.)
- What a never-written block returns is not controlled anywhere: the NVMe driver exposes the deallocate read value, but its only caller is the identify tool; bdev_nvme, nvmf, raid, lvol and blobstore never consult it. raid1 sends each read to the member with the fewest outstanding reads, so members that differ in unmapped or never-written blocks can return different bytes for the same block. The unit-test device and the malloc bdev used by test/lvol both zero on unmap, so a non-zeroing base device is never exercised. (Code: L1.3 evidence.)
- The allocation error path has no test coverage in the tree: the blobstore unit tests inject device failures only into load, close/unload, destroy, metadata sync and snapshot create/delete, and no script under spdk-26.09/test/lvol uses an error-injection bdev.
- Only offset, length, buffers and memory-domain pointers pass through the lvol layer (lvol_write, spdk-26.09/module/bdev/lvol/vbdev_lvol.c:941-956; blob_ext_io_opts_to_bdev_opts, spdk-26.09/module/blob/bdev/blob_bdev.c:175-182); the bdev layer splits lvol I/O at cluster boundaries (vbdev_lvol.c:1196-1197), and a write that needs an allocation is parked and re-submitted afterwards. A per-command ticket or completion counter cannot travel through an lvol; it has to be handled above it.
