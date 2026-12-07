# SPDK blobstore and lvol: thin provisioning as a replacement for dm-thin

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 1: SPDK 26.09 source facts |
| Produced | 2026-12-03, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-facts-wf_9b17ca65-5e3.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |
| Note | The plan under review then still had several active cntlrs (multi-active). SPDK paths are relative to the SPDK 26.09.0 tree. |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The reader's summary

Thin lvols remove most of dnv's one-second commit window: on a first write the extent page (and, once per 512 clusters, the blob metadata) is written before the data write is even submitted. Three facts blunt this. No layer flushes: the blobstore never sends a flush, the lvol bdev does not support FLUSH and the target answers success, so the stack is durable only on disks without a volatile write cache. A small window remains for a second write to a cluster whose mapping is still being written. And nothing zeroes a cluster at allocation: a partial first write exposes whatever the legs hold, which breaks dnv's "unwritten blocks read zeros" promise and its unsynced-mirror assumption unless the blobstore is changed.

Other facts the plan must absorb. There is no on-disk owner record, and auto-examine loads and writes any lvstore it sees. An unclean load scans the whole metadata region with serial 4 KiB reads, one per cluster by default. Growth is capped by a reserve fixed at creation (a few percent by default). There is no separate metadata device and no "add a data group". A metadata write error leaves memory inconsistent with no fail mode. All allocation metadata work runs on the app thread. An lvol bdev cannot be both a namespace and a raid member. Nothing was built or run; times are computed, not measured.

## Findings

### Q1a. Thin allocation path for a write to an unallocated cluster: which thread allocates, which metadata is written, and is the write completed only after that metadata is on the device?

**Answer.** The IO thread claims a cluster bit in memory under a spinlock and sends a message to the metadata thread. That thread inserts the mapping and rewrites the blob's 4 KiB extent page in place. If that 512-cluster range had no extent page yet, it writes a new one and then rewrites the blob's metadata chain. On the first metadata change after a clean load it first rewrites the super block with clean=0. Only after these writes complete is the triggering write (and the writes queued behind it on that thread) submitted to the device. No timer, no batched commit. The used-cluster and used-page bitmaps are not written at allocation, only at clean unload and at the end of recovery.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan. The write that triggers an allocation is never acknowledged before its mapping is on the device, which removes dm-thin's commit window for that write. No work.

**Evidence.**

- `lib/blob/blobstore.c` lines 2948-2951

  ~~~
  rc = bs_allocate_cluster(blob, cluster_number, &ctx->new_cluster, &ctx->new_extent_page,
  ~~~

- `lib/blob/blobstore.c` lines 9171

  ~~~
  spdk_thread_send_msg(blob->bs->md_thread, _blob_cluster_op, ctx);
  ~~~

- `lib/blob/blobstore.c` lines 9141-9144

  ~~~
  * Every cluster allocation, requires just an update of single extent page. */
  ~~~

- `lib/blob/blobstore.c` lines 9099

  ~~~
  bs_mark_dirty(seq, blob->bs, blob_write_extent_page_ready, ctx);
  ~~~

- `lib/blob/blobstore.c` lines 2693-2700

  ~~~
  bs_user_op_execute(op);
  ~~~


### Q1b. Is there any window in which an acknowledged write depends on allocation metadata that is not yet written?

**Answer.** Yes, a small one. The metadata thread sets the in-memory mapping before it submits the extent page write, and the IO path routes by that in-memory array. A second write to the same new cluster that arrives in between is treated as a write to an allocated cluster: it goes straight to the device and can complete before the extent page write does. A crash then loses the mapping and that acknowledged write. Nothing on the IO path checks for an insert in flight. The window is the flight time of one 4 KiB metadata write, several for a new extent page. I did not run it, and the unit tests have no case for it.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Adds work if dnv wants 'acknowledged means durable' strictly: a small blobstore change (hold writes to a cluster until its insert has persisted) and a crash-injection test. Without it the exposure is far smaller than dm-thin's one second, but a host cannot close it with a flush.

**Evidence.**

- `lib/blob/blobstore.c` lines 9109

  ~~~
  rc = blob_insert_cluster(ctx->blob, ctx->cluster_num, ctx->cluster);
  ~~~

- `lib/blob/blobstore.c` lines 160-173

  ~~~
  *cluster_lba = bs_cluster_to_lba(blob->bs, cluster);
  ~~~

- `lib/blob/blobstore.h` lines 587-606

  ~~~
  lba = blob->active.clusters[io_unit >> shift];
  ~~~

- `lib/blob/blobstore.c` lines 3569-3580

  ~~~
  bs_sequence_writev_dev(seq, iov, iovcnt, lba, lba_count, rw_iov_done, NULL);
  ~~~


### Q1c. Does the blobstore ever flush the base device? What does a FLUSH on an lvol bdev do? What follows if the base device has a volatile write cache?

**Answer.** The blobstore never flushes. spdk_bs_dev declares a flush callback, but nothing in lib/ or module/ sets or calls it. The lvol bdev does not support FLUSH, and the NVMe-oF target then answers a host Flush with success and does nothing. A raid bdev supports FLUSH only if all members do, so a raid0 over lvols does not; bdev_nvme drops FLUSH unless enable_flush is set (default off). Lvol and raid bdevs report no write cache, so hosts are told there is none. Everywhere, a completed write is taken as durable. With a volatile cache on a DN disk, a power loss can lose acknowledged writes and undo the metadata-before-data order.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Blocks the plan on disks with a volatile write cache. Either require power-loss-protected disks (or caches off) on every DN, or add flush through vbdev_lvol, blob_bdev and the blobstore and enable it in bdev_nvme: moderate work across four layers. dnv's present flush-based durability does not carry over.

**Evidence.**

- `include/spdk/blob.h` lines 227

  ~~~
  void (*flush)(struct spdk_bs_dev *dev, struct spdk_io_channel *channel,
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 842-860

  ~~~
  default:
  return false;
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 705-713

  ~~~
  /* As for NVMeoF controller, SPDK always set volatile write
  * cache bit to 1, return success for those block devices
  * which can't support FLUSH command.
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1028-1036

  ~~~
  if (spdk_bdev_io_type_supported(spdk_bdev_desc_get_bdev(base_info->desc), io_type) == false) {
  return false;
  ~~~

- `module/bdev/nvme/bdev_nvme.c` lines 3440-3445

  ~~~
  /* No need to send flush if Volatile Write Cache is disabled */
  if (!bdev->write_cache || !g_opts.enable_flush) {
  ~~~


### Q2a. When a thin lvol allocates a cluster and the write covers only part of it, what do the other blocks read? Is the cluster zeroed at allocation, cleared earlier, or copied from a zeroes device? What are the defaults?

**Answer.** They read whatever the base device holds in that cluster. A thin lvol with no snapshot parent copies nothing and zeroes nothing at allocation; the zeroes device only answers reads of unallocated clusters. The blobstore relies on free clusters having been cleared earlier: at lvstore creation (metadata region always zero-written; data region by clear_method, default unmap; write_zeroes and none exist) and when clusters are released by lvol delete or shrink (lvol clear_method, default unmap). Clusters released by a host unmap are always cleared with unmap, whatever the lvol's clear_method. Thick lvols are not cleared at creation, and growing an lvstore does not clear the added region.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Contradicts the idea that a thin lvol can stand in for dm-thin unchanged. dnv's promise rests on dm-thin zeroing a block before a partial first write; SPDK has no such step. See Q2b for the work.

**Evidence.**

- `lib/blob/blobstore.c` lines 2977-2991

  ~~~
  if (blob->parent_id != SPDK_BLOBID_INVALID && !is_zeroes) {
  ~~~

- `doc/blob.md` lines 473

  ~~~
  If the source cluster is backed by a zeroes device, steps 2 through 4 are skipped.
  ~~~

- `lib/blob/blobstore.c` lines 5789-5806

  ~~~
  case BS_CLEAR_WITH_UNMAP:
  /* Trim data clusters */
  bs_batch_unmap_dev(batch, lba, lba_count);
  ~~~

- `lib/blob/blobstore.c` lines 1805-1821

  ~~~
  case BLOB_CLEAR_WITH_DEFAULT:
  case BLOB_CLEAR_WITH_UNMAP:
  bs_batch_unmap_dev(batch, lba, lba_count);
  ~~~

- `lib/blob/blobstore.c` lines 2777-2783

  ~~~
  * The cluster may later be re-allocated by a thick-provisioned blob for example. When
  * reading from this thick-provisioned blob before writing data, we should read zeroes.
  ~~~


### Q2b. What if the base bdev's unmap does not guarantee zeros (a raid1 over remote namespaces backed by thick lvols)? Can a tenant read another pool's old bytes?

**Answer.** Then nothing makes them zeros. An unmap from the CN ends, on the DN, as an unmap of the raw disk range under the thick lvol; a thick lvol releases nothing. Where a blobstore's base bdev has no unmap, the request is completed as success with nothing done. A DN lvstore hands out the lowest free cluster first, does not clear a thick lvol at creation, and on delete removes the lvol's metadata before it clears its clusters, so a crash in between leaves free clusters uncleared. So a partial first write on the CN can expose another volume's or another pool's old bytes, and, if the raid1 members were never made identical, different bytes on different reads.

**Basis:** `inferred_from_source`. **Confidence:** high.

**What it means for the plan.** Blocks dnv's promise and its unsynced-mirror assumption until one of these is done: add zero-on-allocate to the blobstore (a small patch, but each first write then costs a cluster-sized zero write to three legs, emulated with real writes on raid), or prove every DN disk reads zeros after deallocate and close the delete crash gap. write_zeroes clear methods alone do not cover host-unmap frees.

**Evidence.**

- `module/blob/bdev/blob_bdev.c` lines 256-262

  ~~~
  * If the device doesn't support unmap, immediately complete
  * the request. Blobstore does not rely on unmap zeroing
  * data.
  ~~~

- `lib/blob/blobstore.c` lines 3346-3348

  ~~~
  if (is_allocated) {
  bs_batch_unmap_dev(batch, lba, lba_count);
  ~~~

- `lib/util/bit_array.c` lines 434-447

  ~~~
  uint32_t bit_index = pool->lowest_free_bit;
  ~~~

- `lib/blob/blobstore.c` lines 2355-2367

  ~~~
  for (i = num_clusters; i < sz; i++) {
  bs_allocate_cluster(blob, i, &cluster, &lfmd, true);
  ~~~

- `lib/blob/blobstore.c` lines 2150-2151

  ~~~
  /* Move on to clearing clusters */
  blob_persist_clear_clusters(seq, ctx);
  ~~~


### Q3. Unmap on a thin lvol: granularity, do clusters go back to the lvstore, is metadata persisted before completion, what do partial ranges read afterwards, is the unmap passed down?

**Answer.** Only whole clusters are released, and only on a thin lvol without a snapshot parent. Order: unmap the range on the base device; then the metadata thread clears the mapping and rewrites the extent page in place; then the cluster goes back to the lvstore; then the host's unmap completes. A released cluster reads zeros. A sub-cluster range, or any range of a thick lvol or a clone, is only passed down as an unmap of the allocated blocks and then reads whatever the base returns: the old data if the base has no unmap. The unmap is passed to the base bdev in both cases when it supports unmap. Large unmaps run one cluster at a time.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Mostly supports the plan: whole-block granularity like dm-thin (4 MiB by default against dnv's 1 MiB default). Minor work: there is no switch like dm-thin's no_discard_passdown, and a large discard costs two device round trips per cluster in series.

**Evidence.**

- `lib/blob/blobstore.c` lines 3284-3287

  ~~~
  if (spdk_blob_is_thin_provisioned(blob) && is_allocated &&
  (!blob->locked_operation_in_progress) &&
  blob_backed_with_zeroes_dev(blob) &&
  ~~~

- `lib/blob/blobstore.c` lines 3306-3312

  ~~~
  * 2. Once the unmap completes (to avoid any races with incoming writes that may claim the
  * cluster), update and sync metadata freeing the cluster
  * 3. Once metadata update is done, complete the user unmap request
  ~~~

- `lib/blob/blobstore.c` lines 9203-9209

  ~~~
  blob_write_extent_page(ctx->blob, *extent_page, ctx->cluster_num, ctx->page,
  blob_free_cluster_update_ep_cb, ctx);
  ~~~

- `lib/blob/blobstore.c` lines 9005-9012

  ~~~
  spdk_spin_lock(&ctx->blob->bs->used_lock);
  bs_release_cluster(ctx->blob->bs, ctx->cluster);
  ~~~


### Q4a. What is the recovery procedure when the lvstore was not shut down cleanly, and what does its cost depend on?

**Answer.** Load runs recovery whenever the super block is not marked clean, which is the state of any store that changed metadata and was not unloaded. Recovery reads every page of the metadata region not yet claimed by a chain, one 4 KiB read at a time in series; follows each valid blob chain; reads that blob's extent pages; rebuilds the three bitmaps; writes them to disk; then opens every blob. The cost depends on the size of the metadata region (default one page per cluster), not on how much is allocated: 262,144 serial reads for a 1 TiB store at 4 MiB clusters, about a million at 1 MiB, ten times more with room reserved for 10x growth. Not measured.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work and sets a floor on failover time: every takeover of a dead CN's slice is an unclean load over the network. Measure it. Levers: a lower num_md_pages_per_cluster_ratio (which also cuts growth room), or change the scan to read the region in large chunks (a contained change in blobstore.c).

**Evidence.**

- `lib/blob/blobstore.c` lines 5074-5078

  ~~~
  if (ctx->super->used_blobid_mask_len == 0 || ctx->super->clean == 0 || ctx->force_recover) {
  bs_recover(ctx);
  ~~~

- `lib/blob/blobstore.c` lines 4826-4832

  ~~~
  do {
  ctx->page_index++;
  } while (spdk_bit_array_get(ctx->bs->used_md_pages, ctx->page_index) == true);
  ~~~

- `lib/blob/blobstore.c` lines 4955-4965

  ~~~
  bs_sequence_read_dev(ctx->seq, ctx->page, lba,
  bs_byte_to_lba(ctx->bs, ctx->super->md_page_size),
  bs_load_replay_md_cpl, ctx);
  ~~~

- `lib/blob/blobstore.c` lines 5650-5660

  ~~~
  bs->md_len = bs->total_clusters;
  ~~~

- `lib/blob/blobstore.c` lines 4812-4816

  ~~~
  bs_write_used_md(ctx->seq, ctx, bs_load_write_used_pages_cpl);
  ~~~


### Q4b. Is a torn metadata page write detected (crc)? What is the ordering between extent page and blob metadata updates?

**Answer.** Every metadata page and the super block carry a CRC-32C, checked at blob open and in recovery. Updates are in place, with no journal. An existing extent page is overwritten by one page write. For a new extent page the order is: extent page, the chain's other pages to fresh locations, the root page in place, then zeroing of old pages; a crash before the root write leaves orphans that recovery ignores. A torn page is detected but not repaired: a bad root page makes recovery skip that blob without an error, a bad extent page fails the blob open or the whole recovery, a bad super block makes the lvstore 'not found'. The design needs atomic page writes.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds a hardware requirement and a risk. Every DN disk, and the whole chain under the lvstore, must write a 4 KiB page atomically. One torn extent page loses up to 512 mappings (2 GiB at 4 MiB clusters) and can stop a slice from loading. No SPDK work, but there is no repair tool to fall back on.

**Evidence.**

- `lib/blob/blobstore.c` lines 1435-1446

  ~~~
  crc = spdk_crc32c_update(page, SPDK_BS_PAGE_SIZE - 4, crc);
  ~~~

- `doc/blob.md` lines 290-292

  ~~~
  form a linked list. The first page in the list will be written in place on update, while all other pages will
  be written to fresh locations. This requires the backing device to support an atomic write size greater than
  or equal to the page size to guarantee that the operation is atomic. See the section on atomicity for details.
  ~~~

- `lib/blob/blobstore.c` lines 4862-4865

  ~~~
  if (bs_load_cur_extent_page_valid(&ctx->extent_pages[i]) != true) {
  spdk_free(ctx->extent_pages);
  bs_load_ctx_fail(ctx, -EILSEQ);
  ~~~

- `lib/blob/blobstore.c` lines 2248-2250

  ~~~
  /* This starts at 1. The root page is not written until
  * all of the others are finished
  ~~~

- `lib/blob/blobstore.c` lines 9054-9056

  ~~~
  bs_sequence_write_dev(seq, ctx->page, bs_md_page_to_lba(ctx->bs, ctx->extent),
  ~~~


### Q4c. Can a crash lose an allocation whose write was acknowledged?

**Answer.** Not for the write that triggered the allocation, provided a completed write is durable and page writes are atomic: its data is not submitted until the mapping is on the device. Three exceptions follow from the code. One: other writes to the same cluster in the window of Q1b. Two: disks with a volatile write cache, since no flush is ever sent. Three: raid1 members that hold different versions of a metadata page after the owner died mid-write. Each version has a valid CRC; the blobstore reads one member and never writes back what it read, so a later load can see the other version. Whether SPDK raid1 leaves members different is outside my area.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Supports the plan's main durability aim, with conditions. Adds work: decide how a slice's metadata region is made identical on all legs at takeover (a raid resync of that small region, or a read-and-rewrite pass added to recovery). Depends on the raid1 findings.

**Evidence.**

- `lib/blob/blobstore.c` lines 2682-2705

  ~~~
  bs_user_op_execute(op);
  ~~~

- `doc/blob.md` lines 23

  ~~~
  Blobstore is a persistent, power-fail safe block allocator designed to be used as the local storage system
  ~~~

- `doc/blob.md` lines 47-48

  ~~~
  The SSD must be able to perform atomic reads and writes of
  ~~~


### Q5a. How is the metadata region sized at creation (num_md_pages, num_md_pages_per_cluster_ratio)? What are the default and minimum cluster sizes for an lvstore?

**Answer.** The blobstore reserves md_len 4 KiB metadata pages at the front of the device, by default one per cluster. The lvol layer passes ratio x clusters / 100, with num_md_pages_per_cluster_ratio defaulting to 100: the same. Before them sit the super block and three bitmaps; the used-cluster bitmap gets a reserve sized from md_len. Metadata takes about 4 KiB per cluster: 0.1 % of the device at 4 MiB clusters, 0.4 % at 1 MiB, 6 % at 64 KiB. The default lvstore cluster is 4 MiB (raw blobstore: 1 MiB). The minimum is a multiple of 4 KiB, at least the metadata page size and a multiple of the block size: 4 KiB in principle. The maximum is below 4 GiB.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Neutral; adds a design choice. dnv's pool block (64 KiB to 1 GiB, default 1 MiB) maps onto the cluster size, but small clusters cost metadata space, RAM and recovery time, and the ratio must be chosen at creation because it also fixes growth room.

**Evidence.**

- `lib/lvol/lvol.c` lines 670

  ~~~
  bs_opts->num_md_pages = (o->num_md_pages_per_cluster_ratio * total_clusters) / 100;
  ~~~

- `lib/lvol/lvol.c` lines 619-621

  ~~~
  o->cluster_sz = SPDK_LVS_OPTS_CLUSTER_SZ;
  o->clear_method = LVS_CLEAR_WITH_UNMAP;
  o->num_md_pages_per_cluster_ratio = 100;
  ~~~

- `include/spdk_internal/lvolstore.h` lines 17

  ~~~
  #define SPDK_LVS_OPTS_CLUSTER_SZ (4 * 1024 * 1024)
  ~~~

- `lib/blob/blobstore.c` lines 3930-3934

  ~~~
  if ((opts->cluster_sz % SPDK_BS_PAGE_SIZE) != 0) {
  ~~~

- `lib/blob/blobstore.c` lines 4006-4011

  ~~~
  if (opts->cluster_sz < md_page_size) {
  ~~~


### Q5b. Limits on clusters and blobs, RAM per open blob, maximum lvstore size.

**Answer.** Cluster numbers are 32 bit: at most 2^32 clusters, 16 PiB at 4 MiB. Blobs number at most md_len (a blob id is its root page index); each needs one page plus one extent page per 512-cluster range with an allocation; when pages run out, writes fail with ENOSPC. RAM per open blob is 16 bytes per cluster of its logical size, allocated or not (two full arrays): 4 MiB per TiB at 4 MiB clusters, 16 MiB at 1 MiB, 256 MiB at 64 KiB. All lvols are open after load; nothing is paged. One latent bug, from C integer rules and not run: lvol multiplies ratio by cluster count in 32 bits, which wraps above 164 TiB at 4 MiB and ratio 100, sooner with a larger ratio or smaller clusters.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan at dnv's sizes. Adds sizing rules: RAM on a CN grows with the over-provisioned logical size times 16 bytes per cluster, so very small clusters are costly; keep ratio x clusters under 2^32 or fix the multiplication (one line).

**Evidence.**

- `lib/blob/blobstore.h` lines 333-341

  ~~~
  uint32_t	cluster_idx[0];
  ~~~

- `lib/blob/blobstore.h` lines 575-582

  ~~~
  if (page_idx > UINT32_MAX) {
  return SPDK_BLOBID_INVALID;
  ~~~

- `lib/blob/blobstore.c` lines 594-602

  ~~~
  clusters = calloc(blob->active.num_clusters, sizeof(*blob->active.clusters));
  ~~~

- `lib/lvol/lvol.c` lines 663-670

  ~~~
  setup_lvs_opts(struct spdk_bs_opts *bs_opts, struct spdk_lvs_opts *o, uint32_t total_clusters,
  ~~~

- `lib/blob/blobstore.c` lines 198-204

  ~~~
  /* No more free md pages. Cannot satisfy the request */
  ~~~


### Q6. bdev_lvol_grow_lvstore and the spdk_bs_grow functions: preconditions, online or offline, and does the metadata region or the used-cluster mask reserved at creation limit growth?

**Answer.** bdev_lvol_grow_lvstore works online: the lvstore stays loaded, lvols open, IO running. The base bdev must already be larger; a resize event from the base is not acted on, the RPC must be called. It writes the super block with the new size and swaps the in-memory bitmap; the added region is not cleared; shrinking is impossible. The offline variant has no RPC, refuses an unclean store and silently skips when there is no room. The limit is the used-cluster bitmap reserve fixed at creation, reported as max_growable_size. With the default ratio a 1 TiB store at 4 MiB can reach 1.125 TiB, a 500 GiB store 512 GiB. Real growth needs a larger ratio at creation (200 gives 2x). The metadata region never grows.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work. Growth room must be decided at pool creation and paid for in metadata space and recovery time; the agent must call the RPC after the legs and the raid1 have grown; the new region needs clearing (see Q2). A slice cannot grow without limit as with dm-thin.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 1011-1012

  ~~~
  spdk_bdev_update_bs_blockcnt(lvs->bs_dev);
  spdk_lvs_grow_live(lvs, rpc_bdev_lvol_grow_lvstore_cb, request);
  ~~~

- `lib/blob/blobstore.c` lines 10079-10085

  ~~~
  used_cluster_mask_len > max_used_cluster_mask) {
  ~~~

- `lib/blob/blobstore.c` lines 6188-6204

  ~~~
  /* Calculate maximum number of pages reserved for used_cluster_mask,
  * This is immutable.
  */
  ~~~

- `lib/blob/blobstore.c` lines 9849-9852

  ~~~
  Can not grow an unclean blobstore, please load it normally to clean it.
  ~~~

- `doc/jsonrpc.md.jinja2` lines 7643-7645

  ~~~
  wanting to support future growth. For example,
  num_md_pages_per_cluster_ratio = 200 would support future 2x growth of
  the logical volume store, and would result in 0.2% of the underlying
  ~~~


### Q7a. Is there any on-disk lock, lease or owner record that stops two SPDK processes from loading the same lvstore? What does the load do when the super block is not marked clean?

**Answer.** No. The super block holds geometry, a clean flag and a CRC; no owner, host id, lease or generation. The only exclusion is the bdev claim inside one SPDK process, and it is taken after the load. An unclean super block does not stop a load: it triggers recovery, which rewrites the bitmaps and may repair or delete blobs, and the store then serves. clean=0 is also the normal state of a store in use, so a second process cannot tell a crashed store from a live one. Two loaders would allocate from separate in-memory bitmaps and overwrite the same extent pages in place: corruption with no error.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds required work: one owner per slice lvstore must be enforced outside the lvstore, by fencing the old owner at the DNs before the new owner loads. An owner or epoch field in the super block would be an on-disk format change in SPDK; without it there is no second line of defence.

**Evidence.**

- `lib/blob/blobstore.h` lines 411-441

  ~~~
  uint32_t	clean; /* If there was a clean shutdown, this is 1. */
  ~~~

- `module/blob/bdev/blob_bdev.c` lines 338-355

  ~~~
  claim_type = blob_bdev->write ? SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE :
  SPDK_BDEV_CLAIM_READ_MANY_WRITE_NONE;
  ~~~

- `lib/blob/blobstore.c` lines 4981-4987

  ~~~
  Performing recovery on blobstore
  ~~~

- `lib/blob/blobstore.c` lines 5074-5078

  ~~~
  if (ctx->super->used_blobid_mask_len == 0 || ctx->super->clean == 0 || ctx->force_recover) {
  bs_recover(ctx);
  ~~~


### Q7b. What follows for fencing from the way lvstores get loaded?

**Answer.** Loading is automatic by default. With bdev_auto_examine on, the lvol module opens every new unclaimed bdev read-write and loads any lvstore it finds, so creating a slice's raid1 on a standby already runs recovery writes on a store another CN is serving. If such a loader backs off (name clash, lost claim) or unloads, it writes the bitmaps and a clean=1 super block; if the real owner then allocates more and crashes, the next load trusts stale bitmaps (this last step is my inference). The same auto-load fires on a leg that has an lvstore super block at block 0, such as a recycled side still carrying an old pool's store, and on a slice lvol into which a tenant wrote one.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds small but mandatory work: run every dnv SPDK process with bdev_auto_examine off and call bdev_examine only on a slice device this CN owns, after fencing; give each lvstore a unique name; zero the head of every new side before export. That zeroing needs a custom RPC: I found none for zeroing a bdev range among the method names in schema/schema.yaml.

**Evidence.**

- `lib/bdev/bdev.c` lines 45

  ~~~
  #define SPDK_BDEV_AUTO_EXAMINE			true
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1743-1744

  ~~~
  rc = spdk_bdev_create_bs_dev_ext(bdev->name, vbdev_lvs_base_bdev_event_cb,
  NULL, &bs_dev);
  ~~~

- `module/blob/bdev/blob_bdev.c` lines 567-572

  ~~~
  return spdk_bdev_create_bs_dev(bdev_name, true, NULL, 0, event_cb, event_ctx, bs_dev);
  ~~~

- `lib/lvol/lvol.c` lines 308-318

  ~~~
  spdk_bs_unload(bs, bs_unload_with_error_cb, req);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1686-1691

  ~~~
  spdk_lvs_unload(lvol_store, _vbdev_lvs_examine_failed, ori_req);
  ~~~

- `lib/blob/blobstore.c` lines 5937-5939

  ~~~
  ctx->super->clean = 1;
  ~~~


### Q8a. The metadata thread: which operations hop to it, on which thread do steady-state reads and writes to allocated clusters run, and do they take locks?

**Answer.** The metadata thread is the thread that created or loaded the blobstore. RPC handlers and examine run on the SPDK app thread, so every lvstore on a node gets the app thread as its metadata thread, shared with all RPC work. Create, delete, open, close, resize, snapshot and grow must be called there. From IO threads only two things hop to it: inserting a newly allocated cluster and freeing an unmapped one. Reads and writes to allocated clusters run on the submitting thread: a lookup in the in-memory cluster array and a submit to the base bdev, with no lock and no hop. The one spinlock guards only the allocation bitmaps.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan for steady-state IO. Adds a risk: first-write allocations of every pool on a CN queue behind one thread that also serves RPCs, so a slow RPC stalls them. Moving lvstores to dedicated threads would be a code change in how they are loaded.

**Evidence.**

- `lib/blob/blobstore.c` lines 4040

  ~~~
  bs->md_thread = spdk_get_thread();
  ~~~

- `lib/blob/blobstore.c` lines 85-91

  ~~~
  assert(spdk_get_thread() == blob->bs->md_thread);
  ~~~

- `lib/init/rpc.c` lines 179

  ~~~
  g_rpc_poller = SPDK_POLLER_REGISTER(rpc_subsystem_poll_servers, NULL, RPC_SELECT_INTERVAL);
  ~~~

- `lib/lvol/lvol.c` lines 1639-1643

  ~~~
  return spdk_bs_alloc_io_channel(lvol->lvol_store->blobstore);
  ~~~

- `doc/blob.md` lines 111-112

  ~~~
  Because Blobstore is designed to be lock-free, metadata operations need to be isolated to a single
  ~~~


### Q8b. What does a first write cost (serialization, extra device IOs), and what does use_extent_table change?

**Answer.** A first write costs a spinlock claim, a hop to the metadata thread, one in-place 4 KiB extent page write, a hop back, then the data write: two device writes in series instead of one. Once per 512 clusters it also rewrites the blob's metadata chain (two to four more writes), and once per load the super block. Only one allocation is in flight per IO thread per lvstore, shared by all its lvols; the rest queue. Updates of one extent page are serial on the metadata thread. use_extent_table is on by default and lvol leaves it on; without it every allocation rewrites the blob's whole metadata. Over a three-member raid1 each metadata write is three network writes.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan; no work. Expect first-write latency of about two writes plus two thread hops and a per-thread cap on the rate of new clusters. Both shrink with larger clusters, which pulls the opposite way from the zeroing cost in Q2b.

**Evidence.**

- `lib/blob/blobstore.c` lines 2896-2901

  ~~~
  /* There are already operations pending. Queue this user op
  * and return because it will be re-executed when the outstanding
  * cluster allocation completes. */
  ~~~

- `lib/blob/blobstore.h` lines 219-220

  ~~~
  /* This page is only used during insert of a new cluster. */
  struct spdk_blob_md_page	*new_cluster_page;
  ~~~

- `lib/blob/blobstore.c` lines 263

  ~~~
  SET_FIELD(use_extent_table, true);
  ~~~

- `doc/blob.md` lines 306-307

  ~~~
  Every new cluster allocation updates a single extent page, in case when extent page was previously allocated.
  Otherwise additionally incurs serializing whole linked list of pages for the blob.
  ~~~

- `lib/blob/blobstore.c` lines 8915-8937

  ~~~
  /* there is another cluster op on the same extent table id, need queue.
  ~~~


### Q9a. What happens to an lvstore and its lvols when the base bdev fails IOs, is hot-removed, or the store runs full?

**Answer.** A failed base IO becomes EIO for that request and the host IO fails; nothing else changes. There is no error count, no read-only or fail mode, no needs-check flag: the lvstore stays loaded and keeps serving. On hot-remove of the base (for example the raid1 bdev is unregistered) the module unregisters every lvol bdev, so their users see them removed, then unloads the store; the unload's writes fail and EIO is tolerated there. In-memory state is dropped; when the device returns, the store is unclean and is recovered. When clusters or metadata pages run out, writes fail at once with ENOSPC: no queueing, and no low-space event (I searched the lvol code for watermark, threshold and notify).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds agent work. dnv must detect trouble itself (poll free_clusters, notice lvol bdevs vanishing) and rebuild exports after the base returns. dm-thin's low-water event, queue-when-full and read-only-on-error behaviours have no counterpart.

**Evidence.**

- `module/blob/bdev/blob_bdev.c` lines 53-66

  ~~~
  bserrno = -EIO;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 143-154

  ~~~
  vbdev_lvs_unload(lvs_bdev->lvs, NULL, NULL);
  ~~~

- `lib/blob/blobstore.c` lines 5895-5899

  ~~~
  * Exception for EIO is made for hot-remove cases where the underlying
  * block device is no longer available.
  ~~~

- `lib/blob/blobstore.c` lines 184-188

  ~~~
  /* No more free clusters. Cannot satisfy the request */
  return -ENOSPC;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 862-877

  ~~~
  status = SPDK_BDEV_IO_STATUS_FAILED;
  ~~~


### Q9b. What happens when a metadata write fails?

**Answer.** The affected writes fail, but memory is not rolled back correctly. In the allocation path the revert gives back only the cluster and page bits; the in-memory mapping set earlier stays, so later writes to that range go to a cluster that is free again and can be handed to another lvol. The callback that runs after writing a new extent page ignores its error code and goes on to write blob metadata that points at a page that was not written. In the unmap path the cluster is released even when the extent page write failed. So after any metadata write error the loaded lvstore cannot be trusted, and SPDK neither stops it nor flags it.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: a fail-stop rule. On any metadata write error take the lvstore down, fence, and recover with a clean load, either as a small SPDK change (mark the blobstore failed and report it) or as agent logic fed by a new error signal. It matters most when a CN loses all its legs for a moment and then gets them back.

**Evidence.**

- `lib/blob/blobstore.c` lines 2746-2755

  ~~~
  bs_release_cluster(ctx->blob->bs, ctx->new_cluster);
  ~~~

- `lib/blob/blobstore.c` lines 8986-8996

  ~~~
  blob_insert_new_ep_cb(void *arg, int bserrno)
  ~~~

- `lib/blob/blobstore.c` lines 8995

  ~~~
  blob_sync_md(ctx->blob, blob_op_cluster_msg_cb, ctx);
  ~~~

- `lib/blob/blobstore.c` lines 9027-9029

  ~~~
  if (bserrno != 0 || ctx->blob->bs->clean == 0) {
  blob_free_cluster_msg_cb(ctx, bserrno);
  return;
  ~~~


### Q10. Is there an option for a separate metadata device? What is the SPDK equivalent of adding a data group?

**Answer.** No. A blobstore has exactly one device; the super block, bitmaps and metadata pages sit at its front and the data clusters follow. There is no metadata-device option, so dnv's meta group has no counterpart: lvstore metadata lives on the same raid1 as the data. There is also no way to add a device. An lvstore grows only when its one base bdev grows. In the raid module only raid0 and raid1 implement resize; concat does not. So the equivalent of adding a data group is: enlarge all three legs in place on their DNs, let the raid1 follow, then call bdev_lvol_grow_lvstore, within the room reserved at creation.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds design work. The slice layout changes from 'meta group plus N data groups' to one raid1 per slice that grows in place, which needs free space on the same three DNs. Imitating data groups with a concat under the lvstore would need new raid code (append and resize).

**Evidence.**

- `lib/blob/blobstore.h` lines 168

  ~~~
  struct spdk_bs_dev		*dev;
  ~~~

- `doc/blob.md` lines 264-265

  ~~~
  The Blobstore owns the entire storage device. The device is divided into clusters starting from the beginning, such
  that cluster 0 begins at the first logical block.
  ~~~

- `module/bdev/raid/concat.c` lines 319-327

  ~~~
  static struct raid_bdev_module g_concat_module = {
  .level = SPDK_BDEV_RAID_LEVEL_CONCAT,
  ~~~

- `module/bdev/raid/raid1.c` lines 630

  ~~~
  .resize = raid1_resize,
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 157-168

  ~~~
  Unsupported bdev event: type %d
  ~~~


### X1. (Outside this area, noticed on the way) Can a slice lvol be exported over NVMe/TCP to the other CNs and also be a member of the owner's local raid0?

**Answer.** Not in stock SPDK. An NVMe-oF namespace and a raid base bdev each take the exclusive-write claim on their bdev, and a second claim or a second write open is refused with EPERM. So one lvol bdev cannot be a namespace and a raid0 member in the same process, nor a namespace in two subsystems. This is outside my area; I read only these call sites.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Blocks the reviewer's reading as written: the slice owner needs its lvol both ways. Work: attach its own export over loopback (an extra hop for local IO), or change the claim type in nvmf and raid. Check against the raid and nvmf investigators' results.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2628

  ~~~
  rc = spdk_bdev_module_claim_bdev(ns->bdev, ns->desc, &ns_bdev_module);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3494

  ~~~
  rc = spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if);
  ~~~

- `lib/bdev/bdev.c` lines 9494-9504

  ~~~
  if (bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {
  ~~~

- `lib/bdev/bdev.c` lines 8949-8953

  ~~~
  if (write && bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {
  ~~~


### X2. (Extra) What does lvol offer in place of dm-thin snapshots and dm-clone style clones?

**Answer.** Snapshots and clones exist inside one lvstore. The first write to a cluster shared with a snapshot copies the whole cluster, persists the mapping, then writes, so copy-on-write is also metadata-before-ack but costs a cluster-sized copy (4 MiB by default). A snapshot can be deleted only with at most one clone. There is also the external-snapshot clone: a thin lvol that reads unallocated clusters from another read-only bdev; inflate then copies everything in and leaves the lvol thick. That is the stock mechanism closest to dm-clone for cloning a volume, but it works on one bdev inside one lvstore.

**Basis:** `verified_in_source`. **Confidence:** medium.

**What it means for the plan.** Supports keeping snapshots, with work: a dnv volume has one lvol per slice, and with slices owned by different CNs a volume snapshot needs a coordinated pause across them. The external-snapshot clone is an alternative to changing raid1 for volume clones, not for moving a leg.

**Evidence.**

- `doc/blob.md` lines 462-463

  ~~~
  A copy-on-write operation is somewhat expensive, with the cost being proportional to the cluster
  size. Typical copy-on-write involves the following steps:
  ~~~

- `lib/blob/blobstore.c` lines 8544-8546

  ~~~
  Cannot remove snapshot with more than one clone
  ~~~

- `doc/lvol.md` lines 85

  ~~~
  A bdev that is used as an external snapshot cannot be opened for writing by anything else so long as an esnap clone exists.
  ~~~

- `lib/blob/blobstore.c` lines 7273-7281

  ~~~
  ctx->allocate_all = true;
  ~~~

- `lib/lvol/lvol.c` lines 1252-1256

  ~~~
  if ((size_bytes % cluster_sz) != 0) {
  ~~~


## Work the plan needs (reader's list)

- Zero-on-allocate in the blobstore (zero the new cluster, then persist the mapping, then write; skip the zero when the write covers the whole cluster), or proof that every leg reads zeros after deallocate. Choose the lvstore cluster size with the zeroing cost in mind (SPDK default 4 MiB, dnv's pool block default 1 MiB) and match the raid0 strip to it.
- Durability without flush: require power-loss-protected disks (or write cache off) on every DN, or add FLUSH through vbdev_lvol, blob_bdev and the blobstore, enable it in bdev_nvme, and tell hosts there is a write cache.
- Close the allocation window: hold writes to a cluster until its mapping has persisted; add a crash-injection test for it.
- Fencing: enforce one owner per slice lvstore at the DNs before any load; run SPDK with bdev_auto_examine off and call bdev_examine only on owned slice devices; unique lvstore names; optionally add an owner or epoch record to the super block (an on-disk format change).
- Takeover time: measure unclean-load time over the network; choose num_md_pages_per_cluster_ratio for both growth room and scan length; consider changing the recovery scan to read the metadata region in large chunks.
- Metadata on raid1 legs after an owner crash: resync the metadata region, or add a read-and-rewrite pass to recovery, so all legs hold the same pages (depends on the raid1 findings).
- Fail-stop on metadata write errors: unload, fence and recover, as a small SPDK change or as an agent rule with a new error signal.
- DN side lifecycle: zero the head of every new side before export, and clear old data in a crash-safe way (before first use, not only at delete). Needs a custom RPC to zero a bdev range.
- Growth: replace 'add a data group' with 'grow three legs in place, raid1 follows, bdev_lvol_grow_lvstore', reserve growth room at creation, and clear the added region.
- Agent work: poll free_clusters (no low-space events), handle immediate ENOSPC failures, rebuild lvol exports after a base device returns, keep lvstore and lvol names within 63 characters.
- Let a slice lvol be both exported and used in the owner's local raid0: loopback attach or a claim change in nvmf and raid.
- If snapshots stay: a snapshot coordinated across the CNs that own a volume's slices; decide whether external-snapshot clones or raid1 serve volume clones.
- Fix or avoid the 32-bit overflow in lvol's metadata-page calculation for very large or fine-grained lvstores.

## Risks (reader's list)

- Tenant isolation: without zero-on-allocate a partial first write can return another volume's or another pool's old bytes, and reads over mirrors that were never synced can change from one read to the next.
- Silent loss on power failure if any DN disk has a volatile write cache: no flush path exists in the lvol stack, and hosts are told there is no cache.
- Double load: no on-disk owner record; with auto-examine a second SPDK process writes to a live lvstore just by seeing its device; the damage shows no error.
- Failover time grows with slice size and with reserved growth room, because an unclean load reads the whole metadata region one page at a time.
- In-place 4 KiB metadata updates with no journal: a torn extent page, or one that differs between raid1 legs, can lose up to 512 mappings or stop a slice from loading; there is no repair tool.
- A metadata write error leaves the loaded lvstore inconsistent in memory, with no fail mode to stop it.
- All allocation metadata work for every pool on a node runs on the app thread, shared with RPC handling; a slow RPC stalls first writes.
- Growth ceiling fixed at creation: the default leaves about 2 to 12 percent of headroom.
- RAM on a CN grows with over-provisioned logical size at 16 bytes per cluster; small clusters are expensive, and lvol's ratio arithmetic overflows for very large or fine-grained stores.
- A patched blobstore (zeroing, flush, pending insert, fail-stop, owner record) must be carried against upstream; format changes break stock tools.
- A small window remains in which an acknowledged write to a just-allocated cluster can be lost on a crash; a host cannot close it.

## Questions the reader could not settle

- Is the allocation window (a second write to a cluster whose mapping is in flight) reachable in practice? It needs a fault-injection test; nothing was run here.
- How long does an unclean lvstore load take on the target network and disks for realistic slice sizes and ratios? The read counts are computed, not timed.
- Does SPDK raid1 leave members with different content after an owner crash, does it pass unmap down, and what do its members read after unmap? (raid area)
- Do the DN SSDs have power-loss protection, read zeros after deallocate, and write 4 KiB atomically?
- Which cluster size does the plan want? Zeroing cost, RAM, metadata size, recovery time and discard granularity pull apart.
- Does dnv keep snapshots and cross-pool clones in the SPDK design, and at which layer?
- Can a DN cut off a CN (drop its connections and refuse new ones) before the standby loads the lvstore? (nvmf area)
- Does the NVMe-oF path tell the CN what a leg reads after deallocate, and do write-zeroes reach the DN disk as a native command rather than as zero-filled writes? (nvmf and bdev_nvme area)
