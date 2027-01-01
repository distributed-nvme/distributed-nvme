<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# blob: an op split at a cluster boundary creates an esnap channel before the frozen check

Draft for SPDK's issue tracker, not posted. The text to post is between the two rules below; the
section after the second rule is for this folder only.

---

**Title:** blob: `blob_request_submit_op_split()` takes the thread's channel to the external
snapshot before its pieces meet the freeze; a change of an esnap clone's back device can leave a
channel on the old device that nothing destroys

**Version:** v26.09 (commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`). Paths below are in a
checkout of that tag, written `spdk-26.09/...`. Upstream master has the same code (last section).

**Component:** lib/blob (esnap clones; reached through lib/lvol and the lvol bdev)

### What happens

The non-vectored IO entry points (`spdk_blob_io_read()`, `spdk_blob_io_write()`,
`spdk_blob_io_unmap()`, `spdk_blob_io_write_zeroes()`) go through `blob_request_submit_op()`.
An op that crosses a cluster boundary goes to `blob_request_submit_op_split()`
(`spdk-26.09/lib/blob/blobstore.c:3382-3388`), which starts its sequence first
(`bs_sequence_start_blob()`, `spdk-26.09/lib/blob/blobstore.c:3150`) and only then submits its
pieces, each of which meets the frozen check in `blob_request_submit_op_single()`
(`spdk-26.09/lib/blob/blobstore.c:3198-3211`). For an esnap clone, `bs_sequence_start_blob()`
takes the thread's channel to the external snapshot, and creates it if the thread has none
(`spdk-26.09/lib/blob/request.c:118-141`, `blob_esnap_get_io_channel()`,
`spdk-26.09/lib/blob/blobstore.c:10221-10268`). So a split op creates an esnap channel even while
the blob is frozen.

The paths that change an esnap clone's back device rely on the freeze to stop new channels:

- `blob_set_back_bs_dev()` (used by `spdk_bs_blob_set_parent()`,
  `spdk_bs_blob_set_external_parent()` and `spdk_blob_set_esnap_bs_dev()`,
  `spdk-26.09/lib/blob/blobstore.c:7735`, `:7930`, `:10486`) freezes the blob, then destroys the
  blob's esnap channel on every thread (`blob_set_back_bs_dev_frozen()`, `:10455-10474`), and
  only when that sweep is over drops the old device and installs the new one
  (`blob_frozen_set_back_bs_dev()`, `:10421-10453`). The comment at `:10469-10472` notes that
  later IO would create a new channel lazily; the freeze is meant to hold it.
- A snapshot of an esnap clone starts the same sweep on the original blob once it is frozen,
  without waiting for it (`bs_snapshot_freeze_cpl()`, `:6805-6810`), and hands the external
  snapshot's device to the new snapshot.

A split op submitted on a thread after the sweep has visited that thread, and before the device
is swapped, creates a new channel on the old device and caches it under the blob's id in the
thread's blobstore channel (`:10252-10253`). The sweep has passed, so nothing removes it:

- After `spdk_bs_blob_set_parent()` the blob is no longer an esnap clone, so no later sweep looks
  for its id; the channel lives until the thread's blobstore channel is destroyed
  (`blob_esnap_destroy_bs_channel()`, `:10385-10405`).
- After `spdk_bs_blob_set_external_parent()` or `spdk_blob_set_esnap_bs_dev()` the cached channel
  belongs to the old device, but the lookup is by blob id only (`:10229-10235`): later IO of the
  blob on that thread passes it to the new device, and the close's sweep hands it to the new
  device's `destroy_channel()`.
- After a snapshot, the channel is cached under the original blob's id, which no sweep of the
  snapshot (which now owns the device) visits.

The old device is destroyed meanwhile (`blob_unref_back_bs_dev()`, `:349-353`). For a bdev-backed
external snapshot (`module/blob/bdev/blob_bdev.c`) the leftover channel is a bdev channel of the
source bdev; while it exists the bdev's io_device cannot finish unregistering
(`spdk_io_device_unregister()` defers while channels remain, `spdk-26.09/lib/thread/thread.c:2335-2338`),
so a later delete of the source bdev does not complete.

The vectored path (`spdk_blob_io_readv_ext()`, `spdk_blob_io_writev_ext()`) splits without
starting a sequence first (`spdk-26.09/lib/blob/blobstore.c:3597-3619`) and is not affected. The
lvol bdev sends unmaps and Write Zeroes through the non-vectored calls
(`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:888`, `:918`), so an NVMe-oF Deallocate or Write
Zeroes that crosses a cluster boundary of an esnap clone takes this path.

### How to reproduce

As a unit test in `test/unit/lib/blob/blob.c/blob_ut.c` (esnap suite, two threads), with the
file's own esnap device (`test/unit/lib/blob/blob.c/esnap_dev.c`, whose `destroyed` flag is set
only when the device's io_device is freed, `spdk-26.09/test/unit/lib/blob/blob.c/esnap_dev.c:274-293`):

1. an esnap clone E of a few clusters over a `ut_esnap_dev` with `ut_esnap_opts.destroyed =
   &destroyed`; a blobstore channel on thread 0 and on thread 1; one read of E on each thread so
   that both threads hold an esnap channel;
2. on thread 0, `spdk_blob_set_esnap_bs_dev(E, <a second ut_esnap_dev>, ...)` (or
   `spdk_bs_blob_set_external_parent()`);
3. poll the threads one step at a time (`poll_thread_times()`) until the channel sweep of step 2
   has run on thread 1 and has not completed on thread 0;
4. on thread 1, `spdk_blob_io_unmap(E, ch1, offset, length)` with a range that crosses a cluster
   boundary; then `poll_threads()`;
5. after step 2 completes: `destroyed` is still false, the old device has `num_channels == 1`,
   and `ut_esnap_get_io_channel(ch1, E's id)` returns a channel of the old device. Expected: the
   old device freed and no channel of it left.

With rpc.py the window is a race: an lvol esnap clone exported over NVMe-oF, a host sending
Deallocate or Write Zeroes ranges that cross cluster boundaries in a loop, and
`scripts/rpc.py bdev_lvol_set_parent_bdev <clone> <other bdev>` (or `bdev_lvol_snapshot`) run
meanwhile; then `scripts/rpc.py bdev_malloc_delete <old source>` does not answer when the race
was hit.

### Impact

A leaked channel on a destroyed device: the source bdev of an esnap clone cannot be deleted
after a parent change or a snapshot that raced such an op (its unregister waits for ever), and
after `set_external_parent` the blob's reads of unallocated clusters on that thread pass a
channel of the old device to the new device (for a bdev, an I/O channel of the old bdev with the
new bdev's descriptor); what such a read returns was not followed. The external snapshot is only
read, so the leftover channel writes nothing, but it is a leak, a liveness problem and a
mismatched device/channel pair.

### Upstream master

Read on 2026-12-16 from a shallow clone of `https://github.com/spdk/spdk.git`, master at
`b46ac3316ae3373bf557a20ff31be2b720a61998` (committed 2026-12-14): `lib/blob/blobstore.c`,
`lib/blob/request.c`, `lib/thread/thread.c`, `module/bdev/lvol/vbdev_lvol.c` and
`test/unit/lib/blob/blob.c/esnap_dev.c` are byte-identical to v26.09, so every line above is the
same in master (`blob_request_submit_op_split()` at `lib/blob/blobstore.c:3129-3166`,
`bs_sequence_start_blob()` at `lib/blob/request.c:118-141`). **Still present.**

---

## Notes (not for posting)

- Found while writing the fork's detach of an esnap clone (fork change 42, `lib/blob: detach an
  esnap clone from its external snapshot`), which clears the esnap flag before its sweep and so
  avoids the window. A known limit of the fork: [open_questions.md](../../open_questions.md) B4,
  and [blobstore/README.md](../../blobstore/README.md), "Known limits and the fork's choices".
- Not fixed in the fork (decision row 77 of [docs/DECISIONS.md](../DECISIONS.md)); reported as
  this draft (decision rows 78 and 116).
- What is shown and what is read: nothing here was run. The window, the paths that open it and
  the consequences are from reading the v26.09 code. The
  unit-test steps above were not written; the fork's own detach test covers the fork's path, not
  stock `blob_set_back_bs_dev()`. The claim that a later IO passes the old device's channel to the
  new device is from the lookup by blob id; what that does depends on the device and was not
  followed further.
- dnv's flows: set parent is not used. Set external parent is: the CN agent makes a created,
  empty volume an esnap clone of a clone's source with `bdev_lvol_set_parent_bdev` (the
  repository's `doc/llm/cnagent.md` CN14), with every gate that reads the volume suspended for
  the call, so a host's unmap or Write Zeroes across a cluster meets the swap only when a
  suspend ends at its deadline during the call ([open_questions.md](../../open_questions.md) B4).
  A degraded lvol has no bdev, so no host IO, when its external snapshot comes back; a snapshot
  of a volume that still hydrates is deferred by the lab (decision row 72).
