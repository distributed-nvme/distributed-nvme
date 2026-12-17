<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: the load's recovery of an interrupted snapshot delete leaks the snapshot's own clusters

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: after a crash during a snapshot delete, the load clears the snapshot's whole
cluster map before deleting it, and the snapshot's clusters that the clone does not map stay in
use forever

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (snapshot delete and its crash recovery at load; reached through lib/lvol's
`bdev_lvol_delete` of a snapshot that has one clone)

### What happens

Deleting a snapshot S that has one clone C runs in this order:

1. S gets `SNAPSHOT_PENDING_REMOVAL`, naming C, and is synced
   (`delete_snapshot_freeze_io_cb()`, `spdk-26.09/lib/blob/blobstore.c:8436`).
2. C takes S's clusters wherever C maps none (`:8392-8400`). It also takes S's extent pages where it
   has none; where both have an extent page, C's page is rewritten in place with the clusters of
   both (`delete_snapshot_update_extent_pages()`, `:8343-8373`).
3. C gets S's parent and is synced (`delete_snapshot_update_extent_pages_cpl()`, `:8296-8341`).
4. S's entries that C now maps are cleared, and S is synced (`delete_snapshot_sync_clone_cpl()`,
   `:8270-8284`).
5. S is deleted, which frees what S still maps: its own clusters, those under C's own.

A load that finds S still `SNAPSHOT_PENDING_REMOVAL` opens C (`bs_load_iter()`, `:4335-4386`).
When C's parent is no longer S (`bs_examine_clone()`, `:4313-4333`), the crash came after step 3,
and `bs_delete_corrupted_blob()` (`:4255-4287`) deletes S. It does not do step 4. Instead it
clears S's whole cluster map and extent table first (`:4267-4278`), with the comment "Snapshot and
clone have the same copy of cluster map and extent pages at this point".

That holds only when C had no cluster of its own in S's range. If C had written a cluster since the
snapshot, C's cluster is C's, and S's cluster at that index is S's alone. The delete never frees
it: it stays marked in use and is mapped by no blob. A clean unload writes it into the used-cluster
mask, so only a later dirty load (which rebuilds the mask from the maps) gets it back. This is a
leak, not a double use.

A fix has to clear only the entries that C maps. With an extent table, it also has to rewrite S's
extent pages that C does not share before the delete: a persist writes extent pages only on a
resize (`:2524-2538`), and the delete opens S again from disk.

### How to reproduce

As a unit test in `test/unit/lib/blob/blob.c/blob_ut.c`, in the style of the stock
`blob_delete_snapshot_power_failure` (`:7058-7170`). That test's clone has no cluster of its own,
so it cannot see the leak:

1. a thin blob B of 10 clusters; write one io unit in each cluster; take snapshot S of B; write one
   io unit in clusters 0-4 of B again (B allocates 5 clusters of its own, and S keeps its 10);
2. `dev_set_power_failure_thresholds()` with `general_threshold = n`, then
   `spdk_bs_delete_blob(bs, S, ...)` and `poll_threads()`;
3. `dev_reset_power_failure_event()`; dirty load (`bs_free()`, `spdk_bs_load()`);
4. repeat from scratch for n = 1, 2, ... until the delete returns 0.

Expected at each n, counting the clusters in use as the free count right after `spdk_bs_init()`
minus `spdk_bs_free_cluster_count(bs)`:
- if S opens: 15;
- if S is gone: 10, and S's clusters 0-4 are free.

Seen (in a fork whose snapshot delete and load code is the same as v26.09's here): at the two n
that fall after C's sync, S is gone, B maps 10 clusters, and 15 clusters are in use, with S's
clusters 0-4 still allocated. This holds in all five blob_ut configurations.

### Impact

Each crash in that window, during the delete of a snapshot whose clone had overwritten some of the
snapshot's clusters, loses that many clusters of capacity until a dirty load. A clean unload makes
the loss stick: it writes the leaked clusters into the mask. A thin store's free-space accounting
and any check of "clusters in use = clusters mapped" disagree after it.

### Also: a crash after the in-place extent page rewrite keeps the snapshot with clusters shared

**Found by a unit test only** (the test above, extent-table configurations).

In step 2, the in-place rewrite of C's extent page (`:8364-8370`) reaches the disk before C's sync
in step 3. Suppose the crash comes between them:
- C's root page still names S as its parent;
- C's extent page already maps the snapshot's clusters (the mix of both).

The load then takes the "keep snapshot" branch (`bs_examine_clone()`, `:4324-4328`;
`bs_update_corrupted_blob()`, `:4289-4311`). S stays, with its full map, and C stays its clone,
mapping S's clusters as its own.

Consequences:
- a write to such a cluster through C changes S's data;
- a later delete of C frees clusters that S still maps.

A retried delete of S would clear those entries from S as equal to C's, and stay consistent.
This is the crash form of an I/O error case reported separately (a failed clone sync after the
same in-place write).

Seen: at one n per extent-table configuration, after the dirty load S is kept, C is still its
clone, and C maps 10 clusters instead of 5.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14). `lib/blob/blobstore.c` and
`test/unit/lib/blob/blob.c/blob_ut.c` are byte-identical to v26.09, with every line above:
`bs_delete_corrupted_blob()` at `lib/blob/blobstore.c:4255-4287`,
`delete_snapshot_update_extent_pages()` at `:8343-8373`. **Still present** (both).

---

## Notes (not for posting)

- **Found:** by the consistency campaign's scenario `merge_kill` (kill -9 of the CN inside the
  merge's `bdev_lvol_delete` of a snapshot volume, after the clone's md sync). The load found
  cb-s1 gone and cb-s2 parentless, with 64 clusters used and mapped by no blob. A kill 0.95 s
  after the request reaches this window (`--kill-after 0.95`, [lab/README.md](../../lab/README.md));
  a drawn kill at 0.864 s showed it too. On the fork, fork change 60 frees those clusters at that
  load.
- **Fixed in the fork:** fork change 60 (`lib/blob: free a snapshot's own clusters when a load
  ends its delete`). Its test, `blob_delete_snapshot_power_failure_own_clusters`, is the sequence
  above: 12 failed asserts in each configuration without the fix, passing with it.
- **The fork's fix applies only while the clone is as the delete's clone sync left it.** That means
  the snapshot's parent, a cluster at every index the snapshot maps, and none of the snapshot's
  remaining clusters anywhere in the clone's map. Otherwise it keeps the stock clearing.
  - Why: after two failed writes in one delete, the store goes on with the snapshot still on disk,
    and the clone may be snapshotted or unmapped before the next load.
  - Without these conditions the fork's `blob_delete_snapshot_last_sync_fails` fails: its dirty
    load fails.
- **The second section's case:** not fixed ([open_questions.md](../../open_questions.md) A13). The
  fork's test reaches it: an assertion of the clone's own count in its "snapshot kept" branch
  fails there, so the test does not make that assertion. It is the crash form of draft 17's
  item 8.
- **The "seen" results** come from the fork's tree, whose delete, recovery and extent page code at
  these lines is stock. Nothing was run on pure v26.09.
