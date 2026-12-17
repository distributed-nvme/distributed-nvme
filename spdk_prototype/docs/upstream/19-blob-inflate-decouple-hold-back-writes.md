<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: inflate and decouple hold back the writes on their channel that need an allocation

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: during `spdk_bs_inflate_blob()` or `spdk_bs_blob_decouple_parent()`, a write on
the same channel to an unallocated cluster waits until the operation reaches that cluster, or
ends

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (reached through lib/lvol: `bdev_lvol_inflate`,
`bdev_lvol_decouple_parent`)

### What happens

A channel allocates one cluster at a time. While an allocation is in flight, every op of that
channel that needs one is queued on `need_cluster_alloc`
(`spdk-26.09/lib/blob/blobstore.c:2896-2901`). When the allocation ends,
`blob_allocate_and_copy_cluster_cpl()` takes the whole queue and re-executes it in order
(`:2683-2705`, `bs_user_op_execute()` at `:2697`).

An inflate or decouple step is a dummy read of length 0, submitted through
`bs_allocate_and_copy_cluster()` (`bs_inflate_blob_touch_next()`, `:7196-7238`). When the step
started the allocation, its op is the head of that queue, so it is re-executed first. As a read
of length 0 it completes at once (`blob_request_submit_op()`, `:3373-3375`), and its completion
is `bs_inflate_blob_touch_next()` itself (`:7224`). Still inside the loop, that function finds the
next cluster and calls `bs_allocate_and_copy_cluster()`. The queue was just emptied into the
loop's local list, so the next allocation starts at once.

The loop then reaches the ops that were queued behind the step. A write to an unallocated
cluster finds an allocation in flight again and is queued again. This repeats for each cluster.
Such a write runs only once its cluster is allocated:

- by the inflate, when it gets there (an inflate allocates every cluster in order); or
- for a cluster the operation does not copy (a decouple copies only what the parent maps), when
  the operation ends.

Reads, and writes to allocated clusters, are not held. Writes on other threads have channels of
their own and are not held either.

lib/lvol runs inflate and decouple on the metadata thread with that thread's shared channel
(`spdk_bs_alloc_io_channel()`, `spdk-26.09/lib/lvol/lvol.c:1683`, `:1719`). So the writes held are
those that the lvol bdev, or another inflate or decouple, submits on that thread.

### How to reproduce

As a unit test in `test/unit/lib/blob/blob.c/blob_ut.c` (run against this code in a fork whose
inflate is stock):

1. an esnap clone E of 10 clusters over a `ut_esnap_dev`, open, none mapped;
   `ch = spdk_bs_alloc_io_channel(bs)`;
2. `spdk_bs_inflate_blob(bs, ch, E's id, ...)`. E is open, so the first step starts at once and
   cluster 0's allocation is in flight. Without polling, `spdk_blob_io_write(E, ch, ...)` of one
   io unit in cluster 9;
3. `poll_threads()`; in the write's completion, count the clusters E maps.

Seen in all five blob_ut configurations: the write completes with all 10 clusters mapped. The
same with `spdk_bs_blob_decouple_parent()` of a clone whose snapshot maps clusters 0-7 of 10, and
a write to cluster 9: the write completes after the decouple has completed, with 9 clusters
mapped (the 8 copied and its own). Expected: the write completes after at most one more
allocation of the operation.

### Impact

A host write to an unallocated cluster of an lvol being inflated or decoupled, submitted on the
metadata thread, waits for up to the whole operation. On a large lvol that is well past a host's
I/O timeout. It is not a data error.

### Fix (as tested in a fork, for a range hydrate that shares this step)

Take the next step after the loop, not from inside it: the op's completion sends the next step to
its thread with `spdk_thread_send_msg()`. The next step then queues behind the allocation of the
first held write, and the two take turns.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14). `lib/blob/blobstore.c` and
`lib/lvol/lvol.c` are byte-identical to v26.09: `bs_inflate_blob_touch_next()` is at
`lib/blob/blobstore.c:7196-7238`, the loop at `:2683-2705`. **Still present.**

---

## Notes (not for posting)

- **Found:** by reading the code while fixing the same pattern in the fork's range hydrate (fork
  change 55, `lib/blob: a hydrate takes turns with the writes queued behind it`). The F-suite case
  `host_writes` of `esnap_hydrate_detach.sh` (fork change 54) led to that reading; its own wait
  comes from bdev QoS.
- **What was shown:** a scratch probe in a copy of the fork's blob_ut, whose inflate and decouple
  are stock, gave the results above in all five configurations:
  - inflate: op not done, 10 of 10 mapped at the write's completion;
  - decouple: op done, 9 of 10.
  The fork's test of fork change 55 (`blob_esnap_hydrate_yields_to_writes`) is the hydrate's
  version.
- **Not changed in the fork:** dnv's flows call neither inflate nor decouple (a known limit:
  [open_questions.md](../../open_questions.md) B5).
- **Related:** draft 03 (inflate and decouple skip a cluster whose step waits behind another
  allocation) is the other side of the same step.
