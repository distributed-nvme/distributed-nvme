# Patch 3a (conditional, Q30): does the freeze miss unmap frees in flight?

> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

**reproduced = true.** Committed `af66ff063 lib/blob: freeze also waits for cluster frees in flight`
in `spdk-dnv-wt` (branch `dnv/wip`), on top of patches 1, 2 (29555) and 3 (29556).
Patch file: `0001-lib-blob-freeze-also-waits-for-cluster-frees-in-flig.patch` (local only, not in the repo) (this folder).

## What the code does (at HEAD = 8ed76ec76, before this patch)

- A whole-cluster unmap of a thin blob backed by zeroes creates a `spdk_blob_free_cluster_ctx` at
  submission. It captures `ctx->extent_page = *bs_cluster_to_extent_page(blob, n)` there.
- The device unmap runs. On completion, `spdk_free_cluster_unmap_complete` → `blob_free_cluster_serially`
  puts the ctx on `ch->pending_free_cluster`. Only the head runs: it sends `_blob_cluster_op` to the md
  thread. Each later free is started from `blob_free_cluster_cpl` of the free ahead of it, **without
  any check of the freeze**.
- `blob_free_cluster_msg` (md thread) reads `blob->active.clusters[n]` **when it runs**, clears it,
  `assert(*extent_page == ctx->extent_page)`, rewrites the extent page and releases the cluster.
- 29555's `blob_io_sync` parks the freeze only while the channel's head of `need_cluster_alloc` is the
  blob (an allocation). It does not wait for frees.

So a free can run after a freeze has completed and the frozen operation has changed the map. Two
places hold it back, and neither is ordered with the freeze's channel iteration:
1. its **device unmap** (any device latency);
2. **`pending_free_cluster`**: behind every earlier free on the channel, of any blob, until that
   free's md update (extent page write, or md sync without an extent table) completes.

`cluster_op_queue` alone cannot delay the free past the clone's insert: it is per blob, and a free
that entered it before the clone's insert entered runs first and finds the slot empty (harmless). The
free must reach `_blob_cluster_op` after the clone's insert does, hence routes 1 and 2.

## Sequences tested (all in blob_ut, one thread, every configuration)

`blob_snapshot_waits_for_cluster_free`, blob B thin, 2 clusters, both written (0xC3):
- **UT_FREE_UNMAP_HELD** (route 1): hold the device unmap of B's cluster 0 (new helper
  `ut_hold_unmap`), unmap cluster 0, request a snapshot of B, write 0x5A to unit 1 of B, release.
- **UT_FREE_QUEUED** (route 2): another thin blob C with one written cluster; hold C's free md write
  (C's extent page, or C's root md page without an extent table); unmap C's cluster 0, then B's;
  B's free waits in `pending_free_cluster` behind C's (asserted); snapshot; write; release.
- **UT_FREE_UNMAP_FAILS**: route 1 with the held unmap completed as -EIO (covers the new resume in the
  unmap error path).

`blob_resize_waits_for_cluster_free`: B 2 clusters written; hold the device unmap of cluster 1, unmap
it, `spdk_blob_resize(B, 1)`, `spdk_blob_sync_md(B)`, release.

## Red (before the fix; logs in `red/` (local only, not in the repo))

| config | snapshot test | resize test |
|---|---|---|
| nocopy_extent, nocopy_extent_16k_phys, copy_extent | **abort**: `blobstore.c:9494: blob_free_cluster_msg: Assertion '*extent_page == ctx->extent_page' failed.` (the assert the plan predicted, v26.09 :9206) | **ASAN heap-buffer-overflow** READ of 8 bytes in `blob_free_cluster_msg` (`active.clusters[1]` of a map shrunk to 1 by `blob_persist_clear_clusters_cpl`) |
| nocopy_noextent, copy_noextent | 18 failed asserts: `!snap.done`, `!write.done` (snapshot did not wait, write not frozen), then `clone->active.clusters[0] != 0` and the read of unit 1 != 0x5A, before and after reload: **the clone silently lost the cluster with the acknowledged write** (the stale free released the clone's new cluster) | ASAN heap-buffer-overflow, same place |

- The snapshot test aborts in its first mode (unmap held) in the extent configs. `*-QUEUED_only.log`
  is the same test run with only UT_FREE_QUEUED (temporary loop edit, not committed): the same assert
  in the extent configs, 8 failures (lost write) in the others. So both routes reproduce on their own.
- `summary.txt` lists the exit codes.

## The plan's fix is not enough (logs in `plan-head-only-fix/` (local only, not in the repo))

Plan 6.4 step 2 said: wait while the **head** of `ch->pending_free_cluster` belongs to the frozen blob,
and resume from `blob_free_cluster_cpl`. I built that first (experiment, not committed) and ran the new
tests: they fail exactly as on unfixed code (assert / lost write / ASAN). The reasons:
- while its device unmap is in flight, the free is not in `pending_free_cluster` at all (route 1);
- behind another blob's free, it is not the head (route 2). Unlike ops queued behind an allocation,
  which are re-executed through the frozen check, a queued free is started directly by the previous
  free's completion.

## The fix (committed)

- New per-channel list `frees_in_flight` (`blobstore.h`) and entry `in_flight_link` in
  `spdk_blob_free_cluster_ctx`. The ctx is inserted at submission, after the batch opened
  (`blob_request_submit_op_single`), and removed when the free completes (`blob_free_cluster_cpl`) or
  its unmap fails (`spdk_free_cluster_unmap_complete`). Both then call `bs_channel_continue_freezes`.
- `bs_channel_freeing(ch, blob)` scans the list. `bs_channel_changing_map` = allocating || freeing is
  used by `blob_io_sync` (park) and `bs_channel_continue_freezes` (resume).
- `bs_channel_destroy` asserts `frees_in_flight` is empty, like `pending_free_cluster`.
- No deadlock: a free's unmap, md update and the frees ahead of it proceed by messages without checking
  the freeze. Cost: a freeze waits for the slowest free of the blob in flight, with no timeout.
- Mutation check: with the resume in the unmap error path removed, UT_FREE_UNMAP_FAILS never completes
  the snapshot (the test hangs until the timeout), so the test covers that path.

## Green (after the fix; `green/` (local only, not in the repo))

`unit4.sh` after `make -j28` (rc 0):
- blob_ut 570/570 passed (new: 2 tests × 5 configs);
- lvol_ut 37/37 passed;
- vbdev_lvol_ut 23/23 passed;
- blob_bdev_ut 8/8 passed.

## Deviations from the plan

1. The wait covers every free of the blob on the channel, from submission to completion
   (`frees_in_flight`), not only the head of `pending_free_cluster`: the plan's version does not fix
   either route (see above). Same commit title and same resume points, plus the unmap-failure path.
2. Besides the snapshot test, a resize-shrink test: the same gap affects the other users of the freeze
   (resize, and by the same code set_parent and snapshot delete).
3. Test helper `ut_hold_unmap()` added (the plan expected to extend `ut_hold_io` only for patch 7).
4. The plan's "half a day without a reproduction" branch did not apply: both routes reproduce
   directly with a held I/O, without `poll_thread_times` stepping.

## Not covered / notes

- Release-build behavior is inferred, not run: `blob_free_cluster_msg` would rewrite the clone's new
  extent page without the cluster and release a cluster that holds an acknowledged write.
- Locked operations that do not freeze (inflate, decouple, shallow copy) still do not wait for frees
  submitted before they set `locked_operation_in_progress`. Out of scope for this patch; not tested.
- No VM functional test exists for this patch (the plan has none); VM regression is for the next
  F-test run.
