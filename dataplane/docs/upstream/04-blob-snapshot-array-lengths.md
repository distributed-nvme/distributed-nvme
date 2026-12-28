<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: a snapshot swaps the cluster arrays but not their lengths, and the next persist runs past the end

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: `bs_snapshot_swap_cluster_maps()` does not swap `cluster_array_size` (nor
`extent_pages_array_size`); a snapshot of a blob shrunk without a sync reads and frees past the
end of the cluster array

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob

### What happens

`blob_resize()` shrinks a blob in memory only: it sets `active.num_clusters` and
`active.num_extent_pages` to the new size (`spdk-26.09/lib/blob/blobstore.c:2376-2377`) and
keeps the longer arrays ("We only shrink the array when persisting", `:2326-2327`), so
`active.cluster_array_size` (and `active.extent_pages_array_size`) stay at the old length until
the next persist releases the entries past the new size.

`spdk_bs_create_snapshot()` creates the snapshot with the blob's current cluster count
(`spdk-26.09/lib/blob/blobstore.c:6938-6940`), so the snapshot's arrays have exactly the new
length, and then `bs_snapshot_swap_cluster_maps()` (`:6641-6659`, called at `:6842`) swaps
`clusters`, `num_allocated_clusters` and `extent_pages` between the blob and the snapshot, but
not `cluster_array_size` nor `extent_pages_array_size`. After the swap:

- the blob holds the snapshot's array of `num_clusters` entries but records the old, larger
  `cluster_array_size`;
- the snapshot holds the blob's old, longer array but records the shorter length.

The snapshot then syncs the blob (`bs_snapshot_newblob_sync_cpl()`, `:6787`). That persist's
truncation step works on `[num_clusters, cluster_array_size)`:

- `blob_persist_clear_clusters()` sorts that range in place with `qsort()`
  (`spdk-26.09/lib/blob/blobstore.c:2078-2081`), past the end of the array, and clears every
  non-zero value it finds there as a device range with the blob's clear method (`:2082-2113`);
- `blob_persist_clear_clusters_cpl()` releases every non-zero value found there as a cluster
  number (`:2010-2020`).

Whatever lies past the array on the heap is read, rewritten by the sort, and used as LBAs to
clear and as clusters to release. The clusters the shrink truncated are in the snapshot's array
past its recorded length, so nothing ever releases them.

The same holds for the extent page array when the shrink drops an extent page (a blob of more
than 512 clusters with 4 KiB md pages): `blob_persist_clear_extents()` and its completion zero and
release every non-zero value in `[num_extent_pages, extent_pages_array_size)`
(`spdk-26.09/lib/blob/blobstore.c:1985-1992`, `:1943-1949`) past the end of the blob's new array.

### How to reproduce

As a unit test in `test/unit/lib/blob/blob.c/blob_ut.c`, built with ASan:

1. create a thick blob of 10 clusters (`opts.thin_provision = false`, `opts.num_clusters = 10`)
   and keep it open;
2. `spdk_blob_resize(blob, 5, ...)`, `poll_threads()`; no `spdk_blob_sync_md()`;
3. `spdk_bs_create_snapshot(bs, blobid, NULL, ...)`, `poll_threads()`.

Expected: the snapshot succeeds, the blob is a 5-cluster clone of a 5-cluster snapshot, and the
5 truncated clusters are free again. By the code: the blob's persist inside the snapshot reads
and sorts entries 5 to 9 of an array of 5 (ASan reported a heap-buffer-overflow when this was
found, in a test of the same shape); without ASan the free cluster count stays 5 lower than
expected (the truncated clusters are leaked), and any non-zero bytes past the array are cleared
on the device and released as clusters.

A thin blob that is shrunk and snapshotted the same way shows the same out-of-bounds access; a
blob of 1024 clusters shrunk to 100 also reaches the extent page loop.

### Impact

Heap out-of-bounds read and write (by `qsort()`), and, depending on the heap contents past the
array, device ranges cleared and clusters released that belong to other blobs: data loss and a
later double allocation. The clusters the shrink truncated are leaked in any case.

It needs a resize that shrinks the blob, not followed by a metadata sync before the snapshot.
lib/lvol syncs the metadata in the resize's completion (`lvol_blob_resize_cb()`,
`spdk-26.09/lib/lvol/lvol.c:1422-1434`), so an lvol is in that state only while that sync is in
flight; a snapshot inside that window was not checked. A direct user of lib/blob reaches it with
the three calls above.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/blob/blobstore.c` is
byte-identical to v26.09; `bs_snapshot_swap_cluster_maps()` is at `lib/blob/blobstore.c:6641-6659`
and the truncation loops at `:2078-2113`, `:2010-2020`, `:1943-1949` and `:1985-1992`.
**Still present.**

---

## Notes (not for posting)

- Found while the tests of fork change 38 (`lib/blob: add spdk_blob_get_allocated_clusters()`)
  were written: ASan reported it, and those tests resize with a metadata write after the resize
  instead. No test in the fork reproduces it; the three steps above follow that finding and were
  not run against stock.
- The extent page array (`extent_pages_array_size`) was not part of that finding: it was found
  while writing this draft, by reading the same swap function. It is stated above from the code
  only.
- Not fixed in the fork, and reported as this draft (decision rows 77, 78 and 116 of
  [docs/DECISIONS.md](../DECISIONS.md)); a known limit:
  [open_questions.md](../../open_questions.md) B4. dnv's flows resize through lib/lvol.
