# Re-check: lvol load, growth and snapshot claims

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

### L2.1: confirmed (confidence high)

**Claim as tested.** When an lvstore's super block is not marked clean at load, recovery reads the metadata region page by page: one metadata-page-sized read per IO, serially, for every page index up to md_len that was not already consumed as part of a blob's page chain. For an lvstore the metadata region is sized at creation as (number of clusters x num_md_pages_per_cluster_ratio / 100) pages with the ratio defaulting to 100, i.e. one 4 KiB page per cluster; so a 1 TiB lvstore has about 262,144 pages at 4 MiB clusters and about 1,048,576 at 1 MiB clusters. Also check: is the super block of a store that is in use normally in the "not clean" state on disk (when is clean=0 written, when clean=1), so that every takeover of a crashed owner's store is an unclean load? Pointers: lib/blob/blobstore.c:5060-5082, 4800-4835, 4950-4975, 2690-2705; lib/lvol/lvol.c:600-680; include/spdk_internal/lvolstore.h.

**Correction or qualification.** Confirmed, with two details. (1) Pages listed in a blob's extent table are fetched as one parallel batch per blob (still one page per IO), and chain or extent pages below the scan cursor are read twice, so the total is at least md_len reads. (2) Clean flag: clean=0 is written at creation, by the first metadata persist after each load (first cluster allocation on a thin lvol, lvol create/resize/snapshot) and by online grow; clean=1 is written only by spdk_bs_unload. A recovery load does not rewrite the super block. So a store in use is normally unclean on disk; only a store that was loaded clean and whose metadata never changed since stays clean.

**Evidence.**

- `lib/blob/blobstore.c` lines 5074-5075

  ~~~
  if (ctx->super->used_blobid_mask_len == 0 || ctx->super->clean == 0 || ctx->force_recover) {
  		bs_recover(ctx);
  ~~~

- `lib/blob/blobstore.c` lines 4962-4964

  ~~~
  bs_sequence_read_dev(ctx->seq, ctx->page, lba,
  			     bs_byte_to_lba(ctx->bs, ctx->super->md_page_size),
  			     bs_load_replay_md_cpl, ctx);
  ~~~

- `lib/blob/blobstore.c` lines 4826-4828

  ~~~
  do {
  		ctx->page_index++;
  	} while (spdk_bit_array_get(ctx->bs->used_md_pages, ctx->page_index) == true);
  ~~~

- `lib/blob/blobstore.c` lines 4830-4832

  ~~~
  if (ctx->page_index < ctx->super->md_len) {
  		ctx->cur_page = ctx->page_index;
  		bs_load_replay_cur_md_page(ctx);
  ~~~

- `lib/blob/blobstore.c` lines 4906-4907

  ~~~
  bs_batch_read_dev(batch, &ctx->extent_pages[i], lba,
  				  bs_byte_to_lba(ctx->bs, ctx->super->md_page_size));
  ~~~

- `lib/lvol/lvol.c` lines 670

  ~~~
  bs_opts->num_md_pages = (o->num_md_pages_per_cluster_ratio * total_clusters) / 100;
  ~~~

- `lib/lvol/lvol.c` lines 621

  ~~~
  o->num_md_pages_per_cluster_ratio = 100;
  ~~~

- `include/spdk_internal/lvolstore.h` lines 17

  ~~~
  #define SPDK_LVS_OPTS_CLUSTER_SZ (4 * 1024 * 1024)
  ~~~

- `lib/blob/blobstore.c` lines 5693

  ~~~
  ctx->super->clean = 0;
  ~~~

- `lib/blob/blobstore.c` lines 2598-2600

  ~~~
  /* Blobstore is already marked dirty */
  	if (bs->clean == 0) {
  		cb_fn(seq, cb_arg, 0);
  ~~~

- `lib/blob/blobstore.c` lines 2584

  ~~~
  ctx->super->clean = 0;
  ~~~

- `lib/blob/blobstore.c` lines 5937-5939

  ~~~
  ctx->super->clean = 1;
  
  	bs_write_super(seq, ctx->bs, ctx->super, bs_unload_write_super_cpl, ctx);
  ~~~

- `lib/blob/blobstore.c` lines 4777

  ~~~
  bs_load_complete(ctx);
  ~~~


### L2.2: confirmed (confidence high)

**Claim as tested.** An lvstore can grow online (bdev_lvol_grow_lvstore) only up to a limit fixed at creation by the space reserved for the used-cluster mask (reported as max_growable_size); with the default metadata ratio that headroom is small (a 1 TiB store at 4 MiB clusters can reach about 1.125 TiB); the metadata region itself never grows; a resize event from the base bdev is not acted on automatically. Work out the real headroom formula from the code and give two worked examples. Pointers: lib/blob/blobstore.c:10060-10090, 6180-6210, 9840-9855, 5900-5945 (init: mask sizing); module/bdev/lvol/vbdev_lvol_rpc.c:980-1017; module/bdev/lvol/vbdev_lvol.c:140-170.

**Correction or qualification.** Confirmed. Formula (P = metadata page size, 4096; 5 = mask header bytes): reserved mask pages M = max(ceil((5 + ceil(md_len/8))/P), ceil((5 + ceil(C0/8))/P)), with C0 the cluster count at creation; the largest store is 8 x (M x P - 5) clusters. With ratio 100, md_len = C0, so the headroom is only the round-up to the next 32,768-cluster mask page. Examples: 1 TiB at 4 MiB: C0 = 262,144, M = 9, max 294,872 clusters = 1,151.8 GiB (1.125 TiB). 1 TiB at 1 MiB: C0 = 1,048,576, M = 33, max 1,081,304 clusters = 1,056.0 GiB (1.031 TiB). A 500 GiB store at 4 MiB reaches only 511.8 GiB. Ratio 200 gives about 2.125 TiB in the first case.

**Evidence.**

- `lib/blob/blobstore.c` lines 5726-5728

  ~~~
  max_used_cluster_mask_len = spdk_divide_round_up(sizeof(struct spdk_bs_md_mask) +
  				    spdk_divide_round_up(bs->md_len, 8),
  				    ctx->super->md_page_size);
  ~~~

- `lib/blob/blobstore.c` lines 5729-5731

  ~~~
  max_used_cluster_mask_len = spdk_max(max_used_cluster_mask_len,
  					     ctx->super->used_cluster_mask_len);
  	num_md_pages += max_used_cluster_mask_len;
  ~~~

- `lib/blob/blobstore.c` lines 10066

  ~~~
  max_used_cluster_mask = ctx->super->used_blobid_mask_start - ctx->super->used_cluster_mask_start;
  ~~~

- `lib/blob/blobstore.c` lines 10079-10081

  ~~~
  if (dev_size < ctx->super->size ||
  	    total_clusters < spdk_bit_pool_capacity(ctx->bs->used_clusters) ||
  	    used_cluster_mask_len > max_used_cluster_mask) {
  ~~~

- `lib/blob/blobstore.c` lines 10083

  ~~~
  bs_grow_live_done(ctx, -ENOSPC);
  ~~~

- `lib/blob/blobstore.c` lines 6200-6201

  ~~~
  max_number_of_clusters = ((max_used_cluster_mask * spdk_bs_get_page_size(bs))
  				  - sizeof(struct spdk_bs_md_mask)) * 8;
  ~~~

- `lib/blob/blobstore.c` lines 10100-10102

  ~~~
  ctx->super->clean = 0;
  	ctx->super->size = dev_size;
  	ctx->super->used_cluster_mask_len = used_cluster_mask_len;
  ~~~

- `lib/blob/blobstore.h` lines 268-270

  ~~~
  struct spdk_bs_md_mask {
  	uint8_t		type;
  	uint32_t	length; /* In bits */
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 164-166

  ~~~
  default:
  		SPDK_NOTICELOG("Unsupported bdev event: type %d\n", type);
  		break;
  ~~~

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 1011-1012

  ~~~
  spdk_bdev_update_bs_blockcnt(lvs->bs_dev);
  	spdk_lvs_grow_live(lvs, rpc_bdev_lvol_grow_lvstore_cb, request);
  ~~~

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 820

  ~~~
  spdk_json_write_named_uint64(w, "max_growable_size", spdk_bs_get_max_growable_size(bs));
  ~~~


### L2.3: confirmed (confidence high)

**Claim as tested.** Snapshot creation freezes new IO on the blob but does not wait for cluster allocations already in flight; an allocation whose metadata insert reaches the metadata thread after the snapshot swapped the cluster/extent maps can hit assert(ctx->extent_page != 0) in a debug build, or in a release build write an extent page to metadata page 0 (the super blob's page), damaging the lvstore. This is a severe claim made from code reading only: trace blob_insert_cluster_msg, the extent-table handling and the snapshot's swap of clusters very carefully and say whether the bad interleaving is really reachable (which threads, which order), or whether something prevents it. Pointers: lib/blob/blobstore.c:480-550, 6640-6660, 6830-6960, 9080-9180, 3190-3200.

**Correction or qualification.** Confirmed; the bad order is reachable in two ways. Both need an extent page that already existed when the IO thread allocated, so it passes extent_page = 0. (A) Copy-on-write: a write to a clone or esnap clone allocates, copies the cluster asynchronously and only then sends the insert; the snapshot's freeze round trip and map swap finish in between. One thread is enough, so any second or later snapshot of an lvol under write load is exposed. (B) The insert waits in blob->cluster_op_queue behind another operation on the same extent page (two IO threads, or a write plus an unmap) and runs after the swap. Not reachable for a plain allocation with no copy and no queueing: its insert message is sent before the thread answers the freeze, so it runs before the swap.

**Evidence.**

- `lib/blob/blobstore.c` lines 545-547

  ~~~
  blob->frozen_refcnt++;
  
  	spdk_for_each_channel(blob->bs, blob_io_sync, ctx, blob_io_cpl);
  ~~~

- `lib/blob/blobstore.c` lines 488-490

  ~~~
  blob_io_sync(struct spdk_io_channel_iter *i)
  {
  	spdk_for_each_channel_continue(i, 0);
  ~~~

- `lib/blob/blobstore.c` lines 3198-3199

  ~~~
  if (blob->frozen_refcnt) {
  		/* This blob I/O is frozen */
  ~~~

- `lib/blob/blobstore.c` lines 191-192

  ~~~
  extent_page = bs_cluster_to_extent_page(blob, cluster_num);
  		if (*extent_page == 0) {
  ~~~

- `lib/blob/blobstore.c` lines 2981-2982

  ~~~
  /* Read cluster from backing device */
  			bs_sequence_read_bs_dev(ctx->seq, blob->back_bs_dev, ctx->buf,
  ~~~

- `lib/blob/blobstore.c` lines 2834-2835

  ~~~
  blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster,
  					 ctx->new_extent_page, ctx->new_cluster_page, blob_insert_cluster_cpl, ctx);
  ~~~

- `lib/blob/blobstore.c` lines 6841-6842

  ~~~
  /* swap cluster maps */
  	bs_snapshot_swap_cluster_maps(newblob, origblob);
  ~~~

- `lib/blob/blobstore.c` lines 6656-6658

  ~~~
  extent_page_temp = blob1->active.extent_pages;
  	blob1->active.extent_pages = blob2->active.extent_pages;
  	blob2->active.extent_pages = extent_page_temp;
  ~~~

- `lib/blob/blobstore.c` lines 8933-8935

  ~~~
  TAILQ_INSERT_TAIL(&blob->cluster_op_queue, ctx, link);
  
  	if (!queued) {
  ~~~

- `lib/blob/blobstore.c` lines 9122-9123

  ~~~
  extent_page = bs_cluster_to_extent_page(ctx->blob, ctx->cluster_num);
  	if (*extent_page == 0) {
  ~~~

- `lib/blob/blobstore.c` lines 9126-9128

  ~~~
  assert(ctx->extent_page != 0);
  		assert(spdk_bit_array_get(ctx->blob->bs->used_md_pages, ctx->extent_page) == true);
  		blob_write_extent_page(ctx->blob, ctx->extent_page, ctx->cluster_num, ctx->page,
  ~~~

- `lib/blob/blobstore.c` lines 9054-9055

  ~~~
  bs_sequence_write_dev(seq, ctx->page, bs_md_page_to_lba(ctx->bs, ctx->extent),
  			      bs_byte_to_lba(ctx->bs, ctx->bs->md_page_size),
  ~~~

- `lib/blob/blobstore.c` lines 6399

  ~~~
  page_idx = spdk_bit_array_find_first_clear(bs->used_md_pages, 0);
  ~~~

- `lib/lvol/lvol.c` lines 611-612

  ~~~
  /* create super blob */
  	spdk_bs_create_blob(lvs->blobstore, super_blob_create_cb, lvs_req);
  ~~~

- `lib/blob/blobstore.c` lines 975-977

  ~~~
  if (blob->id != pages[0].id) {
  		SPDK_ERRLOG("Blobid (0x%" PRIx64 ") doesn't match what's in metadata "
  			    "(0x%" PRIx64 ")\n", blob->id, pages[0].id);
  ~~~

- `mk/spdk.common.mk` lines 308-309

  ~~~
  else
  COMMON_CFLAGS += -DNDEBUG -O2
  ~~~

- `CONFIG` lines 23

  ~~~
  CONFIG_DEBUG=n
  ~~~


### L2.4: confirmed (confidence high)

**Claim as tested.** For an external-snapshot (esnap) clone, bdev_lvol_inflate and bdev_lvol_decouple_parent both copy every cluster from the external bdev, including clusters that are holes or zeros in the source, so the lvol ends fully allocated; the copy runs one cluster at a time, the RPC replies only at the end, and there is no throttle, cancel or progress report; after a restart a new call skips clusters that are already allocated. Pointers: lib/blob/blobstore.c:7130-7185, 7260-7285; module/bdev/lvol/vbdev_lvol_rpc.c:505-605.

**Correction or qualification.** Confirmed. Precisely: every cluster the lvol has not already allocated itself is read from the external bdev and written, because for an esnap clone the code forces allocate_all (for decouple_parent too) and the bdev-backed device always answers 'not zeroes'. Both calls end with the thin flag and the esnap link removed. Before copying, the call checks that enough free clusters exist for all of them and fails with ENOSPC otherwise. The schema text for bdev_lvol_decouple_parent (unallocated parent clusters 'are kept thin provisioned') does not hold for esnap clones.

**Evidence.**

- `lib/blob/blobstore.c` lines 7273-7280

  ~~~
  case SPDK_BLOBID_EXTERNAL_SNAPSHOT:
  ...
  		ctx->allocate_all = true;
  ~~~

- `lib/blob/blobstore.c` lines 7188-7190

  ~~~
  if (blob->parent_id == SPDK_BLOBID_EXTERNAL_SNAPSHOT) {
  		return true;
  	}
  ~~~

- `lib/blob/blobstore.c` lines 7178-7180

  ~~~
  if (blob->active.clusters[cluster] != 0) {
  		/* Cluster is already allocated */
  		return false;
  ~~~

- `module/blob/bdev/blob_bdev.c` lines 452-454

  ~~~
  bdev_blob_is_zeroes(struct spdk_bs_dev *dev, uint64_t lba, uint64_t lba_count)
  {
  	return false;
  ~~~

- `lib/blob/blobstore.c` lines 2861

  ~~~
  return (!blob_is_esnap_clone(blob) && blob->bs->dev->copy != NULL) &&
  ~~~

- `lib/blob/blobstore.c` lines 7224

  ~~~
  cpl.u.blob_basic.cb_fn = bs_inflate_blob_touch_next;
  ~~~

- `lib/blob/blobstore.c` lines 7234

  ~~~
  bs_allocate_and_copy_cluster(_blob, ctx->channel, offset, op);
  ~~~

- `lib/blob/blobstore.c` lines 7141

  ~~~
  _blob->invalid_flags = _blob->invalid_flags & ~SPDK_BLOB_THIN_PROV;
  ~~~

- `lib/blob/blobstore.c` lines 7302-7304

  ~~~
  if (clusters_needed > _blob->bs->num_free_clusters) {
  		/* Not enough free clusters. Cannot satisfy the request. */
  		bs_clone_snapshot_origblob_cleanup(ctx, -ENOSPC);
  ~~~

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 554

  ~~~
  spdk_lvol_inflate(lvol, rpc_bdev_lvol_inflate_cb, request);
  ~~~

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 595

  ~~~
  spdk_lvol_decouple_parent(lvol, rpc_bdev_lvol_inflate_cb, request);
  ~~~

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 513

  ~~~
  spdk_jsonrpc_send_bool_response(request, true);
  ~~~


### L2.5: confirmed (confidence high)

**Claim as tested.** The blobstore super block holds no owner, lease or generation that would stop a second SPDK process on another machine from loading the same lvstore; with bdev auto-examine on (the default) the lvol module loads any lvstore it finds on a newly registered bdev, and an unclean super block triggers recovery writes. Pointers: lib/blob/blobstore.h:405-445; module/blob/bdev/blob_bdev.c:330-360; module/bdev/lvol/vbdev_lvol.c:1680-1700, 1740-1800; lib/bdev/bdev.c:40-50.

**Correction or qualification.** Confirmed. The only guard is the bdev claim, which is taken after the load and exists only inside one process. Conditions for the automatic load: the bdev is unclaimed when examined, has no metadata format, and holds a valid super block of type LVOLSTORE; an lvstore name already loaded in that process makes the lvol-level load fail. Besides the three mask writes on an unclean load, every load also 'repairs' blobs that carry an in-progress snapshot or snapshot-removal marker by deleting or rewriting them. Auto-examine can be switched off only at startup (bdev_set_options is a startup RPC); bdev_examine then examines named bdevs.

**Evidence.**

- `lib/blob/blobstore.h` lines 415

  ~~~
  uint32_t	clean; /* If there was a clean shutdown, this is 1. */
  ~~~

- `lib/blob/blobstore.h` lines 437-438

  ~~~
  uint32_t        md_page_size; /* Size in bytes */
  	uint8_t		reserved[3996];
  ~~~

- `lib/blob/blobstore.c` lines 1855-1857

  ~~~
  crc = blob_md_page_calc_crc(super);
  	if (crc != super->crc) {
  		return -EILSEQ;
  ~~~

- `lib/bdev/bdev.c` lines 45

  ~~~
  #define SPDK_BDEV_AUTO_EXAMINE			true
  ~~~

- `lib/bdev/bdev.c` lines 759-761

  ~~~
  case SPDK_BDEV_CLAIM_NONE:
  		/* Examine by all bdev modules */
  		TAILQ_FOREACH(module, &g_bdev_mgr.bdev_modules, internal.tailq) {
  ~~~

- `lib/bdev/bdev.c` lines 9483

  ~~~
  bdev_examine(bdev);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1799

  ~~~
  _vbdev_lvs_examine(bdev, req, vbdev_lvs_load);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1743-1744

  ~~~
  rc = spdk_bdev_create_bs_dev_ext(bdev->name, vbdev_lvs_base_bdev_event_cb,
  					 NULL, &bs_dev);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1686

  ~~~
  lvserrno = spdk_bs_bdev_claim(lvol_store->bs_dev, &g_lvol_if);
  ~~~

- `module/blob/bdev/blob_bdev.c` lines 346-348

  ~~~
  claim_type = blob_bdev->write ? SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE :
  		     SPDK_BDEV_CLAIM_READ_MANY_WRITE_NONE;
  	rc = spdk_bdev_module_claim_bdev_desc(desc, claim_type, NULL, module);
  ~~~

- `lib/blob/blobstore.c` lines 4815

  ~~~
  bs_write_used_md(ctx->seq, ctx, bs_load_write_used_pages_cpl);
  ~~~

- `lib/blob/blobstore.c` lines 4347-4349

  ~~~
  rc = blob_get_xattr_value(blob, SNAPSHOT_PENDING_REMOVAL, &value, &len, true);
  		if (rc != 0) {
  			rc = blob_get_xattr_value(blob, SNAPSHOT_IN_PROGRESS, &value, &len, true);
  ~~~

- `lib/bdev/bdev_rpc.c` lines 78

  ~~~
  SPDK_RPC_REGISTER("bdev_set_options", rpc_bdev_set_options, SPDK_RPC_STARTUP)
  ~~~


## Other findings of this reader

- Stale 'clean' flag. Any other process that loads the store and then runs spdk_bs_unload (graceful stop, a failed claim at module/bdev/lvol/vbdev_lvol.c:1686-1690, or a failed lvol-level load such as an lvstore name clash at lib/lvol/lvol.c:363-367 then 315-317) writes its own masks and clean=1 (lib/blob/blobstore.c:5937). The live owner never marks the store dirty again (blobstore.c:2598-2600). The next takeover then skips recovery and trusts stale masks: blobs that own newer clusters fail to open (blobstore.c:864-867) and are skipped, newer blobs are not seen. No lvol RPC can force recovery; force_recover is set only in examples/blob/cli/blobcli.c:938.
- A recovery load never rewrites the super block (blobstore.c:4765-4778 ends in bs_load_complete). After one unclean takeover the store stays clean=0 on disk until a graceful unload, so every later crash repeats the full scan even with no metadata change. There is no online checkpoint.
- Scan length and growth headroom pull in opposite directions, because both come from md_len = ratio x clusters / 100. A ratio below 100 is accepted (vbdev_lvol.c:237-239) and shortens the scan in proportion (ratio 5 gives 13,107 pages for 1 TiB at 4 MiB), but it must still cover one page per blob plus one extent page per 512-cluster range each blob has touched. Raising the ratio for growth (200 gives about 2x, doc/jsonrpc.md.jinja2:7642-7646) doubles the scan and the 1 GiB metadata region.
- L2.3 was established from code, not run here. Public upstream pages (web, not this tree) describe the same failure: https://github.com/spdk/spdk/issues/3113 (same assert when snapshotting under IO, closed in 2024 as not reproduced) and a proposed fix mirrored at https://github.com/auroralabs-loci/spdk/pull/20 (Gerrit change 29555, 'lib/blob: never write an extent page over md page 0'). This 26.09.0 tree has neither a wait in blob_freeze_io (blobstore.c:488-491) nor a page-0 check in blob_write_extent_page. In a release build the new cluster's mapping is also not persisted until the next allocation in that 512-cluster range, so acknowledged writes can be lost on restart.
- There is no RPC to load an lvstore; loading happens only through examine. With raid superblocks, raid examine re-creates the raid from disk (module/bdev/raid/bdev_raid.c:3907) and lvol examine then loads the store, so attaching the member namespaces on a second node is enough. Without a raid superblock the member data offset stays 0 (bdev_raid.c:3514-3534), so every raid1 leg carries the lvstore super block at LBA 0 and lvol examine can load, and write masks to, a single leg before raid claims it.
- lib/lvol/lvol.c:670 multiplies two uint32 values, so ratio x clusters wraps at 2^32. Above 42.9 million clusters at ratio 100 (about 164 TiB at 4 MiB clusters, 41 TiB at 1 MiB; a quarter of that at ratio 400) the metadata region comes out far smaller than intended.
