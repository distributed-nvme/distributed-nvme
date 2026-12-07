# Working notes: area "lvol-features"

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Tree read: `spdk-26.09` (VERSION = 26.09.0).
All paths below are relative to that root. Line numbers are as in this tree.
Nothing was built or run. Read-only work, 2026-12-03.

Files read (in full or in the parts that decide each point):
`lib/blob/blobstore.c`, `lib/blob/blobstore.h`, `lib/blob/blob_bs_dev.c`, `lib/blob/request.c`,
`module/blob/bdev/blob_bdev.c`, `lib/lvol/lvol.c`, `module/bdev/lvol/vbdev_lvol.c`,
`module/bdev/lvol/vbdev_lvol_rpc.c`, `include/spdk/blob.h`, `include/spdk_internal/lvolstore.h`,
`doc/lvol.md`, `doc/blob.md`, `schema/schema.yaml` (lvol RPCs), parts of `lib/bdev/bdev.c`,
`lib/nvmf/ctrlr_bdev.c`, `lib/nvmf/subsystem.c`, `module/bdev/raid/bdev_raid.c`, `raid1.c`,
`module/bdev/nvme/bdev_nvme.c`, `lib/util/bit_array.c`, tests under `test/lvol`, `test/bdev/bdev_raid.sh`,
`test/nvmf/target/nvmf_lvol.sh`, `nvmf_lvs_grow.sh`, `test/unit/lib/blob/blob.c/blob_ut.c`.
Also read: the plan's `ticket-admission-spec.md` (sections 10.3-13, 16-19) to see what it assumes about node B.

---------------------------------------------------------------------------------------------------

## 0. The few facts that matter most

1. Snapshot creation does not drain in-flight cluster allocations. A known upstream bug follows from it
   (assert in debug builds, overwrite of metadata page 0 = the lvstore super blob in release builds).
   The code in this tree has no fix. See section Q2.
2. After an unclean stop (every failover is one) the lvstore load reads every metadata page, one 4 KiB
   read at a time. The count is `md_len` = number of clusters by default. See section Q8/load.
3. FLUSH never passes an lvol. The lvol bdev does not support it, the blobstore never issues it, and the
   NVMe-oF target answers the host's Flush with success. See section Q11.
4. A bdev can have one exclusive claim. The NVMe-oF target and the raid module both take it. One lvol
   cannot be a raid0 member and an exported namespace at the same time. See section Q11.
5. Auto examine is on by default. The lvol, raid and gpt modules read every new bdev and claim it if they
   find their format. With nested layers and tenant data this must be turned off. See section Q11.
6. Thin lvols do not zero a newly allocated cluster. They rely on free clusters reading as zeroes
   (unmap that zeroes, or clear method write_zeroes). See section Q11.
7. The lvstore gives no event when space runs low, fails writes at once when full, and the host sees
   a generic Internal Device Error. Growth is capped by metadata reserved at creation. See section Q9.
8. esnap clone + inflate copies every cluster (holes too), ends as a thick lvol, cannot be cancelled,
   throttled or watched, and the RPC blocks until the end. See sections Q4 and Q7.

---------------------------------------------------------------------------------------------------

## Q1. Snapshots and clones

### Semantics
- A snapshot is a new read-only blob. The original lvol becomes a thin clone of it.
  doc/lvol.md:57-61, doc/blob.md:354-373.
- Clones can be made only from snapshots or read-only lvols (`bs_clone_origblob_open_cpl`,
  blobstore.c:7031-7036 "Clone not from read-only blob").
- "Many snapshots of one volume" is really a chain: `vol -> snapN -> ... -> snap1` (doc/blob.md:354-373).
- Each snapshot and each clone is its own lvol with its own bdev (name = UUID, alias = lvs/name).

### Cost of taking a snapshot (spdk_bs_create_snapshot, blobstore.c:6957-6978)
Steps:
1. open original, set `locked_operation_in_progress` (6925-6932);
2. create a new thin blob of the same size with xattr `SNAPTMP` (6934-6954) - one metadata persist;
3. open the new blob;
4. `blob_freeze_io(origblob)` (6870);
5. in `bs_snapshot_freeze_cpl` (6790-6849): swap the cluster-map pointers (`bs_snapshot_swap_cluster_maps`,
   6641-6659: three pointer swaps), then `spdk_blob_sync_md(newblob)`;
6. `bs_snapshot_newblob_sync_cpl` (6716-6788): set xattr `SNAP` on the original, new back device,
   `spdk_blob_sync_md(origblob)`;
7. `bs_snapshot_origblob_sync_cpl` (6684-6714): remove `SNAPTMP`, set read-only, `spdk_blob_sync_md(newblob)`;
8. unfreeze (6611-6613), close.

So IO on the lvol is frozen across three metadata syncs. None of them rewrites extent pages:
`blob_persist_start` (2524-2536) only writes extent pages when the size changed; here it takes the
"No change in size occurred" branch and writes only the metadata page chain. The existing extent pages
on disk are simply referenced by the snapshot's extent table from now on.
Chain length: the extent table entry is 8 bytes per extent page (blobstore.h:320-331), one extent page
per 512 clusters (blobstore.h:404-407), 4072 descriptor bytes per page (blobstore.h:394). A 1 TiB lvol
with 4 MiB clusters has 512 extent pages -> 2 chain pages.
Each persist also does a full copy of the in-memory cluster array (`blob_mark_clean`, 594-601:
`calloc(num_clusters, 8)` + memcpy). O(num_clusters) CPU three times while frozen.
Estimate: a few metadata page writes + a few memcpys => single-digit milliseconds on a local NVMe, more
on an lvstore whose base is raid1 over NVMe/TCP. Not measured.

Frozen IO is queued, not failed: blobstore.c:3198-3212 and 3531-3547 (`queued_io`), replayed by
`blob_execute_queued_io` (494-514).

Crash safety of one snapshot: on load, `bs_load_iter` (4336-4386) looks for `SNAPTMP` / `SNAPRM` and
either keeps or removes the half-made snapshot (`bs_examine_clone`, 4313-4333). Unit tests
`blob_create_snapshot_power_failure`, `blob_delete_snapshot_power_failure` exist.

### Reads and writes on a chain
- Read of a cluster the lvol does not own goes to `blob->back_bs_dev` (3229-3232, 3562-3567). For a clone
  that is `blob_bs_dev_readv_ext` (blob_bs_dev.c:139-151), which calls `spdk_blob_io_readv_ext` on the
  parent. So the read walks the chain, one hop per level, in memory (no extra disk IO per hop).
  Each hop takes one request set from the same per-thread channel pool (`bs_sequence_start_blob`,
  request.c:119-141; pool taken at request.c:89-93). The pool is 512 per channel
  (`SPDK_LVOL_BLOB_OPTS_CHANNEL_OPS 512`, lvol.c:16; not an RPC option). When it is empty the IO gets
  -ENOMEM -> bdev status NOMEM -> retried by the bdev layer (vbdev_lvol.c:868-874).
  Practical limit: chain depth x concurrent reads per thread must stay under 512.
- First write to a cluster not owned (`bs_allocate_and_copy_cluster`, 2878-2992):
  allocate a cluster, read the WHOLE cluster from the back device into a DMA buffer of cluster size
  (2937-2938, 2981-2985), write the whole cluster (2849-2853), then persist the extent page on the
  metadata thread (`blob_insert_cluster_on_md_thread`, 9148-9172; extent page write 9059-9100), then run
  the user write. doc/blob.md:460-476 describes the same. Device-side copy offload is used only when the
  base bdev supports COPY and the blob is not an esnap clone (2856-2863).
  Default cluster = 4 MiB (lvolstore.h:17). A 4 KiB write after a snapshot costs a 4 MiB read plus a
  4 MiB write plus one 4 KiB metadata write.
- Only one cluster allocation is in flight per channel (per thread), for ALL lvols of that lvstore:
  2896-2901 "There are already operations pending. Queue this user op". So one slow copy delays first
  writes of other volumes of the same lvstore on the same thread.
- The metadata thread is the thread that loaded the lvstore (`bs->md_thread = spdk_get_thread()`,
  4040), i.e. the app thread for RPC/examine loads. All lvstores of a process share it.
- Cluster ops on the same extent page are serialised on the md thread (`_blob_cluster_op`, 8901-8938).

### Deleting a snapshot
- More than one clone: refused. blobstore.c:8544-8546 "Cannot remove snapshot with more than one clone"
  (-EBUSY); vbdev_lvol.c:663-668 (-EPERM "Cannot delete lvol"); lvol.c:1587-1593.
- Exactly one clone: allowed. Metadata-only merge into the clone while the clone's IO is frozen:
  freeze (8476) -> xattr `SNAPRM` + sync snapshot (8436-8450) -> copy map entries (8392-8400) ->
  rewrite every extent page that both have, one write at a time (8343-8373) -> sync clone (8340) ->
  sync snapshot (8293) -> unfreeze (8244).
- No clone: plain delete.
- Error paths after the freeze do not unfreeze: e.g. 8385-8390 calls `delete_snapshot_cleanup_clone`
  (8164-8173), which only clears the lock and closes. `blob_unfreeze_io` is called only on the success
  path (8244). A metadata IO error during a snapshot delete leaves the volume's IO frozen.
  `delete_snapshot_update_extent_pages` (8343-8373) ignores its `bserrno` argument.
  (Outside the tree: Longhorn issue 14474, opened 2026-11-03, lists the same and more holes in this path,
  found by code review, with unit tests in longhorn/spdk PR 89. Read on the web today, not in the tree.)

### Limits
- No stated limit on the number of snapshots/clones (doc/lvol.md:70-71).
- Every blob needs at least one metadata page; `md_len` pages exist in total.
- Memory per open blob: 2 x 8 bytes per cluster of its SIZE (not of what is allocated), because
  `blob_resize` sizes the array by `sz` (2329-2337) and `blob_mark_clean` keeps a second copy. All lvols
  of a loaded lvstore are open (vbdev_lvol.c:1718-1721). Example: 100 GiB lvol, 4 MiB clusters ->
  25,600 clusters -> ~0.4 MiB; with 1 MiB clusters ~1.6 MiB. Every snapshot costs the same again.
- Unmap frees clusters only on a thin lvol with no parent, for whole clusters, and not while a locked
  operation runs (3284-3287). Once a volume has a snapshot, discards free nothing.

---------------------------------------------------------------------------------------------------

## Q2. Atomicity of a snapshot; striped volume

### One lvol
`blob_freeze_io` (527-548): `blob->frozen_refcnt++` then `spdk_for_each_channel(blob->bs, blob_io_sync, ...)`.
`blob_io_sync` (487-491) does nothing but continue. So the freeze makes every thread see the flag
(new IO is queued); it does NOT wait for IO that is already in flight, and it does not wait for cluster
allocations that are in flight.

Consequence 1 (mild): a write already sent to the base device can land in a cluster that the snapshot
now owns, after the snapshot call returned. The write was not acknowledged, so this is still crash
consistent, but the snapshot is not strictly immutable at the moment the RPC returns.

Consequence 2 (serious, a known bug): an allocation whose metadata insert reaches the md thread after
the map swap.
- On the IO thread, `bs_allocate_cluster(..., update_map=false)` (177-220) claims a new extent page only
  if the lvol has none for that 512-cluster range (192-206). If it has one, `ctx->new_extent_page` = 0.
- The snapshot swaps `active.extent_pages` (6656-6658); the lvol's array is now all zero.
- The insert then runs `blob_insert_cluster_msg` (9102-9146): `*extent_page == 0` and
  `ctx->extent_page == 0` -> `assert(ctx->extent_page != 0)` at 9126.
  Debug build: abort of the whole SPDK process.
  Release build (asserts off): `blob_write_extent_page(ctx->blob, 0, ...)` writes an extent page to
  metadata page 0 (9128-9129, 9054: `bs_md_page_to_lba(ctx->bs, ctx->extent)`). Page 0 is the first blob
  created = the lvstore super blob (lvol.c:612, blobstore.c:6399). On the next load the super blob no
  longer parses (975-979 "Blobid ... doesn't match what's in metadata") -> lvstore does not load.
- Two ways to get there:
  a) the lvol already has a parent (it had a snapshot before, or is an esnap clone): the allocation does a
     real copy that takes milliseconds (2977-2986); the snapshot swap falls into that window;
  b) two threads allocate in the same extent-page range: the second op waits in `cluster_op_queue`
     (8915-8937) and runs after the swap.
- I found no guard: `frozen_refcnt` is read only at 3198 and 3531; the snapshot path never looks at
  `cluster_op_queue` or `need_cluster_alloc`.
- Outside the tree (web, read today): spdk/spdk issue 3113 "When in IO test, blobstore creating a snapshot
  will cause an assertion error in assert(ctx->extent_page != 0)" (opened 2023-08-31, closed 2024-09-12
  as not reproducible; a comment of 2026-10 gives this same analysis and proposes Gerrit change 29555,
  status not shown). longhorn/longhorn issue 14353 (2026-10-23) hit it at scale; fixed in their fork
  (longhorn/spdk PR 87 "retry cluster insert when a snapshot swaps the extent table") and by not taking
  snapshots without suspending IO.
  https://github.com/spdk/spdk/issues/3113 , https://github.com/longhorn/longhorn/issues/14353
- Tests in the tree do not cover it: `blob_snapshot_freeze_io` (blob_ut.c:912-975) only checks that IO
  submitted after the freeze is queued; test/lvol/snapshot_clone.sh:85-114 takes one snapshot of a
  fully written thin lvol on a single-threaded app; test/nvmf/target/nvmf_lvol.sh:44-54 takes one
  snapshot of a thick lvol.

Way out: quiesce and drain host IO on the lvol before `bdev_lvol_snapshot` (needed anyway for the
striped volume), and/or carry the fix.

### Striped volume
- The snapshot API works on one blob of one blobstore: `spdk_bs_create_snapshot(bs, blobid, ...)`
  (6957), RPC `bdev_lvol_snapshot` takes one `lvol_name` (schema.yaml:4532-4545).
- Searched lib/lvol, lib/blob, module/bdev/lvol, lvol.h, blob.h, doc/lvol.md, doc/blob.md for
  "consistency", "snapshot_group", "group snapshot", "multi.*snapshot", "quiesce": nothing.
- Building blocks that exist as C API only: `spdk_nvmf_subsystem_pause(subsystem, nsid, ...)`
  (include/spdk/nvmf.h:750-765: "all commands to that namespace are quiesced and incoming commands for
  that namespace are queued until the subsystem is resumed") and `spdk_bdev_quiesce` /
  `spdk_bdev_quiesce_range` (include/spdk/bdev_module.h:1915-1969, used only by the raid module).
  No JSON-RPC exposes either (grep of SPDK_RPC_REGISTER in lib/nvmf/nvmf_rpc.c, lib/bdev,
  module/bdev/raid, module/bdev/nvme for pause/quiesce/freeze: none).
- What the control plane must do for a consistent snapshot of a volume striped over N lvstores with M
  active front ends:
  1. on every active CN: stop taking new host writes for the volume and wait until in-flight ones
     (local and relayed) have completed - a new RPC in the project's SPDK app around
     `spdk_nvmf_subsystem_pause` (or bdev quiesce);
  2. on every slice owner: `bdev_lvol_snapshot`;
  3. resume everywhere; undo (delete the snapshots made) if one step failed;
  4. bound the pause well under the host IO timeout; handle a CN that dies while paused.
  Without step 1 the N snapshots are taken at N different moments and a later acknowledged write can
  be in the snapshot while an earlier one is not.

---------------------------------------------------------------------------------------------------

## Q3. External snapshots (esnap clones)

- RPC `bdev_lvol_clone_bdev bdev lvs_name clone_name` (vbdev_lvol_rpc.c:393-444, schema.yaml:4560-4584).
  The bdev must not be an lvol of the same lvstore (428-436).
- `vbdev_lvol_create_bdev_clone` (vbdev_lvol.c:1320-1373): opens the bdev read-only by name, takes its
  UUID string as the esnap id, size = bdev size.
- Identified by UUID, persisted: internal xattr `EXTSNAP` = UUID string, plus invalid-flag bit
  `SPDK_BLOB_EXTERNAL_SNAPSHOT` (blobstore.c:6450-6465; doc/blob.md:433-439). schema.yaml:4566-4568:
  "it is important that the bdev chosen has a static UUID".
- Size: must be a whole multiple of the cluster size (lvol.c:1251-1257).
- Block size: the esnap block size must divide the lvstore io unit size (blobstore.c:1524-1530).
- Read-only: opened with write=false (vbdev_lvol.c:1956-1957) and claimed
  `SPDK_BDEV_CLAIM_READ_MANY_WRITE_NONE` (blob_bdev.c:346-348). The claim fails if the bdev has another
  kind of claim (bdev.c:9827-9832) or, when unclaimed, any writable descriptor (bdev.c:9705-9713).
  So the source cannot be an exported namespace, a raid member or an lvstore base in the same process.
  Several esnap clones of one bdev are fine (doc/lvol.md:87).
- Missing at load: `vbdev_lvol_esnap_dev_create` (vbdev_lvol.c:1919-1994) falls back to
  `bs_dev_degraded` and records the lvol with `spdk_lvs_esnap_missing_add`. `_create_lvol_disk`
  (1164-1167) then logs "blob is degraded: deferring bdev creation": the lvol exists (visible in
  `bdev_lvol_get_lvols`, `is_degraded: true`) but has no bdev, so no IO at all, even for clusters
  already copied.
- Appears later: `vbdev_lvs_examine_config` (1650-1662) -> `spdk_lvs_notify_hotplug` (lvol.c:2092-2132)
  -> `spdk_blob_set_esnap_bs_dev` (blobstore.c:10476-10487; freeze, swap, unfreeze) -> bdevs of the clone
  and of its clones are created (vbdev_lvol.c:1618-1648). This runs from the examine path, so it needs
  auto examine or the bdev's name on the examine allowlist.
- Removed at run time: `vbdev_lvol_esnap_bdev_event_cb` (1911-1917) only logs
  "received unsupported event type". The descriptor is not closed, the lvol is not marked degraded.
  Reads of uncopied clusters and copy-on-write then fail. Not handled.
- Read path for unallocated clusters: `bs_sequence_readv_bs_dev(seq, blob->back_bs_dev, ...)`
  (3565-3566) on a per-thread, per-blob esnap channel created on first use
  (`blob_esnap_get_io_channel`, 10221-10268) -> `bdev_blob_readv_ext` (blob_bdev.c:184-202).
- Write path: full-cluster copy-on-write from the esnap bdev, always: `bdev_blob_is_zeroes` returns
  false (blob_bdev.c:451-455), `blob_can_copy` excludes esnap clones (2861). doc/blob.md:473-476:
  "Neither of these optimizations are available when the back device is an external snapshot."
  No shortcut when the write covers the whole cluster.
- An esnap clone can itself be snapshotted and cloned (6805-6828; test `blob_esnap_clone_snapshot`).
- Tests: test/lvol/external_snapshot.sh (reload, reload missing, late arrival, remove degraded,
  set_parent_bdev), test/lvol/esnap/esnap.c, unit tests blob_esnap_* in blob_ut.c.

---------------------------------------------------------------------------------------------------

## Q4. bdev_lvol_inflate and bdev_lvol_decouple_parent

Code: `bs_inflate_blob` (7313-7331), `bs_inflate_blob_open_cpl` (7240-7310),
`bs_inflate_blob_touch_next` (7196-7238), `bs_inflate_blob_done` (7126-7168).

- Snapshot-backed clone, inflate (`allocate_all = true`): every unallocated cluster is allocated.
  Clusters that some ancestor owns are copied; clusters that are holes in the whole chain are allocated
  without a copy (the `is_zeroes` test at 2933-2935). Result: thick lvol, no parent (7132-7143).
- Snapshot-backed clone, decouple (`allocate_all = false`): only clusters that the IMMEDIATE parent owns
  are copied (7192-7193). Then the lvol is re-parented to the grandparent, or to the zeroes device
  (7148-7159). Stays thin. One level per call (doc/lvol.md:98-101).
- esnap clone: both RPCs do the same thing. 7273-7281 forces `allocate_all = true` with the comment
  "It would be better to rely on back_bs_dev->is_zeroes() ... Until there is a blobstore consumer that
  uses esnaps with an spdk_bs_dev that implements a useful is_zeroes() it is not worth the effort."
  and 7145: "For now, esnap clones always have allocate_all set." Every cluster is read from the
  external bdev and written, holes included. The lvol ends thick: 7141 clears `SPDK_BLOB_THIN_PROV`.
  There is no RPC to make a thick lvol thin again.
- Space check up front: 7295-7306 (-ENOSPC if not enough free clusters). Not a reservation.
- IO during the operation: allowed. No freeze in this path (the cleanup at 6611 only unfreezes when
  `ctx->frozen`, which inflate never sets). A user write racing the copier on the same cluster is
  resolved by -EEXIST in `blob_insert_cluster` (166-168, 2805-2812).
  `locked_operation_in_progress` stays set for the whole run (7262), so snapshot, resize, delete,
  set_parent and a second inflate return -EBUSY meanwhile, and unmap does not free clusters (3279-3287).
- How it runs: strictly one cluster at a time (7210-7234), on a channel of the calling thread
  (lvol.c:1683) = the RPC/app thread = the metadata thread of every lvstore.
- RPC: `spdk_lvol_inflate(lvol, rpc_bdev_lvol_inflate_cb, request)` (vbdev_lvol_rpc.c:554). The JSON-RPC
  answer is sent when the whole copy is done. No progress, no operation id.
- Cancel / throttle: none. grep for cancel/abort/throttle/bandwidth in the inflate code: nothing.
  The only way to stop is to stop the SPDK process. Delete during the run returns -EBUSY (8620-8625).
- Restart: clusters already copied were persisted one by one (each allocation writes its extent page).
  The lvol is still a clone after the restart (the parent xattr is removed only at the end,
  7135-7140, 7164-7167). Nothing restarts the operation; the caller must issue the RPC again; the new run
  skips allocated clusters (7178-7181 "Cluster is already allocated").
- Tests: `blob_inflate`, `blob_inflate_rw`, `blob_inflate_unmap`, `blob_esnap_clone_inflate`,
  `blob_esnap_clone_decouple`; test/lvol/snapshot_clone.sh test_clone_inflate, test_clone_decouple_parent;
  test/nvmf/target/nvmf_lvol.sh inflates a clone while another lvol has IO.

---------------------------------------------------------------------------------------------------

## Q5. Shallow copy

`spdk_bs_blob_shallow_copy` (7531-7573), RPCs at vbdev_lvol_rpc.c:1042-1192, schema.yaml:4707-4730,
doc/blob.md:441-447.
- Copies only the clusters that THIS lvol owns (7456-7459), each to the same offset of a destination bdev
  (7444-7447). Clusters of parents are not copied; holes are not written (the destination is not zeroed).
- Constraints: source read-only (7490-7494, -EPERM), i.e. a snapshot or an lvol set read-only;
  destination at least as large (7500-7505); lvstore block size a multiple of the destination block size
  (7508-7513); destination is claimed for writing by the lvol module (vbdev_lvol.c:2047-2061).
- One cluster at a time, on the calling (app) thread. Start RPC returns an operation id; check RPC returns
  copied_clusters / total_clusters / state. The status list lives in memory only (lost on restart,
  1086-1099). No cancel, no throttle, no resume (a new run starts at cluster 0).
- Use named in the docs: rebuild a snapshot stack in another lvstore, oldest layer first, with
  `bdev_lvol_set_parent` to re-link.
- Tests: `blob_shallow_copy` unit test, test/lvol/external_copy.sh.

## Q6. set_parent / set_parent_bdev

- `bdev_lvol_set_parent lvol snapshot` (`spdk_bs_blob_set_parent`, 7765-7802): the lvol must be thin
  (7752-7756), the parent must be a snapshot of the same lvstore (7706-7710) with the same number of
  clusters (7713-7717); -EEXIST if it already is the parent (7783-7786). IO is frozen for the swap
  (`blob_set_back_bs_dev`, 457-480; 10421-10453), then the metadata is synced.
- `bdev_lvol_set_parent_bdev lvol bdev` (`spdk_bs_blob_set_external_parent`, 7938-7983): lvol thin
  (7913-7916), esnap size a multiple of the cluster size (7952-7958), not the same esnap as now
  (7905-7910). Stored by UUID like clone_bdev (vbdev_lvol.c:2079-2115).
- Previous parent may be a snapshot, an esnap, or none.
- Neither call looks at data. The caller must know that the new parent holds what the lvol expects in
  its unallocated clusters.

---------------------------------------------------------------------------------------------------

## Q7. "esnap clone + inflate" against dm-clone

| dm-clone feature | lvol esnap clone + inflate | Gap |
|---|---|---|
| Serve IO on the destination during hydration | Yes (no freeze in inflate) | none |
| Read of a region not yet copied comes from the source | Yes, per cluster | none |
| Writes go to the destination only | Yes; first write to a cluster copies the whole cluster first, even if the write covers it | extra copy for full-cluster writes |
| Persistent record of what is copied | Yes: the cluster map (allocated = copied) | none |
| Resume after restart | Only if the caller re-issues the RPC; then allocated clusters are skipped | control plane must restart it |
| Discard / handed-in bitmap skips regions | No. Unmap of an unallocated cluster of a clone is a no-op (3346-3348), `is_zeroes` is always false for a bdev (blob_bdev.c:451-455), inflate of an esnap clone copies everything (7273-7281) | big: a thin source becomes a fully allocated destination |
| Destination stays thin | No: ends thick (7141), no way back | big for a thin pool |
| Throttle of background copy | None; one cluster at a time on the app thread | missing |
| Enable/disable hydration, cancel | None | missing |
| Progress | None (RPC blocks until done) | missing |
| Source lost during hydration | Not handled (event ignored, vbdev_lvol.c:1911-1917) | missing |
| Source must be read-only and exclusive | Same; read-only claim, stable UUID | same |
| Works at any level of the stack | Only where an lvstore owns the destination. For a volume striped over slices there is one esnap per slice lvol, so source and destination need the same stripe geometry, or a new "stripe member view" bdev | design limit |
| Granularity | cluster (4 MiB default) | coarser than dm-clone's region size choice |

Leg migration with esnap would also need: the destination DN attaching the source DN's side, the source
frozen, and a raid1 member swap without rebuild. raid1 has no such operation in what I read (raid is
another investigator's area).

---------------------------------------------------------------------------------------------------

## Q8. Thick lvols as disk-node sides

### Create
- `spdk_lvol_create` (lvol.c:1172-1224) -> `bs_create_blob` (blobstore.c:6381-6496) -> `blob_resize`
  (2263-2386) -> `blob_persist`.
- Allocation is an in-memory loop under `used_lock` (2355-2366), lowest free cluster first
  (bit_array.c:435-447). Then one 4 KiB write per extent page, one at a time (2473-2497), i.e. one per
  512 clusters, then the metadata chain.
- No data is cleared at create. The clear method is used on delete and shrink (doc/lvol.md:39-40;
  `blob_persist_clear_clusters`, 2058-2116) and at lvstore creation (5787-5806).
- Defaults: lvstore cluster 4 MiB, clear method unmap, 100 metadata pages per 100 clusters
  (lvol.c:619-621); lvol clear method "default" = unmap (blobstore.c:1809-1813; RPC default at
  vbdev_lvol_rpc.c:236).
- lvstore creation itself: writes zeroes over the whole metadata region (5789-5790; size = md_len x 4 KiB
  = 0.1 % of the device at 4 MiB clusters) and unmaps the whole data region (5794-5798).
- Size is given in MiB (vbdev_lvol_rpc.c:257) and rounded up to a cluster (lvol.c:1214).
- A large cluster (doc/blob.md:150-154 mentions 1 GiB) makes sense for a DN whose lvols are all large and
  thick: metadata, load time and replay time all scale with the cluster count.

### Contiguity
- Fresh lvstore: ascending, contiguous. After deletes: holes are refilled lowest first, so an lvol can be
  spread over several runs. Lookup is an array index either way and extent pages are not run-length
  encoded (blobstore.h:333-341), so there is no metadata cost. The bdev layer already splits IO at cluster
  boundaries (vbdev_lvol.c:1196-1197). On SSD it does not matter.

### Grow / shrink
- Online, RPC `bdev_lvol_resize`. `spdk_blob_resize` freezes IO around the in-memory change (8032-8068),
  then the lvol layer syncs metadata (lvol.c:1433), then `spdk_bdev_notify_blockcnt_change`
  (vbdev_lvol.c:1430).
- Grow works with open descriptors (resize event). test/bdev/bdev_raid.sh:927-975 grows two lvols that
  are raid members and checks that the raid grows.
- Shrink of an lvol that is open (exported, raid member): `spdk_bdev_notify_blockcnt_change` returns
  -EBUSY when there are open descriptors (bdev.c:5800-5803) - but this is called AFTER the blob was shrunk
  and its clusters cleared and released. The RPC fails, the bdev keeps the old size, IO beyond the new
  blob size fails. Treat shrink of an in-use side as not supported.

### Delete
- `bdev_lvol_delete`: unregister bdev, close, `spdk_bs_delete_blob`. Metadata pages are zeroed
  (2154-2196), clusters are sorted, joined into contiguous runs and cleared with the lvol's clear method
  (2058-2116), then released. With unmap the cost is the device's deallocate time; with write_zeroes it is
  a full overwrite; with none it is metadata only.

### Names, UUIDs, aliases
- bdev name = the lvol UUID string; `bdev->uuid` = lvol UUID (vbdev_lvol.c:1187, 1194).
  Alias = `lvs_name/lvol_name` (1220). The UUID is generated by SPDK (lvol.c:112) and stored in xattr
  "uuid"; the create RPC has no parameter for it (schema.yaml:4505-4531: the `uuid` parameter is the
  lvstore's). It is returned by the RPC.
- lvol name: unique in the lvstore, up to 63 characters (lvol.h:41, lvol.c:1140-1170). lvstore name:
  unique in the process, up to 63 characters (lvol.h:40, lvol.c:43-61); a second lvstore with the same
  name fails to load with -EEXIST (lvol.c:363-369). Both can be renamed.
- Every bdev also gets its UUID as an alias (bdev.c:8527-8537), so UUIDs must be unique in the process.
- Exported namespace UUID/NGUID default to the bdev UUID (subsystem.c:2644-2646).

### Read-only flag
- `bdev_lvol_set_read_only` sets `SPDK_BLOB_READ_ONLY` and persists it (blobstore.c:8813-8821,
  8831-8834). It is never cleared anywhere (grep of `SPDK_BLOB_READ_ONLY`, `data_ro =`): one-way.
  Not usable as a fence that is later lifted. A read-only lvol can be cloned and shallow-copied.

### Number of lvols, load time, memory
- Upper bound: `md_len` metadata pages; one per blob plus one per 512 clusters plus chain pages.
- Load passes over all blobs three times: blobstore iteration (4398), lvstore iteration
  (lvol.c:305), then all lvols are opened and stay open (vbdev_lvol.c:1718-1721). Opening a blob reads
  its chain pages and extent pages one at a time (1625-1634, 1700-1712).
- Clean load: reads three bitmaps (4545-4561 ...), then the above.
- UNCLEAN load (`super->clean == 0`, 5074-5078): `bs_recover` -> `bs_load_replay_md` reads every
  metadata page index from 0 to md_len-1 that is not already part of a chain, one 4 KiB read at a time
  (4826-4832, 4955-4965). md_len = clusters x ratio / 100 (lvol.c:670), ratio 100 by default.
  Examples of the number of serial reads: 1 TiB with 4 MiB clusters = 262,144; with 1 MiB = 1,048,576;
  a 4 TiB DN disk with 4 MiB clusters = 1,048,576; the same disk with 1 GiB clusters = 4,096.
  The super block is marked not clean at the first metadata change after load (2592-2624, called from
  2658 and 9099) and clean again only by `spdk_bs_unload`. A crash, a kill -9, a fenced owner: unclean.
  A normal shutdown unloads cleanly (`vbdev_lvs_fini_start`, vbdev_lvol.c:1550-1555).
  Knob: `num_md_pages_per_cluster_ratio` at lvstore creation. It also caps growth (see Q9).
- Each lvol bdev registration triggers examine by other modules when auto examine is on (see Q11).

---------------------------------------------------------------------------------------------------

## Q9. Space

- `bdev_lvol_get_lvstores`: uuid, name, base_bdev, total_data_clusters, free_clusters, block_size,
  cluster_size, max_growable_size (vbdev_lvol_rpc.c:802-823).
- `bdev_lvol_get_lvols`: alias, uuid, name, is_thin_provisioned, is_snapshot, is_clone, is_esnap_clone,
  is_degraded, num_allocated_clusters (879-903). `bdev_get_bdevs` gives the same count plus
  base_snapshot / clones / external_snapshot_name (vbdev_lvol.c:730-826).
  `num_allocated_clusters` counts only clusters the blob itself owns.
- Low-space event: none. grep for notify_send / threshold / watermark / low_space in lib/lvol, lib/blob,
  module/bdev/lvol, module/blob: nothing. Notify types in the tree are bdev_register, bdev_unregister,
  bdev_resize only (bdev.c:2416-2418). The agent has to poll.
- Full lvstore: `bs_allocate_cluster` returns -ENOSPC (184-188; also when no metadata page is free,
  200-204) -> `bs_user_op_abort(op, rc)` (2952-2956) -> `lvol_op_comp` maps everything except -ENOMEM to
  `SPDK_BDEV_IO_STATUS_FAILED` (vbdev_lvol.c:868-874) -> `spdk_bdev_io_get_nvme_status` gives
  SCT generic / SC Internal Device Error (bdev.c:8354-8357) -> `nvmf_bdev_ctrlr_complete_cmd` copies sc/sct
  and does not set DNR (ctrlr_bdev.c:95-102). So the host gets generic Internal Device Error (06h),
  DNR = 0, not "Capacity Exceeded". There is no "queue while full" mode.
  (What Linux does with it - retry on the same path up to nvme_max_retries, then an IO error - is from the
  plan's ticket spec, section 18, and my memory; not checked here.)
- Thin lvols can over-commit (test_thin_overprovisioning).
- Growth: `bdev_lvol_grow_lvstore` -> `spdk_bs_grow_live` (blobstore.c:10106-10148). The base bdev's RESIZE
  event is not handled (vbdev_lvol.c:157-168 "Unsupported bdev event"), so the RPC must be called.
  Growth is capped by the space reserved for the used-cluster bitmap at creation, which is sized from
  md_len (5722-5731, 6188-6204, 10063-10085 "No space to grow blobstore"; schema.yaml:4490-4492).
  With the default ratio the headroom is only the round-up to one bitmap page (about 32,700 clusters =
  about 128 GiB at 4 MiB). The test creates the lvstore with `--md-pages-per-cluster-ratio 300` to have
  room (test/nvmf/target/nvmf_lvs_grow.sh:27-28). More headroom = more metadata pages = longer unclean
  load. Blobstores cannot shrink (10074-10078).

---------------------------------------------------------------------------------------------------

## Q10. Allocation map

- No RPC returns which clusters are allocated; only the count.
- The lvol bdev supports SEEK_DATA / SEEK_HOLE (vbdev_lvol.c:853-856, 891-907) through
  `spdk_blob_get_next_allocated_io_unit` / `..._unallocated_...` (blobstore.c:6276-6302). They look only
  at the blob's own map (blobstore.h:645-656): a cluster held by a snapshot is a hole of the clone; a
  thick lvol has no holes.
- Only the lvol module implements these IO types (grep: lib/bdev/bdev.c, module/bdev/lvol/vbdev_lvol.c,
  app/spdk_dd/spdk_dd.c). bdev_nvme does not (no "SEEK" in bdev_nvme.c), raid does not
  (`raid_bdev_io_type_supported` default false, bdev_raid.c:1054-1072). So the information stops at the
  first NVMe-oF hop and at the first raid.
- NVMe Get LBA Status: the target only advertises it when the application registered a custom admin
  handler (lib/nvmf/ctrlr.c:3407). No built-in implementation.
- The blobstore's used-cluster bitmap (which clusters of the lvstore are in use) is not exported either;
  only `spdk_bs_free_cluster_count` (6212-6216).
- For the plan: DN sides are thick (everything "allocated"), so skipping needs the CN lvstore's knowledge
  to be passed down to the raid1 rebuild, or across NVMe-oF to a copier. Both are new code.

---------------------------------------------------------------------------------------------------

## Q11. Nesting

### What is tested
- lvstore on raid1 over two aio bdevs, thin lvol, random writes: test/bdev/bdev_raid.sh:106-160.
- lvstore on raid0, lvol exported, snapshot/resize/clone/inflate under IO: test/nvmf/target/nvmf_lvol.sh.
- aio -> lvstore -> thin lvol -> NVMe-oF -> bdev_nvme -> raid1 -> NVMe-oF -> kernel host, with path
  failures: test/bdev/bdev_raid.sh:979-1090, written to reproduce a use-after-free crash
  ("Reproduces issue: https://github.com/spdk/spdk/issues/3703", line 982).
- raid over lvols with online grow: bdev_raid.sh:919-975.
- Nested lvstore on an lvol: test/lvol/basic.sh test_construct_nested_lvol.
- Not found: lvstore on raid1 over NVMe-oF legs that are lvols (the plan's three levels together).

### Claims
- NVMe-oF namespace: `spdk_bdev_module_claim_bdev(ns->bdev, ns->desc, &ns_bdev_module)`
  (lib/nvmf/subsystem.c:2628). raid base bdev: `spdk_bdev_module_claim_bdev(bdev, NULL, &g_raid_if)`
  (bdev_raid.c:3494). Both are the exclusive-write claim, which fails with -EPERM if the bdev has any
  claim (bdev.c:9495-9515).
- So in one SPDK process a bdev cannot be a namespace and a raid member, nor a namespace in two
  subsystems. In the reviewer's reading the owner CN needs its local slice lvol both in its own raid0 and
  exported to the other CNs. Not possible as is. Options: the owner attaches its own export over
  loopback bdev_nvme (the raid test does exactly this), or patch nvmf and raid to shared claims
  (`SPDK_BDEV_CLAIM_READ_MANY_WRITE_SHARED` exists, bdev.c:9720-9762).
- lvstore base: `SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE` (blob_bdev.c:338-355). esnap: read-only-many.

### Examine
- Auto examine is on by default (bdev.c:45, 154). For every new bdev all modules run examine_config, then
  all modules with examine_disk if nobody claimed it (bdev.c:732-771). Modules with examine_disk:
  lvol, raid, gpt, ftl, ocf.
- lvol examine (vbdev_lvol.c:1777-1800) loads any lvstore it finds and claims the bdev. It only skips
  bdevs with metadata.
- raid without superblock has data offset 0 (bdev_raid.c:3514-3519 only sets an offset when the
  superblock is enabled). Then the lvstore super block of an "lvstore on raid1" sits at LBA 0 of every
  leg: a CN that attaches a leg before the raid is configured would load the lvstore from that single
  leg. With superblock the offset is 1 MiB (bdev_raid.h:13) and the raid assembles itself.
- On a DN the side lvol holds what the CN wrote. The raid superblock lists member UUIDs and the examined
  bdev's UUID must match one (bdev_raid.c:3885-3893). The DN lvol's UUID is the namespace UUID the CN saw
  (subsystem.c:2644-2646), so it matches: the DN's raid module would create the raid from the superblock
  and claim the side (3907, 3494); the NVMe-oF export of that side then fails on the claim.
- On a CN the slice lvol starts with the tenant's LBA 0. A GPT (vbdev_gpt.c:580-606), an SPDK lvstore
  or a raid superblock written by the tenant would be picked up the same way (gpt examine at
  vbdev_gpt.c:581-606).
- With auto examine off, `bdev_examine <name>` puts a name on an allowlist and examines it now or when it
  appears (bdev.c:836-872, 714-729). This is what the agents must use. The esnap hot-plug path also runs
  from examine.

### Flush, reset, other IO types
- The lvol bdev supports READ, WRITE, UNMAP, WRITE_ZEROES, RESET, SEEK_DATA, SEEK_HOLE and nothing else
  (vbdev_lvol.c:842-860). No FLUSH, COMPARE, COPY, ABORT, ZCOPY, NVMe passthrough.
- No flush anywhere in lib/blob, lib/lvol, module/bdev/lvol, module/blob/bdev (grep "flush": only the
  unused function pointer in include/spdk/blob.h:227).
- The NVMe-oF target returns success for Flush when the bdev does not support it
  (lib/nvmf/ctrlr_bdev.c:705-713). raid supports FLUSH only if every base bdev does
  (bdev_raid.c:1017-1040), so a raid0 with a local lvol member does not. bdev_nvme completes Flush
  locally unless `enable_flush` is set (bdev_nvme.c:299, 3440-3445).
- Result for the plan: a host Flush is answered at the first node and never reaches a DN disk; the DN
  lvol never flushes its NVMe either. Acknowledged writes and blobstore metadata survive a power loss only
  if the drives have power-loss protection or the volatile write cache is off.
  The plan's ticket spec, section 17, says "Flush: ... Set it on B, C and D" - that assumes the namespace
  bdevs are bdev_nvme bdevs. With lvols on B and D it has no effect.
- RESET on an lvol always fails: `lvol_reset` completes the IO with FAILED (vbdev_lvol.c:958-964).
  The ticket spec uses `spdk_bdev_reset()` on "B's NVMe bdev" to re-establish the B-D association
  (section 13); with an lvol in between the reset must be aimed at the bdev_nvme controllers below.
- Errors from the base are reduced to -EIO (blob_bdev.c:53-66) and then to bdev status FAILED
  (vbdev_lvol.c:868-874). NVMe status codes from below an lvol do not reach the layer above it.
- The ticket spec's relay on C uses a "passthrough" subsystem; only bdev_nvme namespaces can be added to
  one (lib/nvmf/subsystem.c:2635-2638). C's namespace in the plan is a raid0.

### Block size, unmap, write zeroes
- lvol block size = lvstore io unit = block size of the lvstore's base bdev at creation
  (blobstore.c:4058, vbdev_lvol.c:1189). doc/lvol.md:35 ("always 4096") is out of date.
- Metadata page = max(physical block, 4096, option) (4004-4005). The base must have
  phys_blocklen % blocklen == 0 (5620-5626, 5138-5143). doc/blob.md:47-48: "The SSD must be able to perform
  atomic reads and writes of at least the page size."
- lvstore creation needs write (zeroes are emulated with writes when WRITE_ZEROES is missing,
  bdev.c:6902-6938; raid does not support WRITE_ZEROES, bdev_raid.c:1054-1072). Unmap is optional: when
  the base lacks it the blobstore just completes the request (blob_bdev.c:240-264).
- BUT a thin lvol does not zero a new cluster: when there is no parent, `bs_allocate_and_copy_cluster`
  goes straight to the metadata insert (2988-2990), then the user's partial write runs. The rest of the
  cluster is whatever is on the disk. The code's own invariant: 2777-2783 "We must ensure that we clear
  the data on this cluster ... When reading from this thick-provisioned blob before writing data, we
  should read zeroes." Clearing uses the clear method (default unmap). So "unwritten blocks read as
  zeroes" and "no data of a deleted volume shows up in a new one" hold only if unmap really zeroes on
  the whole path below (CN lvstore -> raid1 -> NVMe-oF -> DN thick lvol -> SSD deallocate), or if clear
  method write_zeroes is used (a full overwrite on each delete, times three replicas).
  A thick lvol passes unmap down to the device and keeps its clusters (3346-3348).

### raid1 under an lvstore
- No write-intent bitmap, resync or journal in the raid module (grep of "write intent", "resync",
  "bitmap", "journal", "dirty" in raid1.c, bdev_raid.c, bdev_raid.h, bdev_raid_sb.c: nothing).
  raid1 reads pick the leg with the least outstanding read blocks, lowest index on a tie
  (raid1.c:220-236). Under load the same LBA can be read from different legs.
- After an owner crash, writes in flight may be on some legs only. The blobstore reads each metadata
  page once during replay and again when it opens blobs; the two reads can come from different legs.
  Worst case from the code: replay sees the old extent page (cluster C free), the blob open sees the new
  one (blob owns C); C is later given to another blob. Two volumes then share a cluster.
  This is an inference that needs the raid investigator's confirmation of raid1's behaviour.

---------------------------------------------------------------------------------------------------

## Q12. Maturity

- Age: blobstore since v17.03, logical volumes v17.10, thin provisioning v18.01, snapshots/clones v18.04,
  esnap v23.05, live grow v24.01, shallow copy and set_parent v24.05, variable metadata page size v25.05
  (CHANGELOG.md section headers at lines 5447, 5235, 5132, 4972, 1372, 1131, 1011, 715).
- Tests: test/unit/lib/blob/blob.c/blob_ut.c is 10,680 lines with 100 cases (thin, snapshot, clone,
  inflate, decouple, power-failure during snapshot create/delete, dirty shutdown, esnap with 512/4096
  mixes, hot-plug, shallow copy, set parent, grow). lvol_ut.c 3,614 lines, vbdev_lvol_ut.c 2,120 lines.
  Functional: 10 scripts in test/lvol (malloc and aio bases, small sizes), nvmf_lvol.sh, nvmf_lvs_grow.sh
  (clean and dirty), bdev_raid.sh combinations.
- TODO/FIXME in lib/blob, lib/lvol, module/bdev/lvol, module/blob/bdev and the headers: three in total
  (blobstore.h:132, blobstore.c:4087, vbdev_lvol.c:1086). None about data paths.
- Docs: doc/lvol.md is 218 lines; its block size statement is stale; it says nothing about failure
  handling, about the cost of an unclean load, or about the zero-after-unmap dependency.
- Known weak spots, from the code: the snapshot/allocation race (Q2), error paths of snapshot delete (Q1),
  esnap removal at run time (Q3), shrink of an open lvol (Q8), no flush (Q11).
- Outside the tree (web, read today): Longhorn's v2 engine is the most visible user of the same
  building blocks (lvol snapshots, raid1 over NVMe-oF). In October-November 2026 it reported
  14353 (the snapshot race), 14344 (crash on disk recovery), 14474 (snapshot delete can corrupt, crash or
  leave a disk unloadable) and carries fixes in its own fork (longhorn/spdk PRs 87, 89, 90). The search
  also showed simplyblock/spdk PR 61 "blob: metadata-page journal with torn-write protection". I did not
  read those patches. They say: others who built distributed storage on lvol had to patch the blobstore.

---------------------------------------------------------------------------------------------------

## Numbers used above

- Extent page covers 512 clusters: (4072 - 9) / 4 = 1015 -> rounded down to a power of two = 512
  (blobstore.h:404-407).
- Cluster index is 32 bit (blobstore.h:340, bs_claim_cluster 127-143): at most 2^32 - 1 clusters per
  lvstore; `cluster_sz` is uint32 (include/spdk/blob.h:272).
- Metadata region = md_len x 4 KiB. With ratio 100: 4 KiB per cluster = 0.1 % at 4 MiB, 0.39 % at 1 MiB.
- Bits per bitmap page: (4096 - 5) x 8 = 32,728 clusters.

## Questions I could not settle

- Whether the fix for the snapshot race (Gerrit 29555 or another) was merged upstream after v26.09.
- Real duration of an unclean load on the target hardware and over raid1/NVMe-TCP.
- What SPDK raid1 does about legs that differ after a crash (raid investigator).
- Whether the DN SSDs return zeroes after deallocate and have power-loss protection (hardware).
- dnv's present dm-thin block size, to compare copy-on-write cost.
- Whether a bdev_nvme source that was removed while an esnap clone held it open can be attached again
  without restarting the application (not tested; the event is ignored in the lvol module).
- How Linux hosts treat Internal Device Error on a full pool (not in this tree).
