# SPDK lvol features: snapshots, clones, external snapshots, thick lvols as sides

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

lvol can stand in for dm-thin and for disk-node extents, but not as a drop-in. The code supports: thick lvols as sides (metadata-only create, online grow), thin lvols with cheap snapshots and clones, external-snapshot clones, inflate, shallow copy. Against the plan as written: (1) snapshot creation does not drain in-flight cluster allocations; a known bug can abort SPDK or overwrite the lvstore super blob, and this tree has no fix. (2) No snapshot across lvstores; a striped volume needs a distributed quiesce and a new RPC. (3) Every failover is an unclean lvstore load that reads all metadata pages one by one. (4) Flush never passes an lvol and reset on an lvol always fails; both break assumptions of the ticket document. (5) A bdev takes one exclusive claim: a slice lvol cannot be a raid0 member and an exported namespace at once. (6) Auto examine must be off, or nested and tenant data gets claimed. (7) Thin lvols rely on free clusters reading as zeroes. (8) No low-space event, a full pool shows as a generic error, growth is capped at creation. (9) esnap clone plus inflate is not dm-clone: it copies holes, ends thick, and has no throttle, cancel or progress. (10) No allocation map across NVMe-oF or raid. Expect to carry blobstore patches.

## Findings

### Q1a-snapshot-cost. Q1. Snapshot and clone semantics; cost of taking a snapshot and how long IO is frozen

**Answer.** A snapshot is a new read-only lvol that takes over the lvol's cluster map by a pointer swap; the lvol becomes a thin clone of it. Clones can be made only from snapshots or read-only lvols. IO on the lvol is frozen (queued, not failed) across three small metadata syncs. Extent pages are not rewritten; only the metadata page chain is (about one page per 500 extent pages, one extent page per 512 clusters), plus an in-memory copy of the cluster array per sync. So the cost is a handful of 4 KiB writes: milliseconds, more when the lvstore sits on raid1 over the network. Not measured. A crash in the middle is repaired at the next load.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan: creating a snapshot is cheap enough to replace dm-thin snapshots. The trouble is in what the freeze does not cover (see Q2a).

**Evidence.**

- `lib/blob/blobstore.c` lines 6841-6842

  ~~~
  /* swap cluster maps */
  bs_snapshot_swap_cluster_maps(newblob, origblob);
  ~~~

- `lib/blob/blobstore.c` lines 2533-2534

  ~~~
  /* No change in size occurred */
  blob_persist_generate_new_md(ctx);
  ~~~

- `lib/blob/blobstore.c` lines 3198-3199

  ~~~
  if (blob->frozen_refcnt) {
  /* This blob I/O is frozen */
  ~~~


### Q1b-chain-and-cow. Q1. How reads and writes behave on a snapshot chain

**Answer.** A read of a cluster the lvol does not own is handed to the parent blob, level by level, in memory (no extra disk IO per level). Each level takes one of 512 per-thread request slots (a compile-time constant), so chain depth times concurrent reads per thread must stay below 512, else the IO gets NOMEM and is retried. The first write to such a cluster copies the whole cluster from the parent (4 MiB by default), persists one extent page on the metadata thread, then writes. Only one allocation is in flight per thread for all lvols of an lvstore. The metadata thread is the app thread, shared by all lvstores of the process.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds design work. Cluster size must be chosen on purpose: small clusters make copy-on-write cheap but multiply metadata and failover replay time (Q8c). Expect a write-latency hit after each snapshot and waiting between volumes of one slice.

**Evidence.**

- `lib/blob/blob_bs_dev.c` lines 149-150

  ~~~
  spdk_blob_io_readv_ext(b->blob, channel, iov, iovcnt, lba, lba_count,
  blob_bs_dev_read_cpl, cb_args, ext_opts);
  ~~~

- `lib/blob/blobstore.c` lines 2981-2982

  ~~~
  /* Read cluster from backing device */
  bs_sequence_read_bs_dev(ctx->seq, blob->back_bs_dev, ctx->buf,
  ~~~

- `lib/blob/blobstore.c` lines 2897-2899

  ~~~
  /* There are already operations pending. Queue this user op
   * and return because it will be re-executed when the outstanding
   * cluster allocation completes. */
  ~~~

- `lib/lvol/lvol.c` lines 16

  ~~~
  #define SPDK_LVOL_BLOB_OPTS_CHANNEL_OPS 512
  ~~~


### Q1c-delete-and-limits. Q1. Deleting a snapshot that has clones; limits

**Answer.** A snapshot with more than one clone cannot be deleted (-EBUSY / -EPERM). With exactly one clone it is merged into the clone, metadata only, while the clone's IO is frozen; each extent page both own is rewritten one by one. If a metadata write fails after that freeze, the error path does not unfreeze: the volume's IO hangs. There is no fixed limit on snapshots. Each blob costs a metadata page and 16 bytes of RAM per cluster of its size (allocated or not), and all lvols of a loaded lvstore stay open. Discards free space only on thin lvols that have no parent.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: the control plane must defer deleting a snapshot that still has several clones (dm-thin has no such rule), and the delete error path needs hardening. Memory must be budgeted by provisioned size.

**Evidence.**

- `lib/blob/blobstore.c` lines 8544-8546

  ~~~
  if (snapshot_entry->clone_count > 1) {
  SPDK_ERRLOG("Cannot remove snapshot with more than one clone\n");
  return -EBUSY;
  ~~~

- `lib/blob/blobstore.c` lines 8386-8388

  ~~~
  SPDK_ERRLOG("Failed to sync MD with xattr on blob\n");
  ctx->bserrno = bserrno;
  delete_snapshot_cleanup_clone(ctx, 0);
  ~~~

- `lib/blob/blobstore.c` lines 596

  ~~~
  clusters = calloc(blob->active.num_clusters, sizeof(*blob->active.clusters));
  ~~~


### Q2a-freeze-does-not-drain. Q2. Is snapshot creation atomic with respect to in-flight IO on that lvol?

**Answer.** No. The freeze only makes new IO queue; it does not wait for IO or cluster allocations already in flight. An allocation whose metadata insert reaches the metadata thread after the cluster-map swap finds the lvol's extent table emptied. Debug build: assert(ctx->extent_page != 0) aborts SPDK. Release build: the extent page is written over metadata page 0, the lvstore super blob, and the lvstore will not load again. Trigger: a snapshot under write load of a volume that already has a parent, or two threads allocating in the same 512-cluster range. I found no guard in this tree. Public reports describe the same failure (spdk/spdk issue 3113; longhorn/longhorn issue 14353, fixed only in Longhorn's fork; read on the web today).

**Basis:** `inferred_from_source`. **Confidence:** high.

**What it means for the plan.** Blocks snapshots under load until handled. The plan must drain host IO on the lvol before every snapshot (it needs that anyway, Q2b) and should carry a fix in its SPDK copy. Medium work; loss of a whole slice if missed.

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

- `lib/blob/blobstore.c` lines 9125-9126

  ~~~
   * It was already claimed in the used_md_pages map and placed in ctx. */
  assert(ctx->extent_page != 0);
  ~~~

- `lib/blob/blobstore.c` lines 6656-6658

  ~~~
  extent_page_temp = blob1->active.extent_pages;
  blob1->active.extent_pages = blob2->active.extent_pages;
  blob2->active.extent_pages = extent_page_temp;
  ~~~


### Q2b-no-cross-lvstore-snapshot. Q2. Is there an atomic snapshot across lvstores, and what must the control plane do for a striped volume?

**Answer.** There is none. The blobstore call and the RPC take one lvol of one lvstore; a search of the lvol and blobstore code and docs for group, consistency or quiesce found nothing. For a volume striped over N slice lvstores with several active front ends the control plane must: stop and drain host writes for that volume on every active CN (local and relayed), snapshot each slice lvol, resume, and undo on partial failure, all within the host IO timeout. SPDK has the C functions for the pause (spdk_nvmf_subsystem_pause per namespace, spdk_bdev_quiesce) but no JSON-RPC for either; the project's SPDK app must add one.

**Basis:** `not_found`. **Confidence:** high.

**What it means for the plan.** Adds work: a distributed quiesce protocol across all active CNs plus a new RPC. Today one primary suspends one dm device; with several active CNs this is new and must fit with the ticket scheme.

**Evidence.**

- `schema/schema.yaml` lines 4532-4541

  ~~~
  description: UUID or alias of the logical volume to create a snapshot from
  ~~~

- `lib/blob/blobstore.c` lines 6958

  ~~~
  spdk_bs_create_snapshot(struct spdk_blob_store *bs, spdk_blob_id blobid,
  ~~~

- `include/spdk/nvmf.h` lines 751-752

  ~~~
   * a namespace ID is provided, all commands to that namespace are quiesced and incoming
   * commands for that namespace are queued until the subsystem is resumed.
  ~~~


### Q3a-esnap-requirements. Q3. External snapshot (esnap) clones: semantics, requirements on the external bdev, read and write path, what is persisted

**Answer.** bdev_lvol_clone_bdev makes a thin lvol whose unallocated clusters read from another bdev. That bdev is opened read-only and claimed read-only-many, so nothing in the process may hold it for writing: not an exported namespace, a raid member or an lvstore base. It is remembered by its UUID, so the UUID must be stable. Its size must be a whole multiple of the cluster size and its block size must divide the lvstore's. Persisted: the UUID (internal xattr), a flag, and the cluster map of what has been copied. A write copies the whole cluster from the external bdev first; there is no zero skip and no copy offload for esnaps.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Gives a real 'hydrate from a read-only source' primitive, with the limits listed in Q4 and Q7.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol.c` lines 1956-1957

  ~~~
  rc = spdk_bdev_create_bs_dev(uuid_str, false, NULL, 0,
  vbdev_lvol_esnap_bdev_event_cb, NULL, &bs_dev);
  ~~~

- `module/blob/bdev/blob_bdev.c` lines 346-347

  ~~~
  claim_type = blob_bdev->write ? SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE :
  SPDK_BDEV_CLAIM_READ_MANY_WRITE_NONE;
  ~~~

- `lib/lvol/lvol.c` lines 1252-1253

  ~~~
  if ((size_bytes % cluster_sz) != 0) {
  SPDK_ERRLOG("Cannot create '%s/%s': size %" PRIu64 " is not an integer multiple of "
  ~~~

- `schema/schema.yaml` lines 4567-4568

  ~~~
  in the logical volume's metadata for use while the lvolstore is loading. For this reason,
  it is important that the bdev chosen has a static UUID.
  ~~~


### Q3b-esnap-missing. Q3. What happens when the external bdev is missing at load time, appears later, or goes away

**Answer.** Missing at load: the lvol is kept but marked degraded and gets no bdev, so there is no IO at all, not even to clusters already copied. When a bdev with that UUID registers, the lvol module's examine callback hot-plugs it and creates the bdevs; this runs from the examine path, so it needs auto examine or the bdev's name on the examine allowlist. If the external bdev goes away at run time, the lvol module only logs an 'unsupported event': the descriptor stays open, reads of uncopied clusters and copy-on-write fail, and nothing marks the lvol degraded or reconnects it.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work if esnap is used with a remote source: loss of the source during hydration is not handled and must be built.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol.c` lines 1165-1166

  ~~~
  SPDK_NOTICELOG("lvol %s: blob is degraded: deferring bdev creation\n",
  lvol->unique_id);
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1657

  ~~~
  if (spdk_lvs_notify_hotplug(uuid_str, sizeof(uuid_str), vbdev_lvs_hotplug, bdev)) {
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1915-1916

  ~~~
  SPDK_NOTICELOG("bdev name (%s) received unsupported event type %d\n",
  spdk_bdev_get_name(bdev), type);
  ~~~


### Q4-inflate-decouple. Q4. bdev_lvol_inflate and bdev_lvol_decouple_parent: what they do, IO during the run, resume, cancel, throttle, holes

**Answer.** Inflate allocates every unallocated cluster and removes the parent; holes of a snapshot chain are allocated without a copy. Decouple copies only what the immediate parent owns and stays thin. For an esnap clone both do the same: every cluster is read from the external bdev, holes included, and the lvol ends thick; no RPC makes it thin again. IO continues during the run; snapshot, resize and delete return -EBUSY until it ends. The copy runs one cluster at a time on the app thread. The RPC answers only at the end: no progress, throttle or cancel. After a restart nothing resumes by itself; a new call skips clusters already allocated.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: to use inflate for migration or cross-pool clone, cancel, throttle, progress and hole skipping must be written into the blobstore, and the agent must cope with an RPC that blocks for the whole copy.

**Evidence.**

- `lib/blob/blobstore.c` lines 7275-7280

  ~~~
   * It would be better to rely on back_bs_dev->is_zeroes(), to determine which
   * clusters require allocation. Until there is a blobstore consumer that
  ~~~

- `lib/blob/blobstore.c` lines 7141

  ~~~
  _blob->invalid_flags = _blob->invalid_flags & ~SPDK_BLOB_THIN_PROV;
  ~~~

- `lib/blob/blobstore.c` lines 7178-7180

  ~~~
  if (blob->active.clusters[cluster] != 0) {
  /* Cluster is already allocated */
  return false;
  ~~~

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 554

  ~~~
  spdk_lvol_inflate(lvol, rpc_bdev_lvol_inflate_cb, request);
  ~~~


### Q5-shallow-copy. Q5. Shallow copy: what it does and its constraints

**Answer.** It copies only the clusters that one read-only lvol itself owns (not its parents', not holes) to the same offsets of another bdev. The source must be read-only, in practice a snapshot. The destination must be at least as large, with a compatible block size, and is claimed for writing. It runs one cluster at a time on the app thread. The start RPC returns an operation id; the check RPC returns copied and total clusters and a state, kept in memory only. No cancel, throttle or resume. The docs name its purpose: rebuilding a snapshot stack in another lvstore layer by layer, with bdev_lvol_set_parent to re-link.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** A possible building block for moving snapshot layers between pools (each layer copied while read-only). It keeps thin layout, unlike inflate. It is not a dm-clone replacement.

**Evidence.**

- `lib/blob/blobstore.c` lines 7490-7491

  ~~~
  if (!spdk_blob_is_read_only(_blob)) {
  SPDK_ERRLOG("blob 0x%" PRIx64 " shallow copy, blob must be read only\n", _blob->id);
  ~~~

- `lib/blob/blobstore.c` lines 7456-7458

  ~~~
  while (ctx->cluster < _blob->active.num_clusters) {
  if (_blob->active.clusters[ctx->cluster] != 0) {
  break;
  ~~~

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 1086-1087

  ~~~
  status->operation_id = ++g_shallow_copy_count;
  status->total_clusters = spdk_blob_get_num_allocated_clusters(src_lvol->blob);
  ~~~


### Q6-set-parent. Q6. bdev_lvol_set_parent and bdev_lvol_set_parent_bdev

**Answer.** set_parent makes a thin lvol a clone of a snapshot in the same lvstore; both must have the same number of clusters. set_parent_bdev makes it an esnap clone of a bdev whose size is a whole multiple of the cluster size, stored by UUID. The previous parent may be a snapshot, an esnap, or none. IO is frozen for the switch, then the metadata is synced. Neither call looks at data: the caller must know that the new parent holds what the lvol's unallocated clusters are meant to read.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports re-linking after a layer copy or after a source moved to another bdev. Small.

**Evidence.**

- `lib/blob/blobstore.c` lines 7752-7753

  ~~~
  if (!spdk_blob_is_thin_provisioned(blob)) {
  SPDK_ERRLOG("blob is not thin-provisioned\n");
  ~~~

- `lib/blob/blobstore.c` lines 7713-7714

  ~~~
  if (blob->active.num_clusters != snapshot->active.num_clusters) {
  SPDK_ERRLOG("parent blob has a number of clusters different from child's ones\n");
  ~~~

- `lib/blob/blobstore.c` lines 7954-7955

  ~~~
  if ((esnap_dev_size % cluster_sz) != 0) {
  SPDK_ERRLOG("Esnap device size %" PRIu64 " is not an integer multiple of "
  ~~~


### Q7-dm-clone-comparison. Q7. Could 'esnap clone plus inflate' replace dm-clone? Gaps

**Answer.** It matches dm-clone on: IO during hydration, reads of uncopied regions from the source, writes to the destination only, and a persistent record (the cluster map). Gaps: (1) nothing is skipped: discards are ignored and no bitmap can be handed in, so every cluster is copied and a thin source becomes fully allocated; (2) the destination ends thick; (3) no throttle, pause, cancel or progress, and the RPC blocks; (4) no automatic resume after restart; (5) loss of the source is not handled; (6) a write covering a whole cluster still copies it first; (7) one esnap per lvol, so for a striped volume source and destination need the same stripe layout; (8) the source needs a stable UUID and no writer.

**Basis:** `inferred_from_source`. **Confidence:** high.

**What it means for the plan.** Does not replace dm-clone as it is. Whichever route the plan takes (esnap or a modified raid1), hole awareness and control of the background copy are new code. Large.

**Evidence.**

- `module/blob/bdev/blob_bdev.c` lines 452-454

  ~~~
  bdev_blob_is_zeroes(struct spdk_bs_dev *dev, uint64_t lba, uint64_t lba_count)
  {
  return false;
  ~~~

- `lib/blob/blobstore.c` lines 7145

  ~~~
  /* For now, esnap clones always have allocate_all set. */
  ~~~

- `doc/blob.md` lines 475-476

  ~~~
  offloaded to the device. Neither of these optimizations are available when the back device is an
  external snapshot.
  ~~~


### Q8a-thick-create-delete. Q8. Thick lvols as disk-node sides: create cost, clear method, defaults, contiguity, delete cost

**Answer.** Creating a thick lvol is metadata only: an in-memory loop claims the lowest free clusters, then one 4 KiB write per 512 clusters plus the metadata chain. No data is cleared at creation; clearing (unmap by default) happens on delete and shrink, and once for the whole device at lvstore creation. Defaults: 4 MiB clusters, one metadata page reserved per cluster. Clusters are contiguous on a fresh lvstore and may be spread over holes later; that costs nothing on SSD (array lookup, no run-length metadata). Delete zeroes the metadata pages, then unmaps (or writes zeroes to, or leaves) each contiguous run.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Supports the plan: thick lvols fit disk-node sides. Use a large cluster size on disk nodes, because metadata, load time and replay time all scale with the number of clusters.

**Evidence.**

- `lib/blob/blobstore.c` lines 2358-2359

  ~~~
  for (i = num_clusters; i < sz; i++) {
  bs_allocate_cluster(blob, i, &cluster, &lfmd, true);
  ~~~

- `lib/blob/blobstore.c` lines 2473

  ~~~
  /* Only write out Extent Pages when blob was resized. */
  ~~~

- `lib/lvol/lvol.c` lines 619-621

  ~~~
  o->cluster_sz = SPDK_LVS_OPTS_CLUSTER_SZ;
  o->clear_method = LVS_CLEAR_WITH_UNMAP;
  o->num_md_pages_per_cluster_ratio = 100;
  ~~~

- `lib/util/bit_array.c` lines 443-444

  ~~~
  spdk_bit_array_set(pool->array, bit_index);
  pool->lowest_free_bit = spdk_bit_array_find_first_clear(pool->array, bit_index);
  ~~~


### Q8b-resize-names-readonly. Q8. Online grow and shrink; names, UUIDs and aliases; the read-only flag

**Answer.** Grow is online and raises a resize event to users; the tree tests raid over lvols growing. Shrinking an lvol that is open fails with -EBUSY at the bdev layer, but only after the blob was already shrunk and its clusters released: unsafe for an exported side. The read-only flag is one-way and cannot serve as a temporary fence. The bdev name is the lvol UUID, generated by SPDK with no RPC parameter to choose it; the alias is lvstore/name; names are up to 63 characters; lvstore names must be unique in the process. Sizes are given in MiB and rounded up to a cluster.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Small: the agent must record UUIDs or address lvols by alias, never shrink a side that is in use, and fence at the NVMe-oF host list rather than with the read-only flag.

**Evidence.**

- `lib/bdev/bdev.c` lines 5801-5803

  ~~~
  if (!TAILQ_EMPTY(&bdev->internal.open_descs) &&
      bdev->blockcnt > size) {
  ret = -EBUSY;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1430

  ~~~
  lvolerrno = spdk_bdev_notify_blockcnt_change(lvol->bdev, total_size / lvol->bdev->blocklen);
  ~~~

- `lib/blob/blobstore.c` lines 8817

  ~~~
  blob->data_ro_flags |= SPDK_BLOB_READ_ONLY;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 1187

  ~~~
  bdev->name = lvol->unique_id;
  ~~~


### Q8c-unclean-load. Q8. Practical limits: load time and memory

**Answer.** After an unclean stop the blobstore rebuilds its bitmaps by reading every metadata page, one 4 KiB read after another. The page count is clusters times ratio / 100, ratio 100 by default: 262,144 serial reads for 1 TiB with 4 MiB clusters, about a million with 1 MiB clusters. Every failover of a slice owner is an unclean load, done through raid1 and the network; a crashed disk node pays it per disk. After that every lvol is opened (extent pages read one at a time) and stays open. The ratio is fixed at lvstore creation; lowering it shortens the replay but also caps the number of blobs and the room to grow.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds failover time that grows with slice size; dm-thin has no such step. Cluster size and metadata ratio must be sized and the replay measured on real hardware before committing.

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

- `lib/lvol/lvol.c` lines 670

  ~~~
  bs_opts->num_md_pages = (o->num_md_pages_per_cluster_ratio * total_clusters) / 100;
  ~~~


### Q9a-space-reporting. Q9. How space is reported; is there an event when an lvstore runs low; growth

**Answer.** bdev_lvol_get_lvstores gives total_data_clusters, free_clusters, cluster_size and max_growable_size; bdev_lvol_get_lvols and bdev_get_bdevs give num_allocated_clusters per lvol (own clusters only). There is no low-space event or threshold: a search for notify, threshold and watermark found nothing, and the only notify types are bdev register, unregister and resize. The agent must poll. Growing needs the bdev_lvol_grow_lvstore RPC (the base bdev's resize event is not handled) and is capped by bitmap space reserved at creation: with defaults only up to the next ~32,700 clusters. The tree's own grow test creates the lvstore with ratio 300. Lvstores cannot shrink.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: dnv's auto-grow becomes polling with early thresholds. Room to grow must be bought at creation with more metadata pages (which lengthens unclean loads), or growth is done by adding slices.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol_rpc.c` lines 816-817

  ~~~
  spdk_json_write_named_uint64(w, "total_data_clusters", spdk_bs_total_data_cluster_count(bs));
  spdk_json_write_named_uint64(w, "free_clusters", spdk_bs_free_cluster_count(bs));
  ~~~

- `lib/blob/blobstore.c` lines 10081-10083

  ~~~
  used_cluster_mask_len > max_used_cluster_mask) {
  SPDK_DEBUGLOG(blob, "No space to grow blobstore\n");
  bs_grow_live_done(ctx, -ENOSPC);
  ~~~

- `schema/schema.yaml` lines 4490-4491

  ~~~
  Growth is limited by the number of metadata pages allocated when the lvstore was created,
  and its specific max size can be found using the `max_growable_size` parameter from the
  ~~~

- `lib/bdev/bdev.c` lines 2416-2418

  ~~~
  spdk_notify_type_register("bdev_register");
  spdk_notify_type_register("bdev_unregister");
  spdk_notify_type_register("bdev_resize");
  ~~~


### Q9b-enospc-status. Q9. What a write gets when the lvstore is full, and what NVMe status the host sees

**Answer.** A write that needs a cluster when none is free fails at once with -ENOSPC inside the blobstore. The lvol bdev turns every error except -ENOMEM into a generic failure, the bdev layer turns that into NVMe generic status Internal Device Error, and the target does not set Do Not Retry on this path. So the host sees Internal Device Error (06h) with DNR 0, not Capacity Exceeded, and cannot tell a full pool from a broken one. There is no 'hold writes while full' mode. That Linux retries such a status a few times and then reports an IO error comes from the plan's ticket document and my memory; it is not checked here.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work: map ENOSPC to a meaningful status (a change in the lvol bdev) and keep headroom, because there is no grace period like dm-thin's queue-when-full.

**Evidence.**

- `lib/blob/blobstore.c` lines 185-187

  ~~~
  if (*cluster == UINT32_MAX) {
  /* No more free clusters. Cannot satisfy the request */
  return -ENOSPC;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 871-872

  ~~~
  } else {
  status = SPDK_BDEV_IO_STATUS_FAILED;
  ~~~

- `lib/bdev/bdev.c` lines 8355-8356

  ~~~
  *sct = SPDK_NVME_SCT_GENERIC;
  *sc = SPDK_NVME_SC_INTERNAL_DEVICE_ERROR;
  ~~~


### Q10-allocation-map. Q10. Is there an API or RPC for the allocation map, or seek data/hole, so that rebuild or migration can skip unwritten regions?

**Answer.** No RPC returns the map, only counts. The lvol bdev answers SEEK_DATA and SEEK_HOLE from the lvol's own cluster map: clusters held by a snapshot look like holes, and a thick lvol has no holes. Only the lvol module implements these IO types; bdev_nvme and raid do not, so the information stops at the first NVMe-oF hop or raid. The target advertises NVMe Get LBA Status only when the application registers its own admin handler. The blobstore's used-cluster bitmap is not exported. Disk-node sides are thick, so a raid1 rebuild or a copy cannot skip unused space without new code.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Adds work if rebuild or migration should skip unused space: an RPC or a Get LBA Status handler plus initiator support, or a hint from the CN lvstore down to raid1. Otherwise every leg rebuild is a full copy.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol.c` lines 894-895

  ~~~
  bdev_io->u.bdev.seek.offset = spdk_blob_get_next_allocated_io_unit(lvol->blob,
  bdev_io->u.bdev.offset_blocks);
  ~~~

- `lib/nvmf/ctrlr.c` lines 3407

  ~~~
  cdata->oacs.glss = g_nvmf_custom_admin_cmd_hdlrs[SPDK_NVME_OPC_GET_LBA_STATUS].hdlr !=
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 1066-1067

  ~~~
  default:
  return false;
  ~~~


### Q11a-claims. Q11. Nesting: claims

**Answer.** The NVMe-oF target and the raid module both take the exclusive claim on a bdev, and a second claim of any kind fails with -EPERM. So in one SPDK process an lvol cannot be a raid0 member and an exported namespace, nor a namespace in two subsystems. The reviewer's reading needs exactly that on the owner CN: its local slice lvol sits in its own raid0 and is exported to the other CNs. Ways out: the owner attaches its own export through a loopback bdev_nvme (a raid test in the tree connects back to its own target this way), or nvmf and raid are patched to use the shared claim type that the bdev layer already has.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** Contradicts the reviewer's reading as written. Adds either a loopback hop for local IO or a source patch. Medium.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2628

  ~~~
  rc = spdk_bdev_module_claim_bdev(ns->bdev, ns->desc, &ns_bdev_module);
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3494

  ~~~
  rc = spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if);
  ~~~

- `lib/bdev/bdev.c` lines 9500-9503

  ~~~
  if (bdev->internal.claim_type != SPDK_BDEV_CLAIM_NONE) {
  LOG_ALREADY_CLAIMED_ERROR("already claimed", bdev);
  ~~~


### Q11b-examine. Q11. Nesting: examine

**Answer.** Auto examine is on by default: the lvol, raid and gpt modules read every new bdev and claim it if they find their format. In this plan bdevs hold other layers' or tenants' data. A disk-node side holds the CN's raid superblock, whose member UUID matches the side's UUID, so the disk node's raid module would claim the side and the export fails. Without a raid superblock the CN lvstore sits at LBA 0 of each leg and any node seeing one leg would load it from that leg. A tenant's GPT or lvstore in a slice lvol is picked up the same way. Auto examine must be off and agents must examine by name.

**Basis:** `inferred_from_source`. **Confidence:** high.

**What it means for the plan.** Adds a mandatory configuration rule (auto examine off on every node) and explicit bdev_examine steps in the agents. Small work; wrong or corrupted assembly if missed.

**Evidence.**

- `lib/bdev/bdev.c` lines 45

  ~~~
  #define SPDK_BDEV_AUTO_EXAMINE true
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 35-36

  ~~~
  .examine_config = vbdev_lvs_examine_config,
  .examine_disk = vbdev_lvs_examine_disk,
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3887

  ~~~
  if (spdk_uuid_compare(&sb_base_bdev->uuid, spdk_bdev_get_uuid(bdev)) == 0) {
  ~~~

- `module/bdev/raid/bdev_raid.c` lines 3514

  ~~~
  if (raid_bdev->superblock_enabled) {
  ~~~


### Q11c-flush-reset-errors. Q11. Nesting: IO types an lvol passes down (flush, reset, error status)

**Answer.** The lvol bdev supports read, write, unmap, write zeroes, reset and seek only. The blobstore never issues a flush, and the NVMe-oF target answers a host Flush with success when the bdev lacks it. A raid supports flush only if all members do. So with an lvol on the CN and on the disk node, a host flush is acknowledged at the first node and nothing ever flushes the disk node's SSD cache. The ticket document's rule to set enable_flush on B, C and D has no effect through lvols. Also, reset on an lvol always fails, and errors from below reach the layer above only as a generic failure.

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** A durability step back from today's kernel stack unless drives have power-loss protection or their write cache is off; otherwise flush pass-through must be added to the lvol bdev and blobstore. Medium work, and a hardware rule to state.

**Evidence.**

- `module/bdev/lvol/vbdev_lvol.c` lines 856-858

  ~~~
  return true;
  default:
  return false;
  ~~~

- `lib/nvmf/ctrlr_bdev.c` lines 709-711

  ~~~
  if (!spdk_bdev_io_type_supported(bdev, SPDK_BDEV_IO_TYPE_FLUSH)) {
  response->status.sct = SPDK_NVME_SCT_GENERIC;
  response->status.sc = SPDK_NVME_SC_SUCCESS;
  ~~~

- `module/bdev/lvol/vbdev_lvol.c` lines 959-961

  ~~~
  lvol_reset(struct spdk_bdev_io *bdev_io)
  {
  spdk_bdev_io_complete(bdev_io, SPDK_BDEV_IO_STATUS_FAILED);
  ~~~

- `module/blob/bdev/blob_bdev.c` lines 61-62

  ~~~
  } else {
  bserrno = -EIO;
  ~~~


### Q11d-zero-dependency. Q11. Nesting: block sizes, and unmap or write zeroes needed from the base

**Answer.** Block size is inherited from the base bdev (the doc's 'always 4096' is stale). Metadata pages are 4 KiB and the docs require them to be written atomically. Unmap and write zeroes are optional on the base: a missing unmap is silently skipped and write zeroes is emulated with writes. But a thin lvol does not zero a newly allocated cluster; it relies on free clusters reading as zeroes. That holds only if unmap returns zeroes all the way down (raid1, NVMe-oF, disk-node thick lvol, SSD) or if the clear method is write_zeroes, a full overwrite on each delete. Otherwise unwritten blocks of a new volume can show data of a deleted one.

**Basis:** `inferred_from_source`. **Confidence:** high.

**What it means for the plan.** Adds a hardware rule (SSDs that return zeroes after deallocate, same block size on all legs) or a costly clear method. Data of one tenant can leak to another if ignored.

**Evidence.**

- `lib/blob/blobstore.c` lines 2989-2990

  ~~~
  blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster,
  ctx->new_extent_page, ctx->new_cluster_page, blob_insert_cluster_cpl, ctx);
  ~~~

- `lib/blob/blobstore.c` lines 2781-2782

  ~~~
   * The cluster may later be re-allocated by a thick-provisioned blob for example. When
   * reading from this thick-provisioned blob before writing data, we should read zeroes.
  ~~~

- `module/blob/bdev/blob_bdev.c` lines 258-260

  ~~~
   * If the device doesn't support unmap, immediately complete
   * the request. Blobstore does not rely on unmap zeroing
   * data.
  ~~~

- `lib/blob/blobstore.c` lines 4058

  ~~~
  bs->io_unit_size = dev->blocklen;
  ~~~


### Q11e-lvstore-on-raid1. Q11. Nesting: an lvstore on top of raid1

**Answer.** lvstore on raid1 is tested once in the tree (two local files, thin lvol, random writes). The concern is after a crash of the owner. I found no write-intent bitmap, resync or journal in the raid module, and raid1 reads go to the leg with the fewest outstanding reads. Writes in flight at the crash can be on some legs only. The blobstore reads each metadata page during replay and again when it opens blobs; the two reads may hit different legs. Worst case: replay sees a cluster as free, the blob open sees it as owned, and it is later given to a second volume. Page checksums are valid on both legs, so nothing detects it.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Risk of silent cross-volume corruption after a failover unless the legs are made equal (or reads are pinned to one leg) before the lvstore loads. Needs raid work; confirm with the raid investigator.

**Evidence.**

- `module/bdev/raid/raid1.c` lines 228-230

  ~~~
  if (raid_bdev_channel_get_base_channel(raid_ch, i) != NULL &&
      raid1_ch->read_blocks_outstanding[i] < read_blocks_min) {
  read_blocks_min = raid1_ch->read_blocks_outstanding[i];
  ~~~

- `lib/blob/blobstore.c` lines 1631-1633

  ~~~
  bs_sequence_read_dev(seq, &ctx->pages[0], lba,
  bs_byte_to_lba(blob->bs, blob->bs->md_page_size),
  blob_load_cpl_extents_cpl, ctx);
  ~~~

- `test/bdev/bdev_raid.sh` lines 124-126

  ~~~
  $rpc_py bdev_raid_create -r raid1 -b "'Base_1 Base_2'" -n raid
  
  $rpc_py bdev_lvol_create_lvstore raid lvs -c 8192
  ~~~


### Q12-maturity. Q12. Maturity: test coverage, limitations in the docs, TODO/FIXME

**Answer.** The code is old (blobstore 2017, snapshots 2018, esnap 2023, shallow copy 2024) and well unit-tested: 100 blobstore cases, including power failure during snapshot create and delete, dirty shutdown, esnap with mixed block sizes, hot-plug, grow. Only three TODO/FIXME comments. But functional tests use small malloc or file devices, mostly one thread; the plan's three-level nesting is not tested; the lvol doc is short and partly stale. Weak spots seen in code: the snapshot race, snapshot-delete error paths, esnap loss at run time, shrink of an open lvol. Longhorn, built on the same pieces, reported several of these in late 2026 and patches its own fork (web, not the tree).

**Basis:** `verified_in_source`. **Confidence:** high.

**What it means for the plan.** 'We can modify SPDK' is a need here, not only a benefit: expect to carry blobstore patches and to own a fault-injection and stress suite for the exact nesting the plan uses.

**Evidence.**

- `test/lvol/common.sh` lines 6-7

  ~~~
  MALLOC_SIZE_MB=128
  MALLOC_BS=512
  ~~~

- `test/bdev/bdev_raid.sh` lines 981-982

  ~~~
  # Test for use-after-free crash in RAID1 bdev during NVMe-oF controller failures
  # Reproduces issue: https://github.com/spdk/spdk/issues/3703
  ~~~

- `doc/lvol.md` lines 35

  ~~~
  a form "lvs_name/lvol_name". block_size of the created bdev is always 4096, due to blobstore page size.
  ~~~


### X1-ticket-spec-vs-lvol. Extra: does the ticket document's model of node B hold when B's namespace is an lvol?

**Answer.** Only partly. The document models each node as target, bdev layer, bdev_nvme, with one disk D below B. In the plan B's namespace is a thin lvol on an lvstore on raid1 over three disk nodes. Then: the document's spdk_bdev_reset() to re-establish the B-D link fails on an lvol and must be aimed at the bdev_nvme controllers below; any failure from below arrives as a generic error (the document treats every failure as 'unknown', so that part still fits); a snapshot freeze holds accepted writes inside the lvol; flush does not pass (Q11c). On C, the relay by a passthrough subsystem needs a bdev_nvme namespace, but C's namespace in the plan is a raid0.

**Basis:** `inferred_from_source`. **Confidence:** medium.

**What it means for the plan.** Adds work: the ticket design has to be re-derived for a B that is an lvol over raid1 over three disk nodes and for a C whose namespace is a stripe over several owners. Size depends on the other investigators' findings.

**Evidence.**

- `lib/nvmf/subsystem.c` lines 2636-2637

  ~~~
  if (subsystem->opts.passthrough && ns->passthru_nsid == 0) {
  SPDK_ERRLOG("Only bdev_nvme namespaces can be added to a passthrough subsystem.\n");
  ~~~

- `new-repo/ticket-admission-spec.md` lines 403

  ~~~
  | Reset of the B–D association | `spdk_bdev_reset()` on B's NVMe bdev. `bdev_nvme` disconnects and reconnects the controller and completes queued reset requests with the result. |
  ~~~

- `new-repo/ticket-admission-spec.md` lines 41

  ~~~
  Stock SPDK data path on each node: NVMe-oF target (`lib/nvmf`) → bdev layer → `bdev_nvme` initiator (B, C) or local disk (D). Nothing is cached on B or C.
  ~~~


## Work the plan needs (reader's list)

- Snapshot path: always drain host IO on the lvol before bdev_lvol_snapshot, and carry a fix for the freeze / in-flight allocation race (upstream issue 3113) in the project's SPDK copy; add a stress test (snapshot of a volume that already has a snapshot, under random writes, debug build).
- Consistent snapshot of a striped volume: a quiesce-and-drain protocol over all active CNs, per-slice snapshots, resume and rollback; a new JSON-RPC around spdk_nvmf_subsystem_pause or spdk_bdev_quiesce.
- Snapshot delete: control-plane rule for snapshots with several clones (deferred delete); fix the error paths that leave a clone frozen.
- Lvstore parameters per role: large clusters on disk nodes; on CNs choose cluster size against copy-on-write cost, metadata size, RAM and replay time; set the metadata page ratio for replay time and for room to grow; measure unclean load time over raid1 and NVMe/TCP.
- Auto examine off on every node; agents call bdev_examine by name for the raw disk, the raid legs, the raid bdev and esnap sources.
- Claims: either loopback bdev_nvme for the owner's own slice lvol or a shared-claim patch in nvmf and raid.
- Flush: add FLUSH support to the lvol bdev and blobstore (pass to the base), or require power-loss-protected drives / write cache off; align the ticket document's flush and reset rules with an lvol-based B.
- Space: agent polling of free_clusters with early thresholds (no event); map ENOSPC to a clear NVMe status in the lvol bdev; decide between growth headroom at creation and adding slices.
- Zeroing policy: require SSDs that return zeroes after deallocate, or use clear method write_zeroes; check the whole unmap path CN lvstore - raid1 - NVMe-oF - disk-node lvol - SSD.
- dm-clone replacement: if esnap + inflate is used, add hole skipping (is_zeroes from a bitmap or Get LBA Status), cancel, throttle, progress, an asynchronous RPC, handling of source loss, and a way to stay thin; or use shallow copy per snapshot layer for transfers.
- Allocation map export (RPC or Get LBA Status handler plus bdev_nvme seek support) if rebuild or migration is to skip unused space.
- After an owner crash: make raid1 legs consistent or pin reads before the lvstore is loaded (with the raid investigator).
- Go agent: JSON-RPC client that copes with long-blocking RPCs, limits concurrent metadata operations, records SPDK-generated lvol UUIDs, rounds sizes to MiB and cluster, never shrinks an in-use side, watches is_degraded.

## Risks (reader's list)

- Snapshot under write load can abort the SPDK process (debug build) or overwrite the lvstore super blob so that the slice no longer loads (release build); known upstream, not fixed in this tree.
- Failover time grows with slice size: unclean lvstore load reads every metadata page serially through raid1 and the network.
- No flush reaches the disk-node SSDs; acknowledged data and blobstore metadata can be lost on power failure without power-loss protection.
- After an owner crash the lvstore may read different metadata from different raid1 legs; possible double allocation of a cluster.
- Auto examine left on: a disk node or CN claims or loads another layer's or a tenant's on-disk format; exports fail or an lvstore is loaded from a single leg.
- Thin lvols on a base that does not return zeroes after unmap: unwritten blocks show old data of deleted volumes.
- Full pool: writes fail at once with a generic Internal Device Error; no low-space event; growth capped by metadata reserved at creation.
- Copy-on-write of whole 4 MiB clusters after each snapshot, one allocation at a time per thread for the whole lvstore, metadata work on the single app thread: latency spikes and interference between volumes.
- Metadata IO error during snapshot delete leaves the volume's IO frozen; shrink of an open lvol releases data and then reports failure.
- esnap + inflate turns a thin volume into a fully allocated thick one and cannot be stopped; loss of the source during the copy is not handled.
- RAM grows with provisioned size: 16 bytes per cluster per lvol and per snapshot, all kept open.
- The exact stack of the plan (lvstore on raid1 over NVMe-oF legs that are lvols, re-exported) has no test in the tree; the nearest test exists because of a use-after-free crash.

## Questions the reader could not settle

- Was a fix for the snapshot / in-flight allocation race merged upstream after v26.09 (Gerrit change 29555 or another)? Not visible in this tree.
- How long does an unclean lvstore load really take on the target hardware and through raid1 over NVMe/TCP? Not measured.
- What does SPDK raid1 do about legs that differ after a crash? I found no resync or write-intent log; the raid investigator should confirm.
- Do the disk-node SSDs return zeroes after deallocate and have power-loss protection? Hardware question.
- What dm-thin block size does dnv use today? Needed to compare copy-on-write cost with a 4 MiB (or smaller) cluster.
- Can a bdev_nvme source that vanished while an esnap clone held it open be attached again without restarting the application? Not tested; the lvol module ignores the removal event.
- How does a Linux host treat Internal Device Error on a full pool (retries, then IO error)? From the ticket document and memory, not checked in this tree.
- Are 4 KiB metadata page writes atomic through raid1 over NVMe-oF onto 512-byte-block drives? The blobstore docs require it; not verified for this path.
