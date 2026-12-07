# Which changes to SPDK's blobstore and lvol code cannot be avoided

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

I read the blobstore, blob_bdev and lvol sources of the 26.09 tree; nothing was built or run. The author's split holds: most of what the design needs here fits in the two out-of-tree modules, and the core changes left are small and confined to lib/blob/blobstore.c and three lvol files. Four cannot be done outside SPDK: zeroing a new cluster before its mapping exists (about 30 lines; the no-patch alternative is incomplete after crashes and forces zero-filling every side); not acknowledging writes to a new cluster before its mapping is durable (upstream issue 2144, open change 29556); a distinct no-space status (5 lines); a growth reserve independent of the metadata ratio, since CSI pools start at an eighth. Upstream also has open, unmerged changes for the snapshot race (29555) and a batched unclean scan (29524). A pass-through above the volume covers the snapshot race by draining, hold-while-full and status translation; one under the lvstore covers latch-on-error, write-free teardown, load/unload and growth. A chosen metadata thread is not worth a fork. New traps: bdev_examine works once per bdev and reports nothing; a dirty blob can block unload until restart. Evidence paths are relative to spdk-26.09 and <main-checkout>.

## Findings

### C1-zero-on-allocate. C1. Zero on allocate: is it needed, where does the patch go, how large is it?

**Answer.** Needed. A thin blob with no parent, or whose parent chain holds no data for that cluster, goes straight from claiming the cluster to the metadata insert; nothing is written to the cluster first. The patch is one step in that else-branch of bs_allocate_and_copy_cluster: write zeroes to the new cluster, then continue through blob_write_copy_cpl, the slot the copy-on-write copy already uses. Zeros then land before the mapping exists and before any other writer can see the cluster. About 30 lines in blobstore.c (with a missing release on failure), about 40 of option plumbing, plus tests. A module above the lvol cannot do it: a write-zeroes sent through an lvol maps the cluster first and zeroes after. Upstream might take it as an opt-in; I found no open change for it.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** This is the blobstore change the tenant promise maps onto. It also makes every mapped cluster identical on all legs, so the custom mirror needs no initial sync and its scrub sees no false mismatches. The mirror must forward WRITE_ZEROES to the legs as a command; if it does not, each first write ships a cluster of zeros per leg.

**Evidence.**

- `lib/blob/blobstore.c` lines 2988-2991

  ~~~
  } else { blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster,
  ~~~

- `lib/blob/blobstore.c` lines 2821-2836

  ~~~
  blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster,
  ~~~

- `lib/blob/blobstore.c` lines 3261-3271

  ~~~
  /* Queue this operation and allocate the cluster */
  ~~~

- `doc/human/scope.md` lines 102-103

  ~~~
  dm-thin zeroes a block before the first partial write lands on it.
  ~~~


### C1-no-patch-alternative. C1. Alternative without a patch (a base whose unmap or write zeroes leaves zeros, plus the clear methods): which paths release clusters uncleared, and is it complete?

**Answer.** Not complete. Clusters become free without being cleared when: (1) a crash falls between removing a deleted blob's metadata pages and clearing its clusters (the pages go first); (2) a crash or a failed insert follows a copy-on-write copy (the revert frees the cluster with the copy in it); (3) the clear itself fails (logged, released anyway); (4) the base has no unmap (blob_bdev answers success and does nothing); (5) the store grows (new region never cleared); (6) thick lvols, resize and inflate of holes allocate without clearing. A host unmap always uses unmap, never the clear method. Recovery only rebuilds bitmaps. These leftovers are the same lvstore's own bytes; other pools' bytes come only from the legs, so every side would also have to be zero-filled before its first export.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** The alternative moves the cost to the disk nodes (zero-fill every side, against dnv's rule that data sides are never zeroed), needs the mirror to turn unmap into real zero writes, and still leaves same-pool stale bytes after crashes. 'No cache on the drives' does not help here: it says nothing about what a recycled or deallocated block reads. Upstream unit tests cannot see the problem because their test device zeroes on unmap.

**Evidence.**

- `lib/blob/blobstore.c` lines 2150-2151

  ~~~
  /* Move on to clearing clusters */
  ~~~

- `lib/blob/blobstore.c` lines 2746-2755

  ~~~
  bs_release_cluster(ctx->blob->bs, ctx->new_cluster);
  ~~~

- `lib/blob/blobstore.c` lines 2762-2767

  ~~~
  blob_insert_cluster_revert(ctx);
  ~~~

- `module/blob/bdev/blob_bdev.c` lines 258-260

  ~~~
  If the device doesn't support unmap, immediately complete the request. Blobstore does not rely on unmap zeroing data.
  ~~~

- `test/unit/lib/blob/bs_dev_common.c` lines 341-344

  ~~~
  memset(&g_dev_buffer[offset], 0, length);
  ~~~

- `doc/llm/architecture.md` lines 5671-5672

  ~~~
  A discard cannot give those zeros: discard-reads-zeros is not a hardware property
  ~~~


### C1-cost-and-interactions. C1. What does zero-on-allocate cost per first write, and how do snapshots, external snapshots, unmap and the whole-cluster skip interact?

**Answer.** Cost: one write-zeroes of one cluster to every leg before the metadata write, so three serial round trips instead of two. Allocations run one at a time per IO thread per lvstore, so this also caps the rate of new clusters. Copy-on-write from a snapshot or an external snapshot already writes the whole cluster. A clone's write to a cluster its snapshot never wrote, and inflate of holes, take the unzeroed branch; the same patch covers them. With the patch, clearing on release is no longer needed for the promise. A plain skip for whole-cluster writes is not safe: blobstore persists the mapping before the data, so a crash leaves a mapped, unwritten cluster. dm-thin issues the overwrite first and inserts the mapping after. Leave the skip out at first.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** Pick the cluster size with this cost in mind: 1 MiB (dnv's default block) makes zeroing and copy-on-write four times cheaper than 4 MiB but quadruples metadata pages. Once the patch is in, the mirror sees a write-zeroes for every newly used cluster and an unmap for every released one, which it can use as its in-use map for rebuilds and clones without any blobstore API.

**Evidence.**

- `lib/blob/blobstore.c` lines 2896-2901

  ~~~
  /* There are already operations pending. Queue this user op
  ~~~

- `lib/blob/blobstore.c` lines 7222-7234

  ~~~
  /* Use a dummy 0B read as a context for cluster copy */
  ~~~

- `scratchpad/review2/blobstore-patches-dmthin/dm-thin.c (Linux v7.0 drivers/md/dm-thin.c)` lines 1396-1398

  ~~~
  if (io_overwrites_block(pool, bio)) remap_and_issue_overwrite(tc, bio, data_block, m);
  ~~~

- `scratchpad/review2/blobstore-patches-dmthin/dm-thin.c (Linux v7.0 drivers/md/dm-thin.c)` lines 862-863

  ~~~
  m->status = bio->bi_status; complete_mapping_preparation(m);
  ~~~


### C2-read-counts. C2. Unclean load: how many reads for a 1 TiB store at 1 MiB and 4 MiB clusters, ratios 100 and 10?

**Answer.** The scan issues one metadata-page read per page index, each from the completion of the one before; pages = clusters x ratio / 100. For 1 TiB: 4 MiB clusters, ratio 100: 262,144 reads (a 1 GiB region); ratio 10: 26,214. 1 MiB clusters, ratio 100: 1,048,576 reads (4 GiB); ratio 10: 104,857. Read in 1 MiB runs these become 1,024, 103, 4,096 and 410. At an assumed 100 microseconds per serial read through the mirror that is 26 s, 2.6 s, 105 s and 10.5 s; not measured. After the scan every blob is opened up to three times, and each open reads that blob's extent pages (one per 512 clusters in use) one at a time. Several stores load concurrently, so small slices cost the time of the largest one.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Failover time is set by metadata pages per slice, not by data in use. The author's wish for several slices per volume helps directly: smaller stores, scanned in parallel. Planned handovers should unload cleanly so that only crash failovers pay the scan.

**Evidence.**

- `lib/blob/blobstore.c` lines 4955-4965

  ~~~
  bs_sequence_read_dev(ctx->seq, ctx->page, lba,
  ~~~

- `lib/blob/blobstore.c` lines 4826-4828

  ~~~
  } while (spdk_bit_array_get(ctx->bs->used_md_pages, ctx->page_index) == true);
  ~~~

- `lib/lvol/lvol.c` lines 670

  ~~~
  bs_opts->num_md_pages = (o->num_md_pages_per_cluster_ratio * total_clusters) / 100;
  ~~~

- `lib/blob/blobstore.c` lines 1627-1633

  ~~~
  /* Extent page was allocated, read and parse it. */
  ~~~


### C2-batched-scan. C2. Could the scan read large runs, how contained is that change, and what else shortens an unclean load?

**Answer.** Yes. The scan is a small state machine of static functions in blobstore.c; a read-ahead for its linear part is about 100 to 150 lines and changes no API. Upstream has an open, unmerged change that does more (Gerrit 29524: chunks of 256 pages, several reads in flight, off by default, about 1,160 lines, with 29525 to enable it for lvol). Without a patch: a lower ratio, larger clusters, smaller slices, and a clean unload on planned handover (a clean load reads three bitmaps instead of scanning). Limits of a low ratio: each blob needs one extent page per 512-cluster range it has written; running out returns the same no-space error as a full store; no RPC shows page usage; and in stock code the ratio also sets the growth ceiling (C8).

**Basis:** `verified_in_source`. **Confidence:** medium.

**What it means for the design.** With the growth-reserve option (C8) the ratio can stay near 10, and at the assumed 100 microseconds per read the scan stays within a few seconds for slices up to a few hundred GiB without this patch. If lab measurements say otherwise, take the upstream change rather than writing a private one; it is the largest of the candidates and still in review.

**Evidence.**

- `lib/blob/blobstore.c` lines 4967-4979

  ~~~
  bs_load_replay_md(struct spdk_bs_load_ctx *ctx)
  ~~~

- `https://review.spdk.io/c/spdk/spdk/+/29524` lines commit message, status NEW, updated 2026-11-17

  ~~~
  In Longhorn, recovering an NVMe-backed lvstore after an unclean shutdown took about 12 minutes per disk.
  ~~~

- `lib/blob/blobstore.c` lines 5074-5078

  ~~~
  if (ctx->super->used_blobid_mask_len == 0 || ctx->super->clean == 0 || ctx->force_recover) {
  ~~~

- `lib/blob/blobstore.c` lines 198-204

  ~~~
  /* No more free md pages. Cannot satisfy the request */
  ~~~


### C3-fail-stop. C3. Fail-stop after a metadata write error: where would a failed state be set and checked, and what should the lvol bdevs return?

**Answer.** The need is real. The insert sets the in-memory mapping before the page write; on failure only the bitmap bits are reverted, so later writes go to a cluster that is free again. The unmap path frees a cluster whose page write failed. The callback after writing a new extent page ignores its status. A patch would set a flag in blob_persist_complete, blob_persist_extent_page_cpl and bs_mark_dirty_write_cpl, and test it in blob_request_submit_op, blob_request_submit_rw_iov, blob_persist and spdk_bs_unload (to skip the bitmap and clean-flag writes): about 40 to 60 lines. No patch is needed if the base latches: once it has returned one error to the lvstore it fails every later IO, reads too, until it is torn down. The lvol bdev can only return a plain failure, which a host sees as Internal Device Error.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** Make 'latch on first error' a rule of the module directly under the lvstore: the mirror, or a pass-through with an error state like dm-error. Then no blobstore patch is strictly needed. The pass-through on top should turn the plain failure into a path-related NVMe status, so hosts fail over to the next controller node instead of retrying five times and returning an IO error.

**Evidence.**

- `lib/blob/blobstore.c` lines 9109

  ~~~
  rc = blob_insert_cluster(ctx->blob, ctx->cluster_num, ctx->cluster);
  ~~~

- `lib/blob/blobstore.c` lines 2746-2755

  ~~~
  bs_release_cluster(ctx->blob->bs, ctx->new_cluster);
  ~~~

- `lib/blob/blobstore.c` lines 9027-9028

  ~~~
  if (bserrno != 0 || ctx->blob->bs->clean == 0) { blob_free_cluster_msg_cb(ctx, bserrno);
  ~~~

- `lib/blob/blobstore.c` lines 8986-8996

  ~~~
  *extent_page = ctx->extent_page; ctx->blob->state = SPDK_BLOB_STATE_DIRTY; blob_sync_md(ctx->blob, blob_op_cluster_msg_cb, ctx);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 868-874

  ~~~
  status = SPDK_BDEV_IO_STATUS_FAILED;
  ~~~


### C4-full-lvstore. C4. A full lvstore: where is ENOSPC produced and flattened, what does a distinct NVMe status or queueing take, how is free space polled?

**Answer.** bs_allocate_cluster returns -ENOSPC when no cluster is free, and also when no metadata page is free for a new extent page; bs_allocate_and_copy_cluster fails the write with it at once. lvol_op_comp turns every error but -ENOMEM into a plain failure, so the host sees Internal Device Error. A distinct status is a five-line patch there (complete with Capacity Exceeded, which Linux maps to its no-space error); upstream would plausibly take it. Queueing until space is added fits the pass-through above the volume: hold the write, resubmit after a grow or fail after a timeout (dm-thin's default is 60 s). Inside blobstore it would be 100 to 150 lines. Free space is only polled: bdev_lvol_get_lvstores gives free_clusters. There is no event, and metadata-page usage is not reported at all.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** CSI pools start at an eighth of the volume and grow under load, so hold-while-full is required behaviour, and it belongs in the pass-through. That module must tell no-space from other failures: carry the five-line patch. Growing cures only cluster exhaustion; metadata-page exhaustion gives the same error and is not cured, so keep page margin and expose the counter.

**Evidence.**

- `lib/blob/blobstore.c` lines 184-188

  ~~~
  /* No more free clusters. Cannot satisfy the request */
  ~~~

- `lib/blob/blobstore.c` lines 2952-2956

  ~~~
  bs_user_op_abort(op, rc);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 868-874

  ~~~
  if (bserrno == -ENOMEM) { status = SPDK_BDEV_IO_STATUS_NOMEM; } else { status = SPDK_BDEV_IO_STATUS_FAILED;
  ~~~

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 816-820

  ~~~
  spdk_bs_free_cluster_count(bs)
  ~~~

- `scratchpad/review/linux-v7.0/drivers_nvme_host_core.c (Linux v7.0 drivers/nvme/host/core.c)` lines 286-287

  ~~~
  case NVME_SC_CAP_EXCEEDED: return BLK_STS_NOSPC;
  ~~~

- `scratchpad/review2/blobstore-patches-dmthin/dm-thin.c (Linux v7.0 drivers/md/dm-thin.c)` lines 34

  ~~~
  #define NO_SPACE_TIMEOUT_SECS 60
  ~~~


### C5-snapshot-race. C5. If all IO on the lvol is held and drained before bdev_lvol_snapshot, is the race gone, also for allocations from other paths?

**Answer.** Yes by reading; not run. Every allocation on a writable blob comes from a write or write-zeroes submitted to it, or from inflate or decouple. Inflate, decouple, resize and set-parent take the blob's operation lock, and snapshot returns -EBUSY while it is held. A clone's copy-on-write allocates in the clone, never in its snapshot, and only read-only blobs can have clones. So with host IO drained nothing can insert after the swap. Use the same drain when deleting a snapshot (the live lvol is its clone): that path rewrites the clone's extent pages outside the per-page queue. A module may quiesce only its own bdevs, so the drain belongs in a pass-through above the lvol; quiesce has no timeout. The upstream fix (Gerrit 29555) was still unmerged on 2026-12-02.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** This supports the author's suspendable pass-through and fixes where it must sit: above the lvols, at volume level, where one suspend covers the snapshots of all slices and yields a consistent volume snapshot. The instance used for mirror replacement sits under the lvstore and cannot serve as this drain. Agent rule: suspend around snapshot, snapshot delete, resize and set-parent. Carry 29555 as a guard against a missed drain, which would otherwise overwrite metadata page 0.

**Evidence.**

- `lib/blob/blobstore.c` lines 544-547

  ~~~
  blob->frozen_refcnt++;
  ~~~

- `lib/blob/blobstore.c` lines 9122-9129

  ~~~
  assert(ctx->extent_page != 0);
  ~~~

- `lib/blob/blobstore.c` lines 6925-6930

  ~~~
  if (_blob->locked_operation_in_progress) {
  ~~~

- `lib/blob/blobstore.c` lines 8364-8369

  ~~~
  blob_write_extent_page(ctx->clone, *extent_page, i * SPDK_EXTENTS_PER_EP, ctx->page,
  ~~~

- `lib/bdev/bdev.c` lines 11189-11192

  ~~~
  if (module != bdev->module) {
  ~~~

- `https://review.spdk.io/c/spdk/spdk/+/29555` lines commit message, status NEW, updated 2026-12-02

  ~~~
  blob_freeze_io() now waits, on each channel, until that channel's cluster allocation of the blob is complete.
  ~~~


### C6-load-and-thread. C6. What would an RPC that loads an lvstore from a named bdev on a chosen thread take? Is spdk_lvs_load_ext() usable from outside vbdev_lvol?

**Answer.** Loading a named bdev needs no patch: with auto-examine off, bdev_examine loads it on the app thread. Its limits: it answers before the load ends, reports no result, and a second call for the same bdev is refused, so a failed load can be retried only after the base bdev is registered again. A load RPC that returns the result is about 60 to 80 lines in the lvol module. A chosen thread is not small: the metadata thread is whichever thread calls spdk_bs_load, the lvol code never changes threads, and bdev register and unregister are asserted to run on the app thread, so every RPC and teardown path would need hops. spdk_lvs_load_ext() is public and exported, but the store it returns is unknown to the lvol bdev module: no lvol bdevs, no RPCs.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** Do not fork for thread placement. Keep the app thread's core free of NVMe-oF poll groups with nvmf_set_config poll_groups_mask and measure. A pass-through under the lvstore doubles as the load/unload handle: create it and call bdev_examine to load, delete it to unload, re-create it to retry a failed load. The agent must read bdev_lvol_get_lvstores to learn whether a load worked. Never call bdev_examine for a name before the bdev exists: it would then load at registration.

**Evidence.**

- `lib/bdev/bdev.c` lines 850-853

  ~~~
  if (bdev_examine_allowlist_check(name)) {
  ~~~

- `lib/bdev/bdev_rpc.c` lines 123-129

  ~~~
  spdk_jsonrpc_send_bool_response(request, true);
  ~~~

- `lib/blob/blobstore.c` lines 4040

  ~~~
  bs->md_thread = spdk_get_thread();
  ~~~

- `lib/lvol/lvol.c` lines 79

  ~~~
  lvs->thread = spdk_get_thread();
  ~~~

- `lib/bdev/bdev.c` lines 9461

  ~~~
  assert(spdk_thread_is_app_thread(NULL));
  ~~~

- `include/spdk/lvol.h` lines 339-340

  ~~~
  void spdk_lvs_load_ext(struct spdk_bs_dev *bs_dev, const struct spdk_lvs_opts *lvs_opts,
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1728-1730

  ~~~
  _vbdev_lvs_examine(struct spdk_bdev *bdev, struct spdk_lvs_req *ori_req,
  ~~~

- `module/event/subsystems/nvmf/nvmf_tgt.c` lines 221-223

  ~~~
  if (g_poll_groups_mask && !spdk_cpuset_get_cpu(g_poll_groups_mask, cpu)) {
  ~~~


### C7-unload-without-writing. C7. What does an unload write, and what happens if the base fails every write at that moment?

**Answer.** There is no unload RPC: an lvstore is unloaded when its base bdev is removed, or at shutdown. The unload reads the super block, then writes the used-page, used-blobid and used-cluster bitmaps and the super block with clean=1. If the base fails IO, -EIO is tolerated: the store is freed, the base descriptor closed and the claim released; other errors leave it loaded. One trap: if an lvol's blob is dirty then, for example after a metadata change that failed right after a load, its close reports -EIO, lib/lvol keeps the lvol counted as open, and the lvstore is never unloaded; the base stays claimed until the process restarts. Blobstore itself does close the blob, as its unit test shows. A tolerant close plus an abandon-unload is about 60 to 100 lines.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** A deposed controller node drops a store without writing by switching the module under the lvstore to an error state and then deleting it. That is only a second line: if the legs are still writable, the clean-flag and bitmap writes of a normal unload would land on them, so the fence at the disk nodes stays the real protection. Carry the small lvol fix, or accept a process restart in the dirty-blob case.

**Evidence.**

- `lib/blob/blobstore.c` lines 5895-5902

  ~~~
  Exception for EIO is made for hot-remove cases where the underlying
  ~~~

- `lib/blob/blobstore.c` lines 5937-5939

  ~~~
  ctx->super->clean = 1;
  ~~~

- `lib/lvol/lvol.c` lines 989-994

  ~~~
  if (lvolerrno < 0) {
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 430-433

  ~~~
  /* Lvol store can be unloaded once all lvols are closed. */
  ~~~

- `test/unit/lib/blob/blob.c/blob_ut.c` lines 3448-3458

  ~~~
  spdk_blob_close(blob, blob_op_complete, NULL);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 143-154

  ~~~
  vbdev_lvs_unload(lvs_bdev->lvs, NULL, NULL);
  ~~~


### C8-growth. C8. What caps growth, what would a patch to lift it mean, and how does the lvstore react when its base bdev grows?

**Answer.** The used-cluster bitmap lies between two other bitmaps. At creation, pages are reserved for max(clusters, metadata pages) bits; a grow is refused when the new bitmap needs more. So the ceiling is the larger of clusters x ratio / 100 and the current size rounded up to a bitmap page (about 32,700 clusters). Growing eight times needs ratio 800, which makes the metadata region and the unclean scan eight times larger. A creation option that reserves bitmap pages for a stated maximum, independent of the ratio, is about 60 to 70 lines with plumbing and changes no on-disk format: the grow check already takes the reserve from the super block. When the base grows nothing happens until bdev_lvol_grow_lvstore is called; it works online and does not clear the new region.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** dnv's CSI pools start at an eighth of the volume. Stock code then forces ratio 800 and a long scan; with the reserve option the ratio can stay near 10. 'Add a data group' needs a linear table under the lvstore that can append a mirror; stock concat cannot grow, so this is a third job for the author's pass-through (table reload under suspend), followed by bdev_lvol_grow_lvstore.

**Evidence.**

- `lib/blob/blobstore.c` lines 5726-5731

  ~~~
  max_used_cluster_mask_len = spdk_max(max_used_cluster_mask_len,
  ~~~

- `lib/blob/blobstore.c` lines 10066

  ~~~
  max_used_cluster_mask = ctx->super->used_blobid_mask_start - ctx->super->used_cluster_mask_start;
  ~~~

- `lib/blob/blobstore.c` lines 10079-10085

  ~~~
  used_cluster_mask_len > max_used_cluster_mask) {
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 156-168

  ~~~
  case SPDK_BDEV_EVENT_REMOVE: vbdev_lvs_hotremove_cb(bdev); break; default:
  ~~~

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 1011-1012

  ~~~
  spdk_bdev_update_bs_blockcnt(lvs->bs_dev);
  ~~~

- `doc/llm/csi.md` lines 1276-1277

  ~~~
  The pool starts with one data group of an eighth of the volume and grows one group at a time while the fill runs
  ~~~


### C9-allocation-window. C9. Anything else a production design must patch: can an acknowledged write still depend on metadata that is not yet written?

**Answer.** Yes, one more that no module can fix. The metadata thread sets the in-memory mapping before the extent page is written, and the IO path decides 'allocated' from that array alone. A second write to the same new cluster, from any thread, then goes straight to the device and can be acknowledged before the mapping is durable. A crash loses it: afterwards the cluster reads zeros, or the snapshot's data. This is upstream issue 2144 (opened 2021, closed without a fix). An open change, Gerrit 29556 (about 190 lines in blobstore.c plus tests), maps the cluster only after the page is persisted. Inferred from the source and from that change; not run.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** The stack tells hosts there is no write cache, so hosts never flush and every acknowledgement must already be durable. With cache-less drives this window is the remaining hole in that claim. If dnv states 'acknowledged means durable', 29556 belongs in the branch; if not, the gap must be written down, as dnv does today for its fsync gap.

**Evidence.**

- `lib/blob/blobstore.c` lines 159-174

  ~~~
  *cluster_lba = bs_cluster_to_lba(blob->bs, cluster);
  ~~~

- `lib/blob/blobstore.c` lines 9109-9129

  ~~~
  rc = blob_insert_cluster(ctx->blob, ctx->cluster_num, ctx->cluster);
  ~~~

- `lib/blob/blobstore.h` lines 645-656

  ~~~
  uint64_t lba = bs_blob_io_unit_to_lba(blob, io_unit);
  ~~~

- `https://review.spdk.io/c/spdk/spdk/+/29556` lines subject, status NEW, updated 2026-12-02

  ~~~
  lib/blob: don't complete I/O to a new cluster before its mapping is persisted
  ~~~

- `https://github.com/spdk/spdk/issues/2144` lines title

  ~~~
  [blobstore] cluster can be used by multiple threads before md persist finishes
  ~~~


### C9-other. C9. Other blobstore or lvol points a design on top of a custom mirror runs into.

**Answer.** Smaller points. (1) Metadata-page usage is not reported; add a counter to bdev_lvol_get_lvstores (about 15 lines) if the ratio is lowered. (2) lvol multiplies ratio by cluster count in 32 bits; ratio 800 wraps above about 5.4 million clusters; one-line fix. (3) Errors are flattened twice (blob_bdev to -EIO, lvol to a plain failure), so the mirror cannot pass an NVMe status up through an lvol. (4) Reset on an lvol always fails, so IO stuck below cannot be cancelled from above; the mirror must bound IO time itself. (5) A discard frees clusters one at a time, each with an unmap and a metadata write; cap command sizes with the subsystem options dmrsl and wzsl. (6) Metadata pages are updated in place and need 4 KiB atomic writes on every leg.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** None of these makes the fork much larger. Points 3 to 5 are design rules for the two modules and the agent: status translation in the top pass-through, IO time bounds in the mirror, small dmrsl and wzsl on host-facing subsystems. Point 6 is a drive requirement that 'no cache' does not imply: 4Kn format or an atomic write unit of at least 4 KiB.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 816-820

  ~~~
  spdk_bs_get_max_growable_size(bs)
  ~~~

- `lib/lvol/lvol.c` lines 663-670

  ~~~
  setup_lvs_opts(struct spdk_bs_opts *bs_opts, struct spdk_lvs_opts *o, uint32_t total_clusters,
  ~~~

- `module/blob/bdev/blob_bdev.c` lines 59-63

  ~~~
  bserrno = -EIO;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 958-964

  ~~~
  spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `lib/nvmf/nvmf_rpc.c` lines 269-275

  ~~~
  X(dmrsl)
  ~~~

- `doc/blob.md` lines 290-292

  ~~~
  This requires the backing device to support an atomic write size greater than or equal to the page size to guarantee that the operation is atomic.
  ~~~


### UPSTREAM-open-changes. Which of the candidate patches already exist upstream, and what does that mean for the fork?

**Answer.** Three exist as open, unmerged Gerrit changes (status NEW, last updated between 2026-11-17 and 2026-12-02; read on the web today through a summarising fetch tool, so check before relying on details): 29555 'never write an extent page over md page 0' (the snapshot race; the freeze waits for in-flight allocations; +134 lines in blobstore.c), 29556 'don't complete I/O to a new cluster before its mapping is persisted' (+188), and 29524 'add batched dirty recovery' (+1,163) with 29525 for lvol. None is in the 26.09 tree, which still has the assert, the early mapping and the serial scan. I found no upstream change for zero-on-allocate, a no-space status, a growth reserve or an unload without writes. blobstore.c had about a dozen merged fixes in the last 18 months, so a branch needs regular rebases.

**Basis:** `verified_in_source`. **Confidence:** medium.

**What it means for the design.** The branch can start from upstream's own pending work for three of the candidates instead of private patches, and the private ones should be offered upstream. The price is tracking reviews that may still change. Check each change's state before cherry-picking; the tree facts here are verified, the upstream status is web-read.

**Evidence.**

- `https://review.spdk.io/c/spdk/spdk/+/29555` lines subject, status NEW

  ~~~
  lib/blob: never write an extent page over md page 0
  ~~~

- `https://review.spdk.io/c/spdk/spdk/+/29556` lines subject, status NEW

  ~~~
  lib/blob: don't complete I/O to a new cluster before its mapping is persisted
  ~~~

- `https://review.spdk.io/c/spdk/spdk/+/29524` lines subject and commit message, status NEW

  ~~~
  The default is 0, which keeps the existing serial recovery.
  ~~~

- `lib/blob/blobstore.c` lines 9126

  ~~~
  assert(ctx->extent_page != 0);
  ~~~


### FORK-boundary. Can the blobstore and lvol changes live in the author's out-of-tree modules instead of a branch?

**Answer.** Not blobstore: lib/blob is a library with no hook at allocation, load or unload, and every change above sits inside static functions. Not the lvol behaviour either: the lvol bdev module keeps its lvstore list, examine path and completion mapping static. Two ways to hold the lvol-level changes: patch module/bdev/lvol in the branch (a few small patches), or keep an out-of-tree copy of the lvol bdev module (about 3,400 lines with its RPCs) built on the public lib/lvol API plus one internal header. The copy would also free RPC design and thread placement, but it must then be maintained whole. The spdk_bs_dev interface is public, yet the stock lvol module always creates blob_bdev, so a custom device cannot be slipped in.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the design.** The author's split holds: mirror and pass-through out of tree, plus a branch with a short patch series in lib/blob and the lvol module. 'No custom branch at all' is not reachable for this layer. Nothing in this area needs changes to the bdev layer or the NVMe-oF target.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol.c` lines 20-21

  ~~~
  static TAILQ_HEAD(, lvol_store_bdev) g_spdk_lvol_pairs = TAILQ_HEAD_INITIALIZER(
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1743-1744

  ~~~
  rc = spdk_bdev_create_bs_dev_ext(bdev->name, vbdev_lvs_base_bdev_event_cb,
  ~~~

- `include/spdk/blob.h` lines 183-256

  ~~~
  struct spdk_bs_dev {
  ~~~

- `lib/lvol/spdk_lvol.map` lines public functions list

  ~~~
  spdk_lvs_load_ext;
  ~~~


### LIST. The one list: patches that are unavoidable, patches that are optional, and things that need no patch.

**Answer.** Unavoidable (about 350 lines without tests): zero-on-allocate; the allocation-window fix (take 29556) if acknowledged must mean durable; a distinct no-space status; the growth-reserve option if slices grow by more than a few percent. Optional: the snapshot-race guard (29555); batched recovery (29524, 29525); a failed flag in blobstore; tolerant close and abandon-unload; a load RPC; the metadata-page counter and the 32-bit fix. Avoid: metadata-thread placement, flush plumbing, queue-on-full inside blobstore, NVMe status pass-through. No patch: loading by bdev_examine; draining by the pass-through for snapshot, snapshot delete and resize; latch-on-error and write-free teardown by the module under the lvstore; free-space polling; discard caps (dmrsl, wzsl); a core for the app thread (poll_groups_mask); an owner or epoch record in the mirror's own metadata; growth by a table under the lvstore plus bdev_lvol_grow_lvstore.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the design.** Fork size for this area: four small changes now, three more worth carrying as guards or conveniences, and one large optional one (batched recovery). Everything else is work for the mirror, the pass-through, the agent or configuration. Line counts are my estimates, except those of the three upstream changes.

**Evidence.**

- (no evidence listed)

## Advice (reader's list)

- Keep one small SPDK branch for this layer, confined to lib/blob/blobstore.c, lib/lvol/lvol.c and module/bdev/lvol: zero-on-allocate as an opt-in flag, Gerrit 29556 for the allocation window, a Capacity Exceeded status for -ENOSPC, and a bitmap-reserve option for growth. Add 29555 as a guard. Take batched recovery (29524, 29525) only if measured failover time demands it.
- Use the pass-through at two levels. Above the volume: drain before snapshot, snapshot delete, resize and set-parent; hold writes while the store is full; turn plain failures into a path-related status. Under the lvstore, on top of the mirror: hold for mirror replacement; an error state that fails all IO (latch on first error, write-free teardown); create and delete as the load/unload handle; a linear table that can append a mirror for growth.
- Requirements this layer puts on the mirror: forward WRITE_ZEROES and UNMAP as commands; never return a transient error (queue, then fail and stay failed); bound every IO in time, because quiesce and blobstore have no timeouts and a reset does not pass an lvol; make the metadata region identical on all legs before the lvstore reads it after a crash.
- Once zero-on-allocate is in, let the mirror keep its in-use map from the IO it sees: a write-zeroes or full-cluster write marks a region used, a whole-region unmap marks it free. That gives the skip map for rebuild and clone without a blobstore API. Keep the default unmap on lvol delete so the mirror sees releases.
- Configuration, no code: bdev_auto_examine off; clear_method none when creating CN lvstores once zero-on-allocate is in (saves a whole-device unmap); a ratio near 10 with the reserve option; dmrsl and wzsl on host-facing subsystems; poll_groups_mask to keep the app thread's core free of NVMe-oF poll groups.
- Tests to own: a base whose unmap leaves data (the upstream unit-test device zeroes on unmap); crash injection inside an allocation; snapshot and snapshot delete under write load; base failure during a metadata change followed by teardown; an unclean load timed on the lab for the chosen cluster size, ratio and slice size.
- Do not let 'the drives have no cache' stand in for two other drive properties this stack needs: 4 KiB atomic writes (4Kn format or an atomic write unit of at least 4 KiB) and a native Write Zeroes command.

## Risks (reader's list)

- Without the allocation-window fix an acknowledged write can be lost when a controller node crashes during the allocation of its cluster; hosts never flush because the namespace reports no write cache.
- After a metadata write error the loaded lvstore is inconsistent in memory. If neither the base latches nor blobstore is patched, later writes can land in a cluster that was handed to another lvol.
- A snapshot or snapshot delete taken without a full drain can write an extent page over metadata page 0, after which the lvstore does not load; the guard (29555) is not merged upstream.
- Teardown can hang when a blob is dirty and the base fails: the lvstore is never unloaded and the base stays claimed until the SPDK process restarts, which stops every pool on that controller node.
- bdev_examine gives no result, can be issued once per bdev, and a name examined before its bdev exists is loaded automatically at registration.
- With a low ratio, metadata pages can run out before clusters do; the error is the same no-space error, no RPC shows it coming, and growing the store does not cure it.
- Three of the wanted changes are unmerged upstream reviews that may change, and blobstore.c receives frequent fixes; the branch needs regular rebases and its own regression tests.
- All lvstores of a process share the app thread for metadata work; more slices per volume means more stores on it, and each blob metadata sync copies the blob's whole cluster array.
- Memory grows with provisioned size: 16 bytes per cluster of logical size per open blob, snapshots included, and every lvol of a loaded store stays open.
- If any hop (mirror, bdev_nvme, disk-node lvol, drive) emulates write-zeroes with real writes, zero-on-allocate costs a cluster of written zeros per leg on every first write.

## Questions the reader could not settle

- Growth model: do CSI slices keep starting at an eighth of the volume and growing (then the reserve option, or ratio 800 with batched recovery, is needed), or does thin provisioning move to the disk nodes so that controller-node stores are created at full size?
- Cluster size: 1 MiB (dnv's default block) or 4 MiB? It trades zeroing and copy-on-write cost against scan length, metadata size and memory.
- Does dnv state 'acknowledged means durable' for the SPDK data plane? If yes, the allocation-window fix is mandatory; if no, the gap has to be documented.
- How long does a cluster-sized Write Zeroes take on the chosen drives, and is it a native command on every hop?
- Do the drives write 4 KiB atomically? 'No cache' does not imply it.
- Will upstream merge 29555, 29556 and 29524, and in what form? They were open on 2026-12-02; I read their state through a summarising web fetch.
- What is the real unclean-load time on the lab for the chosen sizes? All times here are computed from an assumed 100 microseconds per read; nothing was run.
