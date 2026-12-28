<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: a thick blob grown while a persist of it is in flight loses the new clusters' mapping

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: a thick blob with an extent table resized up while a metadata persist of it is in
flight never writes the new clusters' extent pages

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (reached through lib/lvol: a thick lvol's `bdev_lvol_resize` racing a
`bdev_lvol_rename` or `bdev_lvol_set_read_only`)

### What happens

A persist decides whether to write extent pages by comparing the clean state with the active
one: `blob_persist_start()` writes them only when `clean.num_clusters < active.num_clusters`
(grown) or the cluster array is longer than `num_clusters` (shrunk); otherwise it goes straight to
the root metadata pages (`spdk-26.09/lib/blob/blobstore.c:2524-2536`).

A second `spdk_blob_sync_md()` while a persist is in flight is queued on `pending_persists`
(`blob_persist()`, `spdk-26.09/lib/blob/blobstore.c:2650-2654`). When the persist in flight
succeeds, `blob_persist_complete()` calls `blob_mark_clean()` (`:1904-1906`), which copies the
whole active state, as it is at that moment, into `clean` (`:576-639`, the copy at `:619-625`),
and only then starts the queued persist (`:1916-1925`).

So, for a thick blob with an extent table:

1. a persist P1 of the blob is in flight (for example the one of a rename: an xattr change and a
   sync);
2. `spdk_blob_resize()` grows the blob; for a thick blob `blob_resize()` allocates the new
   clusters and records them in `active.clusters` (and, past 512 clusters, a new extent page in
   `active.extent_pages`) at once (`spdk-26.09/lib/blob/blobstore.c:2355-2366`);
3. the caller's `spdk_blob_sync_md()` (P2) is queued behind P1;
4. P1 succeeds: `blob_mark_clean()` copies the grown state into `clean`, although P1 wrote the
   state from before the resize;
5. P2 starts, finds `clean.num_clusters == active.num_clusters`, skips the extent pages, and
   writes only the root pages.

The extent page that should map the new clusters is never written: on disk it still lists the
old clusters only (or, for a new extent page, is never written at all). P2 reports success.

### How to reproduce

The window is P1's time in flight. In a unit test (`test/unit/lib/blob/blob.c/blob_ut.c`), with
the device's completion of P1's root page write held back (stock `bs_dev_common.c` has no helper
for that; step the threads with `poll_thread_times()`, or wrap `dev_write`):

1. a thick blob of 1 cluster with an extent table, opened; write a pattern into cluster 0;
2. `spdk_blob_set_xattr()` and `spdk_blob_sync_md()` (P1); hold P1's write;
3. `spdk_blob_resize(blob, 2, ...)` and, in its completion, `spdk_blob_sync_md()` (P2); poll
   until the resize has completed while P1 is still held;
4. release P1's write; poll until P2 completes (it succeeds); write a pattern into cluster 1;
5. close, unload cleanly, load, open the blob.

Expected: 2 clusters, both patterns. A probe of this shape, run on v26.09-based trees with
other blobstore fixes applied, saw the blob load with 1 cluster and the data written to the
second cluster gone; v26.09 itself has the same code in every step above (by reading).

With rpc.py (by reading the code; not run), stretching P1 with a delay bdev under the store
(latencies in microseconds):

```
truncate -s 256M /tmp/aio0.img
scripts/rpc.py bdev_aio_create /tmp/aio0.img aio0 4096
scripts/rpc.py bdev_delay_create -b aio0 -d d0 -r 0 -t 0 -w 0 -n 0
scripts/rpc.py bdev_lvol_create_lvstore d0 lvs0
scripts/rpc.py bdev_lvol_create -l lvs0 lv0 4             # thick, 4 MiB (4 clusters of 1 MiB)
scripts/rpc.py bdev_delay_update_latency d0 avg_write 1000000
scripts/rpc.py bdev_delay_update_latency d0 p99_write 1000000
scripts/rpc.py bdev_lvol_rename lvs0/lv0 lv1 &            # its md sync takes about 1 s per write
sleep 0.2; scripts/rpc.py bdev_lvol_resize lvs0/lv1 8     # thick grow inside that sync
wait
# write a pattern into the last MiB of lvs0/lv1 (nbd), then:
scripts/rpc.py bdev_delay_update_latency d0 avg_write 0
scripts/rpc.py bdev_delay_update_latency d0 p99_write 0
scripts/rpc.py bdev_delay_delete d0                        # unloads the store
scripts/rpc.py bdev_delay_create -b aio0 -d d0 -r 0 -t 0 -w 0 -n 0   # examine loads it
scripts/rpc.py bdev_lvol_get_lvols -l lvs0
```

Expected: `lv1` with 8 clusters and the pattern in its last MiB. By the code: the store's extent
page for `lv1` still lists 4 clusters.

### Impact

Silent loss of a thick blob's growth: the resize and both syncs report success, the data written
into the new clusters is acknowledged, and after the next load the blob has its old size and the
data is unreachable. By reading the code, the clusters the resize took stay claimed (a clean
unload writes them into the used-cluster mask) while no blob maps them. Thin blobs are not
affected this way: their new clusters are mapped by the allocation path, which writes the extent
page itself.

lib/lvol creates thick lvols by default (`bdev_lvol_create` without `-t`), and nothing in lib/lvol
keeps a resize from running while a rename or a set-read-only of the same lvol has its sync in
flight.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/blob/blobstore.c` and
`lib/lvol/lvol.c` are byte-identical to v26.09; the size test is at
`lib/blob/blobstore.c:2524-2536`, `blob_mark_clean()` at `:576`, the queued persist's start at
`:1916-1925`. **Still present.**

---

## Notes (not for posting)

- Found by a review of the fork's persist error handling (fork change 7) with a scratch probe:
  `num_clusters` back to 1 and the data lost after a clean reload, on v26.09 with fork changes 2
  to 5 and also with an early form of fork change 7; thin blobs unaffected. The probe ran on those
  patched trees of v26.09, not on stock, and is not in this folder. Stock has the same code in
  every step above.
- Not fixed in the fork (a known limit: [open_questions.md](../../open_questions.md) B5), and
  reported as this draft (decision rows 78 and 116 of [docs/DECISIONS.md](../DECISIONS.md)).
- dnv's lvols are thin, so dnv's flows do not reach it. The rpc.py sequence was not run.
