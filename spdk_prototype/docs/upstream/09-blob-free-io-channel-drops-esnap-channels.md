<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: `spdk_bs_free_io_channel()` drops every esnap channel of the thread, also those other users hold

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: `spdk_bs_free_io_channel()` destroys all of the thread's external-snapshot
channels before it puts a blobstore channel that other users on the thread still hold

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (esnap clones; reached through lib/lvol)

### What happens

`spdk_bs_alloc_io_channel()` is `spdk_get_io_channel(bs)`
(`spdk-26.09/lib/blob/blobstore.c:9319-9322`): every user on a thread gets the same, reference
counted blobstore channel. The channel keeps one channel per esnap clone to that clone's external
snapshot (`esnap_channels`, created on first use by `blob_esnap_get_io_channel()`,
`:10221-10268`).

`spdk_bs_free_io_channel()` first empties that tree and puts every esnap channel in it, for every
blob, and only then drops its own reference (`:9324-9329`, calling
`blob_esnap_destroy_bs_channel()`, `:10385-10405`). The tree belongs to the shared blobstore
channel, not to the caller; when other references remain, the blobstore channel lives on, but
the esnap channels that other users' IO is using are gone:

- a read in flight from another user on that thread to an esnap clone's external snapshot loses
  its channel while outstanding (for a bdev-backed external snapshot the bdev channel is put, and
  the bdev layer frees a channel without waiting for its IO, `bdev_channel_destroy()`,
  `spdk-26.09/lib/bdev/bdev.c:5074-5096`);
- the next read creates a new channel, so IO that is not in flight only pays a re-creation.

`blob_esnap_destroy_bs_channel()` also calls `spdk_put_io_channel()` directly rather than the
device's `destroy_channel()` (`:10400`), which the per-blob sweep uses (`:10336`). For the bdev
device, `destroy_channel()` is where its reference count drops
(`spdk-26.09/module/blob/bdev/blob_bdev.c:382-410`); skipped, the count stays above zero and
`bdev_blob_destroy()` never frees the device (`:412-443`). This last point is from reading only.

In tree, lib/lvol calls `spdk_bs_free_io_channel()` when an inflate, a decouple or a shallow copy
completes (`spdk-26.09/lib/lvol/lvol.c:1650`, `:2247`, `:2303`), on the thread of the RPC, while
the lvol bdev's channels on that thread (`spdk_lvol_get_io_channel()`, `:1639-1643`, returned to
the bdev layer by `vbdev_lvol_get_io_channel()`,
`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:835-840`) and other inflates may be using the same
blobstore channel.

### How to reproduce

As a unit test in `test/unit/lib/blob/blob.c/blob_ut.c` (esnap suite), next to the stock
`blob_esnap_thread_add_remove` (`spdk-26.09/test/unit/lib/blob/blob.c/blob_ut.c:9041-9132`),
which frees the only reference and so does not see it:

1. an esnap clone E over a `ut_esnap_dev`; on thread 0, `ch_a = spdk_bs_alloc_io_channel(bs)`
   and `ch_b = spdk_bs_alloc_io_channel(bs)` (the same channel, two references);
2. `spdk_blob_io_read(E, ch_a, ...)` of an unallocated cluster; `poll_threads()`; the device has
   `num_channels == 1` and `ut_esnap_get_io_channel(ch_a, E's id)` is not NULL;
3. `spdk_bs_free_io_channel(ch_b)`; `poll_threads()`;
4. the device has `num_channels == 0` and `ut_esnap_get_io_channel(ch_a, E's id)` is NULL,
   although `ch_a` is still held. Expected: the esnap channel kept until the blobstore channel's
   last reference goes.

The test's esnap device completes reads inline, so it cannot show the read in flight. With
rpc.py (not run): an esnap clone E whose external snapshot is a delay bdev with a long read
latency, a read of E in flight on the RPC thread (for example `bdev_lvol_inflate` of E, which
reads the external snapshot on that thread), and meanwhile `bdev_lvol_decouple_parent` of a
small clone of a snapshot in the same store, which ends first and frees its channel (two
inflates or decouples sharing one thread's channel also meet a separate issue: a cluster queued
behind another allocation on the channel is skipped).

### Impact

A use of freed memory for a read in flight to an external snapshot on a thread where another user
frees its blobstore channel; a small leak of the bdev-backed esnap device per such free. lib/lvol
reaches it with inflate, decouple and shallow copy on the thread that also reads esnap clones.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/blob/blobstore.c`,
`lib/lvol/lvol.c`, `module/bdev/lvol/vbdev_lvol.c`, `module/blob/bdev/blob_bdev.c` and
`test/unit/lib/blob/blob.c/blob_ut.c` are byte-identical to v26.09
(`spdk_bs_free_io_channel()` at `lib/blob/blobstore.c:9324-9329`). `lib/bdev/bdev.c` differs,
with the same `bdev_channel_destroy()` at `lib/bdev/bdev.c:5124-5146`. **Still present.**

---

## Notes (not for posting)

- A known limit of the fork ([open_questions.md](../../open_questions.md) B4), not fixed (decision
  row 77 of [docs/DECISIONS.md](../DECISIONS.md)), and reported as this draft (decision rows 78
  and 116). The fork's lvol hydrate (fork change 52) takes a channel of the metadata thread and
  gives it back with `spdk_put_io_channel()`, not with `spdk_bs_free_io_channel()`, so that it does
  not drop the esnap channels of other clones on the thread.
- What is shown and what is read: nothing was run. The sharing of the esnap channels is from
  reading the v26.09 code; the unit-test steps above were not written. The second point (the
  bdev device's reference count, `spdk_put_io_channel()` in place of `destroy_channel()`) is this
  draft's own, from reading `blob_esnap_destroy_bs_channel()` and `blob_bdev.c`. Whether the same
  skip of `destroy_channel()` in `bs_channel_destroy()` (`:3742`) leaks the bdev device on every
  thread exit is not followed here: draft 18 shows that a blobstore channel that goes this way
  leaks it (fork change 57 fixes that in the fork).
- dnv's flows use none of inflate, decouple and shallow copy.
