<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: the error paths of snapshot create, clone create and snapshot delete

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: a failed metadata write during snapshot create, clone create or snapshot delete
leaves shared clusters on disk, a use after free, a frozen clone, or an assert; and recovery and
the dirty load mishandle what is left

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob

Each item needs a failed I/O to the blobstore's device (a metadata write) during the operation,
except 3 and 11, which follow from the earlier ones or from a crash. They are in one report
because they share the code and the way to reproduce them; each can be fixed alone.

### Snapshot create

1. **The new snapshot's sync fails: origblob's back device is freed.** `bs_snapshot_freeze_cpl()`
   gives the snapshot origblob's `back_bs_dev` pointer
   (`spdk-26.09/lib/blob/blobstore.c:6814-6815`), so both blobs hold one device. Every error branch
   from there until origblob takes a new device (the snapshot's sync, `:6723-6737`; the
   `BLOB_SNAPSHOT` set on origblob, `:6741-6748`; `bs_create_blob_bs_dev()` failing, `:6751-6758`;
   the xattr sets of `bs_snapshot_freeze_cpl()`, `:6823-6827`, `:6833-6838`) closes the snapshot
   through `bs_clone_snapshot_newblob_cleanup()` (`:6620-6635`), and the snapshot's free destroys
   that device. origblob then reads through freed memory and destroys it again at its own close.
   Reached by a snapshot of a thin clone or of an esnap clone. In the `bs_create_blob_bs_dev()`
   branch origblob is also left with a NULL `back_bs_dev` and with `BLOB_SNAPSHOT` naming the new
   snapshot.
2. **origblob's sync fails: origblob is left half switched.** `bs_snapshot_origblob_sync_cpl()`
   (`:6684-6698`, its error branch) swaps the cluster maps back (and, for an esnap clone, copies
   the esnap xattr back), but origblob keeps what `bs_snapshot_newblob_sync_cpl()` gave it: the
   snapshot as parent (`:6779-6780`, `:6784`), `BLOB_SNAPSHOT` (`:6741`), a back device reading
   through the snapshot (`:6751`) and the thin flag (`:6782`). origblob's next metadata write puts
   that on disk, next to the snapshot, which is on disk with `SNAPSHOT_IN_PROGRESS` and the same
   clusters. The load keeps such a snapshot when origblob's parent is the snapshot
   (`bs_examine_clone()`, `:4313-4333`), so after a reload both blobs map every cluster. An esnap
   origblob keeps the snapshot's device and crashes on its next read.
3. **Recovery of an unfinished snapshot that has a parent snapshot asserts.**
   `bs_delete_corrupted_blob()` (`:4255-4287`) deletes it through the normal delete, which removes
   it from its parent's clone list (`bs_blob_list_remove()`, `:8648`, `:3828-3845`).
   `bs_load_iter()` lists only blobs that are not corrupted (`:4351-4356`), so it is not in that
   list: `assert(*clone_entry != NULL)` in `blob_get_snapshot_and_clone_entries()` (`:3660`), a
   NULL `TAILQ_REMOVE` in a release build. Any load that finds such a snapshot and deletes it gets
   there: after item 2's failure during a snapshot of a clone, when origblob's metadata is not
   rewritten before the next load; after a crash during a snapshot of a clone, or during the
   delete of a snapshot that has a parent.

### Clone create

4. **A failed create of the clone is ignored.** `bs_clone_newblob_create_cpl()` and
   `bs_clone_newblob_open_cpl()` (`:6994-7013`) do not look at `bserrno`: the clone path opens the
   id that the failed create released, gets a NULL blob, and calls `bs_blob_list_add(NULL)`
   (`assert(blob != NULL)`, `:3787`; a NULL dereference in a release build).

### Snapshot delete

5. **The clone's sync fails: the clone keeps the snapshot's map, parent and device.**
   `delete_snapshot_sync_clone_cpl()` (`:8247-8268`) only takes `SNAPSHOT_PENDING_REMOVAL` off the
   snapshot. The clone keeps the snapshot's clusters (copied at `:8392-8400`) and extent pages
   (`:8357-8361`), the snapshot's parent (`:8326-8338`), and the snapshot's `back_bs_dev`
   (`:8329`; its own was destroyed at `:8302`), now shared by both blobs. With a parent snapshot
   that device is destroyed twice (a use after free); the clone's next metadata write puts the
   shared map on disk, next to the snapshot, which stays.
6. **A failed delete never unfreezes the clone.** The delete freezes the clone (`:8476`); only the
   success path unfreezes it (`:8244`). The cleanup paths (`delete_snapshot_cleanup_clone()`,
   `:8164-8173`; `delete_snapshot_cleanup_snapshot()`, `:8142-8162`) do not, so after any error
   once the clone is frozen, I/O to the clone hangs.
7. **The snapshot's last sync fails: the clone lists are not switched.**
   `delete_snapshot_sync_snapshot_cpl()` (`:8190-8204`) returns on the error before the switch
   (`:8206-8238`), although the clone's sync has succeeded and the clone's parent, in memory and
   on disk, is the snapshot's parent. The snapshot's entry still lists the clone, and the parent's
   lists the snapshot: the next list operation on the clone (its delete, a snapshot of it) asserts
   in `blob_get_snapshot_and_clone_entries()` (`:3660`) when there is a parent snapshot.
8. **An extent page rewritten in place is not undone.** When the clone and the snapshot both have
   an extent page for a range, `delete_snapshot_update_extent_pages()` writes the clone's page in
   place with the clusters of both (`:8364-8370`), before the clone's sync. When that sync fails
   (item 5), the page is not rewritten: after a reload the clone maps the snapshot's cluster as
   its own, writes to the clone change the snapshot's data, and deleting the clone frees a cluster
   the snapshot still maps.
9. **The error of that in-place write is ignored.** `delete_snapshot_update_extent_pages()`
   (`:8343-8373`) is the write's callback and never looks at `bserrno`: the delete goes on, deletes
   the snapshot and returns 0, while the clone's mapping of the snapshot's cluster is not on disk.
   After a reload the data the clone read through the snapshot is gone and the cluster leaks.

### What the load does with what is left

10. **A leftover snapshot's extent pages fail every later dirty load.** After item 2, the snapshot
    stays on disk with `SNAPSHOT_IN_PROGRESS` and origblob's extent page numbers, which origblob
    owns and keeps using. Once origblob frees or rewrites one of them (origblob deleted; or a
    snapshot of it, a write in the same range and that snapshot's delete), a dirty load fails as a
    whole with -EILSEQ: replay requires every extent page a root page names to be valid
    (`bs_load_replay_extent_page_cpl()`, `:4859-4874`). A clean load does not remove the leftover:
    its open fails with -EINVAL and the iteration skips it, so the next unclean shutdown leaves a
    store that does not load.
11. **A dirty load counts free clusters wrong when two blobs map one cluster.**
    `bs_load_replay_md_parse_page()` decrements `num_free_clusters` for every mapped cluster, also
    when its bit is already set (`:4593-4600`, `:4628-4634`); only a clean load recomputes it from
    the bit array (`:4477`). After items 2, 5 or 8 the count stays too low (more -ENOSPC, wrong
    free-space reports) until a clean load.

### How to reproduce

In `test/unit/lib/blob/blob.c/blob_ut.c`, fail one metadata write of the operation with the
device's power-failure counters: `dev_set_power_failure_thresholds()` with a `write_threshold`
that the write to fail reaches (`spdk-26.09/test/unit/lib/blob/bs_dev_common.c:79-83`; from that
write on, every write fails with -EIO, `:155-184`), run the operation, check its result and the
blobs in memory, then `dev_reset_power_failure_event()`, close, `ut_bs_reload()` (or a dirty load
of a copy of the device buffer taken before the unload), and check again.

The outcomes below were seen in such tests on v26.09 with three changes under review applied
(29522, 29555, 29556) and a change of ours that makes the freeze wait for cluster frees in flight.
None of them changes the snapshot, clone or delete functions above (they change the cluster
allocation, the extent page write and the freeze that those operations use). Our tests failed the
write with a helper of their own; the power-failure counters are the stock way to do the same and
were not tried. The cases:

- item 1: a snapshot of a thin clone, the snapshot's second root-page write fails; a read of
  origblob afterwards: AddressSanitizer heap-use-after-free (freed in `blob_bs_dev_destroy_cpl()`
  under the snapshot's close), in all five blob_ut configurations;
- item 2: a snapshot of a thick blob, and of a thin clone of a snapshot, origblob's root-page write
  fails; after origblob's next md write (a write to a new cluster, for example), its close and a
  reload, origblob is still the snapshot's clone and both map the same clusters (13 failed checks
  in the configurations without an extent table), or the reload stops in item 3's assert (with an
  extent table); for an esnap clone, a SEGV on the next read;
- item 4: the clone's root-page write fails during `spdk_bs_create_clone()`: "bs_blob_list_add:
  Assertion `blob != NULL' failed", all configurations;
- item 5: a snapshot with a parent snapshot, the clone's root-page write fails during the delete:
  ASan heap-use-after-free;
- items 6 and 7: a snapshot with a parent snapshot, the snapshot's second root-page write fails
  during its delete, then delete the clone: "blob_get_snapshot_and_clone_entries: Assertion
  `*clone_entry != NULL' failed", all configurations; without a parent snapshot, reads of the
  clone never complete (item 6);
- item 8: a clone that has its own cluster in the range of the snapshot's extent page, the clone's
  sync fails during the delete; after a reload the clone and the snapshot map the same cluster
  (extent configurations);
- item 9: the same blobs, the in-place extent page write fails: the delete returns 0; after a
  reload the clone does not map the cluster and its data is gone (extent configurations);
- item 10: item 2's failure, then delete origblob, then a dirty load: rc -84 (-EILSEQ) in the
  configurations with an extent table that were run (`nocopy_extent`, `copy_extent`);
- item 11: a failed snapshot, a second snapshot, a dirty load: `spdk_bs_free_cluster_count()` below
  the clear bits of the used-cluster array by the number of shared clusters.

### Impact

Items 2, 5, 8 and 9 corrupt data on disk silently: two blobs share a cluster (a write to one
changes the other, a delete frees a cluster still in use), or an acknowledged mapping is lost.
Items 1 and 5 are uses after free, 3, 4 and 7 asserts or NULL dereferences, 6 a hang, 10 a store
that no longer loads after an unclean shutdown. All need an I/O error (or, for 3 and 10, a crash)
during a snapshot, clone or snapshot delete, for example a lost path to the base device.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/blob/blobstore.c` and
`test/unit/lib/blob/bs_dev_common.c` are byte-identical to v26.09, with every line above.
**Still present** (all eleven).

---

## Notes (not for posting)

- Found by the reviews of the fork's persist error handling (fork change 7), with scratch tests
  that are not in this folder. The outcomes listed under "How to reproduce" were seen in those
  scratch tests and in the tests of fork change 6 (`lib/blob: undo snapshot and delete-snapshot
  changes when their md sync fails`), run without that change. **None was run on pure v26.09:**
  the trees were v26.09 plus fork changes 2 to 5 (upstream reviews 29522, 29555 and 29556, and the
  fork's freeze of cluster frees in flight); the posted text says so. Their hunks (the patch files
  in `blobstore/docs/upstream/`) touch the allocation, extent page write and freeze code, not the
  functions cited. Item 11 was seen only on a tree with more of the fork's changes (free 59
  against 61); the stock code above does the same.
- Fork change 6 fixes items 1, 2, 3, 5, 6 and 7, and fork change 59 (`lib/blob: a clone create
  fails when its new blob is not made`) fixes item 4, which the consistency campaign's scenario
  `md_error` reaches (without that change the CN aborts at the assert). Items 8, 9, 10 and 11 stay
  as stock has them (decision row 18 of [docs/DECISIONS.md](../DECISIONS.md); a known limit:
  [open_questions.md](../../open_questions.md) B1) and are reported as this draft (decision rows
  78 and 116). The crash form of item 8 is in draft 21.
- Left out: two failure paths of the same family that need the fork's code. A failed close in
  `bs_delete_corrupted_blob()` hands a freed blob to `spdk_bs_iter_next()`: in stock
  `blob_close_cpl()` (`spdk-26.09/lib/blob/blobstore.c:9239-9262`) a failed close does not free
  the blob, so the use after free needs the fork's close rule (fork change 7); not established on
  stock. Two failures in a row leave the snapshot's root page on disk: a state after the fork's
  fix of item 7 above; on stock one failure gives item 7. Both are in
  [open_questions.md](../../open_questions.md) B1. Fork change 6's finding that an esnap-parent
  delete leaves a stale `BLOB_SNAPSHOT` xattr on the clone was judged harmless there and is left
  out.
- dnv's flows: an I/O error during a snapshot, clone or snapshot delete is what the consistency
  campaign's scenario `md_error` injects.
