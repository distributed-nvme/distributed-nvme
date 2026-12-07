# lvol-core: working notes

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Area: blobstore and lvol thin provisioning as a replacement for dm-thin.
Tree: spdk-26.09 (VERSION 26.09.0). Read-only work; SPDK was not built or run.
All paths below are relative to the SPDK root. Line numbers are as in this tree.

Files read in full: doc/blob.md, doc/lvol.md, lib/blob/blobstore.h, lib/blob/request.c, lib/blob/zeroes.c,
lib/blob/blob_bs_dev.c, module/blob/bdev/blob_bdev.c.
Files read in targeted parts: lib/blob/blobstore.c (most of it: 1-640, 1262-2660, 2660-3620, 3660-4200, 4200-5190,
5575-6250, 6300-6550, 7990-8125, 8500-9400, 9810-10215), lib/lvol/lvol.c (1-1815), module/bdev/lvol/vbdev_lvol.c
(1-700, 760-1480, 1482-2117), module/bdev/lvol/vbdev_lvol_rpc.c (1-300, 780-1020), include/spdk/blob.h,
include/spdk/lvol.h, schema/schema.yaml (lvol RPCs), doc/jsonrpc.md.jinja2 (lvstore section).
Cross-checks outside my area (only what an answer needed): lib/nvmf/ctrlr_bdev.c (flush), lib/nvmf/subsystem.c
(vwc, ns claim), lib/bdev/bdev.c (flush, write zeroes, examine, claims), module/bdev/nvme/bdev_nvme.c (flush),
module/bdev/raid/{bdev_raid.c,raid1.c,concat.c} (io types, resize, claim), lib/util/bit_array.c, lib/init/rpc.c.

dnv context used (from main:doc):
- human/scope.md:100-107: the promise rests on dm-thin zeroing: "dm-thin zeroes a block before the first partial
  write lands on it. So the old bytes of a freed extent never reach a host through a volume."
- human/introduction.md:566: the promise is per volume ("Only what was written to that volume ... Every other block
  reads as zeros, whatever the disk holds there").
- human/introduction.md:569: "A disk node's disk keeps the old bytes of freed extents, since nothing zeroes an extent
  when it is freed, and a new data leg is zeroed only over its first blocks."
- llm/cnagent.md:3240-3243: dnv does not trust discard read-back ("an actual write of zeros rather than a discard
  whose read-back is hardware-optional").
- llm/cnagent.md:3258-3263: md `--assume-clean` rests on dm-thin writing every provisioned block whole.
- human/scope.md:436-446: today's durability is flush based; an unflushed write to a new block is committed about
  once a second.
- common/constants.go:104-106: thin-pool data block 64 KiB..1 GiB, default 1 MiB.

--------------------------------------------------------------------------------------------------------------
## Q1. Thin allocation path

Trace for a write to an unallocated cluster of a thin lvol (extent table in use, the default):

1. vbdev_lvol.c:941-955 lvol_write -> spdk_blob_io_writev_ext -> blobstore.c:3484 blob_request_submit_rw_iov.
   The bdev layer has already split the IO at cluster boundaries (vbdev_lvol.c:1196-1197:
   split_on_optimal_io_boundary = true, optimal_io_boundary = cluster size).
2. blobstore.c:3549 is_allocated = blob_calculate_lba_and_lba_count(); this reads the in-memory array
   blob->active.clusters[] (blobstore.h:587-606) with no lock.
3. Not allocated -> blobstore.c:3585-3594: bs_user_op_alloc(), then bs_allocate_and_copy_cluster().
4. blobstore.c:2896-2901: if another allocation is in flight on this channel, queue the op and return
   (one allocation at a time per thread per blobstore; the channel has one new_cluster_page buffer,
   blobstore.h:219-220, blobstore.c:3696).
5. blobstore.c:2948-2951: the IO thread claims a cluster bit under the used_lock spinlock
   (bs_allocate_cluster(..., update_map=false)). If the 512-cluster range has no extent page yet it also claims
   an md page (blobstore.c:190-206). In-memory only.
6. blobstore.c:2977-2991: thin blob with zeroes back device: no copy, no zeroing; straight to
   blob_insert_cluster_on_md_thread() (blobstore.c:9149-9172, spdk_thread_send_msg to bs->md_thread).
7. md thread: _blob_cluster_op (8902) serialises ops on the same extent page via blob->cluster_op_queue, then
   blob_insert_cluster_msg (9103):
   - 9109 blob_insert_cluster(): sets blob->active.clusters[n] IN MEMORY first (blobstore.c:160-173).
   - extent page exists: 9141-9144 blob_write_extent_page(): serialise the 512-entry page from active.clusters,
     crc, bs_mark_dirty (9099), then one in-place 4 KiB write (9054-9056).
   - extent page is new: write the extent page to the claimed md page, then blob_insert_new_ep_cb (8986-8996)
     -> blob_sync_md -> blob_persist: rewrite the blob's md chain (tail pages to new places, then the root page in
     place, then write_zeroes the old tail pages).
   - bs_mark_dirty (2592-2624): if bs->clean, read the super block and write it back with clean=0 first.
8. blob_op_cluster_msg_cb (8973-8984): message back to the IO thread -> blob_insert_cluster_cpl ->
   bs_sequence_finish -> blob_allocate_and_copy_cluster_cpl (2682-2705): re-executes every op queued in
   need_cluster_alloc (bs_user_op_execute), which now finds the cluster allocated and writes the data.

So: for the write that triggered the allocation (and writes queued behind it), the data write is not even
submitted until the extent page write (and, for a new extent page, the md chain write) has completed.
No timer, no batch commit. The used-cluster / used-md-page / used-blobid masks are NOT written at allocation;
they are written only by spdk_bs_unload (5994-6064) and at the end of recovery (4812-4816).

### Residual window (inferred, not tested)
Step 7 updates active.clusters[n] before the extent page write is submitted. The IO path (step 2) routes by
active.clusters[]. A second write W2 to the same cluster that arrives after the md thread ran step 7 and before
the extent page write completes sees is_allocated == true and is written straight to the new cluster
(3569-3580). W2 can complete, and be acknowledged, before the extent page is on the device. A crash then loses
the allocation and W2 (the cluster reads as zeros after recovery). Nothing on the IO path checks for a pending
insert: the only gates are frozen_refcnt (3531) and is_allocated; need_cluster_alloc is consulted only inside
bs_allocate_and_copy_cluster, which is reached only when !is_allocated. The md write was submitted first, so
the window is the in-flight time of one 4 KiB write (longer for a new extent page: 2-4 sequential md writes),
and wider when the md thread (the app thread, also the RPC thread) is slow to flush its socket.
Compared with dm-thin (up to ~1 s of acknowledged first writes, closed by FLUSH/FUA) this is far smaller, but it
is not zero and the host has no way to close it (FLUSH is a no-op, see below).
Fix sketch: keep the cluster "pending" on the IO path until the insert has persisted (queue writes to it in
need_cluster_alloc), or update active.clusters[] only after the extent page write completes.

### Flush
- grep -i flush over lib/blob, module/blob, lib/lvol, module/bdev/lvol: no hit. include/spdk/blob.h:227 declares
  spdk_bs_dev.flush but nothing in lib/ or module/ sets or calls it (only the unit-test mock,
  test/unit/lib/blob/bs_dev_common.c:420).
- vbdev_lvol.c:842-860 vbdev_lvol_io_type_supported: WRITE, UNMAP, WRITE_ZEROES, RESET, READ, SEEK_DATA,
  SEEK_HOLE; everything else (FLUSH included) false. vbdev_lvol.c:1005-1008: unsupported types are failed.
- lib/bdev/bdev.c:7079-7081: spdk_bdev_flush_blocks returns -ENOTSUP for such a bdev.
- lib/nvmf/ctrlr_bdev.c:705-713: the NVMe-oF target answers a host Flush with SUCCESS, doing nothing, when the
  bdev does not support FLUSH.
- module/bdev/raid/bdev_raid.c:1021-1036: a raid bdev supports FLUSH only if every base bdev does; a raid0 over
  lvols therefore does not.
- module/bdev/nvme/bdev_nvme.c:299 and 3440-3445: bdev_nvme completes FLUSH without sending it unless the option
  enable_flush is set (default false) and the remote reports a write cache.
- The lvol bdev does not set write_cache (vbdev_lvol.c:1186-1213, calloc'd), raid sets write_cache = 0
  (bdev_raid.c:1634), so the front-end subsystem reports no volatile write cache
  (lib/nvmf/subsystem.c:2217-2236) and Linux hosts send no flushes at all.
Meaning: the stack treats "write completed" as "durable". The blobstore's ordering (md before data, root page
last) and every acknowledged host write are only power-fail safe if the DN disks have no volatile write cache
(PLP drives, or cache off). dnv today is flush based end to end (scope.md:436-446); under this plan flushes can
never reach a raw disk through an lvol layer unless code is added (FLUSH in vbdev_lvol + blob_bdev flush + a blob
flush API, bdev_nvme enable_flush, and reporting VWC to hosts).

--------------------------------------------------------------------------------------------------------------
## Q2. Zeroing and isolation

- No zeroing at allocation. blobstore.c:2977-2991: only a blob with a parent that is not the zeroes device copies
  anything; a plain thin blob goes straight to the md insert. doc/blob.md:473 says the same ("If the source cluster
  is backed by a zeroes device, steps 2 through 4 are skipped").
- Reads of an allocated cluster go to the device (3562-3563). So after a partial first write, the other blocks of
  that cluster return whatever the base bdev holds there.
- Reads of an unallocated cluster come from the zeroes device (lib/blob/zeroes.c:19-25 memset 0) without touching
  the disk.
- The design invariant is "free clusters hold zeroes", kept only by clearing at two moments
  (comment at blobstore.c:2777-2783):
  a) lvstore creation: blobstore.c:5789-5806. The md region is always written with zeroes; the data region is
     cleared by clear_method: unmap (default, blobstore.c:3905; lvol.c:620; RPC default vbdev_lvol_rpc.c:88),
     write_zeroes, or none.
  b) cluster release at blob delete / shrink: blob_persist_clear_clusters (2058-2116) -> bs_batch_clear_dev
     (1805-1821): DEFAULT and UNMAP -> unmap, WRITE_ZEROES -> write zeroes, NONE -> nothing. The lvol RPC default
     is "default" (vbdev_lvol_rpc.c:236), i.e. unmap.
  c) cluster release by a host unmap on a thin lvol: always bs_batch_unmap_dev (3346-3348), whatever the lvol's
     clear_method is.
- If the base bdev has no unmap, module/blob/bdev/blob_bdev.c:256-262 completes the unmap at once, doing nothing.
  The comment there ("Blobstore does not rely on unmap zeroing data") is not true for partial first writes to a
  thin cluster or for thick blobs.
- Thick lvols: created with every cluster allocated (blob_resize 2355-2367) and never cleared at creation
  (blob_persist_clear_clusters only clears truncated clusters, 2082). A thick lvol reads whatever its clusters
  held.
- Allocation is lowest-free-first (lib/util/bit_array.c:437-444), so freed clusters are the first to be reused.
- Delete is not crash safe for clearing: blob_persist_start (2514-2520) jumps to blob_persist_zero_pages first
  (md pages incl. the root are zeroed, 2178-2193), then clears the clusters (2150-2151), then releases them.
  A crash between leaves the blob gone and its clusters free but not cleared.
- Growth does not clear the added region: no unmap/write_zeroes in bs_grow_live_load_super_cpl /
  bs_grow_live_super_write_cpl (9993-10104) or in the offline path (9887-9951).
- Write zeroes on a bdev without native support (the raid bdev reports only READ/WRITE/FLUSH/RESET/UNMAP,
  bdev_raid.c:1053-1068) is emulated with real zero-buffer writes (lib/bdev/bdev.c:6929-6937).

What the unmap chain does in the plan's stack (CN lvstore on raid1 over remote thick lvols):
CN lvstore -> blob_bdev unmap -> raid1 (only if all legs support UNMAP) -> bdev_nvme DSM -> DN target -> thick
lvol: no cluster release (3284-3287 needs thin), only bs_batch_unmap_dev to the raw disk (3346-3348) -> the raw
SSD's deallocate. After that the leg reads whatever the SSD returns for deallocated blocks. Nothing in the lvol
layers turns that into zeros. If the raw bdev has no unmap, nothing happens at all.

Consequences for dnv:
- A thin lvol's partial first write to a cluster can expose (1) old bytes of another volume of the same pool
  (clusters freed by host unmap or delete in the CN lvstore), (2) old bytes of another pool (a recycled DN side:
  thick lvol never cleared at creation, lowest-free reuse, crash during delete), and (3) different bytes on
  different reads, if the three legs were never made identical and the raid1 balances reads.
- dnv's promise (per volume) and its assume-clean RAID1 both rest on dm-thin's zero-on-provision. SPDK has no
  such step. Options: (A) add zero-on-allocate to the blobstore (in bs_allocate_and_copy_cluster, zero the new
  cluster before the md insert, skip when the write covers the whole cluster) - a small patch with a real cost:
  one cluster-sized zero write through raid1 to 3 legs per first write (4 MiB by default; emulated writes);
  (B) clear_method=write_zeroes at lvstore creation (zero-fills the whole slice over the network) plus zeroing on
  every release, which still leaves host-unmap frees (always unmap) and the delete crash gap;
  (C) depend on every DN SSD returning zeros after deallocate - dnv explicitly does not trust that today.
- With zero-on-allocate the order should be: zero the cluster, persist the mapping, then write data; today a
  crash between the md write and the data write turns "reads zeros" into "reads whatever the cluster held".

--------------------------------------------------------------------------------------------------------------
## Q3. Unmap on a thin lvol

blobstore.c:3275-3352 (SPDK_BLOB_UNMAP), fed by lvol_unmap (vbdev_lvol.c:879-889); ranges longer than one cluster
are split per cluster and run one after the other (3024-3127).
- A cluster is released only when: thin, allocated, no locked operation, backed by the zeroes device (no
  snapshot parent), and the piece is exactly one whole cluster (3284-3287).
- Order (comment 3306-3312): unmap the area on the device; when that completes, md thread clears the in-memory
  entry and rewrites the extent page in place (blob_free_cluster_msg 9175-9210); then the cluster bit is released
  (blob_free_cluster_msg_cb 9005-9020); then the user's unmap completes (blob_free_cluster_cpl 2707-2727).
  So the extent page is on the device before completion, and the cluster returns to the lvstore.
- A released cluster reads zeros (zeroes device). A sub-cluster range, or any range of a thick lvol or of a clone,
  is only passed down as an unmap of the allocated LBAs (3346-3348); it then reads whatever the base returns (old
  data if the base has no unmap). An unallocated range sends nothing.
- The unmap is passed to the base bdev in both cases, if the base supports UNMAP (blob_bdev.c:247-263).
- Cost: per released cluster one device unmap + one md write + two thread hops, serial per channel
  (pending_free_cluster, 2729-2744). A 100 GiB discard at 4 MiB clusters is 25,600 such rounds.
- WRITE_ZEROES on an unallocated cluster allocates it (3237-3272).
- Error path: blob_free_cluster_update_ep_cb (9022-9034) releases the cluster even when the extent page write
  failed (the in-memory entry is already 0, the on-disk page still maps it).

--------------------------------------------------------------------------------------------------------------
## Q4. Crash consistency

Load: bs_load_super_cpl (5051-5079). Recovery runs when super->clean == 0 (or force_recover, or a pre-v3 store).
clean is set to 1 only by spdk_bs_unload (5937-5939) and to 0 by bs_mark_dirty before the first md change after a
load, by spdk_bs_init (5693) and by grow_live (10100).

bs_recover (4981-5013) -> bs_load_replay_md:
- reads EVERY md page of the md region that is not yet claimed, one 4 KiB read at a time, in series
  (bs_load_replay_cur_md_page 4955-4965 -> bs_load_replay_md_cpl 4913-4953 -> bs_load_replay_md_chain_cpl
  4818-4844). md_len reads at queue depth 1.
- a page is a blob root if crc ok, sequence_num == 0 and id == page index (4741-4760); then the chain is followed
  and the blob's extent pages are read in one batch (4885-4911) and validated (4702-4739).
- used_md_pages / used_blobids / used_clusters are rebuilt in memory, then the three masks are WRITTEN to disk
  (4812-4816), then every blob is opened once (bs_load_iter 4335-4386), which can also delete or fix blobs left by
  an interrupted snapshot operation (4219-4333).
- cost depends on md_len (default = number of clusters, 5650-5657), not on how much is allocated:
  1 TiB at 4 MiB clusters = 262,144 serial reads; at 1 MiB = 1,048,576; a ratio of 1000 for 10x growth makes it
  10x longer. Then the lvol layer opens every lvol (vbdev_lvol.c:1718-1721), each reading its chain and extent
  pages serially (blob_load 1751-1790, 1625-1634).

CRC: every md page and the super block carry crc32c over the first 4092 bytes (1435-1446); checked at blob open
(1687-1692 -> -EINVAL, that lvol is dropped, vbdev_lvol.c:1583-1592), for extent pages (1607-1611), in recovery
(4747-4750, 4709-4712) and for the super (1855-1858 -> -EILSEQ, reported as "Lvol store not found").
In recovery an invalid root/chain page is silently skipped (4927, 4952): that blob is not recovered and its
clusters count as free. An invalid extent page fails the whole load (4862-4865, -EILSEQ).

Ordering:
- existing extent page: rewritten IN PLACE with one page write (9054-9056). No journal, no copy-on-write. Safe only
  if the device writes a 4 KiB page atomically (doc/blob.md:46-48, 289-292). A torn extent page loses up to 512
  mappings and, after an unclean shutdown, the whole lvstore load.
- new extent page: extent page first (to a page nothing references), then the md chain: tail pages to fresh
  pages (2229-2261, "The root page is not written until all of the others are finished"), then the root in place
  (2198-2227), then old tail pages zeroed (2154-2196). A crash before the root write leaves orphans that recovery
  ignores (an orphan extent page has sequence 0 and a foreign id, 4753-4756; orphan tail pages have sequence != 0,
  4928).
- masks are only trusted when clean == 1.

Can a crash lose an allocation whose write was acknowledged? Not for the write that triggered the allocation
(it is issued after the md write completed), given durable write completions and atomic page writes. Yes, in the
small window of Q1 for other writes to the same cluster. And two things outside the blobstore decide the rest:
the DN disks' write cache (no flush is ever sent), and whether the three raid1 legs can hold different versions
of an md page after the owner dies mid-write (each version has a valid crc; the blobstore reads one leg and never
rewrites what it read).

--------------------------------------------------------------------------------------------------------------
## Q5. Sizing and limits

- md_len: spdk_bs_init 5650-5660: default one md page per cluster; lvol passes
  num_md_pages = ratio * total_clusters / 100 (lvol.c:670), ratio default 100 (lvol.c:621).
- layout at the front of the device (5699-5747): super (1 page), used-page mask, used-cluster mask (reserve =
  max(pages for md_len bits, pages for total_clusters bits), 5722-5731), used-blobid mask, then md_len md pages.
  The whole md area is written with zeroes at creation (5790). Share of the device ~ 4 KiB / cluster size:
  0.1 % at 4 MiB, 0.4 % at 1 MiB, 6.25 % at 64 KiB.
- cluster size: lvstore default 4 MiB (include/spdk_internal/lvolstore.h:17); raw blobstore default 1 MiB
  (blobstore.h:24). Minimum: a multiple of 4 KiB (3930-3934), not below the md page size (4006-4011) and a multiple
  of the block size (lvol.c:704-708). So 4 KiB in principle. Maximum below 4 GiB (uint32 bytes, blobstore.h:418).
- md page size: max(phys block, 4096, option) (4004-4005); option 4096..65536, power of two (vbdev_lvol.c:255-264).
- cluster indexes are 32 bit: extent page entries uint32 (blobstore.h:333-341), mask length uint32 bits
  (blobstore.h:268-272), bs_claim_cluster returns uint32 with UINT32_MAX as "none" (127-143).
  Max size = 2^32 clusters: 16 PiB at 4 MiB, 4 PiB at 1 MiB.
- blob id = index of the root md page (blobstore.h:565-582) -> blobs <= md_len; each blob needs >= 1 md page plus
  one extent page per 512-cluster range that has an allocation (SPDK_EXTENTS_PER_EP, blobstore.h:404-407).
  A new extent page with no free md page fails the write with -ENOSPC (198-204).
- RAM per open blob: two uint64 arrays over the blob's LOGICAL cluster count (active and clean,
  blobstore.h:114-120; blob_mark_clean copies the whole array 594-602) = 16 bytes per cluster, allocated or not,
  plus 8 bytes per extent page. 4 MiB per TiB of lvol at 4 MiB clusters, 16 MiB at 1 MiB, 256 MiB at 64 KiB.
  All lvols are opened at load. No paging of metadata. Per blobstore: 1 bit per cluster + 3 bits per md page.
  Per thread per blobstore: 512 request sets (lvol.c:16) + two md page buffers (3675, 3696-3706).
- names: lvstore and lvol names at most 63 characters (include/spdk/lvol.h:40-41). The lvol UUID is generated by
  SPDK (lvol.c:112); bdev_lvol_create has no parameter for it (schema/schema.yaml:4505-4531).
- latent overflow (inferred): lvol.c:663-670 multiplies two uint32 (ratio * total_clusters) before dividing by 100;
  it wraps at 2^32, i.e. above 42.9 M clusters at ratio 100 (164 TiB at 4 MiB, 41 TiB at 1 MiB, 2.56 TiB at
  64 KiB), and 10x sooner at ratio 1000. total_clusters is itself truncated to uint32 (lvol.c:685, 709).
- doc/lvol.md:35 says the lvol block size is always 4096; the code uses the base bdev's block size
  (vbdev_lvol.c:1189; blobstore.c:4058).

--------------------------------------------------------------------------------------------------------------
## Q6. Growth

- RPC bdev_lvol_grow_lvstore (vbdev_lvol_rpc.c:989-1017): the lvstore must be loaded; it re-reads the base bdev
  size (spdk_bdev_update_bs_blockcnt, blob_bdev.c:518-525) and calls spdk_lvs_grow_live -> spdk_bs_grow_live
  (10106-10148). Online, on the md thread (assert 10113), IO not frozen, blobs may be open
  (include/spdk/blob.h:354).
- bs_grow_live_load_super_cpl (10041-10104): same size -> success, nothing done; smaller device or mask too long
  -> -ENOSPC (10079-10085); else write the super with clean=0, the new size and mask length, then swap the bit
  pool under used_lock (9993-10039). The on-disk mask is not rewritten until unload or recovery.
- offline spdk_bs_grow / spdk_lvs_grow (10150-10209, lvol.c:1765-1801): API only, no RPC uses it; refuses an
  unclean store (9849-9852) and silently skips the grow when the mask reserve is too small (9926-9932).
- The base bdev must have grown first. A base RESIZE event is not acted on (vbdev_lvol.c:157-168 handles only
  REMOVE); the RPC must be called.
- Limit: the used-cluster mask reserve fixed at creation (max_used_cluster_mask = used_blobid_mask_start -
  used_cluster_mask_start, 10066). spdk_bs_get_max_growable_size (6188-6204) reports it from md_len. With the
  default ratio 100 the reserve is the mask for today's size rounded up to a page (32,728 clusters per first
  page): a 1 TiB store at 4 MiB can reach 1.125 TiB, a 500 GiB one 511.8 GiB. Real growth needs
  num_md_pages_per_cluster_ratio > 100 at creation (doc/jsonrpc.md.jinja2:7635-7648: 200 = 2x), which costs md
  space and recovery time in the same proportion. md_len itself never grows. No shrink (10073-10078).
- The added region is not cleared.

--------------------------------------------------------------------------------------------------------------
## Q7. Single writer

- The super block (blobstore.h:411-441) has: signature, version, length, clean, super_blob, cluster_size, the three
  mask locations, md_start/md_len, bstype, size, io_unit_size, md_page_size, crc. No owner, host id, lease or
  generation.
- The only exclusion is the in-process bdev claim (blob_bdev.c:338-355, READ_MANY_WRITE_ONE), taken after the load
  (vbdev_lvol.c:184, 1686).
- clean == 0 is also the normal state of a store in use. A second process that attaches the same base device
  sees clean == 0, runs recovery (5074-5075), writes the masks, may fix/delete blobs, and then serves. Both
  processes then allocate from their own in-memory bit pools and rewrite the same 512-entry extent pages in
  place: silent corruption.
- With bdev_auto_examine on (the default, lib/bdev/bdev.c:45, 724) the lvol module examines every new unclaimed
  bdev (bdev.c:759-771), opens it read-write and loads any lvstore it finds (vbdev_lvol.c:1777-1800, 1728-1756).
  On a name clash (lvol.c:363-369) or a lost claim (vbdev_lvol.c:1686-1691) it calls spdk_lvs_unload /
  spdk_bs_unload, which WRITES the masks and a clean=1 super to that bdev.
  A loader that scans a store which another process is still using and then unloads it leaves clean=1 with masks
  that go stale as the owner keeps allocating; if the owner then crashes, the next load trusts those masks and
  hands out clusters that are in use (inferred).
  Each lvstore load also reads every blob's md three times, serially: bs_load_iter (blobstore.c:4398), the lvol
  iteration (lvol.c:305) and the open of every lvol (vbdev_lvol.c:1718-1721).
  So: attaching the raid1 on a standby is already a write to the lvstore; a leg with an lvstore super at LBA 0
  (raid without superblock, or a recycled side that still carries an old pool's super) is auto-loaded; a tenant
  who writes a blobstore super into a volume gets it loaded on the CNs that attach that slice lvol.
- For fencing: exclusion has to be enforced below the lvstore (DN-side access control or reservations) and must
  be in force BEFORE the new owner lets the lvol module see the device; run with bdev_auto_examine=false and call
  bdev_examine (lib/bdev/bdev_rpc.c:108-134) only on the device of a slice this CN owns; give every lvstore a
  unique name; zero the head of every new side. An owner/epoch record in the super block would be a code change.

--------------------------------------------------------------------------------------------------------------
## Q8. Threading and performance

- md thread = the thread that called spdk_bs_init / spdk_bs_load (blobstore.c:4040). RPC handlers and examine run
  on the app thread (lib/init/rpc.c:135, 179), so every lvstore of a node has the app thread as md thread, shared
  with all RPC work.
- md API calls assert the md thread (blob_verify_md_op 85-91): create, delete, open, close, resize, snapshot,
  clone, sync_md, grow. From IO threads only two things hop there: cluster insert (9149-9172) and cluster free
  (9213-9235). Freeze/unfreeze for snapshot/resize iterate all channels (526-573).
- steady state: reads and writes to allocated clusters run on the submitting thread's blobstore channel
  (lvol.c:1639-1643), look up active.clusters[] and submit to the base bdev (3549-3580). No lock, no hop.
  used_lock is taken only to claim/release clusters and md pages. Per channel 512 request sets; when exhausted the
  IO gets -ENOMEM and the bdev layer retries (vbdev_lvol.c:868-871).
- first write to a cluster: spinlock claim, hop to the md thread, one in-place 4 KiB extent page write (plus, once
  per 512 clusters, a blob md rewrite of 2-4 writes; plus, once per load, a super read+write), hop back, then the
  data write. One allocation in flight per thread per lvstore (2896-2901), shared by all lvols of that lvstore;
  ops on one extent page are serial on the md thread (8915-8937). Over a 3-leg raid1 every md write is three
  network writes.
- use_extent_table: default true (263) and lvol does not change it. With it an allocation rewrites one extent
  page; without it every allocation re-serialises and rewrites the blob's whole md chain (9115-9119).
- snapshots (extra): CoW copies a whole cluster before the first write (2977-2986; doc/blob.md:462-476), so the
  cost is proportional to the cluster size.

--------------------------------------------------------------------------------------------------------------
## Q9. Base device trouble

- IO error from the base: blob_bdev.c:53-66 turns it into -EIO for that request; lvol completes the host IO as
  FAILED (vbdev_lvol.c:862-877). No error counting, no read-only or fail mode, no needs_check flag; the lvstore
  stays loaded and keeps serving.
- hot remove of the base (e.g. the raid1 bdev is unregistered): vbdev_lvs_hotremove_cb (vbdev_lvol.c:143-154) ->
  vbdev_lvs_unload: every lvol bdev is unregistered (its users see a remove), then spdk_bs_unload runs; its
  writes fail and -EIO is tolerated (5895-5899). In-memory state is dropped. When the device returns, the store
  is unclean and is recovered.
- md write failure in the allocation path: the user ops are aborted with the error (2696-2700), but
  blob_insert_cluster_revert (2746-2755) only releases the cluster and md page bits; it does not reset
  active.clusters[n], which blob_insert_cluster set earlier. Later writes to that range go to a cluster that is
  free again and can be given to another lvol. blob_insert_new_ep_cb (8986-8996) ignores its bserrno and goes on
  to sync the blob md pointing at an extent page that was not written. So after any md write error the lvstore
  instance must be treated as dead (unload, fence, recover); stock SPDK does not do that by itself.
- out of space: -ENOSPC from bs_allocate_cluster (184-188, also when md pages run out 200-204) fails the write at
  once (2952-2957). No queueing, no low-water event; the agent must poll free_clusters
  (vbdev_lvol_rpc.c:816-817).

--------------------------------------------------------------------------------------------------------------
## Q10. Layout

- One device per blobstore (struct spdk_blob_store has one dev, blobstore.h:168; spdk_bs_init takes one dev,
  5601-5603; spdk_bs_opts has no md device field, include/spdk/blob.h:270-319). The md region is at the front of
  that device (doc/blob.md:262-287). No separate metadata device.
- "Add a data group" has no equivalent. The lvstore grows only when its single base bdev grows
  (bdev_lvol_grow_lvstore). In the raid module only raid0 and raid1 implement resize (raid0.c:445, raid1.c:630;
  raid1_resize takes the smallest leg, raid1.c:586-617); concat has no resize (concat.c:319-327). So growth of a
  slice = grow all three legs in place (bdev_lvol_resize of the thick lvols on the same DNs), let the raid1 pick
  it up, then bdev_lvol_grow_lvstore, within max_growable_size chosen at creation. Putting a concat under the
  lvstore to mimic meta group + data groups would need new code for appending members.

--------------------------------------------------------------------------------------------------------------
## Cross-area fact noticed (outside lvol-core, verified in source)

An lvol bdev cannot be an NVMe-oF namespace and a raid0 member in the same process:
lib/nvmf/subsystem.c:2628 (spdk_bdev_module_claim_bdev for the namespace) and module/bdev/raid/bdev_raid.c:3494
(same call for a raid base bdev) both take the exclusive-write claim, and lib/bdev/bdev.c:9500-9504 refuses a
second claim (-EPERM); bdev.c:8949-8953 refuses a write open of a claimed bdev. The reviewer's reading has the
slice owner both export its slice lvol to the other CNs and use it in its own raid0. That needs a loopback attach
of its own export, or a change to the claims.

--------------------------------------------------------------------------------------------------------------
## Extra: snapshots, clones, external snapshots (not asked, but part of "replace dm-thinpool")

- Snapshots and clones exist per lvstore (doc/lvol.md:55-75). Creating a snapshot freezes IO on the blob on every
  channel (blobstore.c:6791, 526-548), swaps cluster maps and syncs both blobs; an interrupted one is repaired at
  load through the SNAPTMP / SNAPRM xattrs (4335-4368).
- The first write to a cluster shared with a snapshot copies the WHOLE cluster first (2936-2986;
  doc/blob.md:462-476 "the cost being proportional to the cluster size"), then persists the mapping, then writes.
  So copy-on-write is also md-before-ack. With 4 MiB clusters each such first write moves 4 MiB.
- A snapshot can be deleted only with at most one clone (8544-8546).
- A host unmap never frees a cluster of a blob that has a parent (3286).
- External snapshot clone (bdev_lvol_clone_bdev; lvol.c:1226-1289; vbdev_lvol.c:1320-1373): a thin lvol whose
  unallocated clusters read from another bdev, opened read-only and found by its UUID; the source size must be a
  multiple of the cluster size (lvol.c:1252-1256); "A bdev that is used as an external snapshot cannot be opened
  for writing by anything else" (doc/lvol.md:85). bdev_lvol_inflate then copies every cluster and the lvol ends
  thick (blobstore.c:7273-7281, 7132-7143). This is the stock SPDK mechanism closest to dm-clone for a volume
  level clone; it is per lvstore and works on one bdev, so it does not by itself fit a volume striped over
  several slice lvstores.
- A dnv volume has one lvol per slice; in the multi-active reading each slice's lvstore is on a different CN, so
  a volume snapshot is N snapshots on N nodes that must be taken at one point in the host's write stream.

--------------------------------------------------------------------------------------------------------------
## Not settled here

- Whether the Q1 window is reachable in practice (needs a fault-injection test).
- Recovery and load times on real hardware (nothing was run).
- Whether SPDK raid1 leaves legs with different versions of an md page after an owner crash, whether it passes
  unmap, and what its members read after unmap (raid area).
- Whether the DN SSDs have power-loss protection, return zeros after deallocate, and write 4 KiB atomically.
- Which cluster size the plan wants (zeroing cost, RAM, md size, recovery time and discard granularity pull in
  different directions).
- How a volume snapshot is coordinated when each slice's lvstore is on a different CN.
