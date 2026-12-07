# R3: Upstream SPDK changes a v26.09 blobstore/lvol patch series may reuse

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

All facts were fetched on **2026-12-05 between 18:33:00Z and 18:40:15Z (UTC)**, using anonymous GETs to
`review.spdk.io` (Gerrit REST) and `api.github.com`, plus a blobless clone of
`https://github.com/spdk/spdk.git`. Per-fact fetch times are given in each section and in the fetch
log at the end. All Gerrit and GitHub timestamps below are UTC as returned by those APIs. SPDK was not
built or run, and none of the downloaded scripts were run.

Saved artifacts (in `blobstore/docs/upstream/`):

| File | What it is |
|---|---|
| `29555-ps3.patch` | Gerrit 29555 PS3, decoded (`git format-patch` style, commit ff1f84d2e021) |
| `29556-ps3.patch` | Gerrit 29556 PS3 (commit 9f7b7a17ddd4), parent = 29555 PS3 |
| `29522-ps1.patch` | Gerrit 29522 PS1 (commit 5eecb9af8d0f), prerequisite of 29524 |
| `29523-ps2.patch` | Gerrit 29523 PS2 (commit af2e5aa42b4e), prerequisite of 29524 |
| `29524-ps2.patch` | Gerrit 29524 PS2 (commit b033e5dfe698) |
| `29525-ps2.patch` | Gerrit 29525 PS2 (commit b6cd6a515d18) |
| `issue-3113-repro-md0.sh` | Verbatim copy of the hardware-free reproducer posted in spdk/spdk#3113 ([comment 6327105627](https://github.com/spdk/spdk/issues/3113#issuecomment-6327105627), 2026-10-21T21:37:05Z). Saved, **not run** |

`blobstore/docs/upstream/master-fixes/` was **not created**: master has no blob/lvol fix commits since v26.09 (section 3).

---

## Summary

| Change | Subject | Status / PS | Applies to v26.09? |
|---|---|---|---|
| 29555 | lib/blob: never write an extent page over md page 0 (Fixes #3113) | NEW, PS3 | **Clean** (no offsets, no fuzz) |
| 29556 | lib/blob: don't complete I/O to a new cluster before its mapping is persisted (Fixes #2144) | NEW, PS3, child of 29555 | **Clean** on top of 29555; fails without it |
| 29522 | blob: preserve earlier errors in sequence-to-batch completion | NEW, PS1 (prereq.) | **Clean** on its own |
| 29523 | blob: validate metadata during dirty recovery | NEW, PS2 (prereq.) | **Clean** on top of 29522 |
| 29524 | blob: add batched dirty recovery | NEW, PS2 | **Clean** on top of 29522+29523 |
| 29525 | lvol: enable batched dirty recovery | NEW, PS2 | **Clean** on top of 29524. It also applies without 29524 but would not compile: `recovery_qd` does not exist in v26.09 |

* None of the six has a Code-Review vote. 29555 and 29556 list Jim Harris and Tomasz Zawadzki as
  reviewers, but neither has commented or voted. Their only review came from "NVIDIA CR Bot", an
  automated reviewer, on PS2. The author answered every thread in PS3. 29522 to 29525 have no human
  reviewers and no comments at all.
* The current Verified-1 on all six is the CI bot's "OUTDATED PATCH WARNING" (no update for 4 weeks),
  not a test failure. The latest patch set of each one passed CI before that.
* The files these chains touch are **byte-identical** between v26.09 and each chain's Gerrit base
  (blob SHAs match), so they apply exactly as written. The two chains also stack in either order
  with only line offsets.
* **Master since v26.09 has no blob/lvol fix to carry.** Exactly one commit touches the listed paths,
  6713bfcd3, a bdev_aio feature that only updates `create_aio_bdev()` calls in `test/lvol/esnap/esnap.c`.
* GitHub: #2144 and #3113 were both closed without a fix (stale / could not reproduce). They are
  addressed only by the open 29556 and 29555. The fixes for #3703 and #3710 are in v26.09. #3940 is open;
  its proposed fix is test-only (Gerrit 29821).

---

## 1. Gerrit changes

Fetch times: change details 29555 18:33:02Z, 29556 18:33:03Z, 29524 18:33:04Z, 29525 18:33:05Z,
29522 18:33:52Z, 29523 18:33:53Z. Files and comments 18:33:32Z to 18:33:54Z. Relation chains 18:33:43Z to 18:33:44Z.
Patches 18:34:28Z to 18:34:31Z.

### 1.0 Relation chains

```
master 58e2d77bb03a (2026-10-21 08:08:26 UTC, "nvmf: advertise CTRATT.ELBAS for extended-lba namespaces")
  └─ 29555 PS3 ff1f84d2e021  lib/blob: never write an extent page over md page 0
       └─ 29556 PS3 9f7b7a17ddd4  lib/blob: don't complete I/O to a new cluster before its mapping is persisted

master 4828014884dc (2026-10-15 11:22:28 UTC, "bdev: expose and propagate dif storage tag size")
  └─ 29522 PS1 5eecb9af8d0f  blob: preserve earlier errors in sequence-to-batch completion
       └─ 29523 PS2 af2e5aa42b4e  blob: validate metadata during dirty recovery
            └─ 29524 PS2 b033e5dfe698  blob: add batched dirty recovery
                 └─ 29525 PS2 b6cd6a515d18  lvol: enable batched dirty recovery
```

Both base commits are on master after the v26.09 branch point. They are 56 and 52 commits after
the merge-base ab5d9a484 (= v26.09-rc1). None of those commits touches blob/lvol code (section 2.1).
29522 and 29523 are prerequisites of 29524, so they were fetched and saved too. All four
share Gerrit topic `batched-dirty-recovery`. 29555 and 29556 have no topic.

### 1.1 Gerrit 29555: "lib/blob: never write an extent page over md page 0"

* **URL:** https://review.spdk.io/c/spdk/spdk/+/29555, Change-Id I452a0154469e29772040eed147e9ef6099709755
* **Status:** NEW, branch master, current **PS3** (3 patch sets), Gerrit `mergeable: true`
* **Created:** 2026-10-21 21:36:48. **Updated:** 2026-12-02 18:46:26.
  PS1 2026-10-21 21:36:48, PS2 2026-10-21 22:40:01, PS3 2026-11-03 02:25:52.
* **Owner/author:** Dilip Dalton (Gerrit user `ddalton`). Author date 2026-10-21 20:06:00.
* **Size:** +985 / -2
  * `lib/blob/blobstore.c` +134 -2
  * `lib/blob/blobstore.h` +11 -0
  * `test/unit/lib/blob/blob.c/blob_ut.c` +840 -0
* **Functions touched (blobstore.c):** `blob_io_sync` (freeze path), new `bs_channel_allocating()` and
  `bs_channel_continue_freezes()`, `blob_allocate_and_copy_cluster_cpl`, `bs_channel_create/destroy`,
  `struct spdk_blob_cluster_op_ctx` (+`extent_page_claimed_on_md`), new `blob_insert_cluster_undo()`,
  `blob_insert_new_ep_cb`, new `blob_insert_existing_ep_cb`, `blob_write_extent_page` (refuses md
  page 0 with -EINVAL), `blob_insert_cluster_msg` (claims an md page on the md thread if the slot and
  `ctx->extent_page` are both 0). blobstore.h adds `struct spdk_bs_freeze_wait` and
  `spdk_bs_channel.freeze_waits`.

**Full commit message (PS3):**

```
lib/blob: never write an extent page over md page 0

bs_allocate_cluster() claims a new extent page for a cluster allocation
only if the blob's extent page slot for that cluster is empty when the
allocating thread looks at it. The insert itself runs later, on the md
thread, in blob_insert_cluster_msg(). If a snapshot of the blob is
created in between, bs_snapshot_swap_cluster_maps() gives the blob the
snapshot's empty extent table: blob_freeze_io() did not wait for cluster
allocations already in flight. blob_insert_cluster_msg() then finds the
slot empty while ctx->extent_page is 0, and writes the extent page to md
page 0, which holds the metadata of the first blob in the blobstore: for
an lvolstore, its super blob. Only an assert guards it, so release
builds overwrite md page 0, and after a restart the lvolstore fails to
load:

  blob_parse: *ERROR*: Blobid (0x100000000) doesn't match what's in
  metadata (0x100000001)

The same swap breaks an insert whose extent page write fails: undoing
the cluster mapping then acts on the swapped-in map, whose
num_allocated_clusters goes below zero, and blob_insert_cluster_cpl()
releases a cluster that the snapshot's map still holds.

This was found with a 3-way raid1 of thin lvols exported over NVMe-oF,
with periodic snapshots of the lvols under fio: after a restart, the
lvolstore failed to load with the error above. It is the same race as
reported in #3113, which was closed as unreproducible.

Fix the race: blob_freeze_io() now waits, on each channel, until that
channel's cluster allocation of the blob is complete. A channel
allocates one cluster at a time, the one for the head of
need_cluster_alloc. New allocations of a frozen blob do not start,
because its ops are queued on submission. So a snapshot (or resize) no
longer swaps the maps under an insert.

Also guard md page 0 directly. When the slot and ctx->extent_page are
both 0, blob_insert_cluster_msg() claims a free md page (searching from
1) under used_lock on the md thread, and fails the insert with -ENOSPC
if none is free. blob_write_extent_page() refuses md page 0 with -EINVAL
instead of relying on the assert. If the extent page write fails, the
extent table is no longer pointed at the page and the in-memory cluster
mapping is undone, since blob_insert_cluster_cpl() releases the cluster
on error. A page claimed on the md thread is released.

Tests:
- blob_snapshot_waits_for_cluster_alloc holds an allocation's extent
  page write and requests a snapshot, which must wait. The write then
  fails or succeeds, and the cluster maps, counts and free clusters are
  checked, also after a reload.
- blob_snapshot_waits_for_cow_alloc is the race through the I/O path: a
  copy-on-write in a clone, whose read (or copy) of the snapshot is held
  while a snapshot of the clone is requested. After a reload, the super
  blob on md page 0 opens and the clone reads its data.
- blob_insert_cluster_write_fails and
  blob_insert_cluster_after_snapshot_write_fails fail the extent page
  write for a new extent page, for an existing one and for one claimed on
  the md thread. They check that nothing stays mapped or claimed.
- The tests that build the race state by hand (ut_md0_race_setup) check
  the md page 0 guards.

Without the freeze wait, both snapshot tests fail. Without each undo
step (the cluster map, the count, the md page claimed on the md thread,
and either error path), one of the write_fails tests fails.

Fixes #3113

Change-Id: I452a0154469e29772040eed147e9ef6099709755
Signed-off-by: Dilip Dalton <...>
```

**Votes (as of 18:33:02Z):** Code-Review: none. Verified: SPDK Automated Test System **-1**, set
2026-12-02 18:46:26 by the "OUTDATED PATCH WARNING ... not updated for at least 4 weeks (29 days)" bot.
The patch-set history explains it:
* PS1: V-1, build failed (2026-10-21 22:25:05).
* PS2: V+1 (2026-10-21 23:52:07). PS2 fixed a valgrind report in test
  `blob_write_extent_page_refuses_md0`.
* PS3: V+1 (2026-11-03 03:39:01).
* 2026-11-19 04:43:50: 2-week outdated warning, no vote.
* 2026-12-02: the -1 above.

Reviewers: Jim Harris and Tomasz Zawadzki (REVIEWER, no comments or votes) and the CI system. NVIDIA CR Bot is CC.

**Review discussion.** 14 comments, 1 unresolved. The unresolved one is the author's own patchset-level
"please review" note from 2026-10-22 14:08:19, which says the race left the lvolstore unable to load on
2 of 3 nodes in Flint (a Kubernetes CSI driver, raid1 over lvols) benchmarks on EC2.

NVIDIA CR Bot reviewed PS2 on 2026-10-23 at 05:30, 05:37 and 05:40. It reposted "plainer" versions of three
comments and withdrew two:
1. *Undo acts on the wrong map* (blobstore.c PS2 line 8994). If a snapshot swap lands while the extent
   page write is in flight and the write then fails, the undo hits the snapshot's empty map:
   `num_allocated_clusters` underflows (assert in debug, wrap in release), and a cluster the snapshot
   still maps is released. The bot suggested checking `active.clusters[cluster_num]` first.
   **Author (2026-11-03 03:01:10):** reproduced it. A slot check would still leave a released cluster
   mapped by the snapshot, so PS3 instead makes `blob_freeze_io()` wait for in-flight allocations. Resolved.
2. *Split the undo into its own commit with a Fixes: tag.* Withdrawn by the bot at 05:37:39.
3. *"The slot cannot change under us" is overstated.* `cluster_op_queue` orders cluster ops against
   each other, not against snapshot create/delete. The bot's example is snapshot delete merging S into
   clone B while B's new extent page write is in flight, which overwrites slot 0 and loses
   acknowledged data. It called the freeze-wait "the real fix". Withdrawn at 05:40:18 ("wording is
   accurate for what it covers"). Note: in v26.09, snapshot delete freezes the clone through
   `blob_freeze_io()` (`delete_snapshot_open_clone_cb`), so PS3's freeze-wait also covers this example.
   Snapshot create, resize and `blob_set_back_bs_dev` call `blob_freeze_io()` too.
4. *Tests build the post-race state by hand instead of reaching it through I/O.* The bot proposed a COW
   write whose backing read is held across `spdk_bs_create_snapshot`. **Author:** done in PS3
   (`blob_snapshot_waits_for_cow_alloc`). Resolved.
5. *The undo paths are untested* (removing each one still passes blob_ut). The bot asked for
   `write_threshold = 1` tests. **Author:** done in PS3 (`blob_insert_cluster_write_fails`,
   `blob_insert_cluster_after_snapshot_write_fails`). Resolved.

No human reviewer has responded to PS3. No open questions remain from the bot review.

**Observed while reading PS3 (not raised upstream):** the new comment in `blob_insert_cluster_msg()`
still says "(blob_freeze_io() does not wait for cluster allocations already in progress)". PS3 made the
freeze wait, so the comment is stale. It is patch line 265 and line 10653 of the patched blobstore.c.

### 1.2 Gerrit 29556: "lib/blob: don't complete I/O to a new cluster before its mapping is persisted"

* **URL:** https://review.spdk.io/c/spdk/spdk/+/29556, Change-Id Iedd02cdb146a4af3cd6aaa778006fbc9fa410f48
* **Status:** NEW, master, current **PS3**, `mergeable: true`
* **Created:** 2026-10-21 21:36:48. **Updated:** 2026-12-02 18:46:26.
  PS1 2026-10-21 21:36:48, PS2 2026-10-21 22:40:01 (trivial rebase), PS3 2026-11-03 02:25:52.
* **Owner/author:** Dilip Dalton. Author date 2026-10-21 20:07:10.
* **Size:** +675 / -32
  * `lib/blob/blobstore.c` +188 -32
  * `lib/blob/blobstore.h` +4 -0
  * `test/unit/lib/blob/blob.c/blob_ut.c` +483 -0
* **Functions touched:** `blob_serialize_extents_rle`, `blob_serialize_extent_page` (new
  `blob_serialize_extent_page_with()`), `blob_allocate_and_copy_cluster_cpl`,
  `bs_allocate_and_copy_cluster`, `blob_request_submit_op_single`, `blob_request_submit_rw_iov`,
  `bs_channel_create`, `blob_op_cluster_msg_cb`, `blob_insert_cluster_undo`, `blob_insert_new_ep_cb`,
  `blob_write_extent_page_ready`, `blob_write_extent_page` (new `blob_write_extent_page_with()`),
  `blob_insert_cluster_msg`, new `blob_insert_cluster_persisted()`, `blob_insert_cluster_rle_synced()`,
  `bs_queue_behind_cluster_alloc()`. blobstore.h adds `spdk_bs_channel.alloc_blob` and `.alloc_cluster_num`.

**Full commit message (PS3):**

```
lib/blob: don't complete I/O to a new cluster before its mapping is persisted

blob_insert_cluster_msg() maps a newly allocated cluster in
blob->active.clusters before it persists the cluster's extent page (or,
without an extent table, the blob md), and
blob_allocate_and_copy_cluster_cpl() re-executes the ops queued for the
allocation only after that. An op on the same cluster that arrives in
between sees the cluster allocated and goes straight to the device:
write, write_zeroes and unmap in blob_request_submit_op_single(), and
writev in blob_request_submit_rw_iov(), the path vbdev_lvol uses. So it
can complete before the mapping it depends on is persisted. A crash at
that point loses an acknowledged write: after the restart the cluster is
unmapped and reads back as zeroes. This is what #2144 reported, for ops
on any thread, and it was closed as stale. We hit it with a 3-way raid1
of thin lvols exported over NVMe-oF, with periodic snapshots of the lvols
under fio.

With an extent table, map the new cluster only once its extent page is
persisted, and for a new extent page also the md that points the extent
table at it (blob_insert_cluster_persisted()). The extent page is
serialized with the new cluster without mapping it
(blob_write_extent_page_with()). Until then, an op on another channel
sees the cluster unallocated and allocates a cluster of its own. Its
insert, queued behind this one on the same extent page
(cluster_op_queue), finds the cluster mapped and fails with -EEXIST.
blob_insert_cluster_cpl() then releases its cluster and re-executes the
op on the mapped one: the existing path for two channels allocating the
same cluster. A failed insert leaves the map untouched, and a new extent
page whose md sync failed is taken out of the extent table again.

The ops queued behind an allocation are re-executed only when its
completion reaches the allocating channel, after the cluster is mapped.
An op on that channel that arrives in between still sees the cluster
allocated. So record on the channel which cluster of which blob is being
allocated (a channel allocates one cluster at a time), and queue such an
op behind the allocation too. Without an extent table this keeps it from
completing before the md is persisted; with one, it keeps it from running
ahead of the ops queued before it.

Without an extent table the cluster is still mapped before the md is
persisted, so an op on another channel can still complete first; an
extent table is the default. A failed md sync now undoes that mapping,
since blob_insert_cluster_cpl() releases the cluster on error.

Tests:
- blob_alloc_window_keeps_order: write A allocates a cluster, and op B
  and then write C on the same cluster are issued on the same channel
  while the allocation completes. Each write checks from its completion
  callback that the cluster's mapping is in the device image
  (g_dev_buffer). The data read back is the last write's, or zeroes
  after an unmap.
- blob_alloc_window_other_channel: with A's extent page write held,
  write B to the same cluster on another channel must not complete. Once
  the write is released, both complete with the mapping on the device,
  B's own cluster is released, and both writes survive a dirty load.
- blob_alloc_failure_fails_queued_ops: the allocation's first metadata
  write fails. A and the ops queued behind it fail, and nothing stays
  mapped.
- blob_alloc_md_sync_fails: a new extent page is written but the md
  sync that points at it fails. Nothing stays mapped or claimed.

Without mapping late, blob_alloc_window_other_channel fails. Without
queueing on the allocating channel, or with the op queued right after
the head instead of at the tail, blob_alloc_window_keeps_order fails.
Without the undo after a failed md sync, blob_alloc_failure_fails_queued_ops
fails without an extent table and blob_alloc_md_sync_fails with one.

Fixes #2144

Change-Id: Iedd02cdb146a4af3cd6aaa778006fbc9fa410f48
Signed-off-by: Dilip Dalton <...>
```

**Votes (as of 18:33:03Z):** Code-Review: none. Verified **-1**, set 2026-12-02 18:46:26 (outdated-patch bot).
* PS1: V-1, build failed (2026-10-21 22:25:30).
* PS2: V+1 (2026-10-21 23:31:43).
* PS3: V+1 (2026-11-03 04:35:36).

Reviewers are the same as for 29555.

**Review discussion.** 13 comments, 1 unresolved: the author's patchset-level "please review" note
(2026-10-22 14:09:17). That note says the bug diverged the raid1 legs in 2 of 5 fio runs.

NVIDIA CR Bot reviewed PS2 on 2026-10-23 at 05:31 and 05:40, and reposted plainer versions of each comment:
1. *Commit message inaccurate for the extent suites.* In `blob_bs_nocopy_extent` the unmap case aborts
   in `blob_free_cluster_msg()` (assert `*extent_page == ctx->extent_page`). **Author:** PS3 rewrote the
   design, and the unmap variant now passes with asserts on. Resolved.
2. *Only the allocating channel is protected* (the main objection). A write to the same cluster from
   another channel still completes before the extent page is written, so "Fixes #2144" claims too much.
   The bot asked to either track the pending allocation per blob or use "See #2144". **Author:** "Fixed
   in PS3 rather than narrowed". With an extent table the cluster is mapped only once it is persisted.
   Another channel allocates its own cluster, gets -EEXIST, releases it and re-executes. Resolved.
   **Residual (stated in the PS3 message):** without an extent table, another channel can still
   complete first. Extent tables are the default.
3. *The test relies on FIFO completion order*, which `doc/blob.md` says is not guaranteed. Raid1
   divergence under overlapping concurrent writes is not something the blobstore promises to prevent.
   **Author:** PS3 dropped the ordering assert and the divergence rationale. Each completion callback
   now checks that the mapping is on the "device" (`ut_cluster_mapped_on_disk()`). Resolved.
4. *Only one parked op is tested*, and failure of the parked ops is not covered. **Author:** PS3 adds a
   third write C and the tests `blob_alloc_failure_fails_queued_ops` and `blob_alloc_md_sync_fails`. Resolved.

**Design note relevant to the planned series.** 29555 (`bs_channel_allocating()`, freeze waits) and 29556
(`ch->alloc_blob` / `ch->alloc_cluster_num`) both assume **one in-flight cluster allocation per channel**:
the head of `need_cluster_alloc`. v26.09 enforces this. `bs_allocate_and_copy_cluster()` queues any op
behind a non-empty `need_cluster_alloc` (blobstore.c lines 2896 to 2901 at v26.09). A series that allows
several concurrent allocations per channel (an "allocation window") would have to turn both
mechanisms into per-channel sets. The 29556 author's own deployment carries such a patch (up to
32 concurrent allocations per channel) and says that he adapted the queueing to it
([#2144 comment](https://github.com/spdk/spdk/issues/2144#issuecomment-6327106023), 2026-10-21T21:37:06Z).

### 1.3 Gerrit 29522 (prerequisite): "blob: preserve earlier errors in sequence-to-batch completion"

* https://review.spdk.io/c/spdk/spdk/+/29522, Change-Id I843767a1c47b45cf89f1851a51394e238ce4b1ae
* **Status:** NEW, master, **PS1** (only patch set), topic `batched-dirty-recovery`, `mergeable: true`
* **Created:** 2026-10-16 08:49:04. **Updated:** 2026-11-17 05:25:53.
* **Owner:** `davidcheng0922` (author David Cheng). Author date 2026-10-16 06:29:19.
* **Size:** +46 / -1
  * `lib/blob/request.c` +2 -1 (`bs_batch_completion`)
  * `test/unit/lib/blob/blob.c/blob_ut.c` +44 -0
* **Votes:** Verified +1 on PS1 (2026-10-16 09:37:47), then -1 from the outdated bot (2026-11-17 05:25:53).
  No Code-Review. No comments. Only reviewer is the CI system.
* **Commit message:**

```
blob: preserve earlier errors in sequence-to-batch completion

When a batch created with bs_sequence_to_batch() completes from
bs_batch_completion(), the batch callback receives the status of the
last I/O instead of the accumulated set->bserrno. If an earlier I/O in
the batch failed and the last one succeeded, the callback is told the
whole batch succeeded and goes on to consume a buffer that was never
filled.

bs_batch_close() already passes set->bserrno when the batch completes
there; do the same in bs_batch_completion().
```

This is a small, standalone **error-handling bug fix** in `lib/blob/request.c`, and a good candidate to carry by itself.

### 1.4 Gerrit 29523 (prerequisite): "blob: validate metadata during dirty recovery"

* https://review.spdk.io/c/spdk/spdk/+/29523, Change-Id I0beded0e748ecc8af3cb8735619d056ebbb639a8
* **Status:** NEW, master, **PS2** (PS1 2026-10-16 08:49:04, PS2 2026-10-19 01:44:38), topic `batched-dirty-recovery`
* **Created:** 2026-10-16 08:49:04. **Updated:** 2026-11-17 05:25:53.
* **Author:** David Cheng. Author date 2026-10-16 06:31:28.
* **Size:** +562 / -43
  * `lib/blob/blobstore.c` +143 -42
  * `test/unit/lib/blob/blob.c/blob_ut.c` +419 -1
* **Functions touched:** `struct spdk_bs_load_ctx`, `bs_load_iter`, `bs_load_ctx_fail`,
  `bs_load_used_blobids_cpl`, `bs_load_read_used_pages`, `bs_load_replay_md_parse_page`,
  `bs_load_cur_md_page_valid`, `bs_load_write_used_pages_cpl`, `bs_load_replay_md_chain_cpl`,
  `bs_load_replay_extent_page_cpl`, `bs_load_replay_extent_pages`, `bs_load_replay_md_cpl`.
* **Votes:**
  * PS1: V-1, build failed (2026-10-16 09:36:58).
  * PS2: V+1 (2026-10-19 03:12:09), then -1 from the outdated bot (2026-11-17 05:25:53).
  * No Code-Review, no comments.
* **Commit message:**

```
blob: validate metadata during dirty recovery

Dirty recovery trusts metadata pages too much. When a page fails
validation, recovery may skip it or count its clusters twice, and still
write the rebuilt masks.

Make the replay path stricter:

- Check descriptor lengths before dereferencing them. Reject truncated
  extent RLE descriptors and extents beyond the end of the blobstore.
- Count each cluster only once. An interrupted snapshot operation can
  leave the same cluster referenced by two blobs, which used to
  decrement num_free_clusters twice.
- Fail the load with -EILSEQ when a page referenced by a live chain is
  invalid, belongs to another blob, has an unexpected sequence number,
  or points outside the metadata region or to an already claimed page.
  Previously, such a chain was silently truncated.
- Check extent page numbers before submitting the reads, and index the
  extent page buffer by md_page_size instead of
  sizeof(struct spdk_blob_md_page).
- Fail the load if blob data claims a cluster that backs metadata.
- When recovery starts from a clean superblock (force_recover or a
  version 2 store without a used blobid mask), mark the superblock dirty
  before rewriting the masks. If the load fails partway, the next load
  replays metadata again instead of trusting partially written masks.
- Handle a failed used blobid mask read on a clean load, and
  spdk_bit_pool_create_from_array() failures.
- Free the recovery page buffers on every failure path.
```

These are recovery/load bug fixes, but they **change behaviour**: loads that used to "succeed" by
truncating a chain now fail with -EILSEQ. Two items matter for non-4 KiB md pages and snapshot
recovery: the extent page buffer is now indexed by `md_page_size`, and a cluster referenced by two
blobs is now counted once.

### 1.5 Gerrit 29524: "blob: add batched dirty recovery"

* https://review.spdk.io/c/spdk/spdk/+/29524, Change-Id I0562a9803dcb524bcb2671da182a06592f601643
* **Status:** NEW, master, **PS2** (PS1 2026-10-16 08:49:04, PS2 2026-10-19 01:44:38), topic `batched-dirty-recovery`, `mergeable: true`
* **Created:** 2026-10-16 08:49:04. **Updated:** 2026-11-17 05:25:53.
* **Author:** David Cheng. Author date 2026-10-16 06:32:34.
* **Size:** +1856 / -135
  * `lib/blob/blobstore.c` +1163 -5
  * `include/spdk/blob.h` +17 -1
  * `changelog.d/blob/batched_dirty_recovery.md` +4 (new)
  * `test/unit/lib/blob/blob.c/blob_ut.c` +672 -129
* **Functions touched:** `spdk_bs_opts_init`, `bs_opts_copy`, `bs_alloc`, `struct spdk_bs_load_ctx`,
  `bs_load_ctx_fail`, `bs_load_replay_md_parse_page`, `bs_load_write_used_md`, `bs_load_replay_md_cpl`,
  `bs_load_replay_md`, plus about 50 new `bs_recovery_*` functions.
* **Public API/ABI change:** adds `uint32_t recovery_qd` at the end of the packed `struct spdk_bs_opts`.
  The size assert changes from 88 to **92** bytes. Old callers are handled through `opts_size` /
  `SET_FIELD`. The patch does not bump `SO_VER`/`SO_MINOR` of libspdk_blob (14.0 at v26.09).
  Default 0 keeps serial recovery. A value above 1 enables the batched path.
* **Votes:**
  * PS1: V-1, build failed (2026-10-16 10:02:19).
  * PS2: V+1 (2026-10-19 02:35:30), then -1 from the outdated bot (2026-11-17 05:25:53).
  * No Code-Review, no comments.
* **Commit message:**

```
blob: add batched dirty recovery

Dirty recovery reads the metadata region one page at a time and follows
each blob's metadata chain with dependent reads. On large blobstores,
recovery time is dominated by per-I/O latency. In Longhorn, recovering
an NVMe-backed lvstore after an unclean shutdown took about 12 minutes
per disk.

Add a batched recovery path:

1. Scan the metadata region in chunks of up to 256 pages, with up to
   recovery_qd reads in flight, to find blob root pages. If a chunk read
   fails, retry it one page at a time.
2. Read the metadata chains (and extent pages) of the discovered blobs,
   with up to recovery_qd chains in flight. Keep the pages in memory and
   validate each chain before using it.
3. Rebuild the used page, blobid and cluster masks serially, in root page
   order, and write them using the existing serial-path code.

Nothing is written until every chain has been read and validated. If a
read fails or referenced metadata is invalid, the load fails without
rewriting the masks. If a memory allocation fails, the partially built
masks are cleared and the load falls back to serial recovery.

Add a recovery_qd field to struct spdk_bs_opts to select the batched
path. The default is 0, which keeps the existing serial recovery. Values
greater than 1 enable batched recovery.

Link: https://github.com/longhorn/longhorn/issues/12837
```

The matching upstream report is the open spdk/spdk#3864 (see 4.2). On that issue, the 29524 author
described this approach on 2026-07-07.

### 1.6 Gerrit 29525: "lvol: enable batched dirty recovery"

* https://review.spdk.io/c/spdk/spdk/+/29525, Change-Id I41e895829ab8fb4b2bd0cfc9b737afc601f39771
* **Status:** NEW, master, **PS2** (PS1 2026-10-16 08:49:04; PS2 2026-10-19 01:44:38 is a trivial rebase), topic `batched-dirty-recovery`
* **Created:** 2026-10-16 08:49:04. **Updated:** 2026-11-17 05:25:53.
* **Author:** David Cheng. Author date 2026-10-16 07:44:35.
* **Size:** +11 / -0
  * `lib/lvol/lvol.c` +3 (`#define SPDK_LVOL_BLOB_OPTS_RECOVERY_QD 16`, set in `lvs_bs_opts_init()`)
  * `changelog.d/lvol/batched_dirty_recovery.md` +2 (new)
  * `test/unit/lib/lvol/lvol.c/lvol_ut.c` +6
* **Votes:**
  * PS1: V-1, build failed (2026-10-16 10:28:04).
  * PS2: V+1 (2026-10-19 03:08:09), then -1 from the outdated bot (2026-11-17 05:25:53).
  * No Code-Review, no comments.
* **Commit message:**

```
lvol: enable batched dirty recovery

Lvol stores are loaded by the lvol library, and in SPDK applications
usually by vbdev_lvol examine, so users cannot set struct spdk_bs_opts
fields such as recovery_qd. Without this change, dirty lvol stores
always use serial recovery.

Set recovery_qd to 16 in lvs_bs_opts_init(), as is already done for
max_channel_ops. The blobstore default stays 0, so direct users of the
blob API are not affected.
```

### 1.7 Other changes found while following references

Fetched 2026-12-05 18:38:24Z to 18:40:15Z.

* **Gerrit 29821** "test/raid: shrink lvstore metadata in raid_io_resource_dependence" (Fixes #3940)
  * NEW, PS1, created 2026-11-27 11:32:53, updated 2026-11-27 13:43:21, author Artur Paszkiewicz.
  * +1/-1 in `test/bdev/bdev_raid.sh`. Verified +1 after a CI retrigger. No Code-Review.
  * Test-only. Its rationale is a useful fact: lvstore creation zeroes the md region, and with 8 KiB
    clusters on a 2 GB raid1 that is about half the bdev. raid1 has no native WRITE_ZEROES, so this
    becomes about 2 GiB of emulated writes and can exceed the 15 s RPC timeout.
  * It is the base (first) change of a 45-change raid chain (29821 to 29865, all NEW, mostly bdev/raid
    fixes). That chain is out of scope.
* **Gerrit 28822** "lib/blob: release esnap bs_channel through the bs_dev" (Fixes #3891)
  * NEW, PS6, created 2026-06-02 17:52:53, updated 2026-10-22 02:10:18, Verified -1, no Code-Review.
  * Signed-off-by Tomasz Zawadzki, topic `blob-channel-cleanup`.
  * +65/-2: blobstore.c +1/-2, the rest unit tests.
  * Its relation chain: 28821 "lib/blob: track back_bs_dev in esnap channel" (NEW, PS6, created
    2026-06-02, updated 2026-10-22, +14/-7), 28820 "test/unit/blob: count esnap back_bs_dev channel
    create/destroy" and 28819 "test/unit/blob: wrap esnap clone opts setup in a helper" (both NEW, PS6).
  * Relevant only if esnap clones are used. Not test-applied.
* **Merged changes referenced from #3682.** All are in v26.09:
  * 26196 → 0413071fe "lib/blob: Use dedicated buf for cluster release" (2025-09-16)
  * 26254 → 36eae424e "lib/blob: Serialize the cluster release process by bs_channel" (2026-05-21)
  * Also 453faf015 "lib/blob: ensure ordering of operations on same extent_table_id" (2026-05-19).
    This is the `cluster_op_queue` that 29556 relies on.
  * ABANDONED: 26127 "lib/blob: fix concurrency when updating extent pages" (created 2025-06-24, last
    updated 2025-11-28) and 27022 "lib/blob: fix extpage leak when allocating extpage concurrently"
    (created 2025-10-31, last updated 2026-01-13).
* **All open Gerrit changes touching lib/blob, lib/lvol, module/bdev/lvol, blob.h or lvol.h** (query at
  18:40:04Z, 26 results). Listed for awareness, not reviewed:

| # | Owner | PS | Votes | Subject |
|---|---|---|---|---|
| 26170 | T. Zawadzki | 1 | CR +1 (Yankun Li), V-1 | lib/blob: assert that extent page exists on unmap I/O |
| 26691-26693 | T. Zawadzki | 1 | WIP, none | [RFC] lib/blob: refactor out writing extent page / allow single extent page update per blob at a time / only queue up write to the same extent page (2025-09-18) |
| 26734-26738 | T. Zawadzki | 1 | WIP, none | lib/blob: extent page claim/insert refactors; "claim extent page on race between unmap and insert"; "skip caching extent_page on unmap"; "use stric order of first inserting extent page follow by cluster" (2025-09-23) |
| 27372 | Yalong Wang | 15 | CR -1 (T. Zawadzki), -1 (NVIDIA CR Bot), V-1 | lib/blob: batch clear_clusters to reduce I/O performance impact |
| 27572, 27828 | Abhilash Shetty | 14, 24 | V-1 | lvs: set timeout on lvstore / reset a given lvstore |
| 27871 | Abhilash Shetty | 1 | CR -1 (Jim Harris) | blobstore: adding a function to read superblock |
| 27873 | T. Zawadzki | 3 | **CR +2 (Jacek Kalwas), +2 (Ben Walker)**, V-1 | lib/blobstore: share error paths on failures in spdk_bs_init() |
| 27874 | T. Zawadzki | 3 | CR -1 (Jacek Kalwas) | lib/blobstore: handle failure I/O failures during spdk_bs_init() |
| 27879 | Tiago Castro | 3 | V-1 | test/lvol: import/create/delete with I/O errors |
| 28290 | Tiago Castro | 3 | V-1 | lib/blobstore: handle failure to destroy in bs_destroy_trim_cpl |
| 28819-28822 | T. Zawadzki | 6 | V-1 | esnap channel cleanup (above) |
| 29522-29525 | davidcheng0922 | | V-1 | batched dirty recovery (above) |
| 29528 | Yalong Wang | 10 | V-1 (updated 2026-12-03) | bdev/lvol: reject shrink of an lvol with open descriptors up front |
| 29555, 29556 | ddalton | 3 | V-1 | above |

---

## 2. Do the patches apply to v26.09?

Clone: `git clone --filter=blob:none https://github.com/spdk/spdk.git` into the scratchpad, done
2026-12-05 18:33:00Z to 18:33:04Z and re-fetched 18:36:27Z. origin/master at that time was
`5e718baec525` (2026-12-02 08:16:12 UTC, "vfiouserbuild: honor ASan and UBSan").

### 2.1 Where v26.09 sits

* Tag `v26.09` is an annotated tag, tagged 2026-09-25 12:22:09 UTC. It points to `0bbb7fe4dccf`
  "version: v26.09", committed 2026-09-25 12:21:16 UTC.
* v26.09 lives on the release branch, not on master. merge-base(v26.09, origin/master) =
  `ab5d9a4841f0` = **v26.09-rc1** (2026-09-21 13:13:42 UTC). Seven release-only commits follow it
  (CHANGELOG, deprecation notes, version), and none touches blob/lvol. `origin/v26.09.x` adds only
  "version: v26.09.1-pre", so there are no backports.
* The local tree `spdk-26.09/` is **identical to the tag** for
  every file the patches touch. Checked by sha256: blobstore.c, blobstore.h, request.c, lvol.c, blob.h,
  lvol.h, blob_ut.c, lvol_ut.c and vbdev_lvol.c.
* `git diff v26.09 <gerrit-base>` restricted to lib/blob, lib/lvol, module/bdev/lvol, module/blob,
  include/spdk/{blob,lvol,blob_bdev}.h and test/unit/lib/{blob,lvol} is **empty** for both chain bases.
  The pre-image blob SHAs in Gerrit's file lists equal the v26.09 blobs. For example `lib/blob/blobstore.c`
  is 6e852f11f8df in both, and `blob_ut.c` is 9c55cec5d4e3 in both.

### 2.2 Results

All runs were on throwaway branches created from `v26.09`.

| Patch | `git apply --check`, standalone on v26.09 | In chain order, `apply --check` then `git am -3` |
|---|---|---|
| 29555-ps3 | clean | clean, applied directly (no 3-way fallback), **0 offsets** |
| 29556-ps3 | fails: blobstore.c:3763, blobstore.h:232, blob_ut.c:5406. These are hunks that build on 29555's additions | clean on top of 29555, 0 offsets |
| 29522-ps1 | clean | clean, 0 offsets |
| 29523-ps2 | fails: blob_ut.c:10654 (needs 29522's test additions) | clean on top of 29522, 0 offsets |
| 29524-ps2 | fails: blobstore.c:4391, blob_ut.c:4169 (needs 29523) | clean on top of 29523, 0 offsets |
| 29525-ps2 | clean **textually**, but would not compile without 29524: v26.09 has no `recovery_qd` (`git grep` finds 0 hits) | clean on top of 29524, 0 offsets |

**Both chains together:**
* Order A (29555, 29556, 29522 to 29525) and order B (29522 to 29525, 29555, 29556) both apply with
  `git am -3` and no conflicts.
* There is no 3-way fallback and no fuzz, only line offsets:
  * Order A: 29522 to 29524 shift by 138 lines in blobstore.c and 1312 lines in blob_ut.c.
  * Order B: 29555/29556's later blobstore.c hunks shift by 1259 lines (the net growth from 29523 and
    29524), and their blob_ut.c hunks by 978 to 1005 lines.
* No function, struct or `#define` name is added by both chains.
* Not checked, because SPDK was not built: compilation and unit tests of the combined tree. The two
  chains touch different parts of blobstore.c (I/O-path allocation and insert versus the load/recovery
  path). Both add tests to `blob_ut.c` and both register them.

No upstream commit after v26.09 is needed by any of these patches.

---

## 3. master commits since v26.09 touching blob/lvol

Run at 18:36:27Z: `git log v26.09..origin/master -- lib/blob lib/lvol module/bdev/lvol module/blob
include/spdk/blob.h include/spdk/lvol.h test/unit/lib/blob test/unit/lib/lvol test/lvol`.
The range has 215 commits in total, from 2026-09-21 to 2026-12-02.

| Hash | Author date / commit date | Subject | Bug fix relevant to allocation, extent pages, snapshot/clone, recovery/load, unload/close, grow, esnap or error handling? |
|---|---|---|---|
| 6713bfcd3 | 2026-08-20 / 2026-11-09 | bdev/aio: add blkdiscard option for UNMAP support (Gerrit 29351) | **No.** This is a bdev_aio feature. It touches `test/lvol/esnap/esnap.c` (+5/-5) only to add a new `false` argument to five `create_aio_bdev()` calls |

Full diff stat of 6713bfcd3 (`git show --numstat`): 12 files, +590/-10.

| File | + | - |
|---|---|---|
| changelog.d/bdev_aio/blkdiscard.md | 5 | 0 |
| module/bdev/aio/bdev_aio.c | 59 | 2 |
| module/bdev/aio/bdev_aio.h | 2 | 1 |
| module/bdev/aio/bdev_aio_rpc.c | 3 | 1 |
| python/spdk/cli/bdev.py | 8 | 1 |
| schema/schema.yaml | 4 | 0 |
| test/bdev/blockdev.sh | 61 | 0 |
| test/lvol/esnap/esnap.c | 5 | 5 |
| test/unit/lib/bdev/Makefile | 4 | 0 |
| test/unit/lib/bdev/aio.c/Makefile | 14 | 0 |
| test/unit/lib/bdev/aio.c/aio_ut.c | 422 | 0 |
| test/unit/unittest.sh | 3 | 0 |

`git diff --stat v26.09 origin/master` over the same paths is just `test/lvol/esnap/esnap.c | 10`.
**So there are no clear bug fixes, and nothing was saved to `master-fixes/`.**

Cross-checks:
* A subject grep over v26.09..origin/master for blob, lvol, lvs, esnap, snapshot, clone, thin, cluster,
  extent or bs_dev finds no blob/lvol commits.
* Nothing in the v26.09-rc1..v26.09 release commits touches these paths.
* Adjacent and out of scope, listed in case raid1 matters to the project:
  * `34119ac76` bdev/raid: keep base bdev failed even when removal failed (2026-11-23)
  * `79cd17dd3` bdev/raid: return -EALREADY if base bdev removal is in progress (2026-11-23)
  * plus 2 raid test commits

Blob/lvol fixes already in v26.09 that a reader might otherwise look for on master:

| Hash | Commit date | Gerrit | Subject | Note |
|---|---|---|---|---|
| 11ebc9f85 | 2026-09-10 | 28478 | lib/blobstore: default md_page_size before the grow paths consume it | |
| 36eae424e | 2026-05-21 | 26254 | lib/blob: Serialize the cluster release process by bs_channel | #3682 |
| 453faf015 | 2026-05-19 | 27041 | lib/blob: ensure ordering of operations on same extent_table_id | #3682; adds `cluster_op_queue` |
| 780f01bf3 | 2026-04-15 | 28357 | blobstore: fix possible double-free if bit array resize failed | #3826. The commit does not cite the issue; the link comes from the issue's comments (fetched 18:45:59Z) |
| 155f274ba | 2026-01-21 | 27263 | lib/blob: spdk_bs_unload() will free bs on hotremoved disk | Fixes #3727 |
| 0413071fe | 2025-09-16 | 26196 | lib/blob: Use dedicated buf for cluster release | linked from #3682 |

---

## 4. GitHub issues (spdk/spdk)

Fetched through `https://api.github.com/repos/spdk/spdk/issues/<n>`: the issues at 18:37:13Z to 18:37:15Z,
and their comments and timelines at 18:37:27Z to 18:37:34Z. "In v26.09" was checked with
`git merge-base --is-ancestor <commit> v26.09`.

| Issue | Title | State | Created | Closed | Updated | Fix commit referenced? | In v26.09? |
|---|---|---|---|---|---|---|---|
| [#2144](https://github.com/spdk/spdk/issues/2144) | [blobstore] cluster can be used by multiple threads before md persist finishes | closed (as "completed") | 2021-09-03T11:12:30Z | 2024-09-05T12:47:33Z | 2026-10-21T21:37:07Z | **No.** karlatec closed it as stale ("no updates for 3 years"). The only commit reference is from the downstream `ddalton/flint` repo (d89bfedef7, 2026-10-21) | n/a. The fix is the open Gerrit 29556 |
| [#3113](https://github.com/spdk/spdk/issues/3113) | When in IO test, blobstore creating a snapshot will cause an assertion error in assert(ctx->extent_page != 0) | closed (as "completed") | 2023-08-31T12:06:13Z | 2024-09-12T00:36:17Z | 2026-10-21T21:37:05Z | **No.** jimharris closed it because the reporter could no longer reproduce. Later references come only from forks and downstream repos: `derekbit/spdk` 2a7a8a6c80 and 23aaf01493 (2026-10-24), longhorn-spdk-engine PR #760 / #768 / #769 "do not take the rebuild snapshot without suspending I/O" (2026-10-25 to 27), and longhorn/longhorn #14411 / #14417 | n/a. The fix is the open Gerrit 29555 |
| [#3703](https://github.com/spdk/spdk/issues/3703) | Segmentation fault when detaching NVMe controller during reconnect retry from bdev_raid with inflight I/O | closed | 2025-07-25T11:59:24Z | 2025-09-05T07:53:44Z | 2025-09-05T07:53:44Z | **Yes.** spdk-bot closed it via `607f67020d10` "bdev/raid: reset base bdev after quiesce to avoid UAF on removal" (committed 2025-09-05, Gerrit 26443). Also referenced: `6e33993cf4ec` "raid/test: add integration test to avoid UAF during base bdev removal" (2025-09-23, Gerrit 26513) | **Yes, both.** 607f6702 first shipped in v25.09 and 6e33993c in v26.01 |
| [#3710](https://github.com/spdk/spdk/issues/3710) | Hang when deleting thin lvol on top of raid1 bdev due to bdev I/O resource exhaustion | closed | 2025-08-11T02:41:38Z | 2025-09-04T08:24:22Z | 2025-09-04T08:24:22Z | **Yes.** spdk-bot closed it via `d9ff1b591eae` "bdev/raid: set dep_unblock for raid sub-io" (2025-09-04). Related changes named in the issue: `4d5c4b46d` "lib/bdev: add dep_unblock flag in bdev_io_wait_entry" (2025-09-04), `9312b2590` "lib/blob: sort cluster mapping when clear_clusters" (2025-09-12), and the follow-up `79a9b69f5` (2025-10-30) | **Yes, all four** (d9ff1b59 first shipped in v25.09) |
| [#3940](https://github.com/spdk/spdk/issues/3940) | [raid_io_resource_dependence] bdev_lvol_create_lvstore hangs on raid1 over AIO, job hits 1h timeout | **open** (labels: Intermittent Failure, Patches out for review) | 2026-09-29T07:31:21Z | | 2026-11-27T14:26:08Z | **No commit.** The proposed fix is Gerrit 29821 (test-only, NEW; see 1.7), posted by apaszkie on 2026-11-27T14:25:58Z | n/a |

Notes:
* **#2144:** on 2026-10-21T21:37:06Z the 29556 author asked for the issue to be reopened. His comment
  includes field data: in about 1 of 3 runs, a 3-way raid1 of thin lvols over NVMe-oF with a snapshot
  every 30 s diverged in one 4 KiB block. With the fix, 8 of 8 runs had 0 differing blocks.
  It was not reopened as of the fetch.
* **#3113:** on 2026-10-21T21:37:05Z the 29555 author asked for the issue to be reopened. He posted a
  standalone reproducer (saved as `blobstore/docs/upstream/issue-3113-repro-md0.sh`). It needs only an aio
  file, bdevperf and rpc.py, and runs 4K random writes on 4 cores to a thin 256 MiB lvol with 32 KiB
  clusters, with `bdev_lvol_snapshot` every 0.2 s. He says it reproduced in round 1 on master. The
  original field sighting: AWS i4i.2xlarge, 128 KiB clusters, a snapshot every 300 s, and 2 of 3 nodes
  failed to load their lvolstore after a restart. The issue was not reopened as of the fetch.
* **#3113 earlier comments:** on 2024-03-25 arsiesys reproduced the crash (a snapshot during COW
  writes). The next start then failed in recovery with `blob_get_snapshot_and_clone_entries: Assertion
  '*clone_entry != NULL'`. That is a second, recovery-side symptom.

### 4.2 Newer reports about extent pages, md page 0 or cluster-allocation races

Search API queries were run at 18:38:35Z to 18:38:50Z:
* `repo:spdk/spdk is:issue blobstore extent` (20 hits)
* `"extent page"` (13)
* `blob cluster allocation` (18)
* `"md page"` (14)
* `created:>2025-06-01 lvol` (21)
* `created:>2025-06-01 blob` (28)

Details of the hits below were fetched at 18:39:04Z to 18:39:10Z. **No report newer than #3682
(2025-06-20) mentions extent pages, md page 0 or allocation races.** Relevant hits:

| Issue | State | Created | Closed | Relevance |
|---|---|---|---|---|
| [#3682](https://github.com/spdk/spdk/issues/3682) Blobstore lvol reload failed because of extent page inconsistency (bug, High) | closed | 2025-06-20 | 2026-06-11 | Concurrent cluster release/insert on one extent page. Fixed by 453faf015 and 36eae424e (both referenced, both in v26.09, first shipped in v26.05). Earlier 0413071fe is also in v26.09. The reporter confirmed "necessary patches have been merged" on 2026-05-22 |
| [#3864](https://github.com/spdk/spdk/issues/3864) bdev_nvme initialization with existing blobstore metadata takes ~12 minutes per disk | **open** | 2026-04-07 | | Dirty-recovery latency on NVMe (SPDK v25.09, Longhorn). This is the motivation for 29524/29525 |
| [#3621](https://github.com/spdk/spdk/issues/3621) blobstore load fails with -84 | **open** | 2025-02-28 | | Recovery fails with EILSEQ after abrupt shutdown (SPDK v23.05). No comments |
| [#2866](https://github.com/spdk/spdk/issues/2866) [blobstore] crash during copy-on-write can leak data (bug, Medium) | **open** | 2023-01-12 | | A crash between the COW copy write and the md update leaves a non-zeroed free cluster, later handed out without zeroing. Relevant to zero-on-allocate. Proposed fix: a "maybe dirty" cluster set. No patch |
| [#3892](https://github.com/spdk/spdk/issues/3892) Coredump on concurrent `bdev_lvol_decouple_parent` calls with esnap clone | **open** | 2026-06-01 | | esnap. No patch, no comments |
| [#3891](https://github.com/spdk/spdk/issues/3891) Memory leak of `struct blob_bdev` on process kill with esnap clone volumes (Patches out for review) | **open** | 2026-06-01 | | esnap unload. The fix is Gerrit 28822 (NEW) on top of 28819 to 28821 |
| [#3826](https://github.com/spdk/spdk/issues/3826) Possible double-free in blobstore if bit array resize fails | closed | 2026-02-11 | 2026-04-17 | The fix is Gerrit 28357 = 780f01bf3 (2026-04-15), in v26.09. The link comes from the issue's comments |
| [#3727](https://github.com/spdk/spdk/issues/3727) Fails to delete nvme_ctrlr when hotplug-detaching a disk that has an lvstore | closed | 2025-09-02 | 2026-01-21 | Unload/close. Fixed by 155f274ba "spdk_bs_unload() will free bs on hotremoved disk", in v26.09 |
| #2368 EIO during delete leads to zombie blobs | **open** | 2022-02-08 | | Error handling during delete (seen in search results only; not fetched in detail) |
| #3359 loading logical volume store with big lv is much slower than expected | **open** | 2024-04-28 | | Load time (seen in search results only) |

---

## 5. What this means for the patch series (facts only; decisions belong to the plan)

1. **Fixes worth carrying from upstream:**
   * **29555 + 29556 (PS3)**. These fix #3113 (an extent page written over md page 0, which leaves the
     lvolstore unloadable after restart) and #2144 (an acknowledged write lost if a crash comes before
     its cluster mapping is persisted).
   * **29522**, a one-line error-propagation fix in `bs_batch_completion()`.
   * All three apply to v26.09 verbatim.
   * None is merged or human-reviewed. Upstream may still change them, so record the PS numbers and commit IDs.
2. **29523 is a recovery hardening with a behaviour change**: it adds -EILSEQ load failures where the
   old code truncated silently. 29524/29525 are a large feature (+1867 lines with 29525). They change
   the public `struct spdk_bs_opts` ABI (88 to 92 bytes) and turn on batched recovery (QD 16) for every
   lvolstore. They are only needed if dirty-load time matters.
3. **No master commit since v26.09 needs to be carried** for blob/lvol. The relevant 2025-2026 fixes
   (#3682, #3727, #3826, cluster release buffer, md_page_size in grow) are already in v26.09.
4. **Interaction risk to design around:** 29555 and 29556 encode "one cluster allocation in flight per
   channel" (`bs_channel_allocating()`, `ch->alloc_blob`/`alloc_cluster_num`). Any allocation-window
   change in the series must generalize both mechanisms.
   * Without an extent table, 29556 still lets another channel complete first. Extent tables are the
     default for lvols.
   * 29555's PS3 freeze-wait covers every `blob_freeze_io()` caller in v26.09: snapshot create, snapshot
     delete (the clone), resize and `blob_set_back_bs_dev`.
5. **Test assets:** `issue-3113-repro-md0.sh` (hardware-free; aio, bdevperf, rpc.py) is a ready-made
   functional reproducer for VM testing. The new unit tests in 29555/29556 are
   `blob_snapshot_waits_for_cluster_alloc`, `blob_snapshot_waits_for_cow_alloc`, `blob_insert_cluster_*`,
   `blob_alloc_window_*`, `blob_alloc_failure_fails_queued_ops` and `blob_alloc_md_sync_fails`. The
   authors say each one fails without its fix. I have not verified that.

---

## Fetch log (UTC, 2026-12-05)

| Time | Request |
|---|---|
| 18:33:00 to 18:33:04 | `git clone --filter=blob:none https://github.com/spdk/spdk.git` |
| 18:33:02 / 18:33:03 / 18:33:04 / 18:33:05 | Gerrit `/changes/{29555,29556,29524,29525}?o=CURRENT_REVISION&o=CURRENT_COMMIT&o=DETAILED_LABELS&o=MESSAGES&o=DETAILED_ACCOUNTS&o=ALL_REVISIONS` |
| 18:33:32 to 18:33:35 | Gerrit `/revisions/current/files` and `/comments` for the same four |
| 18:33:43 to 18:33:44 | Gerrit `/revisions/current/related`. The change-level `/related` endpoint returned an empty body, so the revision-level one was used |
| 18:33:52 to 18:33:54 | Gerrit details, files, comments and related for 29522 and 29523 |
| 18:34:28 to 18:34:31 | Gerrit `/revisions/<rev>/patch` (base64) for 29522, 29523, 29524, 29525, 29555, 29556 |
| 18:36:27 | `git fetch origin` (origin/master = 5e718baec525) |
| 18:37:13 to 18:37:15 | GitHub `/repos/spdk/spdk/issues/{2144,3113,3703,3710,3940}` |
| 18:37:27 to 18:37:34 | GitHub `/comments` and `/timeline` for those five |
| 18:38:24 | Gerrit 29821 (details, files, related, comments) |
| 18:38:35 to 18:38:50 | GitHub search API, 6 queries (section 4.2) |
| 18:39:04 to 18:39:10 | GitHub issues and timelines 3682, 3892, 3891, 3864, 3621, 2866, 3727, 3826. Comments for 3682, 3891, 3864, 2866 |
| 18:39:38 | Gerrit 26196, 26127, 27022, 26254 (status) |
| 18:39:53 | Gerrit 28822 (details, files, related) |
| 18:40:04 / 18:40:15 | Gerrit query: open changes touching lib/blob, lib/lvol, module/bdev/lvol, blob.h, lvol.h (with labels) |
| 18:45:59 | GitHub `/issues/3826/comments` (to confirm the 780f01bf3 / Gerrit 28357 link) |
