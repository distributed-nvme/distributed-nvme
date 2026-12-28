<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: inflate and decouple skip a cluster when their step waits behind another allocation

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: `spdk_bs_inflate_blob()` and `spdk_bs_blob_decouple_parent()` skip a cluster
whose step is queued behind another cluster allocation on the same channel

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (reached through lib/lvol: `bdev_lvol_inflate`,
`bdev_lvol_decouple_parent`)

### What happens

`bs_inflate_blob_touch_next()` (`spdk-26.09/lib/blob/blobstore.c:7196-7238`) finds the next
cluster that needs an allocation, advances `ctx->cluster` past it before the step is done
(`:7219-7220`, "We may safely increment a cluster before copying"), and submits the step as a
dummy read of length 0 through `bs_allocate_and_copy_cluster()` (`:7222-7234`).

When the channel already has a cluster allocation in flight, `bs_allocate_and_copy_cluster()`
does not allocate: it queues the op on `need_cluster_alloc` to be re-executed later
(`spdk-26.09/lib/blob/blobstore.c:2896-2901`). When the allocation in flight completes,
`blob_allocate_and_copy_cluster_cpl()` re-executes the queued ops (`:2690-2700`). The inflate's op
is re-executed as what it is, a read of length 0, which `blob_request_submit_op()` completes at
once with success (`:3373-3375`). Its completion is `bs_inflate_blob_touch_next()`, which goes on
from `ctx->cluster`, already past the cluster that was never allocated.

What is left:

- **Inflate** (`allocate_all`): `bs_inflate_blob_done()` clears the thin flag, drops the parent and
  destroys the back device (`spdk-26.09/lib/blob/blobstore.c:7132-7143`;
  `blob_back_bs_destroy()` sets `back_bs_dev` to NULL, `:414-422`). The blob is thick with an
  unmapped cluster. A read of it asserts in a debug build (`bs_io_unit_is_allocated()`,
  `spdk-26.09/lib/blob/blobstore.h:651`); in a release build it goes to `blob->back_bs_dev`
  (`spdk-26.09/lib/blob/blobstore.c:3226-3231`), which is NULL.
- **Decouple**: the blob's parent becomes its parent's parent, or none
  (`spdk-26.09/lib/blob/blobstore.c:7144-7160`). The skipped cluster, which the old parent mapped,
  now reads the grandparent's data or zeros instead of the old parent's: the blob's content
  changes, with no error.

How a step gets queued: the inflate's channel is the caller's. lib/lvol takes it with
`spdk_bs_alloc_io_channel()` on the metadata thread (`spdk-26.09/lib/lvol/lvol.c:1683`, `:1719`),
which returns that thread's existing channel, shared with every other user of the blobstore on
that thread: a second inflate or decouple of another lvol running at the same time, or lvol bdev
IO submitted on that thread (for example an nbd disk started by RPC on the app thread). Any
cluster allocation of theirs that is in flight when the inflate takes a step makes the inflate
skip that cluster. With two inflates started together, by reading the code, the second one skips
every cluster for as long as the first one still has clusters to allocate: each time an
allocation of the first completes, its own step is re-executed first and starts the next
allocation, and the second one's step is queued again behind it.

### How to reproduce

As a unit test in `test/unit/lib/blob/blob.c/blob_ut.c` (by reading the code; not run):

1. a thick blob B of 5 clusters, each cluster written with a distinct pattern; a snapshot S of
   B; a clone C of S (C maps no cluster); keep C open; `ch = spdk_bs_alloc_io_channel(bs)` on
   thread 0;
2. without polling in between:
   `spdk_blob_io_write(C, ch, buf, 4 * io_units_per_cluster, 1, ...)` (allocates C's cluster 4
   by copying it from S; in flight), then `spdk_bs_inflate_blob(bs, ch, C's id, ...)` (C is
   open, so the open completes at once and the first step, for cluster 0, is queued behind the
   write's allocation);
3. `poll_threads()`.

Expected: the inflate succeeds and C maps all 5 clusters. By the code above: the inflate
succeeds, C is no longer thin and has no parent, and `C->active.clusters[0] == 0`; a read of
cluster 0 hits the assert at `blobstore.h:651` in a debug build.

The same steps with `spdk_bs_blob_decouple_parent()`, on a clone C of S2 where S2 is a clone of
snapshot S1 and S2 has written cluster 0 over S1's data: after the decouple C's parent is S1 and
cluster 0 of C reads S1's data instead of S2's.

With rpc.py (by reading the code; not run): two `bdev_lvol_inflate` calls on two clones of the
same store, sent at the same time (`scripts/rpc.py bdev_lvol_inflate lvs0/c1 &
scripts/rpc.py bdev_lvol_inflate lvs0/c2; wait`), then `bdev_lvol_get_lvols` and a read of the
second clone.

### Impact

- Inflate: a thick lvol with an unmapped cluster; IO to that cluster asserts (debug) or
  dereferences a NULL back device (release).
- Decouple: silent data change of the clone: a cluster reads the grandparent's data, or zeros,
  instead of its parent's.

Both need another cluster allocation on the metadata thread's channel during the operation,
which concurrent inflates or decouples of different lvols, or host IO on that thread, give.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/blob/blobstore.c`,
`lib/blob/blobstore.h` and `lib/lvol/lvol.c` are byte-identical to v26.09;
`bs_inflate_blob_touch_next()` is at `lib/blob/blobstore.c:7196-7238` with the early increment at
`:7219-7220`, the queueing at `:2896-2901`, the length-0 completion at `:3373-3375`.
**Still present.**

---

## Notes (not for posting)

- Found by reading the code while designing fork change 41 (`lib/blob: hydrate a range of a
  clone's clusters`). No test in this folder runs inflate or decouple in this window: the fork's
  `blob_esnap_hydrate_races_write` (part D, in
  `blobstore/spdk/test/unit/lib/blob/blob.c/blob_ut.c`) checks that the fork's hydrate, which
  looks at the same cluster again after each step, does not skip in the same setting. The steps
  above were not run against stock.
- Not fixed in the fork, and reported as this draft (decision rows 77, 78 and 116 of
  [docs/DECISIONS.md](../DECISIONS.md)); a known limit:
  [open_questions.md](../../open_questions.md) B4. dnv's flows call neither inflate nor decouple.
